package stage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

type fixture struct {
	store *Store
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return &fixture{store: &Store{Dir: filepath.Join(t.TempDir(), "versions"), Free: func(string) (uint64, error) { return 1 << 40, nil }}}
}

// manifest is comp@version's release.json with one linux/amd64 asset of body.
func (f *fixture) manifest(t *testing.T, comp, version, asset string, body []byte, mut func(*release.Release)) json.RawMessage {
	t.Helper()
	sum := sha256.Sum256(body)
	r := release.Release{Schema: 1, Repository: "zeropsio/" + comp, Component: comp, Version: version, Channel: "stable",
		Assets: []release.Asset{{Name: asset, OS: "linux", Arch: "amd64", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}}}
	if mut != nil {
		mut(&r)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func tgz(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		body := []byte(h.Linkname)
		if h.Typeflag == tar.TypeReg {
			body = []byte("content of " + h.Name)
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write(body)
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// server serves path -> body; a body of nil answers 500.
func server(t *testing.T, routes map[string][]byte, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if r.Header.Get("Authorization") != "" {
			t.Errorf("a credential was sent to a carrier: %s", r.URL.Path)
		}
		b, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if b == nil {
			http.Error(w, "boom", 500)
			return
		}
		if r.URL.Query().Get("chunked") == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		} else {
			w.(http.Flusher).Flush() // no length: the size check is the stream's
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func classOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("want an error, got none")
	}
	var ce *run.ClassedError
	if !errors.As(err, &ce) {
		t.Fatalf("unclassed error: %v", err)
	}
	return ce.Class
}

func TestStageBinaryFromSecondURL(t *testing.T) {
	f := newFixture(t)
	bin := []byte("#!/bin/sh\necho zcp\n")
	srv := server(t, map[string][]byte{"/bucket/zcp": nil, "/gh/zcp": bin}, nil)
	f.store.HTTP = srv.Client()
	env := f.manifest(t, "zcp", "9.427.0", "zcp-linux-amd64", bin, nil)
	st, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: env, URLs: []string{srv.URL + "/bucket/zcp", srv.URL + "/gh/zcp"}}, release.Expect{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(st.Dir, "zcp"))
	if err != nil || !bytes.Equal(got, bin) {
		t.Fatalf("binary: %q %v", got, err)
	}
	if info, _ := os.Stat(filepath.Join(st.Dir, "zcp")); info.Mode().Perm()&0o111 == 0 {
		t.Fatal("binary not executable")
	}
	if _, ok := f.store.Has("zcp", "9.427.0"); !ok {
		t.Fatal("Has: not staged")
	}
	if _, err := os.Stat(filepath.Join(f.store.Dir, ".dl", st.Manifest.SHA256)); !os.IsNotExist(err) {
		t.Fatal("download kept after a successful stage")
	}
}

func TestStageTarball(t *testing.T) {
	f := newFixture(t)
	body := tgz(t,
		&tar.Header{Name: "package/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "package/dist/bin.mjs", Typeflag: tar.TypeReg, Mode: 0o755},
		&tar.Header{Name: "package/node_modules/.bin/x", Typeflag: tar.TypeSymlink, Linkname: "../x/cli.js", Mode: 0o777},
		&tar.Header{Name: "package/node_modules/x/cli.js", Typeflag: tar.TypeReg, Mode: 0o644},
	)
	srv := server(t, map[string][]byte{"/m.tgz": body}, nil)
	f.store.HTTP = srv.Client()
	env := f.manifest(t, "mate", "0.16.701", "mate-0.16.701-linux-amd64.tgz", body, nil)
	st, err := f.store.Stage(context.Background(), "mate", run.Offer{Release: env, URLs: []string{srv.URL + "/m.tgz"}}, release.Expect{})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(st.Dir, "package/node_modules/.bin/x")); err != nil || string(b) != "content of package/node_modules/x/cli.js" {
		t.Fatalf("symlinked file: %q %v", b, err)
	}
	if st.Manifest.Version != "0.16.701" {
		t.Fatal(st.Manifest)
	}
}

// A second Stage of a verified artifact touches no network.
func TestStageAlreadyVerified(t *testing.T) {
	f := newFixture(t)
	bin := []byte("zcp")
	var hits atomic.Int64
	srv := server(t, map[string][]byte{"/z": bin}, &hits)
	f.store.HTTP = srv.Client()
	env := f.manifest(t, "zcp", "1.0.0", "zcp-linux-amd64", bin, nil)
	offer := run.Offer{Release: env, URLs: []string{srv.URL + "/z"}}
	for i := 0; i < 2; i++ {
		if _, err := f.store.Stage(context.Background(), "zcp", offer, release.Expect{}); err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("hits %d, want 1", hits.Load())
	}
}

// §20 K2 and the bounds of §7: wrong bytes are bad-artifact, a failing carrier is transient.
func TestStageFailureClasses(t *testing.T) {
	good := []byte("the real zcp binary")
	cases := []struct {
		name   string
		served []byte
		mut    func(*release.Release)
		urls   []string // relative; "" = /a
		want   string
	}{
		{"bad sha256", []byte("the fake zcp binary"), nil, nil, run.ClassBad},
		{"wrong size, longer", append(append([]byte{}, good...), 'x'), nil, nil, run.ClassBad},
		{"wrong size, shorter", good[:5], nil, nil, run.ClassBad},
		{"wrong size, longer, no length", append(append([]byte{}, good...), 'x'), nil, []string{"/a?chunked=1"}, run.ClassBad},
		{"wrong size, shorter, no length", good[:5], nil, []string{"/a?chunked=1"}, run.ClassBad},
		{"carrier 500", nil, nil, nil, run.ClassTransient},
		{"carrier 404", good, nil, []string{"/nothing"}, run.ClassTransient},
		{"bad bytes then 500: retry later", []byte("the fake zcp binary"), nil, []string{"/a", "/500"}, run.ClassTransient},
		{"not https", good, nil, []string{"http://127.0.0.1:1/a"}, run.ClassTransient},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			srv := server(t, map[string][]byte{"/a": c.served, "/500": nil}, nil)
			f.store.HTTP = srv.Client()
			env := f.manifest(t, "zcp", "2.0.0", "zcp-linux-amd64", good, c.mut)
			urls := []string{srv.URL + "/a"}
			if c.urls != nil {
				urls = nil
				for _, u := range c.urls {
					if u[0] == '/' {
						u = srv.URL + u
					}
					urls = append(urls, u)
				}
			}
			_, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: env, URLs: urls}, release.Expect{})
			if got := classOf(t, err); got != c.want {
				t.Fatalf("class %s, want %s (%v)", got, c.want, err)
			}
			if strings.HasPrefix(c.name, "wrong size") && !strings.Contains(err.Error(), "size") {
				t.Fatalf("a wrong size is reported as: %v", err)
			}
			if _, ok := f.store.Has("zcp", "2.0.0"); ok {
				t.Fatal("a failed stage left a verified artifact")
			}
		})
	}
}

