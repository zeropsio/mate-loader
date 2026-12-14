package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/release"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

type env struct {
	b     *Boot
	now   time.Time
	calls []string
	log   *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{now: t0, log: &bytes.Buffer{}}
	store := t.TempDir()
	e.b = &Boot{Store: store, Now: func() time.Time { return e.now }, Stdout: e.log, Stderr: e.log,
		Systemctl: func(a ...string) error { e.calls = append(e.calls, strings.Join(a, " ")); return nil }}
	os.MkdirAll(e.b.dir(), 0o755)
	return e
}

// script writes a fake loader: it appends "<name> <args>" to calls.log, writes the record's
// lastDiscovery when DISCOVER is in its body, and exits with code.
func script(t *testing.T, path, name string, code int, discover string) string {
	t.Helper()
	body := "#!/bin/sh\ncase \"$1\" in version) echo \"$GOOD_VERSION\"; exit 0;; esac\n" +
		"echo \"" + name + " $*\" >> \"$(dirname \"$0\")/../calls.log\"\n"
	if discover != "" {
		body += "case \"$1\" in run) printf '{\"lastDiscovery\":\"" + discover + "\"}' > \"$STORE/record.json\";; esac\n"
	}
	body += "exit " + itoa(code) + "\n"
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func itoa(i int) string { return strings.TrimSpace(strings.Repeat(" ", 0) + string(rune('0'+i))) }

func (e *env) calls_(t *testing.T) string {
	b, _ := os.ReadFile(filepath.Join(e.b.Store, "calls.log"))
	return string(b)
}

func (e *env) state(t *testing.T) *State {
	s, err := e.b.load()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sum(t *testing.T, p string) string {
	s, err := hashFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stage places a fake loader as the loader would: versions/loader/<v>/mate-loader with its
// manifest and .verified, and loader/next pointing at it.
func (e *env) stageNext(t *testing.T, v string, code int, selftest int) string {
	dir := filepath.Join(e.b.Store, "versions", "loader", v)
	body := "#!/bin/sh\necho \"next-" + v + " $*\" >> \"" + filepath.Join(e.b.Store, "calls.log") + "\"\n" +
		"case \"$1\" in selftest) [ -d \"$3\" ] || exit 9; exit " + itoa(selftest) + ";; esac\nexit " + itoa(code) + "\n"
	p := filepath.Join(dir, "mate-loader")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(p, []byte(body), 0o755)
	h := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(h[:])
	m := release.Manifest{Component: "loader", Version: v, SHA256: sha, Size: int64(len(body))}
	raw, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644)
	os.WriteFile(filepath.Join(dir, ".verified"), []byte(sha+"\n"), 0o644)
	os.Symlink(p, e.b.next())
	return sha
}

func TestRunSeedSuccessResetsFailures(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.good(), "good", 0, "2026-12-13T10:00:01Z")
	if code := e.b.Run(context.Background(), nil); code != 0 {
		t.Fatalf("exit %d: %s", code, e.log)
	}
	s := e.state(t)
	if s.Good.SHA256 != sum(t, e.b.good()) || s.Failures != 0 || s.Good.LastDiscovery.IsZero() {
		t.Fatalf("%+v", s)
	}
	if got := e.calls_(t); got != "good run\n" {
		t.Fatalf("calls %q", got)
	}
}

// §20 row: boot failure count. Three failed runs of good in a row run prev instead.
func TestThreeFailuresRevertToPrev(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.prev(), "prev", 0, "")
	script(t, e.b.good(), "good", 3, "")
	s := &State{Schema: 1, Good: Loader{SHA256: sum(t, e.b.good()), Since: t0}, Prev: &Loader{SHA256: sum(t, e.b.prev()), Since: t0.Add(-time.Hour), LastDiscovery: t0.Add(-time.Minute)}}
	e.b.save(s)
	for i := 1; i <= 3; i++ {
		if code := e.b.Run(context.Background(), nil); code != 3 {
			t.Fatalf("run %d exit %d", i, code)
		}
		if f := e.state(t).Failures; f != i {
			t.Fatalf("after run %d failures %d", i, f)
		}
	}
	if code := e.b.Run(context.Background(), nil); code != 0 {
		t.Fatalf("fourth run exit %d: %s", code, e.log)
	}
	s = e.state(t)
	if s.Prev != nil || s.Failures != 0 || len(s.Rejected) != 1 || exists(e.b.prev()) {
		t.Fatalf("after revert %+v", s)
	}
	if got := e.calls_(t); got != "good run\ngood run\ngood run\nprev run\n" {
		t.Fatalf("calls %q", got)
	}
}

