package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zeropsio/mate-loader/internal/release"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/units"
	"github.com/zeropsio/mate-loader/internal/version"
)

// Rules of section 9.
const (
	MaxFailures   = 3              // consecutive failed runs of good before prev runs
	DiscoveryWait = 24 * time.Hour // a promoted loader that never discovers within this reverts
	WakeLimit     = 35 * time.Minute
	// EnvFailure is the loader's exit code for a failure of its environment (an unreadable record, a
	// gate directory it cannot make): not the loader's fault, never counted toward a revert (F9).
	EnvFailure = 75
)

// Loader is one loader binary as the bootstrap remembers it.
type Loader struct {
	SHA256        string    `json:"sha256"`
	Version       string    `json:"version,omitempty"`
	Since         time.Time `json:"since"`                  // when it became good
	LastDiscovery time.Time `json:"lastDiscovery,omitzero"` // its newest successful discovery seen in the record
}

// State is loader/boot.json, the bootstrap's own record.
type State struct {
	Schema   int      `json:"schema"`
	Failures int      `json:"failures"` // consecutive failed runs of good
	Good     Loader   `json:"good"`
	Prev     *Loader  `json:"prev,omitempty"`
	Rejected []string `json:"rejected,omitempty"` // sha256 of loaders that were reverted
	Events   []string `json:"events,omitempty"`   // newest 20: promotions, reverts, rejections
}

// Boot is the bootstrap with its environment (tests replace the effects).
type Boot struct {
	Store     string // /var/lib/mate-loader
	UnitsDir  string // /etc/systemd/system; "" writes no units
	Link      string // /usr/local/lib/mate-loader/mate-loader
	BootBin   string // /usr/local/sbin/mate-boot; "" installs none
	Launch    units.LaunchEnv
	Now       func() time.Time
	Systemctl func(args ...string) error
	Stdout    io.Writer
	Stderr    io.Writer
}

func (b *Boot) dir() string             { return filepath.Join(b.Store, "loader") }
func (b *Boot) good() string            { return filepath.Join(b.dir(), "good") }
func (b *Boot) prev() string            { return filepath.Join(b.dir(), "prev") }
func (b *Boot) next() string            { return filepath.Join(b.dir(), "next") }
func (b *Boot) statePath() string       { return filepath.Join(b.dir(), "boot.json") }
func (b *Boot) logf(f string, a ...any) { fmt.Fprintf(b.Stderr, "mate-boot: "+f+"\n", a...) }

func (b *Boot) load() (*State, error) {
	s := &State{Schema: 1}
	raw, err := os.ReadFile(b.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, s); err != nil {
		// an unreadable bootstrap record must not stop the Mate: start over, counting from zero
		b.logf("boot.json unreadable (%v): starting a new one", err)
		return &State{Schema: 1}, nil
	}
	return s, nil
}

func (b *Boot) save(s *State) error {
	raw, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	return record.WriteAtomic(b.statePath(), raw, 0o644)
}

func (s *State) event(now time.Time, f string, a ...any) {
	s.Events = append(s.Events, now.UTC().Format(time.RFC3339)+" "+fmt.Sprintf(f, a...))
	if len(s.Events) > 20 {
		s.Events = s.Events[len(s.Events)-20:]
	}
}

