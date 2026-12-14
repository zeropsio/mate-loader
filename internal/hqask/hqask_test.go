package hqask

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/run"
)

func hq(t *testing.T, h http.HandlerFunc) (*httptest.Server, *Client) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv, &Client{HTTP: srv.Client()}
}

const answer200 = `{"protocol":1,
 "policy":{"state":"hold","org":"o1","project":"p1","keyGen":"g1","revision":3},
 "catalogGen":42,
 "components":{"mate":{"release":{"schema":1,"component":"mate"},"url":"https://bucket/mate/0.16.701/x/mate.tgz?X-Sig=s","assets":{"mate.tgz":"https://bucket/mate.tgz","bad":"ftp://x"}},
               "zcp":{"release":{"schema":1,"component":"zcp"},"url":"http://plain/zcp"},
               "bogus":{"release":{"schema":1},"url":"https://x"}},
 "withdrawn":["mate@0.16.699"],
 "askAgainAfter":600,
 "later":"a field HQ adds"}`

func TestAskSendsBodyAndKey(t *testing.T) {
	var got run.AskBody
	srv, c := hq(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != Path {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if a := r.Header.Get("Authorization"); a != "Project k-123" {
			t.Errorf("authorization %q", a)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("content type %q", ct)
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &got); err != nil {
			t.Error(err)
		}
		io.WriteString(w, answer200)
	})
	a, err := c.Ask(context.Background(), srv.URL, "k-123", run.AskBody{Project: "p1", Committed: map[string]string{"mate": "0.16.700"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Protocol != 1 || got.Project != "p1" || got.Committed["mate"] != "0.16.700" {
		t.Fatalf("body %+v", got)
	}
	if a.Policy.State != "hold" || a.Policy.Revision != 3 {
		t.Fatalf("answer %+v", a)
	}
	if len(a.Components) != 2 || len(a.Components["mate"].URLs) != 1 || len(a.Components["zcp"].URLs) != 0 {
		t.Fatalf("components %+v (bogus dropped, a non-https url dropped)", a.Components)
	}
	if len(a.Withdrawn) != 1 {
		t.Fatal(a.Withdrawn)
	}
}

func TestAskWithoutKeySendsNoAuthorization(t *testing.T) {
	srv, c := hq(t, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Error("authorization sent for an unclaimed container")
		}
		io.WriteString(w, `{"protocol":1,"policy":{"state":"unknown"},"catalogGen":1,"components":{}}`)
	})
	a, err := c.Ask(context.Background(), srv.URL, "", run.AskBody{})
	if err != nil || a.Policy.State != "unknown" {
		t.Fatal(a, err)
	}
}

// Row D2: 401/403 is a key problem, everything else is no answer.
func TestAskRefusedVersusNoAnswer(t *testing.T) {
	for _, c := range []struct {
		code    int
		body    string
		refused bool
	}{
		{401, "", true},
		{403, "", true},
		{500, "", false},
		{502, "", false},
		{404, "", false},
		{302, "", false},
		{200, "not json", false},
		{200, `{"protocol":2,"policy":{"state":"auto"}}`, false},
		{200, `{"protocol":1,"policy":{"state":"maybe"}}`, false},
	} {
		srv, cl := hq(t, func(w http.ResponseWriter, r *http.Request) {
			if c.code == 302 {
				w.Header().Set("Location", "https://elsewhere.example/steal")
			}
			w.WriteHeader(c.code)
			io.WriteString(w, c.body)
		})
		_, err := cl.Ask(context.Background(), srv.URL, "k", run.AskBody{})
		if err == nil {
			t.Fatalf("%d %q: no error", c.code, c.body)
		}
		if errors.Is(err, run.ErrKeyRefused) != c.refused || errors.Is(err, ErrNoAnswer) == c.refused {
			t.Fatalf("%d %q: %v", c.code, c.body, err)
		}
	}
}

// The key goes to HQ's origin only: a redirect is not followed (§4).
func TestAskFollowsNoRedirect(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect followed, authorization %q", r.Header.Get("Authorization"))
		io.WriteString(w, `{"protocol":1,"policy":{"state":"auto"},"components":{}}`)
	}))
	defer other.Close()
	srv, c := hq(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+Path, http.StatusTemporaryRedirect)
	})
	if _, err := c.Ask(context.Background(), srv.URL, "k", run.AskBody{}); !errors.Is(err, ErrNoAnswer) {
		t.Fatal(err)
	}
}

func TestAskTimeoutIsNoAnswer(t *testing.T) {
	srv, c := hq(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := c.Ask(ctx, srv.URL, "k", run.AskBody{})
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatal(err)
	}
}

func TestAskRefusesPlainOrigin(t *testing.T) {
	_, err := (&Client{}).Ask(context.Background(), "http://hq.example", "k", run.AskBody{})
	if !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "https") {
		t.Fatal(err)
	}
}

func TestAskAssetsMap(t *testing.T) {
	srv, c := hq(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer200) })
	a, err := c.Ask(context.Background(), srv.URL, "k", run.AskBody{})
	if err != nil {
		t.Fatal(err)
	}
	m := a.Components["mate"]
	if m.AssetURLs["mate.tgz"] != "https://bucket/mate.tgz" || m.AssetURLs["bad"] != "" || len(m.Release) == 0 {
		t.Fatalf("%+v", m)
	}
	if _, ok := a.Components["bogus"]; ok {
		t.Fatal("unknown component kept")
	}
}

func TestAskAllowHTTPKeepsPlainURLs(t *testing.T) {
	srv, c := hq(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer200) })
	c.AllowHTTP = true
	a, err := c.Ask(context.Background(), srv.URL, "k", run.AskBody{})
	if err != nil {
		t.Fatal(err)
	}
	if u := a.Components["zcp"].URLs; len(u) != 1 || u[0] != "http://plain/zcp" {
		t.Fatalf("test carrier url dropped: %v", u)
	}
}
