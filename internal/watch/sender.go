package watch

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

type Outcome int

const (
	Failed Outcome = iota
	Kept
	Refused
	TooLarge
)

type Result struct {
	Batch   Batch
	Outcome Outcome
	Numbers []int64
}

const streams = 8

type Sender struct {
	facts             func() (string, string, bool)
	client            http.Client
	AllowLoopbackHTTP bool
	Results           chan Result
	Wake              chan struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	stop      chan struct{}
	reconnect chan struct{}
	mu        sync.Mutex
	wg        sync.WaitGroup
	active    int
	conn      *senderConn
	origin    string
	last      time.Time
}

func NewSender(facts func() (string, string, bool), client *http.Client) *Sender {
	s := &Sender{
		facts:     facts,
		Results:   make(chan Result, streams),
		Wake:      make(chan struct{}, 1),
		stop:      make(chan struct{}),
		reconnect: make(chan struct{}, 1),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if client != nil {
		s.client.Transport = client.Transport
	}
	s.client.Timeout = 10 * time.Second
	s.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tr, ok := s.client.Transport.(*http.Transport)
	if s.client.Transport == nil {
		tr = &http.Transport{}
	} else if ok {
		tr = tr.Clone()
	} else {
		return s
	}
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConnsPerHost = 1
	tr.MaxConnsPerHost = 1
	tr.TLSHandshakeTimeout = 5 * time.Second
	if tr.HTTP2 == nil {
		// A path that died without a word is found before the next visitor's report needs it.
		tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 5 * time.Second}
	}
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &senderConn{Conn: c, s: s}, nil
	}
	s.client.Transport = tr
	return s
}

// An idle close has no request to report it.
type senderConn struct {
	net.Conn
	s      *Sender
	closed bool
}

func (c *senderConn) Close() error {
	s := c.s
	s.mu.Lock()
	c.closed = true
	if s.conn == c {
		s.conn = nil
		signal(s.reconnect)
	}
	s.mu.Unlock()
	return c.Conn.Close()
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Sender) Ready() bool {
	origin, _, ok := s.facts()
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stop:
		return false
	default:
	}
	return ok && s.active < streams && (s.active == 0 || s.conn != nil && s.origin == origin)
}

func (s *Sender) begin(health bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stop:
		return false
	default:
	}
	// A health check cannot take the last stream between Ready and Send.
	if s.active == streams || health && s.active >= streams-1 {
		return false
	}
	s.active++
	s.wg.Add(1)
	s.last = time.Now()
	return true
}

func (s *Sender) finish() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	signal(s.Wake)
}

// The outbox owner checks Ready before taking a batch.
func (s *Sender) Send(b Batch, written func(time.Time)) {
	if !s.begin(false) {
		return
	}
	// Bind the batch to its origin before the owner can move the outbox.
	origin, key, ok := s.facts()
	go func() {
		defer s.wg.Done()
		v := Result{Batch: b}
		resp, err := s.request(origin, key, ok, http.MethodPost, "/api/mate/visits", b.Body, written)
		if err == nil && resp != nil {
			v.Outcome, v.Numbers = answer(resp)
			resp.Body.Close()
		} else if err != nil {
			s.mu.Lock()
			if s.conn == nil {
				signal(s.reconnect)
			}
			s.mu.Unlock()
		}
		s.finish()
		select {
		case s.Results <- v:
		case <-s.ctx.Done():
		}
	}()
}

func (s *Sender) request(origin, key string, ok bool, method, path string, body []byte, written func(time.Time)) (*http.Response, error) {
	if !ok || key == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return nil, nil
	}
	if u.Scheme != "https" && !(s.AllowLoopbackHTTP && u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, nil
	}
	u.Path = path
	req, err := http.NewRequestWithContext(s.ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil
	}
	var sent atomic.Bool
	if method == http.MethodPost {
		// The outbox retries reports. A transport replay after a successful
		// write would make its timestamp unknowable until the answer.
		if reset := req.GetBody; reset != nil {
			req.GetBody = func() (io.ReadCloser, error) {
				if sent.Load() {
					return nil, io.ErrClosedPipe
				}
				return reset()
			}
		}
		req.Header.Set("Authorization", "Project "+key)
		req.Header.Set("Content-Type", "application/json")
	}

	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			c := info.Conn
			if tc, ok := c.(*tls.Conn); ok {
				c = tc.NetConn()
			}
			if conn, ok := c.(*senderConn); ok {
				s.mu.Lock()
				if !conn.closed {
					s.conn = conn
					s.origin = origin
				}
				s.mu.Unlock()
				signal(s.Wake)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil && !sent.Swap(true) && written != nil {
				written(time.Now())
			}
		},
	}
	return s.client.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
}

func answer(resp *http.Response) (Outcome, []int64) {
	if resp.StatusCode == 413 {
		return TooLarge, nil
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil || len(data) == limit && resp.ContentLength != limit {
		return Failed, nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return Failed, nil
	}
	switch resp.StatusCode {
	case 200:
		var numbers []*int64
		if json.Unmarshal(obj["kept"], &numbers) != nil || numbers == nil {
			return Failed, nil
		}
		kept := make([]int64, len(numbers))
		for i, n := range numbers {
			if n == nil {
				return Failed, nil
			}
			kept[i] = *n
		}
		return Kept, kept
	case 400:
		var code, reason string
		if json.Unmarshal(obj["code"], &code) == nil && json.Unmarshal(obj["reason"], &reason) == nil && code == "invalid" && reason == "report" {
			return Refused, nil
		}
	}
	return Failed, nil
}

func (s *Sender) Warm() {
	const idle = 50 * time.Second
	retry := time.Second
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-s.reconnect:
		case <-timer.C:
			s.mu.Lock()
			left := time.Until(s.last.Add(idle))
			s.mu.Unlock()
			if retry == time.Second && left > 0 {
				timer.Reset(left)
				continue
			}
		}
		if !s.begin(true) {
			timer.Reset(time.Second)
			continue
		}
		origin, key, ok := s.facts()
		resp, err := s.request(origin, key, ok, http.MethodHead, "/health", nil, nil)
		success := err == nil && resp != nil && resp.StatusCode/100 == 2
		if resp != nil {
			resp.Body.Close()
		}
		s.finish()
		s.wg.Done()
		if success {
			retry = time.Second
			timer.Reset(idle)
		} else {
			timer.Reset(retry)
			retry = min(2*retry, 30*time.Second)
		}
	}
}

func (s *Sender) Close(limit time.Duration) {
	s.mu.Lock()
	close(s.stop)
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
	}
	s.cancel()
	s.client.CloseIdleConnections()
}
