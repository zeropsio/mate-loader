package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeropsio/mate-loader/internal/gate"
	"github.com/zeropsio/mate-loader/internal/plan"
	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/units"
)

// apply runs the planned steps for what was staged, then restarts and receipts.
func (r *Runner) apply(ctx context.Context, staged map[string]Staged) {
	due := map[string]string{}
	for c, s := range staged {
		due[c] = s.Manifest.Version
	}
	if s, ok := staged["loader"]; ok && r.switchAllowed(ctx, staged, []string{"loader"}) {
		// the bootstrap tries it on the next run (section 9); it is promoted by mate-boot; armed only
		// after the switch-time policy read, as Mate and zcp are (review 12-13)
		if err := symlink(filepath.Join(s.Dir, "mate-loader"), filepath.Join(r.Cfg.Dir, "loader", "next")); err != nil {
			r.logf("loader next: %v", err)
		} else {
			r.wakeAfter(s.Manifest.SHA256)
		}
	}
	// a step that marks its component bad is planned again without it (a failed zcp must not keep
	// a Mate whose floors allow it alone from going); at most once per component
	for tries := 0; tries < 3 && r.applyPlan(ctx, staged); tries++ {
	}
	r.restarts(ctx)
	r.mu.Lock()
	r.settleRequests(due)
	r.mu.Unlock()
}

// applyPlan plans and runs the steps; true when a step failed with its component now marked bad
// and other components remain to plan again.
func (r *Runner) applyPlan(ctx context.Context, staged map[string]Staged) bool {
	r.mu.Lock()
	in := plan.Input{Committed: map[string]release.Manifest{}, Wanted: map[string]release.Manifest{}}
	for _, comp := range []string{"mate", "zcp"} {
		if c, ok := r.rec.Committed[comp]; ok {
			if s, ok := r.Stage.Has(comp, c.Version); ok {
				in.Committed[comp] = s.Manifest
			} else {
				in.Committed[comp] = release.Manifest{Component: comp, Version: c.Version}
			}
		}
		if s, ok := staged[comp]; ok {
			in.Wanted[comp] = s.Manifest
		}
	}
	p, err := plan.Make(in)
	r.mu.Unlock()
	if err != nil {
		var np plan.ErrNoPath
		r.mu.Lock()
		if errors.As(err, &np) {
			for comp := range in.Wanted {
				r.setWaiting(comp, err.Error())
			}
		}
		r.mu.Unlock()
		r.logf("plan: %v", err)
	} else if len(p.Steps) == 0 && p.Why != "nothing due" {
		r.mu.Lock()
		r.setWaiting("mate", p.Why)
		r.mu.Unlock()
	}
	for _, st := range p.Steps {
		if r.step(ctx, st, staged) {
			for _, c := range st.Components {
				delete(staged, c)
			}
			continue
		}
		r.mu.Lock()
		dropped := false
		for _, c := range st.Components {
			if s, ok := staged[c]; ok {
				if ok, _ := r.rec.Eligible(c, s.Manifest.Version, r.now()); !ok {
					delete(staged, c)
					dropped = true
				}
			}
		}
		r.mu.Unlock()
		return dropped && (staged["mate"].Dir != "" || staged["zcp"].Dir != "")
	}
	return false
}

func ver(s Staged) record.Version {
	return record.Version{Version: s.Manifest.Version, SHA256: s.Manifest.SHA256}
}

