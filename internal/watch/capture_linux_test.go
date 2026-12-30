package watch

import (
	"bytes"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestCapture(t *testing.T) {
	c, err := OpenCapture()
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skip("packet capture needs CAP_NET_RAW")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	l, err := net.Listen("tcp4", "127.0.0.1:65436")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	start := time.Now()
	client, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	deadline := start.Add(2 * time.Second)
	var p Packet
	for {
		p, err = c.Peek(deadline)
		if err != nil {
			t.Fatal(err)
		}
		syn, v := ReadPacket(p.Bytes)
		if v == Opens && syn.Remote.String() == client.LocalAddr().String() && syn.Local.String() == l.Addr().String() {
			break
		}
		if err := c.Take(); err != nil {
			t.Fatal(err)
		}
	}
	if !p.Loopback || p.At.Before(start) || p.At.After(time.Now()) {
		t.Fatalf("loopback %v, stamp %v", p.Loopback, p.At)
	}
	fd, err := syscall.Dup(int(c.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	kept, err := KeptCapture(fd)
	if err != nil {
		syscall.Close(fd)
		t.Fatal(err)
	}
	defer kept.Close()
	again, err := kept.Peek(deadline)
	if err != nil || !bytes.Equal(p.Bytes, again.Bytes) || !p.At.Equal(again.At) || !again.Loopback {
		t.Fatalf("peek changed after reopen, error %v", err)
	}
	if err := kept.Take(); err != nil {
		t.Fatal(err)
	}
	if _, err := kept.Drops(); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(25 * time.Millisecond)
	for {
		next, err := kept.Peek(deadline)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(next.Bytes, p.Bytes) {
			t.Fatal("packet still queued after Take")
		}
		if err := kept.Take(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKeptCaptureRejectsOtherSockets(t *testing.T) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if _, err := KeptCapture(fd); err == nil {
		t.Error("accepted a UDP socket")
	}
}

func TestKeptMemory(t *testing.T) {
	m, err := NewMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Write([]byte("saved")); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(m.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	kept, err := OpenMemory(fd)
	if err != nil {
		syscall.Close(fd)
		t.Fatal(err)
	}
	defer kept.Close()
	if got, ok := kept.Read(); !ok || string(got) != "saved" {
		t.Fatalf("read %q, valid %v", got, ok)
	}
}
