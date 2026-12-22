package stage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

// The host's copy is staged only when it is the release offered. Another release and none are
// downloaded instead, packed first and then plain as without a host; and what was staged is the Mate's own: it stays
// when the host moves on.
func TestStageTakesTheHostsCopyWhenItIsTheRelease(t *testing.T) {
	bin := []byte("#!/bin/sh\necho zcp 9.2.0\n")
	other := []byte("#!/bin/sh\necho zcp 9.1.0\n") // of the same size
	packed := zst(t, bin)
	for _, c := range []struct {
		name         string
		host, packed []byte // the host's file (nil: none) and what the packed asset's address serves
		downloads    int64
	}{
		{"the release", bin, packed, 0},
		{"another release", other, packed, 1},
		{"none", nil, packed, 1},
		{"another release and a bad packed asset", other, []byte("garbage"), 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			host := filepath.Join(t.TempDir(), "zcp")
			f.store.Host = map[string]string{"zcp": host}
			if c.host != nil {
				if err := os.WriteFile(host, c.host, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var hits atomic.Int64
			srv := server(t, map[string][]byte{"/gh/v9.2.0/zcp-linux-amd64.zst": c.packed, "/gh/v9.2.0/zcp-linux-amd64": bin}, &hits)
			f.store.HTTP = srv.Client()
			rel := f.manifest(t, "zcp", "9.2.0", "zcp-linux-amd64", bin, withPacked("zcp-linux-amd64.zst", packed))
			st, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/gh/v9.2.0/zcp-linux-amd64"}},
				release.Expect{OS: "linux", Arch: "amd64"})
			if err != nil || hits.Load() != c.downloads {
				t.Fatalf("%v, %d downloads, want %d", err, hits.Load(), c.downloads)
			}
			if err := os.WriteFile(host, []byte("the next release"), 0o755); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(filepath.Join(st.Dir, "zcp")); err != nil || !bytes.Equal(b, bin) {
				t.Fatalf("staged %q %v", b, err)
			}
		})
	}
}

// bad-artifact marks a version bad for good, so a run stopped while the host or a packed asset holds other bytes
// must not say it: the release was never asked for from its own address.
func TestStageStoppedAfterAnotherCopyWasRefusedIsNoVerdict(t *testing.T) {
	bin := []byte("#!/bin/sh\necho zcp 9.2.0\n")
	other := []byte("#!/bin/sh\necho zcp 9.1.0\n")
	packed := zst(t, other)
	for _, c := range []struct {
		name string
		host []byte // nil: none
		mut  func(*release.Release)
	}{
		{"the host's", other, nil},
		{"a packed asset, downloaded before the stop", nil, withPacked("zcp-linux-amd64.zst", packed)},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			host := filepath.Join(t.TempDir(), "zcp")
			if c.host != nil {
				if err := os.WriteFile(host, c.host, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			f.store.Host = map[string]string{"zcp": host}
			dl := filepath.Join(f.store.Dir, ".dl")
			if err := os.MkdirAll(dl, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dl, fmt.Sprintf("%x", sha256.Sum256(packed))), packed, 0o600); err != nil {
				t.Fatal(err)
			}
			srv := server(t, map[string][]byte{"/zcp-linux-amd64": bin}, nil)
			f.store.HTTP = srv.Client()
			rel := f.manifest(t, "zcp", "9.2.0", "zcp-linux-amd64", bin, c.mut)
			ctx, stop := context.WithCancel(context.Background())
			stop()
			_, err := f.store.Stage(ctx, "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/zcp-linux-amd64"}}, release.Expect{OS: "linux", Arch: "amd64"})
			if err == nil || run.ClassOf(err) != run.ClassTransient {
				t.Fatalf("%v, want %s", err, run.ClassTransient)
			}
		})
	}
}