// A release.json naming another repository, or a dev channel without AllowDev, is refused before a download.
func TestStageForeignReleaseRefused(t *testing.T) {
	f := newFixture(t)
	bin := []byte("zcp")
	var hits atomic.Int64
	srv := server(t, map[string][]byte{"/z": bin}, &hits)
	f.store.HTTP = srv.Client()
	foreign := f.manifest(t, "zcp", "1.0.0", "zcp", bin, func(m *release.Release) { m.Repository = "someone/zcp" })
	_, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: foreign, URLs: []string{srv.URL + "/z"}}, release.Expect{Repository: "zeropsio/zcp"})
	if classOf(t, err) != run.ClassBad {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatal("fetched a foreign release")
	}
	dev := f.manifest(t, "zcp", "1.0.1", "zcp", bin, func(m *release.Release) { m.Channel = "dev" })
	_, err = f.store.Stage(context.Background(), "zcp", run.Offer{Release: dev, URLs: []string{srv.URL + "/z"}}, release.Expect{})
	if classOf(t, err) != run.ClassBad {
		t.Fatal("dev channel staged without AllowDev")
	}
}

func TestStageTimeout(t *testing.T) {
	f := newFixture(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	f.store.HTTP = srv.Client()
	env := f.manifest(t, "zcp", "1.0.0", "zcp", []byte("zcp"), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := f.store.Stage(ctx, "zcp", run.Offer{Release: env, URLs: []string{srv.URL + "/z"}}, release.Expect{})
	if got := classOf(t, err); got != run.ClassTimeout {
		t.Fatalf("class %s: %v", got, err)
	}
}

// audit F8: a carrier that stalls mid-body is cut by the store's own deadline (the run has none),
// classed timeout, and the next carrier is tried.
func TestStalledCarrierCutByDeadline(t *testing.T) {
	f := newFixture(t)
	bin := []byte("a zcp binary that the stalled carrier never finishes")
	stalled := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(bin)))
		w.Write(bin[:5])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer stalled.Close()
	good := server(t, map[string][]byte{"/z": bin}, nil)
	f.store.HTTP = good.Client()
	f.store.HTTP.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true
	f.store.FetchFloor = 300 * time.Millisecond
	env := f.manifest(t, "zcp", "4.0.0", "zcp", bin, nil)
	start := time.Now()
	if _, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: env, URLs: []string{stalled.URL + "/z", good.URL + "/z"}}, release.Expect{}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("stalled carrier held the stage %s", d)
	}
	_, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: f.manifest(t, "zcp", "4.0.1", "zcp", bin, nil), URLs: []string{stalled.URL + "/z"}}, release.Expect{})
	if got := classOf(t, err); got != run.ClassTimeout {
		t.Fatalf("class %s: %v", got, err)
	}
}

