// Package run is the loader's oneshot: local first, then discovery under a guard, then the planned
// switches, every effect preceded by a durable record write.
package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/zeropsio/mate-loader/internal/gate"
	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/server"
	"github.com/zeropsio/mate-loader/internal/systemd"
)

// Config is what cmd/mate-loader resolves before a run.
type Config struct {
	Dir      string // /var/lib/mate-loader
	RunDir   string // /run/mate-loader
	ZcpLink  string // /usr/local/bin/zcp
	UnitDir  string // /etc/systemd/system; "" skips unit changes
	ShellEnv string // /etc/zsh/zshenv; "" sets no score for commands

	CurrentLoader func() bool // nil compares this process with LoaderLink

	Project, Service string
	Origin           string // HQ; "" with OriginErr set: ask nobody
	OriginErr        error
	Production       bool   // the origin is production: dev requests are refused
	Key              string // the project key, "" when none
	KeyGen           string // a hash of the key, bound with the policy

	// Repos overrides each component's repository: a test channel, off production only.
	Repos map[string]string

	OS, Arch string
}

// Timeouts bound every wait; tests shorten them.
type Timeouts struct {
	Prepared, Judge, OldExit, ZcpReady, Smoke, Ask, Drain time.Duration
	Start                                                 time.Duration // the slot unit's TimeoutStartSec: activating until READY
	Guard                                                 time.Duration // the guard's tick
}

// DefaultTimeouts are the design's.
var DefaultTimeouts = Timeouts{Prepared: 60 * time.Second, Start: 20 * time.Minute, Judge: 60 * time.Second, OldExit: 10 * time.Second,
	ZcpReady: 30 * time.Second, Smoke: 10 * time.Second, Ask: 10 * time.Second, Drain: 30 * time.Second, Guard: time.Second}

// Runner holds a run's parts. The record is guarded by mu: the guard and the main path both write it.
type Runner struct {
	Cfg    Config
	Store  record.Store
	SD     systemd.Systemd
	Server server.Client
	Stage  Stager
	HQ     Asker
	Index  IndexReader

	Now      func() time.Time
	BootID   func() string
	PidAlive func(pid int) bool
	Smoke    func(ctx context.Context, zcp, mate string) error // zcp version + zcp selfcheck --mate beside Mate version mate
	// Capabilities is a zcp binary's own answer (zcp capabilities --json), kept in an imported zcp's mark:
	// an imported version has no release.json to name them
	Capabilities func(zcp string) ([]string, error)
	Log          func(format string, a ...any)
	T            Timeouts

	mu         sync.Mutex
	rec        *record.Record
	gate       *gate.Gate
	workEnds   int // the worker's ends by itself this run found (readWorkEnds)
	starts     int // failed local starts of the committed Mate in this run (row A3)
	newer      bool
	discovered bool              // this run had a usable answer from HQ or read GitHub's releases
	offered    map[string]string // component -> the newest version this run's discovery offered, marked or not
	changed    bool
	ctx        context.Context   // the run's context (finish reads systemd through it)
	legacyHeld bool              // today's server serves a pre-loader Mate; apply hands the port to a staged one
	before     string            // committed versions after intake: a change prunes at the end
	staged     map[string]Staged // this run's staged offers, kept by the prune
}

// Unit names (C5).
const (
	WorkUnit = "zcp-work.service"
)

// SlotUnit is a slot's unit.
func SlotUnit(slot string) string { return "mate-server@" + slot + ".service" }

func other(slot string) string {
	if slot == "a" {
		return "b"
	}
	return "a"
}

