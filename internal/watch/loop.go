package watch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"
)

type Config struct {
	Dir, Folder, Computers, LoaderLink string
	HQ                                 func(map[string]string) (string, string)
	Client                             *http.Client
}

type Packet struct {
	Bytes    []byte
	At       time.Time
	Loopback bool
}

type socket interface {
	Peek(time.Time) (Packet, error)
	Take() error
	Empty() (bool, error)
	Drops() (uint32, error)
	Close() error
	Drain()
}

type reporter interface {
	Ready() bool
	Send(Batch, func(time.Time))
	Close(time.Duration)
}

type owner struct {
	State
	vouched            bool
	saveComputer       bool
	checkTake          atomic.Bool
	lookFailed         bool
	readEnv            bool
	envSent, envDone   int64
	listener           net.Listener
	warned             bool
	clients            map[*client]bool
	requests           chan request
	replaced           func() bool
	lookup             func(context.Context, string, string) ([]netip.Addr, error)
	answers            map[string][]netip.Addr
	cfg                Config
	mem                Memory
	disk               *Saver
	sender             reporter
	results            <-chan Result
	wake               <-chan struct{}
	sock               socket
	open               func() socket
	look               func() ([]Conn, error)
	now                func() time.Time
	notify             func(string)
	stopping           func(context.Context) bool
	env                <-chan map[string]string
	retry              chan struct{}
	facts              atomic.Pointer[destination]
	settling           Settling
	computers          map[netip.Addr]bool
	modified           time.Time
	sequence, saved    int64
	lookAt, extra      time.Time
	looking, again     bool
	rows               chan observation
	resolved           chan map[string][]netip.Addr
	resolving, refresh bool
}

type destination struct{ origin, key string }

func (w *owner) credentials() (string, string, bool) {
	d := w.facts.Load()
	if d == nil {
		return "", "", false
	}
	return d.origin, d.key, d.origin != "" && d.key != ""
}

func environment(ctx context.Context, dir string, events chan<- map[string]string, retry <-chan struct{}, watch func(context.Context, string, []string, func())) {
	changed := make(chan struct{}, 1)
	go watch(ctx, dir, []string{"env", "env.json"}, func() { signal(changed) })
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-retry:
		}
		var env map[string]string
		if b, err := os.ReadFile(filepath.Join(dir, "env.json")); err == nil {
			env, _ = ReadEnv(b)
		}
		select {
		case events <- env:
		case <-ctx.Done():
			return
		}
	}
}

func (w *owner) variables(ctx context.Context, env map[string]string, now time.Time) {
	var changed bool
	if env == nil {
		changed = w.settling.Unreadable(now)
	} else {
		changed = w.settling.Readable(w.Names.Compare(env), now)
	}
	if changed {
		w.Outbox.Variables(w.Core.Number(), now)
	}
	if env == nil {
		return
	}
	origin, key := w.cfg.HQ(env)
	if w.Origin != "" && w.Origin != origin {
		log.Print("watch: origin changed, earlier coverage unknown")
		w.Outbox.Moved(now)
		w.Outbox.Started(w.Core.Number(), now, Missed{Unknown: true})
	}
	w.Origin = origin
	w.facts.Store(&destination{origin, key})
	w.resolve(ctx)
}

func (w *owner) resolve(ctx context.Context) {
	if w.resolving {
		w.refresh = true
		return
	}
	names := w.Names.Other
	if len(names) == 0 {
		w.answers = nil
		w.Core.Addresses = nil
		return
	}
	if w.lookup == nil {
		w.lookup = net.DefaultResolver.LookupNetIP
	}
	previous := w.answers
	w.resolving = true
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		type answer struct {
			name  string
			addrs []netip.Addr
		}
		answers := make(chan answer, len(names))
		for _, name := range names {
			go func() {
				a, err := w.lookup(ctx, "ip", name)
				if err != nil {
					var dns *net.DNSError
					if errors.As(err, &dns) && dns.IsNotFound {
						a = nil
					} else {
						a = previous[name]
					}
				}
				answers <- answer{name, a}
			}()
		}
		next := make(map[string][]netip.Addr, len(names))
		for range names {
			a := <-answers
			next[a.name] = a.addrs
		}
		w.resolved <- next
	}()
}

