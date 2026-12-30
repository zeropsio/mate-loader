package watch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"
)

type closing struct {
	Number   int64     `json:"number"`
	Kind     string    `json:"kind"`
	At       time.Time `json:"at"`
	Visit    int64     `json:"visit,omitempty"`
	Way      string    `json:"way,omitempty"`
	Address  string    `json:"address,omitempty"`
	Computer bool      `json:"computer,omitempty"`
}

type client struct {
	out     chan any
	cut     context.CancelFunc
	waiting []question
}

type question struct {
	at      time.Time
	packets bool
	env     int64
	Read    string
	Told    string
	Number  *int64
	Mine    netip.Addr
}

type request struct {
	c           *client
	join, leave bool
	err         error
	question
}

func (w *owner) doorError(err error) {
	if !w.warned {
		log.Printf("watch: door unavailable: %v", err)
		w.warned = true
	}
}

func (w *owner) listen(ctx context.Context) {
	if w.cfg.Dir == "" || w.listener != nil {
		return
	}
	if err := os.MkdirAll(w.cfg.Dir, 0700); err != nil {
		w.doorError(err)
		return
	}
	path := filepath.Join(w.cfg.Dir, "door")
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		os.Remove(path)
	}
	l, err := net.Listen("unix", path)
	if err == nil {
		err = os.Chmod(path, 0600)
		if err != nil {
			l.Close()
		}
	}
	if err != nil {
		w.doorError(err)
		return
	}
	w.listener = l
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				select {
				case w.requests <- request{err: err}:
				case <-ctx.Done():
				}
				return
			}
			go serve(ctx, conn, w.requests)
		}
	}()
}

func serve(parent context.Context, conn net.Conn, requests chan<- request) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	context.AfterFunc(ctx, func() { conn.Close() })
	c := &client{out: make(chan any, 128), cut: cancel}
	select {
	case requests <- request{c: c, join: true}:
	case <-ctx.Done():
		return
	}
	defer func() {
		cancel()
		select {
		case requests <- request{c: c, leave: true}:
		case <-parent.Done():
		}
	}()
	go func() {
		enc := json.NewEncoder(conn)
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-c.out:
				if enc.Encode(msg) != nil {
					cancel()
					return
				}
			}
		}
	}()
	r := bufio.NewReaderSize(conn, 4<<10)
	for {
		b, err := r.ReadSlice('\n')
		if err != nil || !utf8.Valid(b) {
			return
		}
		q, ok := parseQuestion(b)
		if !ok {
			return
		}
		select {
		case requests <- request{c: c, question: q}:
		case <-ctx.Done():
			return
		}
	}
}

func parseQuestion(b []byte) (question, bool) {
	var q question
	if !json.Valid(b) {
		return q, false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if tok, _ := d.Token(); tok != json.Delim('{') {
		return q, false
	}
	for d.More() {
		key, _ := d.Token()
		switch key {
		case "read":
			if q.Read != "" || d.Decode(&q.Read) != nil || q.Read == "" {
				return q, false
			}
		case "told":
			if q.Told != "" || d.Decode(&q.Told) != nil || q.Told == "" {
				return q, false
			}
		case "number":
			if q.Number != nil || d.Decode(&q.Number) != nil || q.Number == nil || *q.Number < 0 {
				return q, false
			}
		case "mine":
			if q.Mine.IsValid() || d.Decode(&q.Mine) != nil || !q.Mine.IsValid() {
				return q, false
			}
		default:
			return q, false
		}
	}
	if q.Number != nil || q.Told != "" {
		return q, q.Number != nil && q.Told != "" && q.Read == "" && !q.Mine.IsValid()
	}
	return q, (q.Read != "") != q.Mine.IsValid()
}

func (w *owner) send(c *client, msg any) {
	select {
	case c.out <- msg:
	default:
		c.cut()
		delete(w.clients, c)
	}
}

func (w *owner) announce(v closing) {
	v.At = v.At.UTC()
	for c := range w.clients {
		w.send(c, map[string]closing{"closing": v})
	}
}

func (w *owner) request(r request) bool {
	c := r.c
	switch {
	case r.err != nil:
		w.doorError(r.err)
		w.listener.Close()
		w.listener = nil
	case r.join:
		w.clients[c] = true
		w.send(c, map[string]any{"hello": map[string]any{"container": w.Container, "number": w.Core.Last}})
	case r.leave:
		delete(w.clients, c)
	case !w.clients[c]:
	case r.Mine.IsValid():
		w.mine(r.Mine.Unmap(), w.now())
		return true
	case len(c.waiting) >= cap(c.out):
		c.cut()
		delete(w.clients, c)
	default:
		r.at = w.now()
		r.env = w.envSent + 1
		c.waiting = append(c.waiting, r.question)
		if r.Read != "" && w.sock != nil && !w.lookFailed {
			w.readEnv = true
		}
	}
	return false
}

func (w *owner) checkPackets(taken time.Time) (bool, error) {
	// Arm the reader before looking. A concurrent Take either leaves an empty
	// queue here or sends us another chance to check it.
	var checked, empty bool
	ready, more := false, false
	for c := range w.clients {
		for i := range c.waiting {
			q := &c.waiting[i]
			if q.Read == "" || q.packets {
				continue
			}
			if !checked {
				w.checkTake.Store(true)
				var err error
				empty, err = w.sock.Empty()
				if err != nil {
					return false, err
				}
				checked = true
			}
			if empty || taken.After(q.at) {
				q.packets = true
				ready = true
			} else {
				more = true
			}
		}
	}
	if !more {
		w.checkTake.Store(false)
	}
	if ready {
		return true, w.statistics(w.now())
	}
	return false, nil
}

func (w *owner) pending(n int64) bool {
	for _, p := range w.Waiting {
		if p.Number <= n {
			return true
		}
	}
	for _, i := range w.Outbox.Items {
		if i.first() <= n {
			return true
		}
	}
	for _, v := range w.Core.Visits {
		if v.Untold && v.Number <= n {
			return true
		}
	}
	return false
}

func (w *owner) answer(now time.Time) {
	for c := range w.clients {
		c.waiting = slices.DeleteFunc(c.waiting, func(q question) bool {
			switch {
			case q.Told != "":
				if w.pending(*q.Number) {
					return false
				}
				w.send(c, map[string]any{"told": q.Told, "number": w.Outbox.Highest})
			case w.sock == nil:
				w.send(c, map[string]string{"read": q.Read, "unknown": "no packet socket"})
			case w.lookFailed:
				w.send(c, map[string]string{"read": q.Read, "unknown": "look failed"})
			case !q.packets || q.env > w.envDone || w.looking || !w.extra.IsZero() || w.settling.pending || !w.settling.limit.IsZero():
				return false
			default:
				w.send(c, map[string]any{"read": q.Read, "number": w.Core.Last, "now": now.UTC()})
			}
			return true
		})
	}
}
