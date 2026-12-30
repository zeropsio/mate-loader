package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type doorQueue struct {
	*queue
	remaining atomic.Int32
	release   chan struct{}
	taking    chan struct{}
	hold      chan struct{}
	checked   chan struct{}
	endless   bool
}

func (q *doorQueue) Peek(end time.Time) (Packet, error) {
	select {
	case <-q.closed:
		return Packet{}, io.EOF
	case <-q.release:
	}
	if q.endless && len(q.packets) == 0 {
		return Packet{At: time.Now(), Loopback: true}, nil
	}
	return q.queue.Peek(end)
}

func (q *doorQueue) Take() error {
	if q.hold != nil {
		signal(q.taking)
		select {
		case <-q.hold:
		case <-q.closed:
			return io.EOF
		}
	}
	if len(q.packets) > 0 {
		q.remaining.Add(-1)
		return q.queue.Take()
	}
	return nil
}

func (q *doorQueue) Empty() (bool, error) {
	signal(q.checked)
	return !q.endless && q.remaining.Load() == 0, nil
}

type line struct {
	Hello struct {
		Container string
		Number    int64
	}
	Closing struct {
		Number, Visit      int64
		Kind, Way, Address string
		At                 time.Time
		Computer           bool
	}
	Read, Told, Unknown string
	Now                 time.Time
	Number              int64
}

type peer struct {
	net.Conn
	d *json.Decoder
}

func (c peer) ask(t *testing.T, s string) {
	t.Helper()
	if _, err := fmt.Fprintln(c, s); err != nil {
		t.Fatal(err)
	}
}

func (c peer) next(t *testing.T) line {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var l line
	if err := c.d.Decode(&l); err != nil {
		t.Fatal(err)
	}
	return l
}

type house struct {
	*owner
	ctx      context.Context
	envStart chan struct{}
	q        *doorQueue
	offset   atomic.Int64
	results  chan Result
}

func home(t *testing.T, j *journal) *house {
	t.Helper()
	dir := t.TempDir()
	q := &doorQueue{queue: new(queue), release: make(chan struct{}), checked: make(chan struct{}, 1)}
	h := &house{owner: fixture(q.queue, j, new(sink)), q: q, results: make(chan Result)}
	h.sock = q
	h.now = func() time.Time { return time.Now().Add(time.Duration(h.offset.Load())) }
	h.cfg = Config{Folder: dir, Computers: dir + "/computers", HQ: func(map[string]string) (string, string) { return "same", "" }}
	h.owner.results = h.results
	h.write(t, "env.json", "{}")
	h.Names.Compare(map[string]string{})
	return h
}