// §20 K2: no space is its own class; the precheck fires before any byte is fetched, and an ENOSPC
// mid-write is classed the same; a retry reuses an already verified download.
func TestStageNoSpace(t *testing.T) {
	f := newFixture(t)
	bin := []byte("a zcp binary of some size")
	var hits atomic.Int64
	srv := server(t, map[string][]byte{"/z": bin}, &hits)
	f.store.HTTP = srv.Client()
	f.store.Free = func(string) (uint64, error) { return 10, nil }
	env := f.manifest(t, "zcp", "3.0.0", "zcp", bin, nil)
	offer := run.Offer{Release: env, URLs: []string{srv.URL + "/z"}}
	_, err := f.store.Stage(context.Background(), "zcp", offer, release.Expect{})
	if got := classOf(t, err); got != run.ClassNoSpace {
		t.Fatalf("class %s: %v", got, err)
	}
	if hits.Load() != 0 {
		t.Fatal("fetched despite no space")
	}
	if c := classify(context.Background(), &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}); c != run.ClassNoSpace {
		t.Fatalf("ENOSPC classed %s", c)
	}
	// a verified download already on disk is used without fetching
	f.store.Free = func(string) (uint64, error) { return 1 << 40, nil }
	os.MkdirAll(filepath.Join(f.store.Dir, ".dl"), 0o755)
	m, _ := release.Check(env, release.Expect{Component: "zcp"})
	os.WriteFile(filepath.Join(f.store.Dir, ".dl", m.SHA256), bin, 0o644)
	if _, err := f.store.Stage(context.Background(), "zcp", offer, release.Expect{}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatal("refetched a verified download")
	}
}

func TestExtractRefusesEscapes(t *testing.T) {
	for name, h := range map[string]*tar.Header{
		"dotdot":       {Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"absolute":     {Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"symlink out":  {Name: "package/x", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"},
		"symlink abs":  {Name: "package/x", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"hardlink out": {Name: "package/x", Typeflag: tar.TypeLink, Linkname: "../outside"},
		"device":       {Name: "package/dev", Typeflag: tar.TypeChar},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			body := tgz(t, h)
			srv := server(t, map[string][]byte{"/m.tgz": body}, nil)
			f.store.HTTP = srv.Client()
			env := f.manifest(t, "mate", "1.0.0", "mate-1.0.0-linux-amd64.tgz", body, nil)
			_, err := f.store.Stage(context.Background(), "mate", run.Offer{Release: env, URLs: []string{srv.URL + "/m.tgz"}}, release.Expect{})
			if classOf(t, err) != run.ClassBad {
				t.Fatal(err)
			}
			if _, ok := f.store.Has("mate", "1.0.0"); ok {
				t.Fatal("staged")
			}
		})
	}
}

func TestPrune(t *testing.T) {
	f := newFixture(t)
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"} {
		os.MkdirAll(f.store.VersionDir("mate", v), 0o755)
	}
	os.MkdirAll(f.store.VersionDir("zcp", "9.0.0"), 0o755)
	keep := map[string][]string{"mate": {"1.1.0", "1.2.0", "1.3.0"}}
	if err := f.store.Prune(keep); err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]bool{"1.0.0": false, "1.1.0": true, "1.2.0": true, "1.3.0": true} {
		_, err := os.Stat(f.store.VersionDir("mate", v))
		if (err == nil) != want {
			t.Errorf("mate %s present=%v want %v", v, err == nil, want)
		}
	}
	if _, err := os.Stat(f.store.VersionDir("zcp", "9.0.0")); err != nil {
		t.Fatal("a component absent from keep was pruned")
	}
}

func TestStageLocal(t *testing.T) {
	f := newFixture(t)
	p := filepath.Join(t.TempDir(), "zcp-9.427.0-dev.3")
	os.WriteFile(p, []byte("dev zcp"), 0o755)
	st, err := f.store.StageLocal(context.Background(), "zcp", p, "")
	if err != nil {
		t.Fatal(err)
	}
	if st.Manifest.Version != "9.427.0-dev.3" || st.Manifest.Channel != "dev" {
		t.Fatal(st.Manifest)
	}
	if got, ok := f.store.Has("zcp", "9.427.0-dev.3"); !ok || got.Manifest.SHA256 != st.Manifest.SHA256 {
		t.Fatal("Has after StageLocal")
	}
	if _, err := f.store.StageLocal(context.Background(), "zcp", filepath.Join(t.TempDir(), "whatever"), ""); err == nil {
		t.Fatal("unnamed dev artifact accepted")
	}
}

