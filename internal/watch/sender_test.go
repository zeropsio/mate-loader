package watch

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"

	"slices"
	"strings"
	"sync/atomic"

	"testing"
	"testing/synctest"
	"time"
)

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out")
	}
	panic("unreachable")
}

func reportServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func testSender(t *testing.T, srv *httptest.Server) *Sender {
	s := NewSender(func() (string, string, bool) { return srv.URL, "sample", true }, srv.Client())
	t.Cleanup(func() { s.Close(time.Second) })
	return s
}

func TestSenderAnswers(t *testing.T) {
	const kept = `{"kept":[7]}`
	var redirected atomic.Bool
	target := reportServer(t, func(w http.ResponseWriter, r *http.Request) { redirected.Store(true); io.WriteString(w, kept) })
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   Outcome
	}{
		{"page", 502, "<html>", Failed}, {"html", 200, "<html>", Failed}, {"missing", 200, "{}", Failed},
		{"null number", 200, `{"kept":[null]}`, Failed}, {"empty", 200, `{"kept":[]}`, Kept},
		{"kept", 200, kept, Kept}, {"large", 413, "", TooLarge},
		{"generic", 400, `{"code":"invalid"}`, Failed}, {"other", 400, `{"code":"invalid","reason":"other"}`, Failed},
		{"report", 400, `{"code":"invalid","reason":"report"}`, Refused},
		{"redirect", 307, "", Failed}, {"unauthorized", 401, kept, Failed}, {"missing route", 404, kept, Failed},
		{"cut", 200, kept, Failed}, {"long", 200, kept + strings.Repeat(" ", 64<<10), Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := reportServer(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 307 {
					w.Header().Set("Location", target.URL+"/kept")
				}
				if tc.name == "cut" {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			s := testSender(t, srv)
			s.Send(Batch{Body: []byte("{}"), generation: 3}, nil)
			v := receive(t, s.Results)
			if v.Outcome != tc.want || v.Batch.generation != 3 || tc.name == "kept" && !slices.Equal(v.Numbers, []int64{7}) {
				t.Errorf("got %+v, want outcome %v", v, tc.want)
			}
			if redirected.Load() {
				t.Fatal("followed redirect")
			}
		})
	}
}

func TestSenderStreams(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan string, 9)
	srv := reportServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.ProtoMajor != 2 {
			t.Error("expected HTTP/2")
		}
		if r.Method != "POST" || r.URL.Path != "/api/mate/visits" || r.Header.Get("Authorization") != "Project sample" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cookie") != "" {
			t.Error("wrong protocol, request or headers")
		}
		arrived <- r.RemoteAddr
		if string(body) != "2" {
			<-release
		}
		io.WriteString(w, `{"kept":[]}`)
	})
	srv.Client().Jar, _ = cookiejar.New(nil)
	u, _ := url.Parse(srv.URL)
	srv.Client().Jar.SetCookies(u, []*http.Cookie{{Name: "test", Value: "value"}})
	s := testSender(t, srv)
	defer close(release)
	s.Send(Batch{Body: []byte("1")}, nil)
	addr := receive(t, arrived)
	for n := 2; n <= 9; n++ {
		if !s.Ready() {
			t.Fatalf("stream %d blocked", n)
		}
		s.Send(Batch{Body: fmt.Append(nil, n)}, nil)
		if receive(t, arrived) != addr {
			t.Error("opened another connection")
		}
		if n == 2 && receive(t, s.Results).Outcome != Kept {
			t.Fatal("second report failed")
		}
	}
	if s.Ready() {
		t.Error("allowed a ninth stream")
	}
}

type lateListener struct {
	net.Listener
	open chan struct{}
}

func (l lateListener) Accept() (net.Conn, error) { <-l.open; return l.Listener.Accept() }

func TestSenderOpening(t *testing.T) {
	open := make(chan struct{})
	bodies := make(chan []int64, 10)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Items []reportItem }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		var ns []int64
		for _, i := range body.Items {
			ns = append(ns, i.Number)
		}
		bodies <- ns
		io.WriteString(w, `{"kept":[]}`)
	}))
	srv.Listener = lateListener{srv.Listener, open}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	s := testSender(t, srv)
	var o Outbox
	now := time.Now()
	flush := func() {
		if s.Ready() {
			if b, ok := o.Batch(now); ok {
				s.Send(b, nil)
			}
		}
	}
	for n := int64(1); n <= 10; n++ {
		o.Variables(n, now)
		flush()
	}
	close(open)
	if len(o.Items) != 10 || o.Items[1].Tries != 0 {
		t.Fatal("sent more while opening")
	}
	receive(t, s.Results)
	flush()
	got := append(receive(t, bodies), receive(t, bodies)...)
	if !slices.Equal(got, []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}) {
		t.Errorf("first two requests carried %v", got)
	}
}