func (r *Runner) logf(f string, a ...any) {
	if r.Log != nil {
		r.Log(f, a...)
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// save writes the record and its projection; a failed record write ends the run's effects.
func (r *Runner) save() error {
	if r.newer {
		return nil // a newer loader's record: the fallback reads it, never rewrites it
	}
	if err := r.Store.Save(r.rec); err != nil {
		return err
	}
	return r.writeState()
}

// ErrEnv marks a run that failed for its environment (lock, record, gate directory), not for the
// loader's own logic; the bootstrap does not count it toward a revert (F9).
var ErrEnv = errors.New("environment")

// Run is one oneshot run. It returns an error only when the run could not do its local part.
func (r *Runner) Run(ctx context.Context) error {
	if r.T == (Timeouts{}) {
		r.T = DefaultTimeouts
	}
	r.ctx = ctx
	unlock, err := lock(filepath.Join(r.Cfg.Dir, "lock"))
	if err != nil {
		return fmt.Errorf("%w: lock: %v", ErrEnv, err)
	}
	defer unlock()
	wake := ReadWake(r.Cfg.Dir)

	rec, err := r.Store.Load()
	switch {
	case errors.Is(err, record.ErrNewerSchema):
		// a newer loader wrote it and the bootstrap fell back: start the committed pair, nothing else (H3)
		r.newer = true
	case err != nil:
		return fmt.Errorf("%w: record: %v", ErrEnv, err)
	}
	r.rec = rec
	if err := r.Store.EnsureReserve(); err != nil {
		r.logf("reserve: %v", err)
	}
	g, err := gate.Listen(filepath.Join(r.Cfg.RunDir, "gate.sock"))
	if err != nil {
		return fmt.Errorf("%w: gate: %v", ErrEnv, err)
	}
	r.gate = g
	defer g.Close()

	incomplete := false
	if !r.newer {
		incomplete = r.fold()
		r.resume(ctx)
		r.intake()
		r.refuseStale()
	}
	r.before = committedVersions(r.rec)
	if err := r.ensureDropIns(ctx); err != nil {
		r.logf("drop-ins: %v; the next run writes them", err)
	}
	r.ensureWatcher(ctx)
	if err := r.ensureCommandScore(); err != nil {
		r.logf("the commands' memory score: %v; the next run writes it", err)
	}
	if hold := r.holdLocal(); hold != "" {
		if err := r.stopSlots(ctx); err != nil {
			r.logf("hold-local: %s; not held: %v", hold, err)
			r.notHeld("hold-local", err)
		} else {
			r.logf("hold-local: %s; the server stays stopped", hold)
			r.heldLocal()
		}
		return r.finish(wake)
	}
	if r.disabled() {
		if err := r.stopSlots(ctx); err != nil {
			r.logf("off: not stopped: %v", err)
			r.notHeld("off", err)
		} else {
			r.settleOff()
		}
		return r.finish(wake)
	}

	// the crossing: today's server gives up the port first; when the committed Mate predates the
	// loader, today's server keeps the port until a loader Mate is staged (apply hands it over)
	if r.legacyUp(ctx) {
		if c, ok := r.rec.Committed["mate"]; ok && r.capable(c.Version) {
			if !r.legacy(ctx) {
				return r.finish(wake)
			}
		} else {
			r.legacyHeld = true
		}
	}
	// local first: before any network read
	if !r.legacyHeld {
		r.localFirst(ctx)
	}
	r.ensureWork(ctx)
	if r.newer {
		return r.finish(wake)
	}
	if incomplete {
		// a copy of today's install failed: the committed part serves, nothing is born or discovered over a
		// half-imported pair, and the next run imports again (review 12-13)
		r.logf("import incomplete: the run ends after local first")
		return r.finish(wake)
	}

	offers := r.discoverGuarded(ctx)
	if offers == nil {
		offers = map[string]Staged{}
	}
	r.stageDev(ctx, offers)
	r.staged = offers
	if !r.legacyHeld {
		r.startAgain(ctx) // before apply, which settles a restart request by what serves
	}
	r.apply(ctx, offers)
	err = r.finish(wake)
	r.report(ctx)
	return err
}

// report tells HQ what this run committed, once it is recorded: discovery's ask went before the switch, so
// without it HQ would read the old versions until the next run, 10 to 20 minutes on (lead 12-14). One ask,
// its answer read past: the policy and offers are discovery's, lastAsk stays discovery's (z3 counts a
// browser's asks from it). A run that committed nothing new sends none.
func (r *Runner) report(ctx context.Context) {
	if r.Cfg.OriginErr != nil || r.Cfg.Origin == "" || r.HQ == nil {
		return
	}
	r.mu.Lock()
	if committedVersions(r.rec) == r.before {
		r.mu.Unlock()
		return
	}
	body := r.askBody(ctx)
	r.mu.Unlock()
	actx, cancel := context.WithTimeout(ctx, r.T.Ask)
	defer cancel()
	if _, err := r.HQ.Ask(actx, r.Cfg.Origin, r.Cfg.Key, body); err != nil {
		r.logf("the report of the commit: %v; the next run reports it", err)
	}
}

func (r *Runner) finish(wake uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.newer && wake > r.rec.WakeConsumed {
		r.rec.WakeConsumed = wake
	}
	if r.newer {
		return r.writeState()
	}
	r.settleReleased()
	err := r.save()
	if err == nil && r.rec.Phase == record.Idle {
		keep := r.keep()
		if committedVersions(r.rec) == r.before {
			// nothing committed: only what a version staged by this run took the place of goes, so releases
			// during a long wait do not fill the disk; the loader's own stay, loader/next may name one
			maps.DeleteFunc(keep, func(c string, _ []string) bool { return c == "loader" || r.staged[c].Dir == "" })
		}
		if perr := r.Stage.Prune(keep); perr != nil {
			r.logf("prune: %v", perr)
		}
	}
	return err
}

func committedVersions(rec *record.Record) string {
	if rec == nil {
		return ""
	}
	return rec.Committed["mate"].Version + " " + rec.Committed["zcp"].Version + " " + rec.Committed["loader"].Version
}

// keep is retention (row K2): committed, previous, the attempt's pair, and every version staged for a
// waiting switch (a version waiting on a drain is not fetched again).
func (r *Runner) keep() map[string][]string {
	k := map[string][]string{}
	add := func(c, v string) {
		if v == "" {
			return
		}
		for _, h := range k[c] {
			if h == v {
				return
			}
		}
		k[c] = append(k[c], v)
	}
	for c, v := range r.rec.Committed {
		add(c, v.Version)
	}
	for c, v := range r.rec.Previous {
		add(c, v.Version)
	}
	if r.rec.Attempt != nil {
		for c, v := range r.rec.Attempt.Pair {
			add(c, v.Version)
		}
	}
	for c, s := range r.staged {
		add(c, s.Manifest.Version)
	}
	return k
}

// stopSlots stops both slots and says whether nothing serves now, positively: every slot
// unit reads inactive or failed and today's server is not up.
func (r *Runner) stopSlots(ctx context.Context) error {
	var errs []error
	for _, s := range []string{"a", "b"} {
		if err := r.SD.Stop(ctx, SlotUnit(s)); err != nil {
			errs = append(errs, fmt.Errorf("stop %s: %w", SlotUnit(s), err))
		}
		st, err := r.SD.State(ctx, SlotUnit(s))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", SlotUnit(s), err))
		} else if st.Active != "inactive" && st.Active != "failed" {
			errs = append(errs, fmt.Errorf("%s is %s", SlotUnit(s), st.Active))
		}
	}
	if r.legacyUp(ctx) {
		errs = append(errs, errors.New("today's server still serves"))
	}
	return errors.Join(errs...)
}

// serving is the active slot, "" when none.
func (r *Runner) serving(ctx context.Context) string {
	for _, s := range []string{"a", "b"} {
		if st, err := r.SD.State(ctx, SlotUnit(s)); err == nil && (st.Active == "active" || st.Active == "activating" || st.Active == "reloading") {
			return s
		}
	}
	return ""
}

// servingVersion is C2's and C6's serving: the committed Mate version while idle and a server is
// ready (a slot unit active, which under Type=notify means READY, or today's server up), else nil.
// Called under r.mu.
func (r *Runner) servingVersion() *string {
	c, ok := r.rec.Committed["mate"]
	if !ok || r.rec.Phase != record.Idle {
		return nil
	}
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	up := r.legacyUp(ctx)
	for _, s := range []string{"a", "b"} {
		if st, err := r.SD.State(ctx, SlotUnit(s)); err == nil && (st.Active == "active" || st.Active == "reloading") {
			up = true
		}
	}
	if !up {
		return nil
	}
	v := c.Version
	return &v
}

func lock(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock: %w", err)
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}
