package ghlatest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
)

// the GitHub reader reads the Mate's and zcp's repositories, never mate-loader's.
func TestReadNeverAsksForTheLoader(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		http.NotFound(w, r)
	}))
	defer srv.Close()
	rd := &Reader{Base: srv.URL}
	if _, err := rd.Read(context.Background(), &record.Record{}, "p", time.Now()); err == nil {
		t.Fatal("no release anywhere read without an error")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 {
		t.Fatalf("paths %v, want the Mate's and zcp's", paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "mate-loader") {
			t.Fatalf("read %s: the loader comes only through HQ", p)
		}
	}
	if _, ok := Repos["loader"]; ok {
		t.Fatal("Repos names the loader's repository")
	}
}