func TestSenderWritten(t *testing.T) {
	release := make(chan struct{})
	headers := make(chan struct{})
	proceed := make(chan struct{})
	read := make(chan struct{})
	body := strings.Repeat("a", 6<<20)
	srv := reportServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(headers)
		<-proceed
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != body {
			t.Error("incomplete body")
		}
		close(read)
		<-release
	})
	s := testSender(t, srv)
	defer close(release)
	written := make(chan time.Time, 2)
	s.Send(Batch{Body: []byte(body)}, func(at time.Time) { written <- at })
	receive(t, headers)
	select {
	case <-written:
		t.Error("write reported while body blocked")
	default:
	}
	close(proceed)
	receive(t, read)
	if receive(t, written).IsZero() {
		t.Error("missing write time")
	}
}

func TestSenderWarm(t *testing.T) {
	heads := make(chan string, 4)
	srv := reportServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" && r.URL.Path == "/health" {
			heads <- r.RemoteAddr
			return
		}
		io.WriteString(w, `{"kept":[]}`)
	})
	s := testSender(t, srv)
	go s.Warm()
	first := receive(t, heads)
	for {
		s.mu.Lock()
		idle := s.active == 0
		s.mu.Unlock()
		if idle {
			break
		}
		receive(t, s.Wake)
	}
	srv.CloseClientConnections()
	if receive(t, heads) == first {
		t.Fatal("connection not replaced")
	}
	s.Send(Batch{Body: []byte("{}")}, nil)
	if receive(t, s.Results).Outcome != Kept {
		t.Fatal("report failed after idle close")
	}
}

func TestSenderFacts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); io.WriteString(w, `{"kept":[]}`) }))
	srv.Start()

	defer srv.Close()
	var known atomic.Bool
	s := NewSender(func() (string, string, bool) { return srv.URL, "sample", known.Load() }, srv.Client())
	defer s.Close(time.Second)
	if s.Ready() {
		t.Error("ready without facts")
	}
	known.Store(true)
	s.Send(Batch{}, nil)
	if receive(t, s.Results).Outcome != Failed || calls.Load() != 0 {
		t.Error("sent over plain HTTP")
	}
	s.AllowLoopbackHTTP = true
	s.Send(Batch{}, nil)
	if receive(t, s.Results).Outcome != Kept || calls.Load() != 1 {
		t.Error("loopback test request failed")
	}
}

func TestSenderLastWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := NewSender(func() (string, string, bool) { return "https://example.invalid", "sample", true }, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			trace := httptrace.ContextClientTrace(r.Context())
			trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.EOF})
			if r.GetBody == nil {
				t.Error("cannot retry failed write")
				return nil, io.EOF
			}
			if _, err := r.GetBody(); err != nil {
				t.Error("retry failed")
				return nil, err
			}
			time.Sleep(time.Second)
			trace.WroteRequest(httptrace.WroteRequestInfo{})
			if r.GetBody != nil {
				if _, err := r.GetBody(); err == nil {
					time.Sleep(time.Second)
					trace.WroteRequest(httptrace.WroteRequestInfo{})
				}
			}
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})})
		defer s.Close(0)
		written := make(chan time.Time, 3)
		s.Send(Batch{Body: []byte("{}")}, func(at time.Time) { written <- at })
		<-s.Results
		if len(written) != 1 || !(<-written).Equal(time.Now()) || time.Since(start) < time.Second {
			t.Error("wrong final write time")
		}
	})
}

type brokenTransport struct{}

func (brokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("failed %s", r.Header.Get("Authorization"))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSenderTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := NewSender(func() (string, string, bool) { return "https://example.invalid", "sample", true }, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Minute):
			}
			return nil, io.EOF
		})})
		s.Send(Batch{}, nil)
		if v := <-s.Results; v.Outcome != Failed || time.Since(start) != 10*time.Second {
			t.Errorf("request ended after %v", time.Since(start))
		}
		s.Send(Batch{}, nil)
		synctest.Wait()
		start = time.Now()
		s.Close(500 * time.Millisecond)
		if time.Since(start) != 500*time.Millisecond || s.Ready() {
			t.Error("wrong shutdown wait or still ready")
		}
	})
}

func TestSenderSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		prev := start
		calls := make(chan time.Time, 10)
		s := NewSender(func() (string, string, bool) { return "https://example.invalid", "sample", true }, &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls <- time.Now()
			code := 502
			if time.Now().Sub(start) >= 91*time.Second {
				code = 200
			}
			return &http.Response{StatusCode: code, Body: http.NoBody}, nil
		})})
		defer s.Close(0)
		go s.Warm()
		for _, d := range []int{0, 1, 2, 4, 8, 16, 30, 30, 50} {
			select {
			case at := <-calls:
				if at.Sub(prev) != time.Duration(d)*time.Second {
					t.Fatalf("interval %v, want %d seconds", at.Sub(prev), d)
				}
				prev = at
			case <-time.After(time.Minute):
				t.Fatal("missing health request")
			}
		}
	})
}

func TestSenderError(t *testing.T) {
	s := NewSender(func() (string, string, bool) { return "https://example.invalid", "sample", true }, &http.Client{Transport: brokenTransport{}})
	defer s.Close(time.Second)
	s.Send(Batch{}, nil)
	v := receive(t, s.Results)
	if strings.Contains(fmt.Sprintf("%+v %+v", s, v), "sample") {
		t.Error("key in error text")
	}
	if v.Outcome != Failed {
		t.Error("expected failure")
	}
}
