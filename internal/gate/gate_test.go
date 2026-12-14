package gate

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sock(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "g")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return filepath.Join(d, "gate.sock")
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestHandshakeGo(t *testing.T) {
	p := sock(t)
	g, err := Listen(p)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.Offer("a", Offer{ID: "7.abcd1234.a", Kind: Candidate})
	got := make(chan string, 1)
	go func() {
		uc, o, ok, err := Dial(p, "a", 42)
		if err != nil || !ok {
			got <- fmt.Sprint("dial", ok, err)
			return
		}
		// the server's part, on the same connection (fd 4)
		fmt.Fprintf(uc, "prepared %s\n", o.ID)
		line, _ := bufio.NewReader(uc).ReadString('\n')
		got <- o.Kind + " " + strings.TrimSpace(line)
	}()
	c, err := g.Wait(ctx(t), "a")
	if err != nil {
		t.Fatal(err)
	}
	if c.Hello.Pid != 42 || c.Hello.Slot != "a" {
		t.Fatalf("hello %+v", c.Hello)
	}
	if err := c.Prepared(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if err := c.Go(); err != nil {
		t.Fatal(err)
	}
	if s := <-got; s != "candidate go 7.abcd1234.a" {
		t.Fatalf("server saw %q", s)
	}
}

func TestNoRunNoOffer(t *testing.T) {
	p := sock(t)
	if _, _, ok, err := Dial(p, "a", 1); ok || err != nil {
		t.Fatalf("no gate: ok=%v err=%v", ok, err)
	}
	g, _ := Listen(p)
	defer g.Close()
	if _, _, ok, err := Dial(p, "b", 1); ok || err != nil {
		t.Fatalf("not offered: ok=%v err=%v", ok, err)
	}
	g.Offer("b", Offer{ID: "1.x.b", Kind: Committed})
	g.Withdraw("b")
	if _, _, ok, _ := Dial(p, "b", 1); ok {
		t.Fatal("withdrawn offer answered")
	}
}

func TestOneHelloPerOffer(t *testing.T) {
	p := sock(t)
	g, _ := Listen(p)
	defer g.Close()
	g.Offer("a", Offer{ID: "1.x.a", Kind: Committed})
	c1, _, ok, _ := Dial(p, "a", 1)
	if !ok {
		t.Fatal("first hello refused")
	}
	defer c1.Close()
	if _, _, ok, _ := Dial(p, "a", 2); ok {
		t.Fatal("second hello for one offer answered")
	}
}

func TestEndedBeforePrepared(t *testing.T) {
	p := sock(t)
	g, _ := Listen(p)
	defer g.Close()
	g.Offer("a", Offer{ID: "1.x.a", Kind: Candidate})
	go func() {
		uc, _, _, _ := Dial(p, "a", 9)
		uc.Close()
	}()
	c, err := g.Wait(ctx(t), "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Prepared(ctx(t)); err != ErrEnded {
		t.Fatalf("want ErrEnded, got %v", err)
	}
}

func TestWrongPreparedID(t *testing.T) {
	p := sock(t)
	g, _ := Listen(p)
	defer g.Close()
	g.Offer("a", Offer{ID: "2.x.a", Kind: Candidate})
	go func() {
		uc, _, _, _ := Dial(p, "a", 9)
		fmt.Fprintf(uc, "prepared 1.x.a\n")
		time.Sleep(time.Second)
		uc.Close()
	}()
	c, _ := g.Wait(ctx(t), "a")
	if err := c.Prepared(ctx(t)); err == nil || !strings.Contains(err.Error(), "expected prepared") {
		t.Fatalf("got %v", err)
	}
}

func TestPreparedTimeout(t *testing.T) {
	p := sock(t)
	g, _ := Listen(p)
	defer g.Close()
	g.Offer("a", Offer{ID: "3.x.a", Kind: Candidate})
	go func() {
		uc, _, _, _ := Dial(p, "a", 9)
		time.Sleep(2 * time.Second)
		uc.Close()
	}()
	c, _ := g.Wait(ctx(t), "a")
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := c.Prepared(short); err == nil {
		t.Fatal("no timeout")
	}
}

// F12: a shim that connected for an attempt nobody waited for is never handed to the next attempt.
func TestStaleConnNotHandedToNextOffer(t *testing.T) {
	p := sock(t)
	g, err := Listen(p)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.Offer("a", Offer{ID: "1.abcd1234.a", Kind: Candidate})
	if _, _, ok, err := Dial(p, "a", 41); err != nil || !ok {
		t.Fatal(ok, err)
	}
	time.Sleep(50 * time.Millisecond) // the stale shim is queued; its Wait timed out
	g.Offer("a", Offer{ID: "2.abcd1234.a", Kind: Candidate})
	go Dial(p, "a", 42)
	c, err := g.Wait(ctx(t), "a")
	if err != nil {
		t.Fatal(err)
	}
	if c.Offer.ID != "2.abcd1234.a" || c.Hello.Pid != 42 {
		t.Fatalf("handed %s from pid %d", c.Offer.ID, c.Hello.Pid)
	}
}
