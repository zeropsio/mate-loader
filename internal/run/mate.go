package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/mate-loader/internal/gate"
	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/server"
)

// AttemptID is the opaque id the gate and the server carry: <seq>.<bootid8>.<slot>.
func AttemptID(a *record.Attempt) string {
	b := a.BootID
	if len(b) > 8 {
		b = b[:8]
	}
	return fmt.Sprintf("%d.%s.%s", a.Seq, b, a.Slot)
}

// writeSlot tells the slot's shim which package to exec (C1): "<attempt id> <package dir>".
// The shim execs only when the gate's attempt line names the same id.
func (r *Runner) writeSlot(slot, id, dir string) error {
	return record.WriteAtomic(filepath.Join(r.Cfg.RunDir, "slot-"+slot), []byte(id+" "+dir+"\n"), 0o644)
}

func (r *Runner) newAttempt(slot, kind string, pair map[string]record.Version) *record.Attempt {
	r.rec.Seq++
	return &record.Attempt{Seq: r.rec.Seq, BootID: r.BootID(), Slot: slot, Pair: pair, Kind: kind}
}

// mateDir is the staged package of the committed (or given) Mate.
func (r *Runner) mateDir(v string) (string, bool) {
	s, ok := r.Stage.Has("mate", v)
	return s.Dir, ok
}

// localFirst starts the committed Mate when no slot serves (section 7), at most three failed tries
// per run (row A3: a repair can then still arrive).
func (r *Runner) localFirst(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.coldLocked(ctx, "local first")
}

// startAgain uses the tries that are left when a start failed and nothing serves after discovery. The guard
// tries only while a run discovers, which can take less than its tick, and the next run is 10 to 20 minutes away.
func (r *Runner) startAgain(ctx context.Context) {
	for n := r.starts; n > 0 && n < 3; n++ {
		r.mu.Lock()
		up := r.serving(ctx) != ""
		r.mu.Unlock()
		if up {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.T.Guard):
		}
		r.localFirst(ctx)
	}
}

func (r *Runner) coldLocked(ctx context.Context, why string) {
	c, ok := r.rec.Committed["mate"]
	if !ok || r.rec.Phase != record.Idle || r.starts >= 3 {
		return
	}
	if r.serving(ctx) != "" {
		return
	}
	if _, ok := r.mateDir(c.Version); !ok {
		r.logf("%s: committed mate %s is not on disk", why, c.Version)
		return
	}
	if !r.capable(c.Version) {
		r.setWaiting("mate", "crossing: the committed Mate "+c.Version+" predates the loader; a newer one starts when it is staged")
		r.logf("%s: committed mate %s predates the loader; not started", why, c.Version)
		return
	}
	if err := r.cold(ctx, why); err != nil {
		r.starts++
		r.logf("%s: %v (try %d)", why, err, r.starts)
	}
}

// cold starts the committed Mate through the gate with no server running: no turn runs, nothing to
// drain. The committed version is never marked failed.
func (r *Runner) cold(ctx context.Context, why string) error {
	c := r.rec.Committed["mate"]
	dir, _ := r.mateDir(c.Version)
	slot := "a"
	if r.rec.Attempt != nil && r.rec.Attempt.Slot != "" {
		slot = r.rec.Attempt.Slot
	}
	a := r.newAttempt(slot, "cold", map[string]record.Version{"mate": c})
	r.rec.Attempt = a
	if err := r.rec.Move(record.EvCold); err != nil {
		return err
	}
	if err := r.save(); err != nil {
		return err
	}
	t0 := r.now()
	id := AttemptID(a)
	conn, err := r.startSlot(ctx, slot, id, gate.Committed, dir)
	if err != nil {
		r.abandonLocked(ctx, a, "", "")
		return fmt.Errorf("cold start of %s: %w", c.Version, err)
	}
	if r.serving(ctx) == other(slot) {
		conn.Close()
		r.abandonLocked(ctx, a, "", "")
		return errors.New("cold start: the other slot became active")
	}
	if err := conn.Go(); err != nil {
		conn.Close()
		r.abandonLocked(ctx, a, "", "")
		return err
	}
	conn.Close()
	if why, err := r.judge(ctx, a, "", gate.Committed); err != nil {
		r.abandonLocked(ctx, a, "", "")
		return fmt.Errorf("cold start judged down: %s", why)
	}
	if err := r.commitLocked(ctx, a); err != nil {
		return err
	}
	r.logf("%s: committed mate %s serving in %d ms", why, c.Version, r.now().Sub(t0).Milliseconds())
	return nil
}

