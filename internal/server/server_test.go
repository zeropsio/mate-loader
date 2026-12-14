package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRoutes(t *testing.T) {
	var got []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/api/mate/update/readiness":
			w.Write([]byte(`{"protocol":2,"loader":3,"phase":"candidate","attempt":"1.x.a","bootId":"b","exit":null}`))
		case "/api/mate/update/commit":
			if body["attempt"] != "1.x.a" || body["protocol"] != float64(3) {
				w.WriteHeader(409)
				return
			}
			w.Write([]byte(`{"committed":true}`))
		default:
			w.WriteHeader(409)
			w.Write([]byte(`{"why":"other attempt"}`))
		}
	}))
	defer s.Close()
	c := Client{Base: s.URL}
	ctx := context.Background()
	r, err := c.Readiness(ctx)
	if err != nil || r.Loader != 3 || r.Phase != "candidate" || r.Exit != nil {
		t.Fatalf("%+v %v", r, err)
	}
	if err := c.Commit(ctx, "1.x.a"); err != nil {
		t.Fatal(err)
	}
	err = c.Abandon(ctx, "1.x.a")
	if e, ok := err.(*Error); !ok || e.Status != 409 {
		t.Fatalf("%v", err)
	}
}