// A success between failures resets the count: two, success, two more never revert.
func TestFailuresMustBeConsecutive(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.prev(), "prev", 0, "")
	script(t, e.b.good(), "good", 1, "")
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: sum(t, e.b.good()), Since: t0}, Prev: &Loader{SHA256: sum(t, e.b.prev())}})
	e.b.Run(context.Background(), nil)
	e.b.Run(context.Background(), nil)
	good := sum(t, e.b.good())
	script(t, e.b.good()+".ok", "good", 0, "")
	os.Rename(e.b.good()+".ok", e.b.good())
	s := e.state(t)
	s.Good.SHA256 = sum(t, e.b.good())
	e.b.save(s)
	e.b.Run(context.Background(), nil)
	if e.state(t).Failures != 0 {
		t.Fatal("success did not reset the count")
	}
	_ = good
}

// Section 9: a promoted loader that discovers nothing for 24 h reverts when prev had discovered.
func TestNoDiscoveryFor24hRevertsToPrev(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.prev(), "prev", 0, "")
	script(t, e.b.good(), "good", 0, "")
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: sum(t, e.b.good()), Since: t0}, Prev: &Loader{SHA256: sum(t, e.b.prev()), LastDiscovery: t0.Add(-time.Hour)}})
	e.now = t0.Add(23 * time.Hour)
	e.b.Run(context.Background(), nil)
	if e.state(t).Prev == nil {
		t.Fatal("reverted before 24 h")
	}
	e.now = t0.Add(25 * time.Hour)
	e.b.Run(context.Background(), nil)
	if s := e.state(t); s.Prev != nil || !strings.HasSuffix(e.calls_(t), "prev run\n") {
		t.Fatalf("not reverted after 24 h: %+v %q", s, e.calls_(t))
	}
}

func TestDiscoveryKeepsGood(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.prev(), "prev", 0, "")
	script(t, e.b.good(), "good", 0, "2026-12-13T11:00:00Z")
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: sum(t, e.b.good()), Since: t0}, Prev: &Loader{SHA256: sum(t, e.b.prev()), LastDiscovery: t0.Add(-time.Hour)}})
	e.now = t0.Add(2 * time.Hour)
	e.b.Run(context.Background(), nil)
	e.now = t0.Add(48 * time.Hour)
	e.b.Run(context.Background(), nil)
	if s := e.state(t); s.Prev == nil {
		t.Fatal("a good that discovered was reverted")
	}
}

func (e *env) record(t *testing.T, rec string) {
	if err := os.WriteFile(filepath.Join(e.b.Store, "record.json"), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Revision 7 (D8): a staged, verified, newer loader is promoted at once, no selftest, no probation;
// good becomes prev and the new good runs in the same run.
func TestStagedLoaderPromotedDirectly(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.good(), "good", 0, "")
	old := sum(t, e.b.good())
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: old, Version: "1.0.0", Since: t0}})
	sha := e.stageNext(t, "1.1.0", 0, 0)
	if code := e.b.Run(context.Background(), nil); code != 0 {
		t.Fatalf("exit %d: %s", code, e.log)
	}
	s := e.state(t)
	if s.Good.SHA256 != sha || s.Good.Version != "1.1.0" || s.Prev == nil || s.Prev.SHA256 != old || exists(e.b.next()) {
		t.Fatalf("%+v", s)
	}
	if sum(t, e.b.prev()) != old || sum(t, e.b.good()) != sha {
		t.Fatal("files do not match the record")
	}
	if got := e.calls_(t); got != "next-1.1.0 run\n" {
		t.Fatalf("calls %q", got)
	}
}