// startSlot arms the gate, starts the unit and waits for prepared.
func (r *Runner) startSlot(ctx context.Context, slot, id, kind, dir string) (*gate.Conn, error) {
	if err := r.writeSlot(slot, id, dir); err != nil {
		return nil, err
	}
	r.gate.Offer(slot, gate.Offer{ID: id, Kind: kind})
	_ = r.SD.ResetFailed(ctx, SlotUnit(slot))
	if err := r.SD.Start(ctx, SlotUnit(slot)); err != nil {
		r.gate.Withdraw(slot)
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, r.T.Prepared)
	defer cancel()
	conn, err := r.gate.Wait(pctx, slot)
	if err != nil {
		r.gate.Withdraw(slot)
		_ = r.SD.Stop(ctx, SlotUnit(slot))
		return nil, err
	}
	if err := conn.Prepared(pctx); err != nil {
		conn.Close()
		_ = r.SD.Stop(ctx, SlotUnit(slot))
		return nil, err
	}
	return conn, nil
}

// judge waits until the started server answers its attempt: the new boot id, the phase it was
// started for, the package's own version, once its unit turned active (READY). The why is set when
// the artifact itself is wrong (bad-artifact).
func (r *Runner) judge(ctx context.Context, a *record.Attempt, oldBoot, kind string) (bad string, err error) {
	id := AttemptID(a)
	want := a.Pair["mate"].Version
	phase := "committed"
	if kind == gate.Candidate {
		phase = "candidate"
	}
	// C3: the unit turns active at READY (the server's 'R' on fd 5 once go came and both migrations
	// are done) within the start timeout; then one readiness answer names this attempt.
	startEnd := r.now().Add(r.T.Start)
	var end time.Time
	var last error = errors.New("no answer")
	for {
		st, _ := r.SD.State(ctx, SlotUnit(a.Slot))
		switch st.Active {
		case "failed", "inactive":
			return "", fmt.Errorf("the server ended (%s)", st.Active)
		case "active":
			if end.IsZero() {
				end = r.now().Add(r.T.Judge)
			}
			rd, err := r.Server.Readiness(ctx)
			if err != nil {
				last = err
			} else if rd.Attempt == id && rd.BootID != "" && rd.BootID != oldBoot {
				if rd.Version != want {
					return fmt.Sprintf("the package says version %s, the manifest %s", rd.Version, want), errors.New("wrong version")
				}
				if rd.Phase != phase {
					return "", fmt.Errorf("phase %s, want %s", rd.Phase, phase)
				}
				return "", nil
			} else {
				last = fmt.Errorf("readiness names attempt %q boot %q", rd.Attempt, rd.BootID)
			}
			if r.now().After(end) {
				return "", fmt.Errorf("judge: %v", last)
			}
		default: // activating: migrations run; the server extends the start timeout while it works
			if r.now().After(startEnd) {
				return "", fmt.Errorf("not ready within %s (%s)", r.T.Start, st.Active)
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// commitLocked: committing names the pair committed in the same write (rule 1 of 20.1), then the
// server's commit is repeated until acknowledged; unacknowledged, the record stays committing and
// the next run repeats it.
func (r *Runner) commitLocked(ctx context.Context, a *record.Attempt) error {
	if err := r.rec.Move(record.EvJudged); err != nil {
		return err
	}
	r.rec.Commit()
	if err := r.save(); err != nil {
		return err
	}
	r.links()
	if err := r.ackLocked(ctx, a); err != nil {
		return r.unackedLocked(ctx, a, err)
	}
	return nil
}

// unackedLocked: the record names the pair committed but its server did not acknowledge (audit F2). A
// committed-kind server is open at go, so nothing is dark; a candidate stays dark until it commits,
// so its slot is stopped and the committed pair is started as committed, open at go.
func (r *Runner) unackedLocked(ctx context.Context, a *record.Attempt, ackErr error) error {
	if a.Kind == "cold" || a.Kind == "restart" {
		r.logf("%v; a committed server is open at go", ackErr)
		if err := r.rec.Move(record.EvAcked); err != nil {
			return err
		}
		return r.save()
	}
	r.logf("%v; stopping the dark candidate, starting the committed pair", ackErr)
	_ = r.SD.Stop(ctx, SlotUnit(a.Slot))
	r.waitInactive(ctx, a.Slot)
	if err := r.rec.Move(record.EvAcked); err != nil {
		return err
	}
	if err := r.save(); err != nil {
		return err
	}
	r.coldLocked(ctx, "unacknowledged commit")
	if r.serving(ctx) == "" {
		return fmt.Errorf("unacknowledged commit, and the committed start failed: %w", ackErr)
	}
	return nil
}

func (r *Runner) ackLocked(ctx context.Context, a *record.Attempt) error {
	var err error
	for i := 0; i < 3; i++ {
		if err = r.Server.Commit(ctx, AttemptID(a)); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("commit not acknowledged (the next run repeats it): %w", err)
	}
	if err := r.rec.Move(record.EvAcked); err != nil {
		return err
	}
	return r.save()
}

// abandonLocked ends an attempt before committing: the candidate restores its snapshot and exits
// (it was told abandon) or never got go; its slot is stopped; a mark is written unless class is "".
func (r *Runner) abandonLocked(ctx context.Context, a *record.Attempt, class, why string) {
	if class != "" {
		// a server attempt's evidence is the Mate's own; a zcp beside it is judged by its
		// smoke and worker and marked there. A zcp-only attempt marks its zcp.
		blame := a.Pair
		if mv, ok := a.Pair["mate"]; ok {
			blame = map[string]record.Version{"mate": mv}
		}
		for comp, v := range blame {
			if r.rec.MarkFailed(comp, v.Version, class, why, r.now()) {
				r.logf("%s %s marked %s: %s", comp, v.Version, class, why)
			}
		}
	}
	r.gate.Withdraw(a.Slot)
	_ = r.SD.Stop(ctx, SlotUnit(a.Slot))
	// only a candidate snapshots; a committed start failing must not hide the candidate's attempt
	// its restore needs
	if a.Seq > 0 && a.Kind != "cold" && a.Kind != "restart" {
		r.rec.Abandoned = &record.Abandoned{Attempt: AttemptID(a), At: r.now().UTC()}
	}
	if r.rec.Phase != record.Idle {
		_ = r.rec.Move(record.EvAbandon)
	}
	if err := r.save(); err != nil {
		r.logf("abandon: %v", err)
	}
}

// links points mate-current and /usr/local/bin/zcp at the committed pair.
func (r *Runner) links() {
	if c, ok := r.rec.Committed["mate"]; ok {
		if d, ok := r.mateDir(c.Version); ok {
			if err := symlink(d, filepath.Join(r.Cfg.Dir, "mate-current")); err != nil {
				r.logf("mate-current: %v", err)
			}
		}
	}
	if c, ok := r.rec.Committed["zcp"]; ok {
		if s, ok := r.Stage.Has("zcp", c.Version); ok {
			bin := filepath.Join(s.Dir, "zcp")
			if err := symlink(bin, r.Cfg.ZcpLink); err != nil {
				r.logf("zcp link: %v", err)
			}
			if err := symlink(bin, filepath.Join(r.Cfg.Dir, "zcp-work")); err != nil {
				r.logf("zcp-work link: %v", err)
			}
		}
	}
}

func symlink(target, link string) error {
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	tmp := link + ".new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// handover switches the serving Mate to the plan's pair (section 5): drain, candidate prepared,
// fenced exit, go, judge, commit; a zcp in the same step is prepared under the closed admission and
// committed with the Mate. kind is gate.Candidate, or gate.Committed for a restart.
func (r *Runner) handover(ctx context.Context, pair map[string]record.Version, kind string, req *record.Request) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	from := r.serving(ctx)
	if from == "" {
		return "", errors.New("nothing serves")
	}
	to := other(from)
	mv := pair["mate"]
	dir, ok := r.mateDir(mv.Version)
	if !ok {
		return "", fmt.Errorf("mate %s not staged", mv.Version)
	}
	reqID := ""
	if req != nil {
		reqID = req.ID
	}
	dctx, cancel := context.WithTimeout(ctx, r.T.Drain)
	d, err := r.Server.Drain(dctx, mv.Version, req == nil, reqID)
	cancel()
	if err != nil {
		return "drain: " + err.Error(), nil
	}
	if !d.Drained {
		return r.waitBusy(d.Blockers), nil
	}
	st, _ := r.SD.State(ctx, SlotUnit(from))
	a := r.newAttempt(to, "handover", pair)
	if kind == gate.Committed {
		a.Kind = "restart"
	}
	a.OldPID, a.OldBootID = st.MainPID, d.BootID
	r.rec.Attempt = a
	if err := r.rec.Move(record.EvStart); err != nil {
		return "", err
	}
	if err := r.save(); err != nil {
		return "", err
	}
	id := AttemptID(a)
	cancelDrain := func() { _ = r.Server.Cancel(ctx) }

	_ = r.SD.Stop(ctx, SlotUnit(to)) // a stray
	conn, err := r.startSlot(ctx, to, id, kind, dir)
	if err != nil {
		cancelDrain()
		r.abandonLocked(ctx, a, ClassTransient, "not prepared: "+err.Error())
		return "", err
	}
	if err := r.rec.Move(record.EvPrepared); err != nil {
		return "", err
	}
	if err := r.save(); err != nil {
		conn.Close()
		return "", err
	}
	if err := r.Server.Exit(ctx, a.OldBootID, id); err != nil {
		if refused := r.exitRefused(ctx, err, a, id); refused != "" {
			conn.Close()
			cancelDrain()
			r.abandonLocked(ctx, a, "", "")
			return "the serving Mate refused the exit: " + refused, nil
		}
	}
	if !r.waitPid(a.OldPID, r.T.OldExit) {
		r.logf("the old server's pid %d still runs after %s; stopping its unit", a.OldPID, r.T.OldExit)
	}
	if err := r.oldGone(ctx, from, a.OldPID); err != nil {
		// no go on doubt. The candidate reads EOF and exits touching nothing; the record
		// stays exiting, so nothing cold-starts beside a live old server, and the next run settles it.
		conn.Close()
		r.gate.Withdraw(to)
		_ = r.SD.Stop(ctx, SlotUnit(to))
		r.logf("no go: %v; the attempt stays exiting", err)
		return "", fmt.Errorf("the old server is not positively gone: %w", err)
	}
	if err := r.rec.Move(record.EvOldGone); err != nil {
		return "", err
	}
	if err := r.save(); err != nil {
		conn.Close()
		return "", err
	}
	if err := conn.Go(); err != nil {
		conn.Close()
		r.abandonLocked(ctx, a, ClassTransient, "go: "+err.Error())
		r.coldLocked(ctx, "back after a failed go")
		return "", err
	}
	conn.Close()
	bad, err := r.judge(ctx, a, a.OldBootID, kind)
	if err == nil && pair["zcp"].Version != "" && pair["zcp"] != r.rec.Committed["zcp"] {
		if zerr := r.prepareZcp(ctx, pair["zcp"], pair["mate"].Version); zerr != nil {
			err = zerr
			_ = r.Server.Abandon(ctx, id)
			r.waitInactive(ctx, to)
			r.revertWork(ctx)
			// the attempt itself, so the old Mate finds its snapshot; only the zcp is blamed (as resume does)
			r.rec.MarkFailed("zcp", pair["zcp"].Version, ClassOf(zerr), zerr.Error(), r.now())
			r.abandonLocked(ctx, a, "", zerr.Error())
			r.coldLocked(ctx, "back after a failed zcp in a together step")
			return "", err
		}
	}
	if err != nil {
		if kind == gate.Candidate {
			_ = r.Server.Abandon(ctx, id)
			r.waitInactive(ctx, to)
		}
		class := ClassTransient
		why := err.Error()
		if bad != "" {
			class, why = ClassBad, bad
		}
		if kind == gate.Committed {
			class = "" // the committed version is never marked
		}
		r.abandonLocked(ctx, a, class, why)
		r.coldLocked(ctx, "back to the committed Mate")
		return "", fmt.Errorf("judged down: %s", why)
	}
	if err := r.commitLocked(ctx, a); err != nil {
		return "", err
	}
	return "", nil
}

// oldGone stops the old slot and says, positively, whether the old server is gone: its pid ended and
// its unit reads inactive or failed. An unreadable unit or a failed stop is doubt.
func (r *Runner) oldGone(ctx context.Context, slot string, pid int) error {
	var errs []error
	if err := r.SD.Stop(ctx, SlotUnit(slot)); err != nil {
		errs = append(errs, fmt.Errorf("stop %s: %w", SlotUnit(slot), err))
	}
	if !r.waitPid(pid, r.T.OldExit) {
		errs = append(errs, fmt.Errorf("pid %d still runs", pid))
	}
	if st, err := r.SD.State(ctx, SlotUnit(slot)); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", SlotUnit(slot), err))
	} else if st.Active != "inactive" && st.Active != "failed" {
		errs = append(errs, fmt.Errorf("%s is %s", SlotUnit(slot), st.Active))
	}
	return errors.Join(errs...)
}

// exitRefused reads an exit that failed: a status is the old server's refusal. No status (the line
// broke) is none by itself: a server that ends its process as it answers can cut its own answer.
// It is taken where the old server's process ends within OldExit or the old boot says it latched
// this attempt's exit; refused where the old boot answers serving without it, or where neither
// happens within OldExit, said with what was seen. "" is taken: the switch goes on as after a 200.
func (r *Runner) exitRefused(ctx context.Context, err error, a *record.Attempt, id string) string {
	var answered *server.Error
	if errors.As(err, &answered) {
		return err.Error()
	}
	end := time.Now().Add(r.T.OldExit)
	for {
		// Only a known pid seen gone counts: with none, the old boot's own word decides.
		if a.OldPID > 0 && r.PidAlive != nil && !r.PidAlive(a.OldPID) {
			r.logf("the exit got no answer (%v); the old server's pid %d is gone: going on", err, a.OldPID)
			return ""
		}
		rctx, cancel := context.WithTimeout(ctx, min(r.T.Ask, time.Until(end)+20*time.Millisecond))
		rd, rerr := r.Server.Readiness(rctx)
		cancel()
		if rerr == nil && rd.BootID == a.OldBootID {
			if rd.Exit != nil && rd.Exit.Attempt == id {
				r.logf("the exit got no answer (%v); the old server says it exits for %s: going on", err, id)
				return ""
			}
			return fmt.Sprintf("%v; the old server serves on without exiting", err)
		}
		if !time.Now().Before(end) {
			return fmt.Sprintf("%v; no word from the old server since, and its pid %d still ran after %s", err, a.OldPID, r.T.OldExit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *Runner) waitPid(pid int, d time.Duration) bool {
	if pid <= 0 || r.PidAlive == nil {
		return true
	}
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if !r.PidAlive(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func (r *Runner) waitInactive(ctx context.Context, slot string) {
	end := time.Now().Add(r.T.OldExit)
	for time.Now().Before(end) {
		if st, _ := r.SD.State(ctx, SlotUnit(slot)); st.Active != "active" && st.Active != "deactivating" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// resume settles an attempt a previous run left (section 5, rule 1 of 20.1), then a zcp trial no
// attempt commits (audit F3): the worker goes back to the committed zcp and is restarted.
func (r *Runner) resume(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resumeMate(ctx)
	if t := r.rec.ZcpTrial; t != nil && r.rec.Committed["zcp"] != *t {
		r.logf("resume: zcp %s was never committed; the worker goes back to the committed zcp", t.Version)
		r.revertWork(ctx)
	} else if t != nil {
		r.rec.ZcpTrial = nil
		_ = r.save()
	}
}

func (r *Runner) resumeMate(ctx context.Context) {
	a := r.rec.Attempt
	if r.rec.Phase == record.Idle || a == nil {
		return
	}
	id := AttemptID(a)
	if a.BootID != r.BootID() {
		// another boot: nothing the attempt names runs. committing already named the pair committed;
		// the committed start deletes a leftover snapshot itself.
		r.logf("resume: attempt %s (%s) is from another boot", id, r.rec.Phase)
		if r.rec.Phase == record.Committing {
			_ = r.rec.Move(record.EvAcked)
		} else {
			if a.Kind != "cold" && a.Kind != "restart" {
				r.rec.Abandoned = &record.Abandoned{Attempt: id, At: r.now().UTC()}
			}
			_ = r.rec.Move(record.EvAbandon)
		}
		r.links()
		_ = r.save()
		return
	}
	switch r.rec.Phase {
	case record.Starting:
		r.logf("resume from starting: the candidate read EOF; stopping %s", a.Slot)
		_ = r.Server.Cancel(ctx)
		r.abandonLocked(ctx, a, "", "")
	case record.Exiting:
		rd, err := r.Server.Readiness(ctx)
		if err == nil && rd.BootID == a.OldBootID && rd.Exit == nil {
			r.logf("resume from exiting: the old server still serves; the attempt is dropped")
			r.abandonLocked(ctx, a, "", "")
			_ = r.Server.Cancel(ctx)
			return
		}
		// it was told to exit (or answers nothing): it must be positively gone before anything starts
		old := other(a.Slot)
		r.gate.Withdraw(a.Slot)
		_ = r.SD.Stop(ctx, SlotUnit(a.Slot))
		if gerr := r.oldGone(ctx, old, a.OldPID); gerr != nil {
			r.logf("resume from exiting: %v; the attempt stays exiting", gerr)
			return
		}
		r.abandonLocked(ctx, a, "", "")
	case record.Go:
		st, _ := r.SD.State(ctx, SlotUnit(a.Slot))
		if st.Active == "active" {
			kind := gate.Candidate
			if a.Kind == "restart" || a.Kind == "cold" {
				kind = gate.Committed
			}
			bad, err := r.judge(ctx, a, a.OldBootID, kind)
			if zv := a.Pair["zcp"]; err == nil && zv.Version != "" && zv != r.rec.Committed["zcp"] {
				// a together step that died before its zcp was judged: judge it now (audit F3)
				if zerr := r.prepareZcp(ctx, zv, a.Pair["mate"].Version); zerr != nil {
					r.revertWork(ctx)
					r.rec.MarkFailed("zcp", zv.Version, ClassOf(zerr), zerr.Error(), r.now())
					err = zerr
				}
			}
			if err == nil {
				if err := r.commitLocked(ctx, a); err != nil {
					r.logf("resume from go: %v", err)
				}
				return
			} else {
				_ = r.Server.Abandon(ctx, id)
				r.waitInactive(ctx, a.Slot)
				class, why := ClassTransient, err.Error()
				if bad != "" {
					class, why = ClassBad, bad
				}
				if a.Kind != "handover" {
					class = ""
				}
				r.abandonLocked(ctx, a, class, why)
				return
			}
		}
		class := ""
		if st.Active == "failed" && a.Kind == "handover" {
			class = ClassTransient
		}
		r.abandonLocked(ctx, a, class, "the candidate ended after go ("+st.Active+")")
	case record.Committing:
		if st, _ := r.SD.State(ctx, SlotUnit(a.Slot)); st.Active == "active" {
			err := r.ackLocked(ctx, a)
			if err != nil {
				err = r.unackedLocked(ctx, a, err)
			}
			if err != nil {
				r.logf("resume: %v", err)
			}
			r.links()
			return
		}
		_ = r.rec.Move(record.EvAcked)
		r.links()
		_ = r.save()
	}
}