func (s *State) rejected(sha string) bool {
	for _, r := range s.Rejected {
		if r == sha {
			return true
		}
	}
	return false
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// lock holds loader/boot.lock for the bootstrap's own bookkeeping.
func (b *Boot) lock() (func(), error) {
	if err := os.MkdirAll(b.dir(), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(b.dir(), "boot.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// EnsureUnits writes the units when they differ, reloads systemd and enables them; the link the
// slot unit execs follows loader/good.
func (b *Boot) EnsureUnits() error {
	if err := b.ensureLink(); err != nil {
		return err
	}
	if b.UnitsDir == "" {
		return nil
	}
	changed, err := units.Write(b.UnitsDir, b.Launch)
	if err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	b.logf("units written: %s", strings.Join(changed, " "))
	if err := b.Systemctl("daemon-reload"); err != nil {
		return err
	}
	return b.Systemctl(append([]string{"enable"}, units.Enabled...)...)
}

// rearmInbox clears a failed wake or inbox path unit and starts the path again (found in testing: a wake
// refused by systemd's start limit left mate-loader-inbox.path failed, so no request woke the loader).
// Both calls are harmless on healthy units; a failure is logged and the run goes on.
func (b *Boot) rearmInbox() {
	if b.UnitsDir == "" {
		return
	}
	if err := b.Systemctl("reset-failed", units.Wake, units.InboxPath); err != nil {
		b.logf("reset-failed: %v", err)
	}
	if err := b.Systemctl("start", units.InboxPath); err != nil {
		b.logf("start %s: %v", units.InboxPath, err)
	}
}

func (b *Boot) ensureLink() error {
	if b.Link == "" {
		return nil
	}
	if cur, err := os.Readlink(b.Link); err == nil && cur == b.good() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.Link), 0o755); err != nil {
		return err
	}
	tmp := b.Link + ".new"
	_ = os.Remove(tmp)
	if err := os.Symlink(b.good(), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, b.Link)
}

// lastDiscovery reads only the record field the bootstrap needs, so a newer record shape cannot
// stop it.
func (b *Boot) lastDiscovery() time.Time {
	raw, err := os.ReadFile(filepath.Join(b.Store, "record.json"))
	if err != nil {
		return time.Time{}
	}
	var r struct {
		LastDiscovery time.Time `json:"lastDiscovery"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.LastDiscovery
}

// Run is one bootstrap run (section 9, revision 7 D8): promotion of loader/next, choice of good or
// prev, the run, and its bookkeeping. It returns the loader's exit code.
func (b *Boot) Run(ctx context.Context, args []string) int {
	if err := b.EnsureUnits(); err != nil {
		b.logf("units: %v (running the loader anyway)", err)
	}
	b.rearmInbox()
	unlock, err := b.lock()
	if err != nil {
		b.logf("lock: %v", err)
		return 1
	}
	s, err := b.load()
	if err != nil {
		unlock()
		b.logf("boot.json: %v", err)
		return 1
	}
	now := b.Now()
	b.restoreGood(s, now)
	b.adoptSeed(s, now)
	b.promoteNext(s, now)
	b.fallback(s, now)
	_ = b.save(s)
	unlock()

	bin := b.good()
	if !exists(bin) {
		b.logf("no loader at %s", bin)
		return 1
	}
	code := b.exec(ctx, bin, append([]string{"run"}, args...), 0)

	unlock, err = b.lock()
	if err != nil {
		return code
	}
	defer unlock()
	if s, err = b.load(); err != nil {
		return code
	}
	switch code {
	case 0:
		s.Failures = 0
		// a loader this run armed is promoted now, not a wake later
		b.promoteNext(s, b.Now())
	case EnvFailure:
		b.logf("loader run failed for its environment (exit %d), not counted", code)
	default:
		s.Failures++
		b.logf("loader run failed (exit %d), %d in a row", code, s.Failures)
	}
	if d := b.lastDiscovery(); d.After(s.Good.Since) && d.After(s.Good.LastDiscovery) {
		s.Good.LastDiscovery = d
	}
	_ = b.save(s)
	return code
}

// adoptSeed notes a good binary the recipe (or install) placed that the bootstrap has not seen.
func (b *Boot) adoptSeed(s *State, now time.Time) {
	sha, err := hashFile(b.good())
	if err != nil || sha == s.Good.SHA256 {
		return
	}
	if s.Good.SHA256 != "" {
		s.event(now, "good changed outside the bootstrap: %s -> %s", short(s.Good.SHA256), short(sha))
		// a promotion cut after its rename and before boot.json's save left the old good as prev
		// (review 12-13): it stays the fallback
		if p, err := hashFile(b.prev()); err == nil && p == s.Good.SHA256 {
			old := s.Good
			s.Prev = &old
		}
	}
	s.Good = Loader{SHA256: sha, Version: b.versionOf(b.good()), Since: now}
	s.Failures = 0
}

// versionOf asks a loader binary its version ("mate-loader version"); a dev build, an old binary or
// one that does not answer within 5 s yields "", and the good stays without a version as before.
func (b *Boot) versionOf(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "version")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(out))
	if _, err := version.Parse(v); err != nil {
		return ""
	}
	return v
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// stagedLoader checks that path is a loader the loader staged and verified: its directory has
// manifest.json and .verified naming the file's sha256.
func stagedLoader(path string) (sha, version string, err error) {
	dir := filepath.Dir(path)
	mark, err := os.ReadFile(filepath.Join(dir, ".verified"))
	if err != nil {
		return "", "", fmt.Errorf("not verified: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return "", "", err
	}
	var env struct {
		Signed json.RawMessage `json:"signed"` // a directory staged before revision 6
	}
	var m struct {
		Component, Version, SHA256 string
	}
	if json.Unmarshal(raw, &env) == nil && len(env.Signed) > 0 {
		raw = env.Signed
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", "", err
	}
	sha, err = hashFile(path)
	if err != nil {
		return "", "", err
	}
	if m.Component != "loader" || m.SHA256 != sha || strings.TrimSpace(string(mark)) != sha {
		return "", "", fmt.Errorf("manifest (%s %s) does not name this file (%s)", m.Component, short(m.SHA256), short(sha))
	}
	return sha, m.Version, nil
}

// promoteNext promotes loader/next at once (revision 7 D8: no selftest, no probation; the proof of
// a new loader is its staged rollout to internal Mates, and the fallback below guards each Mate): it
// must be a loader the loader staged and verified, not rejected before, and newer than good.
func (b *Boot) promoteNext(s *State, now time.Time) {
	target, err := os.Readlink(b.next())
	if err != nil {
		if exists(b.next()) {
			_ = os.Remove(b.next()) // only a link is staged
		}
		return
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(b.dir(), target)
	}
	drop := func(why string) {
		_ = os.Remove(b.next())
		s.event(now, "next dropped: %s", why)
		b.logf("next dropped: %s", why)
	}
	sha, ver, err := stagedLoader(target)
	switch {
	case err != nil:
		drop(err.Error())
		return
	case s.rejected(sha):
		drop(short(sha) + " rejected before")
		return
	case sha == s.Good.SHA256:
		_ = os.Remove(b.next())
		return
	}
	if s.Good.Version != "" {
		if c, err := version.Compare(ver, s.Good.Version); err == nil && c <= 0 {
			drop(fmt.Sprintf("%s is not newer than good %s", ver, s.Good.Version))
			return
		}
	}
	if err := b.promote(s, target, sha, ver, now); err != nil {
		b.logf("promotion failed: %v (good unchanged, next kept)", err)
		return
	}
	_ = os.Remove(b.next())
}

// restoreGood puts prev back as good when good is missing (a crash inside an older promotion, or a
// hand): a container is never left without a loader (F11).
func (b *Boot) restoreGood(s *State, now time.Time) {
	if exists(b.good()) || !exists(b.prev()) {
		return
	}
	if err := copyExec(b.prev(), b.good()+".new"); err != nil {
		b.logf("restore good from prev: %v", err)
		return
	}
	if err := rename(b.good()+".new", b.good()); err != nil {
		b.logf("restore good from prev: %v", err)
		return
	}
	syncDir(b.dir())
	if s.Prev != nil {
		s.Good = *s.Prev
		s.Good.Since = now
	}
	s.Failures = 0
	s.event(now, "good missing: restored from prev")
}

// renameHook lets a test look at the directory before each rename.
var renameHook func(from, to string)

func rename(from, to string) error {
	if renameHook != nil {
		renameHook(from, to)
	}
	return os.Rename(from, to)
}

func copyExec(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func syncDir(d string) {
	if f, err := os.Open(d); err == nil {
		f.Sync()
		f.Close()
	}
}

func (b *Boot) promote(s *State, target, sha, version string, now time.Time) error {
	tmp := b.good() + ".new"
	if err := copyExec(target, tmp); err != nil {
		return err
	}
	if got, err := hashFile(tmp); err != nil || got != sha {
		_ = os.Remove(tmp)
		return fmt.Errorf("copy of %s does not hash to its manifest", target)
	}
	// good stays on disk throughout (F11): prev becomes a copy of good, then the new binary replaces
	// good by one rename
	if exists(b.good()) {
		if err := copyExec(b.good(), b.prev()+".new"); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := rename(b.prev()+".new", b.prev()); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := rename(tmp, b.good()); err != nil {
		return err
	}
	syncDir(b.dir())
	old := s.Good
	if old.SHA256 != "" {
		s.Prev = &old
	}
	s.Good = Loader{SHA256: sha, Version: version, Since: now}
	s.Failures = 0
	s.event(now, "promoted %s (%s); prev %s", version, short(sha), short(old.SHA256))
	b.logf("promoted loader %s", version)
	return nil
}

// fallback reverts to prev when good failed MaxFailures runs in a row, or has discovered nothing
// in DiscoveryWait since it became good while prev had discovered (section 9).
func (b *Boot) fallback(s *State, now time.Time) {
	if s.Prev == nil || !exists(b.prev()) {
		return
	}
	why := ""
	switch {
	case s.Failures >= MaxFailures:
		why = fmt.Sprintf("%d failed runs in a row", s.Failures)
	case s.Good.LastDiscovery.IsZero() && !s.Prev.LastDiscovery.IsZero() && now.Sub(s.Good.Since) > DiscoveryWait:
		why = fmt.Sprintf("no discovery since %s", s.Good.Since.UTC().Format(time.RFC3339))
	default:
		return
	}
	if sha, err := hashFile(b.prev()); err != nil || sha != s.Prev.SHA256 {
		b.logf("prev does not match its record, not reverting (%s)", why)
		return
	}
	if err := rename(b.prev(), b.good()); err != nil {
		b.logf("revert failed: %v", err)
		return
	}
	syncDir(b.dir())
	bad := s.Good
	if !s.rejected(bad.SHA256) {
		s.Rejected = append(s.Rejected, bad.SHA256)
	}
	s.Good = *s.Prev
	s.Good.Since = now
	s.Prev = nil
	s.Failures = 0
	s.event(now, "reverted to prev %s: good %s %s", short(s.Good.SHA256), short(bad.SHA256), why)
	b.logf("reverted to prev: %s", why)
}

// exec runs a loader binary with the bootstrap's stdio and returns its exit code (127 when it
// cannot start at all, counted as a failure).
func (b *Boot) exec(ctx context.Context, bin string, args []string, limit time.Duration) int {
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = b.Stdout, b.Stderr
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		return ee.ExitCode()
	}
	b.logf("%s %s: %v", bin, args[0], err)
	if errors.As(err, &ee) {
		return 1 // killed by a signal or the limit
	}
	return 127
}

// Wake runs good's wake (C5); if good cannot do it, the loader service is started directly, so a
// broken loader still reaches the bootstrap's failure count and its fallback.
func (b *Boot) Wake(ctx context.Context) int {
	if exists(b.good()) {
		if code := b.exec(ctx, b.good(), []string{"wake"}, WakeLimit); code == 0 {
			return 0
		}
	}
	b.logf("wake through the loader failed: starting %s directly", units.Loader)
	if err := b.Systemctl("start", units.Loader); err != nil {
		b.logf("start %s: %v", units.Loader, err)
		return 1
	}
	return 0
}

// Install is C12's mate-boot install --from <dir>: dir holds mate-boot, mate-loader and the loader
// release's release.json (revision 6: no root, no signature). It checks both binaries' size and
// sha256 against release.json (integrity), installs mate-boot, seeds loader/good only into a store
// without one (a promoted loader is never regressed), writes and enables the units, starts the timer
// and the inbox path (not the socket or zcp-work: the run does, after the hand-off) and wakes.
// Idempotent.
func (b *Boot) Install(from string) error {
	if from == "" {
		return errors.New("--from <dir> is required")
	}
	for _, d := range []struct {
		p    string
		mode os.FileMode
	}{{b.Store, 0o755}, {filepath.Join(b.Store, "versions"), 0o755}, {b.dir(), 0o755}, {filepath.Join(b.Store, "inbox"), os.ModeSticky | 0o733}} {
		if err := os.MkdirAll(d.p, d.mode); err != nil {
			return err
		}
		if err := os.Chmod(d.p, d.mode); err != nil {
			return err
		}
	}
	raw, err := os.ReadFile(filepath.Join(from, "release.json"))
	if err != nil {
		return err
	}
	rel, err := release.Parse(raw)
	if err != nil {
		return err
	}
	m, err := rel.For(release.Expect{Component: release.Loader, OS: goos, Arch: goarch})
	if err != nil {
		return err
	}
	loaderBin := filepath.Join(from, "mate-loader")
	sha, err := matches(loaderBin, m.Size, m.SHA256)
	if err != nil {
		return fmt.Errorf("mate-loader does not match release %s: %w", m.Version, err)
	}
	if b.BootBin != "" {
		src := filepath.Join(from, "mate-boot")
		want := ""
		for _, a := range rel.Assets {
			if strings.HasPrefix(a.Name, release.BootAssetPrefix) && (a.OS == "" || (a.OS == goos && a.Arch == goarch)) {
				if want, err = matches(src, a.Size, a.SHA256); err != nil {
					return fmt.Errorf("mate-boot does not match release %s: %w", m.Version, err)
				}
				break
			}
		}
		if want == "" {
			return fmt.Errorf("release %s names no mate-boot asset", m.Version)
		}
		if have, _ := hashFile(b.BootBin); have != want {
			if err := os.MkdirAll(filepath.Dir(b.BootBin), 0o755); err != nil {
				return err
			}
			if err := copyExec(src, b.BootBin+".new"); err != nil {
				return err
			}
			if err := os.Rename(b.BootBin+".new", b.BootBin); err != nil {
				return err
			}
		}
	}
	unlock, err := b.lock()
	if err != nil {
		return err
	}
	if !exists(b.good()) {
		err := copyExec(loaderBin, b.good()+".new")
		if err == nil {
			err = rename(b.good()+".new", b.good())
		}
		if err != nil {
			unlock()
			return fmt.Errorf("seed loader/good: %w", err)
		}
		syncDir(b.dir())
	}
	s, err := b.load()
	if err == nil {
		b.adoptSeed(s, b.Now())
		if s.Good.SHA256 == sha {
			s.Good.Version = m.Version // the verified release names it, whatever the binary says
		}
		err = b.save(s)
	}
	unlock()
	if err != nil {
		return err
	}
	if err := b.ensureLink(); err != nil {
		return err
	}
	if b.UnitsDir == "" {
		return nil
	}
	if _, err := units.Write(b.UnitsDir, b.Launch); err != nil {
		return err
	}
	if err := b.Systemctl("daemon-reload"); err != nil {
		return err
	}
	if err := b.Systemctl(append([]string{"enable"}, units.Enabled...)...); err != nil {
		return err
	}
	if err := b.Systemctl("start", units.Timer, units.InboxPath); err != nil {
		return err
	}
	return b.Systemctl("start", "--no-block", units.Wake)
}

// goos and goarch pick the release's assets (tests set them; mate-boot runs on linux).
var goos, goarch = runtime.GOOS, runtime.GOARCH

// matches checks a file's size and sha256 and returns the sha256.
func matches(path string, size int64, sha string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	got, err := hashFile(path)
	if err != nil {
		return "", err
	}
	if st.Size() != size || got != sha {
		return got, fmt.Errorf("size %d sha256 %s, release.json states %d %s", st.Size(), short(got), size, short(sha))
	}
	return got, nil
}
