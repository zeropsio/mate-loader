package watch

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchFolderIgnoresNeighbour(t *testing.T) {
	dir := t.TempDir()
	file, err := openFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	events := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		readFolder(ctx, file, []string{"env", "env.json"}, func() {
			select {
			case events <- struct{}{}:
			default:
			}
		})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("watch did not stop")
		}
	}()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for range 10 {
		write("env.json.tmp")
		select {
		case <-events:
			t.Fatal("event for a neighbouring file")
		case <-time.After(10 * time.Millisecond):
		}
	}
	write("env.json")
	select {
	case <-events:
	case <-time.After(time.Second):
		t.Fatal("no event for env.json")
	}
}