func (w *owner) computer(k Key) bool {
	if k.Local.Port() != PortSSH || w.cfg.Computers == "" {
		return false
	}
	info, err := os.Stat(w.cfg.Computers)
	if err != nil {
		w.computers = nil
	} else if w.computers == nil || !info.ModTime().Equal(w.modified) {
		w.computers = nil
		var list struct {
			Addresses []netip.Addr
			Vouched   bool
		}
		if b, err := os.ReadFile(w.cfg.Computers); err == nil && json.Unmarshal(b, &list) == nil {
			w.vouched = list.Vouched
			w.modified = info.ModTime()
			w.computers = make(map[netip.Addr]bool)
			for _, a := range list.Addresses {
				w.computers[a.Unmap()] = true
			}
		}
	}
	return w.computers[k.Remote.Addr()]
}

type observation struct {
	rows []Conn
	at   time.Time
	err  error
}

func (w *owner) requestLook(now time.Time) {
	w.lookAt = now.Add(time.Minute)
	if w.looking {
		w.again = true
		return
	}
	w.looking = true
	go func() {
		rows, err := w.look()
		w.rows <- observation{rows, w.now(), err}
	}()
}

func (w *owner) standing(o observation) {
	w.looking = false
	w.lookFailed = o.err != nil
	if o.err == nil {
		var keys []Key
		for _, c := range o.rows {
			if c.State != Established || c.Own() || Way(c.Local.Port()) == "" {
				continue
			}
			if w.computer(c.Key()) && !w.vouched {
				w.Core.Known(c.Key())
			}
			keys = append(keys, c.Key())
		}
		for _, v := range w.Core.Standing(keys, o.at) {
			w.visit(v, o.at)
		}
	}
	if w.again {
		w.again = false
		w.requestLook(w.now())
	}
}

func (w *owner) packet(p Packet, now time.Time) {
	if p.Loopback {
		return
	}
	syn, verdict := ReadPacket(p.Bytes)
	switch verdict {
	case Unclear:
		if w.extra.IsZero() {
			w.extra = now.Add(250 * time.Millisecond)
		}
	case Opens:
		if w.computer(syn.Key) && !w.vouched {
			w.Core.Known(syn.Key)
			return
		}
		if v, fresh := w.Core.Opened(syn, p.At); fresh {
			w.visit(*v, p.At)
		}
	}
}

func (w *owner) save(now time.Time) error {
	if w.sock != nil {
		w.Mark = now
	}
	b, err := json.Marshal(&w.State)
	if err != nil {
		return err
	}
	if err = w.mem.Write(b); err != nil {
		return err
	}
	w.disk.Write(b)
	w.saveComputer = false
	w.sequence, w.saved = w.Outbox.Sequence, w.Core.Last
	return nil
}

func (w *owner) turn(now time.Time, force bool) error {
	w.expire(now)
	for _, v := range w.Core.Due(now) {
		w.Outbox.Visit(v, now)
	}
	w.Outbox.Lost(now, w.Core.Number)
	// Every new connection is safe before its packet leaves the queue. In a flood a save grows
	// with what is remembered, so there a crash may lose up to a second of a visit's extra tries.
	fresh := w.saved != w.Core.Last && len(w.Core.recent) <= 256
	if force || w.saveComputer || fresh || w.sequence != w.Outbox.Sequence || now.Sub(w.Mark) >= time.Second {
		if err := w.save(now); err != nil {
			return err
		}
	}
	for w.sender.Ready() {
		b, ok := w.Outbox.Batch(now)
		if !ok {
			if w.Outbox.Quiet(now) {
				w.sender.Send(w.Outbox.Empty(now), nil)
			}
			break
		}
		w.sender.Send(b, func(at time.Time) {
			for _, i := range b.Items {
				if v := i.Visit; v != nil && i.Tries == 1 && v.Ended == nil {
					log.Printf("watch: %d %s report written after %d ms", v.Newest, v.Way, at.Sub(v.Seen).Milliseconds())
				}
			}
		})
	}
	return nil
}