func (h *house) write(t *testing.T, name, s string) {
	t.Helper()
	if err := os.WriteFile(h.cfg.Folder+"/"+name, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}

func (h *house) start(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	h.ctx = ctx
	h.q.remaining.Store(int32(len(h.q.packets)))
	h.requests = make(chan request)

	events := make(chan map[string]string)
	h.env = events
	h.retry = make(chan struct{})
	go func() {
		if h.envStart != nil {
			select {
			case <-h.envStart:
			case <-ctx.Done():
				return
			}
		}
		environment(ctx, h.cfg.Folder, events, h.retry, func(context.Context, string, []string, func()) {})
	}()
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := receive(t, done); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func (h *house) dial(t *testing.T, n int64) peer {
	t.Helper()
	conn, server := net.Pipe()
	go serve(h.ctx, server, h.requests)
	t.Cleanup(func() { conn.Close() })
	c := peer{conn, json.NewDecoder(conn)}
	if got := c.next(t).Hello; got.Number != n || got.Container != h.Container {
		t.Fatalf("hello %+v", got)
	}
	return c
}

func TestDoorPackets(t *testing.T) {
	for _, mode := range []string{"six", "between", "stream", "drops", "failed", "absent"} {
		t.Run(mode, func(t *testing.T) {
			h := home(t, new(journal))
			q := h.q
			switch mode {
			case "six", "between":
				for i := range 6 {
					p := opening(22)
					p.Bytes[21] = byte(i)
					q.packets = append(q.packets, p)
				}
				if mode == "between" {
					q.hold = make(chan struct{})
					q.taking = make(chan struct{}, 1)
				}
			case "stream":
				q.endless = true
			case "drops":
				q.drops = func() {}
			case "failed":
				h.look = func() ([]Conn, error) { return nil, os.ErrPermission }
			case "absent":
				h.sock = nil
			}
			var at time.Time
			if len(q.packets) > 0 {
				at = q.packets[5].At
				h.now = func() time.Time { return at }
			}
			h.start(t)
			c := h.dial(t, 1)
			if q.hold != nil {
				close(q.release)
				receive(t, q.taking)
			}
			c.ask(t, `{"read":"a"}`)
			if mode == "absent" || mode == "failed" {
				if l := c.next(t); l.Read != "a" || l.Unknown == "" {
					t.Fatal(l)
				}
				return
			}
			receive(t, q.checked)
			if q.hold != nil {
				close(q.hold)
			} else {
				close(q.release)
			}
			n := int64(1)
			if !at.IsZero() {
				for range 6 {
					n++
					v := c.next(t).Closing
					if v.Number != n || v.Visit != 2 || v.Kind != "visit" || v.Way != "ssh" || v.Address != "192.0.2.1" || n == 7 && !v.At.Equal(at) {
						t.Fatal(v)
					}
				}
			}
			if mode == "drops" {
				n++
				if v := c.next(t).Closing; v.Kind != "unwatched" || v.Number != n {
					t.Fatal(v)
				}
			}
			if l := c.next(t); l.Read != "a" || l.Number != n || l.Now.IsZero() {
				t.Fatal(l)
			}
		})
	}
}

func TestDoorEnvironment(t *testing.T) {
	h := home(t, new(journal))
	h.start(t)
	c := h.dial(t, 1)
	for _, s := range []string{"one", "two"} {
		h.write(t, "env.json", `{"value":"`+s+`"}`)
		c.ask(t, `{"read":"`+s+`"}`)
		if v := c.next(t).Closing; v.Kind != "variables" {
			t.Fatal(v)
		}
		if l := c.next(t); l.Read != s {
			t.Fatal(l)
		}
	}
}

func TestDoorTold(t *testing.T) {
	j := new(journal)
	h := home(t, j)
	h.Outbox.Items = nil
	h.Core.Last = 10
	h.Outbox.Variables(h.Core.Number(), visitStart)
	h.Outbox.Variables(h.Core.Number(), visitStart)
	b := send(t, &h.Outbox, visitStart, 11, 12)
	stop := h.start(t)
	c := h.dial(t, 12)
	h.results <- Result{Batch: b, Numbers: []int64{12}, Outcome: Kept}
	c.ask(t, `{"told":"both","number":12}
{"told":"first","number":10}`)
	if l := c.next(t); l.Told != "first" || l.Number != 12 {
		t.Fatal(l)
	}
	h.results <- Result{Batch: b, Numbers: []int64{11}, Outcome: Kept}
	if l := c.next(t); l.Told != "both" || l.Number != 12 {
		t.Fatal(l)
	}
	stop()
	h = home(t, j)
	h.start(t)
	c = h.dial(t, 13)
	c.ask(t, `{"told":"again","number":12}`)
	if l := c.next(t); l.Told != "again" || l.Number != 12 {
		t.Fatal(l)
	}
}

func TestDoorComputer(t *testing.T) {
	for _, mode := range []string{"before", "after", "late", "restart", "legacy", "standing"} {
		t.Run(mode, func(t *testing.T) {
			j := new(journal)
			h := home(t, j)
			list := `{"addresses":["192.0.2.1"],"vouched":true}`
			if mode == "legacy" {
				list = `{"addresses":["192.0.2.1"]}`
			}
			h.write(t, "computers", list)
			p := opening(22)
			if mode == "standing" {
				h.q.drops = func() {}
				var looks atomic.Int32
				h.look = func() ([]Conn, error) {
					if looks.Add(1) == 1 {
						return nil, nil
					}
					k := visitPacket()
					return []Conn{{k.Local, k.Remote, Established}}, nil
				}
			} else {
				h.q.packets = []Packet{p, p}
			}
			stop := h.start(t)
			c := h.dial(t, 1)
			if mode == "before" {
				c.ask(t, `{"mine":"192.0.2.1"}`)
			}
			c.ask(t, `{"read":"start"}`)
			receive(t, h.q.checked)
			close(h.q.release)
			if mode == "legacy" {
				if l := c.next(t); l.Read != "start" || l.Number != 1 {
					t.Fatal(l)
				}
				return
			}
			if mode == "standing" {
				if l := c.next(t); l.Closing.Kind != "unwatched" {
					t.Fatal(l)
				}
			}
			v := c.next(t).Closing
			if !v.Computer || v.Visit != v.Number || v.Address != "192.0.2.1" {
				t.Fatal(v)
			}
			if l := c.next(t); l.Read != "start" {
				t.Fatal(l)
			}
			if mode == "late" {
				h.offset.Store(int64(25 * time.Second))
			}
			if mode == "after" || mode == "late" {
				c.ask(t, `{"mine":"192.0.2.1"}
{"told":"sync","number":0}`)
				if l := c.next(t); l.Told != "sync" {
					t.Fatal(l)
				}
			}
			if mode == "restart" {
				stop()
				h = home(t, j)
				h.write(t, "computers", list)
				h.start(t)
				c = h.dial(t, 3)
			}
			h.offset.Store(int64(31 * time.Second))
			c.ask(t, `{"read":"end"}`)
			if mode == "restart" || mode == "standing" {
				got := c.next(t).Closing
				if mode == "standing" {
					other := c.next(t).Closing
					if got.Kind == "unwatched" {
						got, other = other, got
					}
					if other.Kind != "unwatched" {
						t.Fatal(other)
					}
				}
				if got.Kind != "visit" || got.Computer || got.Number != v.Number || got.Visit != v.Visit || !got.At.Equal(v.At) {
					t.Fatal(got)
				}
			}
			if l := c.next(t); l.Read != "end" {
				t.Fatal(l)
			}
			stop()
			visits := 0
			for _, i := range h.sender.(*sink).items {
				if i.Visit != nil {
					visits++
					if i.Number != v.Number || !i.Visit.Began.Equal(v.At) {
						t.Fatal(i)
					}
				}
			}
			want := 0
			if mode == "restart" || mode == "standing" {
				want = 1
			}
			if visits != want {
				t.Fatal(visits)
			}
		})
	}
}

func TestDoorSlow(t *testing.T) {
	h := home(t, new(journal))
	h.start(t)
	slow := h.dial(t, 1)
	fast := h.dial(t, 1)
	slow.SetWriteDeadline(time.Now().Add(time.Second))
	msg := `{"told":"` + strings.Repeat("x", 3900) + `","number":0}` + "\n"
	if _, err := io.WriteString(slow, strings.Repeat(msg, 1024)); err != io.ErrClosedPipe {
		t.Errorf("slow client write returned %v", err)
	}
	fast.ask(t, `{"read":"ok"}`)
	if l := fast.next(t); l.Read != "ok" {
		t.Fatal(l)
	}
}

func TestDoorSharedRead(t *testing.T) {
	h := home(t, new(journal))
	h.q.drops = func() {}
	h.envStart = make(chan struct{})
	h.start(t)
	c := h.dial(t, 1)
	c.ask(t, `{"read":"one"}
{"read":"two"}
{"told":"sync","number":0}`)
	if l := c.next(t); l.Told != "sync" {
		t.Fatal(l)
	}
	close(h.envStart)
	if l := c.next(t); l.Closing.Kind != "unwatched" {
		t.Fatal(l)
	}
	for _, id := range []string{"one", "two"} {
		if l := c.next(t); l.Read != id || l.Number != 2 {
			t.Fatal(l)
		}
	}
}

func TestDoorBadLine(t *testing.T) {
	h := home(t, new(journal))
	h.start(t)
	for _, s := range []string{`{"read":"a","read":"b"}`, `{"told":"a"}`, `{"mine":"bad"}`, `{"read":"` + strings.Repeat("x", 4096) + `"}`} {
		c := h.dial(t, 1)
		c.SetDeadline(time.Now().Add(time.Second))
		fmt.Fprintln(c, s)
		if _, err := c.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("bad line got %v", err)
		}
	}
}

func TestDoorReplacement(t *testing.T) {
	var w owner
	w.Outbox.Variables(w.Core.Number(), visitStart)
	w.Outbox.Refused(send(t, &w.Outbox, visitStart, 1), visitStart, w.Core.Number)
	restoreBox(t, &w.Outbox)
	if !w.pending(1) {
		t.Fatal("the gap that replaced change 1 still needs an answer")
	}
	w.Outbox.Kept(send(t, &w.Outbox, visitStart, 2), []int64{2})
	if w.pending(1) || w.Outbox.Highest != 2 {
		t.Fatal("the gap covers change 1")
	}
}

func TestDoorOverflow(t *testing.T) {
	for _, kind := range []string{"variables", "visit"} {
		t.Run(kind, func(t *testing.T) {
			var w owner
			for range maxPending + 1 {
				n := w.Core.Number()
				if kind == "visit" {
					v := pendingVisit(n, visitStart)
					w.Outbox.Visit(v.end(), visitStart)
				} else {
					w.Outbox.Variables(n, visitStart)
				}
			}
			w.Outbox.Lost(visitStart, w.Core.Number)
			w.Outbox.Moved(visitStart)
			if !w.pending(1) {
				t.Fatal("the report that covers 1 still needs an answer")
			}
		})
	}
}