// step runs one step; false stops the plan.
func (r *Runner) step(ctx context.Context, st plan.Step, staged map[string]Staged) bool {
	pair := map[string]record.Version{}
	for _, c := range st.Components {
		pair[c] = ver(staged[c])
	}
	if !r.switchAllowed(ctx, staged, st.Components) {
		return false
	}
	if _, onlyZcp := pair["zcp"]; onlyZcp && len(pair) == 1 {
		if err := r.switchZcp(ctx, pair["zcp"]); err != nil {
			r.logf("zcp: %v", err)
			return false
		}
		return true
	}
	r.mu.Lock()
	serving := r.serving(ctx)
	r.mu.Unlock()
	if serving == "" {
		if r.legacyHeld {
			mv, ok := pair["mate"]
			if !ok || !r.capable(mv.Version) {
				r.mu.Lock()
				r.setWaiting("mate", "crossing: today's server keeps serving until a loader Mate is staged")
				r.mu.Unlock()
				return false
			}
			if !r.legacy(ctx) {
				return false
			}
		}
		// nothing serves: no turn runs; a birth, a crossing from a pre-loader Mate, or a container
		// whose committed start failed
		return r.coldNew(ctx, pair)
	}
	req := r.requestedFor("mate", pair["mate"].Version)
	if _, ok := pair["mate"]; !ok {
		req = r.requestedFor("zcp", pair["zcp"].Version)
	}
	wait, err := r.handover(ctx, pair, gate.Candidate, req)
	r.mu.Lock()
	defer r.mu.Unlock()
	if wait != "" {
		r.setWaiting("mate", wait)
		return false
	}
	if err != nil {
		r.logf("handover: %v", err)
		return false
	}
	return true
}

// coldNew starts a new pair with no server running (birth, or after three failed local starts):
// candidate kind, judged, committed.
func (r *Runner) coldNew(ctx context.Context, pair map[string]record.Version) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if zv, ok := pair["zcp"]; ok {
		if err := r.prepareZcp(ctx, zv, pair["mate"].Version); err != nil {
			r.revertWork(ctx)
			r.rec.MarkFailed("zcp", zv.Version, ClassOf(err), err.Error(), r.now())
			_ = r.save()
			return false
		}
	}
	mv := pair["mate"]
	dir, ok := r.mateDir(mv.Version)
	if !ok {
		return false
	}
	slot := "a"
	a := r.newAttempt(slot, "handover", pair)
	r.rec.Attempt = a
	if err := r.rec.Move(record.EvStart); err != nil {
		return false
	}
	if err := r.save(); err != nil {
		return false
	}
	conn, err := r.startSlot(ctx, slot, AttemptID(a), gate.Candidate, dir)
	if err != nil {
		r.abandonLocked(ctx, a, ClassTransient, "not prepared: "+err.Error())
		return false
	}
	_ = r.rec.Move(record.EvPrepared)
	_ = r.rec.Move(record.EvOldGone)
	if err := r.save(); err != nil {
		conn.Close()
		return false
	}
	_ = conn.Go()
	conn.Close()
	bad, err := r.judge(ctx, a, "", gate.Candidate)
	if err != nil {
		_ = r.Server.Abandon(ctx, AttemptID(a))
		r.waitInactive(ctx, slot)
		class, why := ClassTransient, err.Error()
		if bad != "" {
			class, why = ClassBad, bad
		}
		r.abandonLocked(ctx, a, class, why)
		if _, ok := pair["zcp"]; ok {
			r.revertWork(ctx)
		}
		r.coldLocked(ctx, "back to the committed Mate")
		return false
	}
	if err := r.commitLocked(ctx, a); err != nil {
		r.logf("%v", err)
		return false
	}
	return true
}

// restarts serves pending restart requests: the committed Mate handed over to itself.
func (r *Runner) restarts(ctx context.Context) {
	for {
		r.mu.Lock()
		var q *record.Request
		for i := range r.rec.Requests {
			if r.rec.Requests[i].Kind == "restart" {
				c := r.rec.Requests[i]
				q = &c
				break
			}
		}
		c, ok := r.rec.Committed["mate"]
		serving := r.serving(ctx)
		r.mu.Unlock()
		if q == nil || !ok {
			return
		}
		var wait string
		var err error
		if serving == "" {
			r.mu.Lock()
			r.coldLocked(ctx, "restart")
			if r.serving(ctx) == "" {
				err = errors.New("no server serves after the cold start (see the loader's log)") // F5
			}
			r.mu.Unlock()
		} else {
			wait, err = r.handover(ctx, map[string]record.Version{"mate": c}, gate.Committed, q)
		}
		r.mu.Lock()
		rc := r.rec.Receipt(q.ID, q.Kind, r.now())
		switch {
		case wait != "":
			// the wait is the loader's, in state.json like a handover's, not the receipt's alone
			r.setWaiting("mate", wait)
			rc.Outcomes["mate"] = record.Outcome{State: "waiting", Why: wait, Version: c.Version, At: r.now()}
			_ = r.save()
			r.mu.Unlock()
			return
		case err != nil:
			rc.Outcomes["mate"] = record.Outcome{State: "failed", Why: err.Error(), Version: c.Version, At: r.now()}
		default:
			rc.Outcomes["mate"] = record.Outcome{State: "committed", Version: c.Version, At: r.now()}
		}
		rc.Done = true
		r.dropRequest(q.ID)
		_ = r.save()
		r.mu.Unlock()
	}
}

