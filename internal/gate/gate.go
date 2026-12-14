// Package gate is the slot gate: the loader holds a unix socket during a run; each slot's gate-exec shim says
// hello, gets its attempt, and passes the connection to the server as fd 4, which says prepared and
// waits for go. No go (EOF) means the server exits 0 touching nothing.
package gate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kinds of an attempt line.
const (
	Candidate = "candidate" // a new pair: snapshot, migrate, stay dark until commit
	Committed = "committed" // the committed pair (recovery, restart): open at go
)

// Offer is what the loader answers one slot's hello with.
type Offer struct {
	ID   string // opaque to the server: <seq>.<bootid8>.<slot>
	Kind string
}

// Hello is a shim's first line.
type Hello struct {
	Slot string
	Pid  int
}

// Gate is the loader's side.
type Gate struct {
	path string
	l    net.Listener

	mu     sync.Mutex
	offers map[string]Offer // slot -> offer; a slot not offered gets EOF
	conns  map[string]chan *Conn
}

// Listen opens the gate socket at path (mode 0666: the shim runs as the server's user).
func Listen(path string) (*Gate, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("gate listen: %w", err)
	}
	_ = os.Chmod(path, 0o666)
	g := &Gate{path: path, l: l, offers: map[string]Offer{}, conns: map[string]chan *Conn{}}
	go g.serve()
	return g, nil
}

// Close stops the gate; connected shims and servers see EOF.
func (g *Gate) Close() error {
	err := g.l.Close()
	_ = os.Remove(g.path)
	return err
}

// Offer arms slot with an attempt; the next hello from slot gets it.
func (g *Gate) Offer(slot string, o Offer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.offers[slot] = o
	// F12: a fresh channel per offer; a shim queued for an earlier attempt nobody waited for is closed
	if old := g.conns[slot]; old != nil {
		select {
		case c := <-old:
			c.c.Close()
		default:
		}
	}
	g.conns[slot] = make(chan *Conn, 1)
}

// Withdraw disarms slot: a later hello gets EOF.
func (g *Gate) Withdraw(slot string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.offers, slot)
}

func (g *Gate) serve() {
	for {
		c, err := g.l.Accept()
		if err != nil {
			return
		}
		go g.handle(c)
	}
}

func (g *Gate) handle(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	h, perr := parseHello(line)
	if err != nil || perr != nil {
		c.Close()
		return
	}
	g.mu.Lock()
	o, ok := g.offers[h.Slot]
	ch := g.conns[h.Slot]
	if ok {
		delete(g.offers, h.Slot) // one hello per offer
	}
	g.mu.Unlock()
	if !ok {
		c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	if _, err := fmt.Fprintf(c, "attempt %s %s\n", o.ID, o.Kind); err != nil {
		c.Close()
		return
	}
	conn := &Conn{c: c, r: r, Hello: h, Offer: o}
	select {
	case ch <- conn:
	default:
		c.Close()
	}
}

func parseHello(line string) (Hello, error) {
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != "hello" {
		return Hello{}, fmt.Errorf("gate: not a hello: %q", line)
	}
	pid, err := strconv.Atoi(f[2])
	if err != nil || pid <= 0 {
		return Hello{}, fmt.Errorf("gate: bad pid in %q", line)
	}
	return Hello{Slot: f[1], Pid: pid}, nil
}

// Conn is one slot's connection after its attempt line.
type Conn struct {
	c     net.Conn
	r     *bufio.Reader
	Hello Hello
	Offer Offer
}

// ErrEnded is a server that closed the gate before saying prepared.
var ErrEnded = errors.New("gate: the server ended before prepared")

// Wait waits for slot's shim to connect after Offer.
func (g *Gate) Wait(ctx context.Context, slot string) (*Conn, error) {
	g.mu.Lock()
	ch := g.conns[slot]
	g.mu.Unlock()
	if ch == nil {
		return nil, fmt.Errorf("gate: slot %s not offered", slot)
	}
	select {
	case c := <-ch:
		return c, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("gate: slot %s did not connect: %w", slot, ctx.Err())
	}
}

// Prepared waits for "prepared <id>" from the server.
func (c *Conn) Prepared(ctx context.Context) error {
	done := make(chan error, 1)
	go func() {
		line, err := c.r.ReadString('\n')
		if err != nil {
			done <- ErrEnded
			return
		}
		f := strings.Fields(line)
		if len(f) != 2 || f[0] != "prepared" || f[1] != c.Offer.ID {
			done <- fmt.Errorf("gate: expected prepared %s, got %q", c.Offer.ID, strings.TrimSpace(line))
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		c.c.Close()
		return fmt.Errorf("gate: not prepared: %w", ctx.Err())
	}
}

// Go lets the server accept and serve.
func (c *Conn) Go() error {
	_, err := fmt.Fprintf(c.c, "go %s\n", c.Offer.ID)
	return err
}

// Close without go: the server exits 0 touching nothing. After go, closing is harmless: the
// server no longer reads the gate.
func (c *Conn) Close() error { return c.c.Close() }

// Dial is the shim's side: hello, read the attempt line. The returned connection becomes fd 4.
// ok=false (no error) means no run holds the gate or this slot was not offered: exit 0.
func Dial(path, slot string, pid int) (conn *net.UnixConn, o Offer, ok bool, err error) {
	c, err := net.Dial("unix", path)
	if err != nil {
		return nil, Offer{}, false, nil
	}
	uc := c.(*net.UnixConn)
	if _, err := fmt.Fprintf(uc, "hello %s %d\n", slot, pid); err != nil {
		uc.Close()
		return nil, Offer{}, false, nil
	}
	_ = uc.SetReadDeadline(time.Now().Add(10 * time.Second))
	// Read byte by byte: nothing after the attempt line may be buffered here, the server reads it.
	var b strings.Builder
	one := make([]byte, 1)
	for {
		n, rerr := uc.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			b.WriteByte(one[0])
			if b.Len() > 256 {
				uc.Close()
				return nil, Offer{}, false, errors.New("gate: attempt line too long")
			}
		}
		if rerr != nil {
			uc.Close()
			return nil, Offer{}, false, nil
		}
	}
	_ = uc.SetReadDeadline(time.Time{})
	f := strings.Fields(b.String())
	if len(f) != 3 || f[0] != "attempt" || (f[2] != Candidate && f[2] != Committed) {
		uc.Close()
		return nil, Offer{}, false, fmt.Errorf("gate: bad attempt line %q", b.String())
	}
	return uc, Offer{ID: f[1], Kind: f[2]}, true, nil
}