// a dev zcp's manifest names the capabilities its staged copy reports, so a pinned dev build shows
// them in state.json as a release does (zcp b1 12-15: none under a pin, the Draft answered 409); a dev
// zcp that does not answer is not staged.
func TestStageLocalZcpCapabilities(t *testing.T) {
	f := newFixture(t)
	var asked string
	f.store.Capabilities = func(bin string) ([]string, error) {
		asked = bin
		if b, _ := os.ReadFile(bin); string(b) == "mute zcp" {
			return nil, errors.New("test: no answer")
		}
		return []string{"previews", "change-numbers"}, nil
	}
	p := filepath.Join(t.TempDir(), "zcp-9.427.0-dev.6")
	os.WriteFile(p, []byte("dev zcp"), 0o755)
	if _, err := f.store.StageLocal(context.Background(), "zcp", p, ""); err != nil {
		t.Fatal(err)
	}
	if asked == p || !strings.HasPrefix(asked, f.store.Dir) {
		t.Fatalf("asked %s, not the staged copy", asked)
	}
	got, ok := f.store.Has("zcp", "9.427.0-dev.6")
	if !ok || strings.Join(got.Manifest.Capabilities, ",") != "previews,change-numbers" {
		t.Fatalf("Has: %v %+v", ok, got.Manifest)
	}
	q := filepath.Join(t.TempDir(), "zcp-9.427.0-dev.7")
	os.WriteFile(q, []byte("mute zcp"), 0o755)
	if _, err := f.store.StageLocal(context.Background(), "zcp", q, ""); err == nil {
		t.Fatal("a dev zcp without capabilities staged")
	}
	if _, ok := f.store.Has("zcp", "9.427.0-dev.7"); ok {
		t.Fatal("a refused dev zcp is on disk")
	}
}

// a dev Mate tarball named as its release asset (mate-<v>-linux-amd64.tgz) was staged as
// version "<v>-linux-amd64" and marked bad-artifact under that name. The version a request names wins, and
// a name alone drops the asset's platform.
func TestStageLocalVersionNamedOrFromAssetName(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "zcp-9.427.0-dev.4-linux-amd64")
	os.WriteFile(p, []byte("dev zcp"), 0o755)
	st, err := f.store.StageLocal(context.Background(), "zcp", p, "")
	if err != nil || st.Manifest.Version != "9.427.0-dev.4" {
		t.Fatalf("from the asset name: %+v %v", st.Manifest, err)
	}
	q := filepath.Join(dir, "build-output")
	os.WriteFile(q, []byte("dev zcp 2"), 0o755)
	st, err = f.store.StageLocal(context.Background(), "zcp", q, "9.427.0-dev.5")
	if err != nil || st.Manifest.Version != "9.427.0-dev.5" {
		t.Fatalf("named: %+v %v", st.Manifest, err)
	}
}

// HQ's assets map names the asset's own URL; it is tried first, and the staged directory keeps the
// release.json as offered beside a plain manifest.json.
func TestStageAssetURLFirstAndReleaseKept(t *testing.T) {
	f := newFixture(t)
	bin := []byte("#!/bin/sh\necho zcp\n")
	var hits atomic.Int64
	srv := server(t, map[string][]byte{"/asset/zcp-linux-amd64": bin, "/other": nil}, &hits)
	f.store.HTTP = srv.Client()
	rel := f.manifest(t, "zcp", "9.5.0", "zcp-linux-amd64", bin, nil)
	st, err := f.store.Stage(context.Background(), "zcp", run.Offer{Release: rel, URLs: []string{srv.URL + "/other"},
		AssetURLs: map[string]string{"zcp-linux-amd64": srv.URL + "/asset/zcp-linux-amd64"}}, release.Expect{OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits %d, want 1 (the asset URL first)", hits.Load())
	}
	kept, _ := os.ReadFile(filepath.Join(st.Dir, ReleaseFile))
	if string(kept) != string(rel) {
		t.Fatalf("release.json %q", kept)
	}
	m, err := readManifest(st.Dir)
	if err != nil || m.SHA256 != st.Manifest.SHA256 || m.Version != "9.5.0" {
		t.Fatalf("manifest.json %+v %v", m, err)
	}
}

// A directory staged before revision 6 holds a signed envelope; it still reads.
func TestReadManifestOldEnvelope(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, ManifestFile), []byte(`{"signed":{"component":"zcp","version":"9.0.0","sha256":"ab"},"signatures":[]}`), 0o644)
	m, err := readManifest(d)
	if err != nil || m.Version != "9.0.0" || m.Component != "zcp" {
		t.Fatalf("%+v %v", m, err)
	}
}