// a good placed outside the bootstrap (a recipe seed, a hand copy) is adopted with the
// version it names, so C2 shows committed.loader and an older loader is still refused.
func TestAdoptedGoodNamesItsVersion(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	t.Setenv("GOOD_VERSION", "1.1.0")
	script(t, e.b.good(), "good", 0, "")
	e.b.Run(context.Background(), nil)
	if v := e.state(t).Good.Version; v != "1.1.0" {
		t.Fatalf("adopted good has version %q, want 1.1.0", v)
	}
	e.stageNext(t, "1.0.9", 0, 0)
	e.b.Run(context.Background(), nil)
	if strings.Contains(e.calls_(t), "next-1.0.9") || e.state(t).Good.Version != "1.1.0" {
		t.Fatalf("an older loader was promoted over an adopted good: %q", e.calls_(t))
	}
}

// A good that answers no usable version (a dev build, an old binary) is adopted without one.
func TestAdoptedGoodWithoutVersion(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	t.Setenv("GOOD_VERSION", "dev")
	script(t, e.b.good(), "good", 0, "")
	e.b.Run(context.Background(), nil)
	if v := e.state(t).Good.Version; v != "" || e.calls_(t) != "good run\n" {
		t.Fatalf("version %q calls %q", v, e.calls_(t))
	}
}

// an older loader linked as next is never promoted, since good may hold a store shape it does
// not read.
func TestPromotionRefusesNotNewer(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.good(), "good", 0, "")
	sha := e.stageNext(t, "1.1.0", 0, 0)
	e.b.Run(context.Background(), nil)
	e.stageNext(t, "1.0.9", 0, 0)
	e.b.Run(context.Background(), nil)
	s := e.state(t)
	if s.Good.SHA256 != sha || exists(e.b.next()) || strings.Contains(e.calls_(t), "next-1.0.9") {
		t.Fatalf("an older loader was promoted: %+v %q", s, e.calls_(t))
	}
}

func TestPromotionRefusesUnverified(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.good(), "good", 0, "")
	e.stageNext(t, "1.3.0", 0, 0)
	p := filepath.Join(e.b.Store, "versions", "loader", "1.3.0", "mate-loader")
	os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755) // bytes no manifest names
	e.b.Run(context.Background(), nil)
	if e.state(t).Prev != nil || e.calls_(t) != "good run\n" {
		t.Fatalf("an unverified loader was promoted: %q", e.calls_(t))
	}
}

// A promoted loader that fails three runs is reverted and rejected; staged again, it is not promoted.
func TestRevertedLoaderNotPromotedAgain(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.good(), "good", 0, "")
	sha := e.stageNext(t, "1.2.0", 4, 0)
	for i := 0; i < 4; i++ {
		e.b.Run(context.Background(), nil)
	}
	s := e.state(t)
	if s.Good.SHA256 == sha || len(s.Rejected) != 1 || s.Rejected[0] != sha {
		t.Fatalf("%+v", s)
	}
	os.Symlink(filepath.Join(e.b.Store, "versions", "loader", "1.2.0", "mate-loader"), e.b.next())
	e.b.Run(context.Background(), nil)
	if e.state(t).Good.SHA256 == sha {
		t.Fatal("a rejected loader was promoted again")
	}
}

// F11: a crash between promotion's renames must never leave the container without a loader. good
// missing with prev on disk: the run uses prev and puts it back as good.
func TestMissingGoodRunsPrev(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.prev(), "prev", 0, "")
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: "gone", Since: t0}, Prev: &Loader{SHA256: sum(t, e.b.prev()), Since: t0.Add(-time.Hour)}})
	if code := e.b.Run(context.Background(), nil); code != 0 {
		t.Fatalf("exit %d: %s", code, e.log)
	}
	if !exists(e.b.good()) || e.calls_(t) != "prev run\n" {
		t.Fatalf("good %v calls %q", exists(e.b.good()), e.calls_(t))
	}
}