func (w *owner) result(r Result) {
	now := w.now()
	switch r.Outcome {
	case Kept:
		w.Outbox.Kept(r.Batch, r.Numbers)
	case Refused:
		w.Outbox.Refused(r.Batch, now, w.Core.Number)
	case TooLarge:
		w.Outbox.TooLarge(r.Batch, now, w.Core.Number)
	default:
		w.Outbox.Failed(r.Batch, now)
	}
}

type reading struct {
	p     Packet
	err   error
	alive bool
	taken bool
}

func readPackets(ctx context.Context, s socket, now func() time.Time, out chan<- reading, take <-chan struct{}, check *atomic.Bool) {
	end := now().Add(5 * time.Second)
	for {
		p, err := s.Peek(end)
		alive := !now().Before(end) || errors.Is(err, os.ErrDeadlineExceeded)
		if alive {
			end = now().Add(5 * time.Second)
		}
		select {
		case out <- reading{p: p, err: err, alive: alive}:
		case <-ctx.Done():
			return
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-take:
		}
		if err = s.Take(); err != nil {
			select {
			case out <- reading{err: err}:
			case <-ctx.Done():
			}
			return
		}
		if check.Swap(false) {
			select {
			case out <- reading{taken: true, p: p}:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (w *owner) gap(now time.Time, reason string) {
	log.Printf("watch: not watched, %s", reason)
	w.Outbox.Unwatched(w.Core.Number(), w.LastReading, now, now)
	w.LastReading = now
	w.Mark = now
}

func (w *owner) statistics(now time.Time) error {
	w.Reading = &now
	if err := w.save(now); err != nil {
		return err
	}
	drops, err := w.sock.Drops()
	if err != nil {
		return err
	}
	if drops > 0 {
		w.gap(now, "packets dropped")
		w.requestLook(now)
	}
	w.LastReading = now
	w.Reading = nil
	return nil
}

func (w *owner) nextLook() time.Time {
	if len(w.Core.Visits) > 0 {
		return w.lookAt.Add(-30 * time.Second)
	}
	return w.lookAt
}

func (w *owner) next(now time.Time) time.Duration {
	at := w.nextLook()
	earlier := func(t time.Time, ok bool) {
		if ok && t.Before(at) {
			at = t
		}
	}
	for _, p := range w.Waiting {
		earlier(p.At.Add(proofWindow), true)
	}
	earlier(w.extra, !w.extra.IsZero())
	earlier(w.Core.Next())
	earlier(w.settling.Next())
	if w.sender.Ready() {
		earlier(w.Outbox.Next())
		earlier(w.Outbox.LastSent.Add(4*time.Minute), true)
	}
	return at.Sub(now)
}

func (w *owner) run(ctx context.Context) error {
	workers, cancel := context.WithCancel(context.Background())
	packets := make(chan reading)
	take := make(chan struct{})
	w.rows = make(chan observation, 1)
	w.resolved = make(chan map[string][]netip.Addr, 1)
	defer func() {
		cancel()
		if w.sock != nil {
			w.sock.Close()
		}
	}()
	defer w.sender.Close(500 * time.Millisecond)
	now := w.now()
	w.Core.vouch = w.vouch
	w.requestLook(now)
	if w.sock != nil {
		go readPackets(workers, w.sock, w.now, packets, take, &w.checkTake)
	} else {
		log.Print("watch: not watched, packet socket unavailable")
	}
	if err := w.turn(now, true); err != nil {
		return err
	}
	w.Outbox.announce = w.announce
	w.clients = make(map[*client]bool)
	if w.requests == nil {
		w.requests = make(chan request)
	}
	w.listen(workers)
	defer func() {
		if w.listener != nil {
			w.listener.Close()
		}
	}()
	var heartbeat <-chan time.Time
	if w.sock == nil {
		fallback := time.NewTicker(5 * time.Second)
		defer fallback.Stop()
		heartbeat = fallback.C
	}
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	stop := ctx.Done()
	var draining bool
	for {
		timer.Reset(w.next(w.now()))
		var ack, force, exit bool
		var err error
		var read chan struct{}
		if w.readEnv {
			read = w.retry
		}
		select {
		case <-stop:
			w.notify("STOPPING=1")
			stop = nil
			if w.stopping(context.Background()) && w.sock != nil {
				draining = true
				w.sock.Drain()
			} else {
				exit = true
			}
		case r := <-w.requests:
			force = w.request(r)
		case r := <-packets:
			if r.alive {
				w.notify("WATCHDOG=1")
			}
			switch {
			case r.taken:
				force, err = w.checkPackets(r.p.At)
			case r.err == nil:
				w.packet(r.p, w.now())
				ack = true
			case draining && errors.Is(r.err, io.EOF):
				if err := w.statistics(w.now()); err != nil {
					return err
				}
				w.Clean = true
				exit = true
			case !errors.Is(r.err, os.ErrDeadlineExceeded):
				return r.err
			}
		case o := <-w.rows:
			w.standing(o)
			// Both environment channels are unbuffered. Once the worker takes
		// this request, the next result must come from a new file read.
		case read <- struct{}{}:
			w.readEnv = false
			w.envSent++
			force, err = w.checkPackets(time.Time{})
		case env := <-w.env:
			w.envDone = w.envSent
			force = env != nil && (!w.Names.Ready || w.Origin == "")
			w.variables(workers, env, w.now())
		case a := <-w.resolved:
			w.resolving = false
			w.answers = a
			if w.refresh {
				w.refresh = false
				w.resolve(workers)
			} else {
				w.Core.Addresses = Pair(slices.Collect(maps.Values(a)))
			}
		case r := <-w.results:
			w.result(r)
			force = r.Outcome == Kept
		case <-w.wake:
		case <-heartbeat:
			w.notify("WATCHDOG=1")
		case <-tick.C:
			now = w.now()
			if w.sock != nil {
				if err := w.statistics(now); err != nil {
					return err
				}
				force = true
			} else if w.sock = w.open(); w.sock != nil {
				heartbeat = nil
				w.gap(now, "packet capture resumed")
				go readPackets(workers, w.sock, w.now, packets, take, &w.checkTake)
			} else if now.Sub(w.LastReading) >= 5*time.Minute {
				w.gap(now, "packet socket unavailable")
			}
		case <-minute.C:
			w.listen(workers)
			if !draining && w.replaced != nil && w.replaced() {
				exit = true
			} else {
				w.resolve(workers)
			}
			force = true
		case <-timer.C:
			now = w.now()
			if w.settling.Retry(now) {
				w.readEnv = true
				w.settling.retry = time.Time{}
			}
			if w.settling.Due(now) {
				w.Outbox.Variables(w.Core.Number(), now)
			}
			if !w.extra.IsZero() && !now.Before(w.extra) {
				w.extra = time.Time{}
				w.requestLook(now)
			}
			if !now.Before(w.nextLook()) {
				w.requestLook(now)
			}
		}
		if err != nil {
			return err
		}
		if err := w.turn(w.now(), force || exit); err != nil {
			return err
		}
		w.answer(w.now())
		if ack {
			take <- struct{}{}
		}
		if exit {
			w.disk.Flush(time.Second)
			return nil
		}
	}
}
