package stage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

func zst(t *testing.T, b []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(b, nil)
}

// withPacked lists packed as the zstd form of the release's first asset, after it.
func withPacked(name string, packed []byte) func(*release.Release) {
	return func(r *release.Release) {
		sum := sha256.Sum256(packed)
		r.Assets = append(r.Assets, release.Asset{Name: name, OS: "linux", Arch: "amd64", Size: int64(len(packed)),
			SHA256: hex.EncodeToString(sum[:]), Encoding: release.EncodingZstd, Of: r.Assets[0].Name})
	}
}

// A release listing the asset's zstd form is staged from it: the plain asset is never fetched.
func TestStagePackedInPlaceOfPlain(t *testing.T) {
	f := newFixture(t)
	bin := bytes.Repeat([]byte("zcp binary "), 4096)
	packed := zst(t, bin)
	var hits atomic.Int64
	srv := server(t, map[string][]byte{"/gh/v9.6.0/zcp-linux-amd64.zst": packed, "/gh/v9.6.0/zcp-linux-amd64": nil}, &hits)
	f.store.HTTP = srv.Client()
	rel := f.manifest(t, "zcp", "9.6.0", "zcp-linux-amd64", bin, withPacked("zcp-linux-amd64.zst", packed))
	st, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/gh/v9.6.0/zcp-linux-amd64"}},
		release.Expect{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(st.Dir, "zcp"))
	if err != nil || !bytes.Equal(got, bin) {
		t.Fatalf("binary: %d bytes %v", len(got), err)
	}
	if hits.Load() != 1 || st.Manifest.Asset != "zcp-linux-amd64" || st.Manifest.Packed == nil {
		t.Fatalf("hits %d, manifest %+v", hits.Load(), st.Manifest)
	}
	left, _ := os.ReadDir(filepath.Join(f.store.Dir, ".dl"))
	if len(left) != 0 {
		t.Fatalf(".dl keeps %v", left)
	}
}

// HQ's URL for the packed asset goes first, as for the plain one.
func TestStagePackedFromHQFirst(t *testing.T) {
	f := newFixture(t)
	bin := []byte("#!/bin/sh\necho zcp\n")
	packed := zst(t, bin)
	var hits atomic.Int64
	srv := server(t, map[string][]byte{"/bucket/packed": packed}, &hits)
	f.store.HTTP = srv.Client()
	rel := f.manifest(t, "zcp", "9.6.0", "zcp-linux-amd64", bin, withPacked("zcp-linux-amd64.zst", packed))
	_, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/bucket/plain?sig=1"},
		AssetURLs: map[string]string{"zcp-linux-amd64.zst": srv.URL + "/bucket/packed"}}, release.Expect{OS: "linux", Arch: "amd64"})
	if err != nil || hits.Load() != 1 {
		t.Fatalf("hits %d %v", hits.Load(), err)
	}
}

// A packed asset that decodes to other bytes than the plain one's sha256 is not placed: the plain asset
// is fetched instead and the choice is logged.
func TestStagePackedDecodingWrongFallsBack(t *testing.T) {
	f := newFixture(t)
	bin := []byte("#!/bin/sh\necho zcp\n")
	packed := zst(t, []byte("#!/bin/sh\necho evl\n"))
	srv := server(t, map[string][]byte{"/gh/v9.6.0/zcp-linux-amd64.zst": packed, "/gh/v9.6.0/zcp-linux-amd64": bin}, nil)
	f.store.HTTP = srv.Client()
	var logged []string
	f.store.Log = func(format string, a ...any) { logged = append(logged, fmt.Sprintf(format, a...)) }
	rel := f.manifest(t, "zcp", "9.6.0", "zcp-linux-amd64", bin, withPacked("zcp-linux-amd64.zst", packed))
	st, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/gh/v9.6.0/zcp-linux-amd64"}},
		release.Expect{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(st.Dir, "zcp"))
	if !bytes.Equal(got, bin) || len(logged) != 1 || !strings.Contains(logged[0], "decodes to sha256") {
		t.Fatalf("binary %q, logged %q", got, logged)
	}
}

// Every carrier refusing both forms is bad-artifact, naming both.
func TestStagePackedAndPlainBothBad(t *testing.T) {
	f := newFixture(t)
	bin := []byte("#!/bin/sh\necho zcp\n")
	packed := zst(t, bin)
	srv := server(t, map[string][]byte{"/gh/v9.6.0/zcp-linux-amd64.zst": []byte("garbage"), "/gh/v9.6.0/zcp-linux-amd64": []byte("garbage!")}, nil)
	f.store.HTTP = srv.Client()
	rel := f.manifest(t, "zcp", "9.6.0", "zcp-linux-amd64", bin, withPacked("zcp-linux-amd64.zst", packed))
	_, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/gh/v9.6.0/zcp-linux-amd64"}},
		release.Expect{OS: "linux", Arch: "amd64"})
	if c := classOf(t, err); c != run.ClassBad {
		t.Fatalf("class %s: %v", c, err)
	}
}