// switchAllowed reads HQ's policy and withdrawals again at the switch, since a download can outlast an
// organisation's hold, then asks allowed once more for each component of the step. An HQ
// that does not answer leaves the bound decision as it is. A dev request is the operator's own choice.
func (r *Runner) switchAllowed(ctx context.Context, staged map[string]Staged, comps []string) bool {
	if r.Cfg.OriginErr == nil && r.Cfg.Origin != "" && r.HQ != nil {
		r.mu.Lock()
		body := r.askBody(ctx)
		r.mu.Unlock()
		actx, cancel := context.WithTimeout(ctx, r.T.Ask)
		ans, err := r.HQ.Ask(actx, r.Cfg.Origin, r.Cfg.Key, body)
		cancel()
		r.mu.Lock()
		if err == nil {
			// lastAsk is discovery's, once per discovery (z3 counts a browser's asks from it)
			r.bindPolicy(ans.Policy, r.now())
			r.rec.Withdrawn = ans.Withdrawn
			// a withdrawal answered at the switch ends the decided requests in this run
			for _, c := range comps {
				r.failWithdrawn(c)
			}
		} else {
			r.logf("the switch's policy read: %v; the bound policy holds", err)
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ok := true
	for _, c := range comps {
		if r.devRequested(c) {
			continue
		}
		if yes, why := r.allowed(c, staged[c].Manifest); !yes {
			if why == "" {
				why = "no longer newer than the committed one"
			}
			r.setWaiting(c, "at the switch: "+why)
			r.logf("%s %s not switched: %s", c, staged[c].Manifest.Version, why)
			ok = false
		}
	}
	return ok
}

// devRequested says whether a pending dev request names comp; called under r.mu.
func (r *Runner) devRequested(comp string) bool {
	for _, q := range r.rec.Requests {
		if _, ok := q.Targets[comp]; ok && q.Kind == "dev" {
			return true
		}
	}
	return false
}

// wakeAfter asks for a run right after this one, past this run's wake: the bootstrap promotes the loader
// this run armed once the run ends, and that run is the new loader's first, so HQ hears it at once and not
// at the timer's next run (prod 12-14: loader 1.4.0 promoted at 15:03:59 on a Mate, reported at 15:23). The
// wake service starts the loader until a run consumed the counter, which this run, having read it at its
// start, does not. The bootstrap installed on a Mate is never replaced by a loader release, so this is the
// loader's to ask. Once per loader (loader/woke holds its sha256): a loader the bootstrap drops (rejected
// before, a manifest that does not match) is armed again by every run and must not wake the next one.
func (r *Runner) wakeAfter(sha string) {
	woke := filepath.Join(r.Cfg.Dir, "loader", "woke")
	if b, err := os.ReadFile(woke); err == nil && strings.TrimSpace(string(b)) == sha {
		return
	}
	if err := record.WriteAtomic(woke, []byte(sha+"\n"), 0o644); err != nil {
		r.logf("loader next: no run after this one: %v", err)
		return
	}
	if _, err := Wake(r.Cfg.Dir); err != nil {
		r.logf("loader next: no run after this one: %v", err)
		return
	}
	if err := r.SD.Start(r.ctx, units.Wake); err != nil {
		r.logf("loader next: no run after this one: %v", err)
	}
}
