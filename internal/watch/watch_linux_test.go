package watch

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

type queue struct {
	packets []Packet
	closed  chan struct{}
	frozen  bool
	drops   func()
}

func (q *queue) Peek(end time.Time) (Packet, error) {
	if len(q.packets) > 0 {
		return q.packets[0], nil
	}
	if !q.frozen {
		select {
		case <-time.After(time.Until(end)):
			return Packet{}, os.ErrDeadlineExceeded
		case <-q.closed:
		}
	} else {
		<-q.closed
	}
	return Packet{}, io.EOF
}
func (q *queue) Drain()      { close(q.closed) }
func (q *queue) Take() error { q.packets = q.packets[1:]; return nil }
func (q *queue) Close() error {
	select {
	case <-q.closed:
	default:
		close(q.closed)
	}
	return nil
}
func (q *queue) Drops() (uint32, error) {
	if q.drops != nil {
		q.drops()
		return 1, nil
	}
	return 0, nil
}

type journal struct {
	data   []byte
	writes int
}

func (j *journal) Read() ([]byte, bool) { return j.data, j.data != nil }
func (j *journal) Write(b []byte) error { j.data = b; j.writes++; return nil }

type sink struct {
	empty int
	items []Item
	check func(Item)
}

func (s *sink) Ready() bool { return true }
func (s *sink) Send(b Batch, _ func(time.Time)) {
	if len(b.Items) == 0 {
		s.empty++
	}
	for _, i := range b.Items {
		s.items = append(s.items, i)
		if i.Visit != nil && s.check != nil {
			s.check(i)
		}
	}
}
func (s *sink) Close(time.Duration) {}
func opening(port uint16) Packet {
	return Packet{Bytes: packet4(5, 0, 6, tcpHeader(port, 2)), At: time.Now()}
}

func fixture(q *queue, j *journal, s *sink) *owner {
	q.closed = make(chan struct{})
	st, _, _ := Begin(Found{Socket: true, Memory: DecodeState(j.data), Now: time.Now(), Boot: "same", ContainerStart: time.Now()})
	return &owner{
		State: st, sock: q, mem: j, sender: s, now: time.Now,
		disk:   &Saver{save: func([]byte) error { return nil }},
		look:   func() ([]Conn, error) { return nil, nil },
		notify: func(string) {}, stopping: func(context.Context) bool { return false },
	}
}

func startOwner(t *testing.T, w *owner) func() {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.run(ctx) }()
	synctest.Wait()
	return func() {
		cancel()
		if err := receive(t, done); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOwnerOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &queue{packets: []Packet{opening(22)}}
		j, s := new(journal), new(sink)
		checked := false
		s.check = func(i Item) {
			checked = true
			st := DecodeState(j.data)
			if st == nil || len(st.Core.Visits) != 1 || st.Core.Visits[0].Number != i.Number || len(q.packets) != 1 {
				t.Error("send needs the saved visit and the queued packet")
			}
		}
		stop := startOwner(t, fixture(q, j, s))
		if !checked || len(q.packets) != 0 {
			t.Error("packet did not reach the sender and leave the queue")
		}
		stop()
	})
}

func TestOwnerCrash(t *testing.T) {
	for _, cut := range []string{"peek", "memory", "send", "take"} {
		t.Run(cut, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := opening(22)
				q := &queue{packets: []Packet{p}}
				j, s := new(journal), new(sink)
				w := fixture(q, j, s)
				j.data = snapshot(t, w.State)
				before := j.data
				var saved []byte
				s.check = func(Item) { saved = j.data }
				stop := startOwner(t, w)
				after := j.data
				stop()
				switch cut {
				case "peek":
					j.data = before
				case "memory", "send":
					j.data = saved
				case "take":
					j.data = after
				}
				if cut != "take" {
					q.packets = []Packet{p}
				}
				if cut == "peek" || cut == "memory" {
					s.items = nil
				}
				s.check = nil
				time.Sleep(2 * time.Second)
				w = fixture(q, j, s)
				stop = startOwner(t, w)
				defer stop()
				numbers := map[int64]bool{}
				for _, i := range s.items {
					if i.Visit != nil {
						numbers[i.Number] = true
						if i.Visit.Times != 1 {
							t.Error("counted twice")
						}
					}
				}
				if len(numbers) != 1 || len(w.Core.Visits) != 1 || w.Core.Visits[0].Times != 1 || !numbers[w.Core.Visits[0].Number] {
					t.Error("lost or repeated visit")
				}
				for _, i := range w.Outbox.Items {
					if i.Started != nil && i.Number > 1 && string(i.Started.MissedFrom) != "null" {
						t.Error("reported a gap")
					}
				}
				if DecodeState(j.data) == nil || DecodeState(j.data).Core.Last != w.Core.Last {
					t.Error("restart did not save its result")
				}
			})
		})
	}
}

