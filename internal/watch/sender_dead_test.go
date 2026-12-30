package watch

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// deadConn answers nothing and takes everything once dead.
type deadConn struct {
	net.Conn
	dead *atomic.Bool
}

func (c *deadConn) Write(b []byte) (int, error) {
	if c.dead.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func TestSenderDeadPath(t *testing.T) {
	var dials atomic.Int32
	dead := &atomic.Bool{}
	srv := reportServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 20 * time.Millisecond, PingTimeout: 20 * time.Millisecond}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if dials.Add(1) == 1 {
			return &deadConn{Conn: c, dead: dead}, nil
		}
		return c, nil
	}
	s := NewSender(func() (string, string, bool) { return srv.URL, "k", true }, &http.Client{Transport: tr})
	defer s.Close(0)
	go s.Warm()
	for end := time.Now().Add(3 * time.Second); dials.Load() < 1 || !s.standing(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never connected")
		}
	}
	dead.Store(true)
	for end := time.Now().Add(3 * time.Second); dials.Load() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a path that died without a word was not opened again")
		}
	}
}

func (s *Sender) standing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil
}