// F11: promotion keeps good on disk throughout: prev is a copy, the new binary replaces good by one
// rename.
func TestPromotionKeepsGoodThroughout(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.good(), "good", 0, "")
	sha := e.stageNext(t, "1.1.0", 0, 0)
	seen := false
	renameHook = func(from, to string) {
		if !exists(e.b.good()) {
			seen = true
		}
	}
	defer func() { renameHook = nil }()
	e.b.Run(context.Background(), nil)
	if seen || e.state(t).Good.SHA256 != sha {
		t.Fatal("good was missing during promotion")
	}
}

// F9: a run that fails for its environment (exit 75: unreadable record, gate directory) is not the
// loader's fault and never counts toward a revert.
func TestEnvironmentFailuresNotCounted(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	script(t, e.b.prev(), "prev", 0, "")
	os.WriteFile(e.b.good(), []byte("#!/bin/sh\necho \"good $*\" >> \"$(dirname \"$0\")/../calls.log\"\nexit 75\n"), 0o755)
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: sum(t, e.b.good()), Since: t0}, Prev: &Loader{SHA256: sum(t, e.b.prev()), Since: t0.Add(-time.Hour)}})
	for i := 0; i < 4; i++ {
		e.b.Run(context.Background(), nil)
	}
	if s := e.state(t); s.Failures != 0 || s.Prev == nil || strings.Contains(e.calls_(t), "prev") {
		t.Fatalf("environment failures counted: %+v %q", s, e.calls_(t))
	}
}

func TestWakeFallsBackToDirectStart(t *testing.T) {
	e := newEnv(t)
	script(t, e.b.good(), "good", 0, "")
	if e.b.Wake(context.Background()) != 0 || len(e.calls) != 0 {
		t.Fatal(e.calls)
	}
	script(t, e.b.good(), "good", 2, "")
	if e.b.Wake(context.Background()) != 0 || len(e.calls) != 1 || e.calls[0] != "start mate-loader.service" {
		t.Fatal(e.calls)
	}
	os.Remove(e.b.good())
	e.calls = nil
	if e.b.Wake(context.Background()) != 0 || len(e.calls) != 1 {
		t.Fatal("no loader: no direct start")
	}
}

// a wake refused by the start limit failed mate-loader-inbox.path for good; every run
// re-arms it, so a request waits at most for the floor timer.
func TestRunRearmsInboxPath(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	e.b.UnitsDir = t.TempDir()
	script(t, e.b.good(), "good", 0, "")
	e.b.Run(context.Background(), nil)
	got := strings.Join(e.calls, "|")
	if !strings.Contains(got, "reset-failed mate-loader-wake.service mate-loader-inbox.path|start mate-loader-inbox.path") {
		t.Fatalf("inbox path not re-armed: %q", got)
	}
}

// Auditor 12-13 #2: a loader the run armed is promoted right after that run, not a wake later.
func TestLoaderArmedByTheRunIsPromotedAfterIt(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STORE", e.b.Store)
	sha := e.stageNext(t, "1.1.0", 0, 0)
	target, err := os.Readlink(e.b.next())
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(e.b.next())
	body := "#!/bin/sh\ncase \"$1\" in version) exit 0;; esac\nln -s '" + target + "' '" + e.b.next() + "'\nexit 0\n"
	os.MkdirAll(filepath.Dir(e.b.good()), 0o755)
	os.WriteFile(e.b.good(), []byte(body), 0o755)
	old := sum(t, e.b.good())
	e.b.save(&State{Schema: 1, Good: Loader{SHA256: old, Version: "1.0.0", Since: t0}})
	if code := e.b.Run(context.Background(), nil); code != 0 {
		t.Fatalf("exit %d: %s", code, e.log)
	}
	s := e.state(t)
	if s.Good.SHA256 != sha || s.Good.Version != "1.1.0" || exists(e.b.next()) {
		t.Fatalf("not promoted after the run that armed it: %+v\n%s", s, e.log)
	}
}