func TestOwnerBlocked(t *testing.T) {
	for _, mode := range []string{"hanging", "refused"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := &queue{packets: []Packet{opening(22), opening(65436)}}
				s := new(sink)
				w := fixture(q, new(journal), s)
				release := make(chan struct{})
				called := false
				w.disk.save = func([]byte) error {
					called = true
					if mode == "hanging" {
						<-release
					}
					return os.ErrPermission
				}
				stop := startOwner(t, w)
				if !called || len(q.packets) != 0 || len(w.Core.Visits) != 2 || len(s.items) < 2 || s.items[len(s.items)-1].Visit == nil {
					t.Error("expected disk write and both packets without replies")
				}
				close(release)
				stop()
			})
		})
	}
}

func TestOwnerSources(t *testing.T) {
	for _, mode := range []string{"loopback", "computer", "standing", "address"} {
		t.Run(mode, func(t *testing.T) {
			path := t.TempDir() + "/computers"
			if err := os.WriteFile(path, []byte(`{"addresses":["192.0.2.1"]}`), 0600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				p := opening(22)
				q := &queue{}
				s := new(sink)
				w := fixture(q, new(journal), s)
				want := ""
				switch mode {
				case "loopback":
					p.Loopback = true
					q.packets = []Packet{p}
				case "computer":
					w.cfg.Computers = path
					q.packets = []Packet{p, opening(65436)}
					want = "zerops"
				case "standing":
					k := visitPacket()
					w.look = func() ([]Conn, error) { return []Conn{{k.Local, k.Remote, Established}}, nil }
					want = "ssh"
				case "address":
					w.Core.Addresses = Addresses{visitPacket().Remote.Addr(): netip.MustParseAddr("2001:db8::1")}
					q.packets = []Packet{p}
					want = "ssh"
				}
				stop := startOwner(t, w)
				defer stop()
				if mode == "address" {
					time.Sleep(16 * time.Minute)
					synctest.Wait()
				}
				got := ""
				for _, i := range s.items {
					if i.Visit != nil {
						if mode == "address" && i.Visit.Address != "2001:db8::1" {
							t.Error("address changed")
						}
						if i.Visit.Ended == nil {
							got += i.Visit.Way
						}
					}
				}
				if got != want {
					t.Errorf("ways %q, want %q", got, want)
				}
			})
		})
	}
}

func TestOwnerNewComputer(t *testing.T) {
	path := t.TempDir() + "/computers"
	w := fixture(new(queue), new(journal), new(sink))
	w.cfg.Computers = path
	for i, addr := range []string{"192.0.2.1", "192.0.2.3"} {
		if err := os.WriteFile(path, []byte(`{"addresses":["`+addr+`"]}`), 0600); err != nil {
			t.Fatal(err)
		}
		modified := visitStart.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		p := opening(22)
		p.At = visitStart.Add(time.Duration(i) * time.Millisecond)
		p.Bytes[15] = netip.MustParseAddr(addr).As4()[3]
		w.packet(p, p.At)
	}
	if len(w.Core.Visits) != 0 {
		t.Error("counted a computer as a visitor")
	}
}

func TestOwnerLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := fixture(new(queue), new(journal), new(sink))
		w.Names.Other = []string{"service"}
		four, six := visitPacket().Remote.Addr(), netip.MustParseAddr("2001:db8::1")
		calls := 0
		w.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
			calls++
			switch calls {
			case 1:
				return []netip.Addr{four, six}, nil
			case 2:
				return nil, context.DeadlineExceeded
			default:
				return nil, &net.DNSError{IsNotFound: true}
			}
		}
		defer startOwner(t, w)()
		for i, want := range []netip.Addr{six, six, four} {
			time.Sleep(time.Minute)
			synctest.Wait()
			s := visitPacket()
			s.Seq = uint32(i)
			if v, _ := w.Core.Opened(s, time.Now()); v.Address != want {
				t.Errorf("lookup %d gave %v, want %v", i+1, v.Address, want)
			}
		}
	})
}

func TestOwnerEnv(t *testing.T) {
	for _, mode := range []string{"same", "changed", "moved"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := make(chan map[string]string, 1)
				w := fixture(new(queue), new(journal), new(sink))
				w.env = env
				w.cfg.HQ = func(m map[string]string) (string, string) { return m["destination"], "sample" }
				old := map[string]string{"destination": "first"}
				w.Names.Compare(old)
				w.Origin = "first"
				w.State, _, _ = Begin(Found{Memory: DecodeState(snapshot(t, w.State)), Boot: "same", Socket: true, Now: time.Now()})
				if mode == "changed" {
					old["field"] = "new"
				}
				if mode == "moved" {
					old["destination"] = "second"
				}
				env <- old
				stop := startOwner(t, w)
				defer stop()
				n := 0
				for _, i := range w.Outbox.Items {
					if i.Variables {
						n++
					}
				}
				if !w.Names.Ready || len(env) != 0 || n != map[string]int{"same": 0, "changed": 1, "moved": 1}[mode] {
					t.Errorf("comparison pending %d, changes %d", len(env), n)
				}
				if mode == "moved" {
					last := w.Outbox.Items[len(w.Outbox.Items)-1]
					if w.Origin != "second" || w.Outbox.Generation != 1 || last.Started == nil || len(last.Started.MissedFrom) != 0 {
						t.Error("missing new origin or unknown start")
					}
				}
			})
		})
	}
}

func TestOwnerWatchdog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &queue{frozen: true}
		w := fixture(q, new(journal), new(sink))
		beats := 0
		w.notify = func(s string) {
			if s == "WATCHDOG=1" {
				beats++
			}
		}
		stop := startOwner(t, w)
		time.Sleep(12 * time.Second)
		synctest.Wait()
		if beats != 0 || w.Mark.Equal(time.Now().Add(-12*time.Second)) {
			t.Error("owner must keep working without feeding a frozen reader")
		}
		stop()
	})
}

func TestOwnerNoSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := new(journal)
		w := fixture(new(queue), j, new(sink))
		w.sock = nil
		w.open = func() socket { return nil }
		end := time.Now()
		w.replaced = func() bool { return time.Since(end) >= 2*time.Minute }
		if err := w.run(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, gap, _ := Begin(Found{Memory: DecodeState(j.data), Boot: "same", Now: time.Now()})
		if gap.From == nil || !gap.From.Equal(end) {
			t.Errorf("missed from %v, want %v", gap.From, end)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		w := fixture(new(queue), new(journal), new(sink))
		w.sock = nil
		attempts := 0
		w.open = func() socket {
			attempts++
			if attempts == 61 {
				return &queue{closed: make(chan struct{})}
			}
			return nil
		}
		stop := startOwner(t, w)
		time.Sleep(611 * time.Second)
		synctest.Wait()
		gaps := 0
		for _, i := range w.Outbox.Items {
			if i.Unwatched != nil {
				gaps++
			}
		}
		if gaps != 3 || attempts != 61 {
			t.Errorf("%d intervals in %d attempts", gaps, attempts)
		}
		stop()
	})
}

func TestOwnerStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := new(journal)
		w := fixture(&queue{packets: []Packet{opening(22)}}, j, new(sink))
		w.stopping = func(context.Context) bool { return true }
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := w.run(ctx); err != nil {
			t.Fatal(err)
		}
		var st State
		if json.Unmarshal(j.data, &st) != nil || !st.Clean || len(st.Core.Visits) != 1 {
			t.Fatal("did not drain and save a clean stop")
		}
		_, gap, _ := Begin(Found{Disk: st, Status: Whole, Boot: "next", Now: time.Now(), TakeClean: func() bool { return true }})
		if gap != (Missed{}) {
			t.Error("gap after clean stop")
		}
	})
}

func TestOwnerDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := new(journal)
		read := false
		q := &queue{drops: func() {
			st := DecodeState(j.data)
			if st == nil || st.Reading == nil {
				t.Error("read without saving the reading first")
			}
			read = true
		}}
		w := fixture(q, j, new(sink))
		looks := 0
		w.look = func() ([]Conn, error) { looks++; return nil, nil }
		stop := startOwner(t, w)
		defer stop()
		time.Sleep(11 * time.Second)
		synctest.Wait()
		st := DecodeState(j.data)
		if !read || looks != 2 || st == nil || st.Reading != nil || len(st.Outbox.Items) != 2 || st.Outbox.Items[1].Unwatched == nil {
			t.Error("missing interval or look after drops")
		}
	})
}

func TestOwnerBurst(t *testing.T) {
	for _, tries := range []int{10, 3000} {
		t.Run(strconv.Itoa(tries), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := new(queue)
				for n := range tries {
					p := opening(22)
					p.Bytes[20], p.Bytes[21] = byte(n>>8), byte(n)
					q.packets = append(q.packets, p)
				}
				j := new(journal)
				w := fixture(q, j, new(sink))
				defer startOwner(t, w)()
				// What a crash would leave now: every try of a person, and of a flood what the last second saved.
				if saved := DecodeState(j.data).Core.Visits[0].Times; tries == 10 && saved != tries {
					t.Errorf("a crash would lose %d of %d tries", tries-saved, tries)
				}
				if j.writes > 300 {
					t.Errorf("a flood saved %d times", j.writes)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if saved := DecodeState(j.data).Core.Visits[0].Times; saved != tries {
					t.Errorf("gathered %d of %d tries", saved, tries)
				}
			})
		})
	}
}

func TestOwnerReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := new(journal)
		w := fixture(new(queue), j, new(sink))
		w.replaced = func() bool { return true }
		done := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { done <- w.run(ctx) }()
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil || j.data == nil || DecodeState(j.data).Clean {
				t.Error("wrong replacement state")
			}
		default:
			t.Error("did not exit for replacement")
		}
	})
}

func TestOwnerFolder(t *testing.T) {
	dir := t.TempDir()
	write := func(name, value string) {
		if err := os.WriteFile(dir+"/"+name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("env.json", "{}")
	events := make(chan map[string]string, 8)
	retry := make(chan struct{}, 1)
	files := make(chan string)
	go environment(t.Context(), dir, events, retry, func(ctx context.Context, dir string, names []string, changed func()) {
		changed()
		for name := range files {
			if slices.Contains(names, name) {
				changed()
			}
		}
	})
	defer close(files)
	if receive(t, events) == nil {
		t.Fatal("missing baseline")
	}
	write("health", "ok")
	files <- "health"
	select {
	case <-events:
		t.Error("read environment on a health check")
	case <-time.After(25 * time.Millisecond):
	}
	write("env.json", `{"field":"new"}`)
	files <- "env.json"
	if receive(t, events)["field"] != "new" {
		t.Error("missed environment change")
	}
}

func TestRun(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires root on linux")
	}
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("LISTEN_PID", "")
	dir := t.TempDir()
	write := func(name, value string) {
		if err := os.WriteFile(dir+"/"+name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("env.json", "{}")
	var source net.IP
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			source = ip.IP
			break
		}
	}
	if source != nil {
		l, err := net.Listen("tcp4", "127.0.0.1:65436")
		if err != nil {
			t.Fatal("cannot listen on the watched port")
		}
		defer l.Close()
		dial := net.Dialer{LocalAddr: &net.TCPAddr{IP: source}, Timeout: time.Second}
		c, err := dial.Dial("tcp4", l.Addr().String())
		if err != nil {
			t.Fatal("cannot connect from the second address")
		}
		defer c.Close()
	}
	reports := make(chan reportItem, 32)
	srv := reportServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			return
		}
		var body struct{ Items []reportItem }
		if r.ProtoMajor != 2 || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("expected an HTTP/2 report")
			return
		}
		var kept []int64
		for _, i := range body.Items {
			kept = append(kept, i.Number)
			reports <- i
		}
		json.NewEncoder(w).Encode(map[string][]int64{"kept": kept})
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{Dir: dir, Folder: dir, Client: srv.Client(), HQ: func(map[string]string) (string, string) { return srv.URL, "sample" }})
	}()
	defer func() {
		cancel()
		if err := receive(t, done); err != nil {
			t.Error(err)
		}
	}()
	started, visit := false, source == nil
	for !started || !visit {
		i := receive(t, reports)
		started = started || i.Started != nil
		visit = visit || i.Visit != nil && i.Visit.Way == "zerops" && i.Visit.Address == source.String()
	}
	write("health", "ok")
	write("env.json", `{"field":"new"}`)
	for !receive(t, reports).Variables {
	}
}

func TestOwnerQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := new(sink)
		w := fixture(new(queue), new(journal), s)
		stop := startOwner(t, w)
		defer stop()
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if s.empty != 1 {
			t.Errorf("got %d empty reports", s.empty)
		}
	})
}

func TestOwnerInFlightOrigin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := fixture(new(queue), new(journal), nil)
		w.facts.Store(&destination{"https://first.invalid", "one"})
		hosts := make(chan string, 1)
		s := NewSender(w.credentials, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hosts <- r.URL.Host
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})})
		defer s.Close(0)
		w.sender = s
		if err := w.turn(time.Now(), true); err != nil {
			t.Fatal(err)
		}
		w.facts.Store(&destination{"https://second.invalid", "two"})
		if receive(t, hosts) != "first.invalid" {
			t.Error("an earlier batch followed the new destination")
		}
	})
}

func TestOwnerRetryEnv(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := make(chan map[string]string, 1)
		w := fixture(new(queue), new(journal), new(sink))
		w.cfg.HQ = func(m map[string]string) (string, string) { return "first", "sample" }
		w.env = env
		w.retry = make(chan struct{}, 1)
		env <- map[string]string{"field": "first"}
		stop := startOwner(t, w)
		defer stop()
		env <- nil
		for n := range 5 {
			time.Sleep(20 * time.Millisecond)
			synctest.Wait()
			select {
			case <-w.retry:
			default:
				t.Fatalf("missing retry %d", n)
			}
			env <- nil
		}
		synctest.Wait()
		if _, _, ok := w.credentials(); !ok || len(w.Outbox.Items) != 2 || !w.Outbox.Items[1].Variables {
			t.Fatal("unreadable file lost the destination or change")
		}
		env <- map[string]string{"field": "second"}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(w.Outbox.Items) != 3 || !w.Outbox.Items[2].Variables {
			t.Error("missing trailing change")
		}
	})
}

func TestOwnerDelayedLook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := fixture(&queue{packets: []Packet{{}, {}}}, new(journal), new(sink))
		calls := 0
		hold := make(chan struct{})
		w.look = func() ([]Conn, error) { calls++; <-hold; return nil, nil }
		stop := startOwner(t, w)
		defer stop()
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if calls != 1 || !w.again {
			t.Error("expected one pending look")
		}
		close(hold)
		synctest.Wait()
		if calls != 2 {
			t.Error("missing second look")
		}
	})
}

func TestOwnerFinalDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := fixture(&queue{drops: func() {}}, new(journal), new(sink))
		w.stopping = func(context.Context) bool { return true }
		stop := startOwner(t, w)
		stop()
		if !w.Clean || len(w.Outbox.Items) != 2 || w.Outbox.Items[1].Unwatched == nil {
			t.Fatal("clean stop lost the last drops")
		}
	})
}

func TestOwnerUnchanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j := new(journal)
		w := fixture(new(queue), j, new(sink))
		env := make(chan map[string]string, 5)
		w.env = env
		w.cfg.HQ = func(map[string]string) (string, string) { return "first", "sample" }
		for range cap(env) {
			env <- map[string]string{}
		}
		stop := startOwner(t, w)
		defer stop()
		st := DecodeState(j.data)
		if st == nil || !st.Names.Ready || st.Origin != "first" || j.writes != 2 {
			t.Errorf("%d writes for start and one baseline", j.writes)
		}
	})
}
