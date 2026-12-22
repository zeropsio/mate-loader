package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/systemd"
)

// The worker runs the binary behind <dir>/zcp-work (its ExecStart), agents the one behind
// /usr/local/bin/zcp; a candidate worker never moves the agents' link before it is judged (section 6).

func (r *Runner) zcpBin(v string) (string, bool) {
	s, ok := r.Stage.Has("zcp", v)
	return filepath.Join(s.Dir, "zcp"), ok
}

// prepareZcp: private smoke beside the Mate the zcp will run with (mate: the pair's candidate at a
// birth or a together step, else the committed one), then the worker on the new binary (revision 7 D9: no hold;
// zcp's acceptance of a request is its durable rename). Found in testing: a birth smoked zcp against state.json, which commits no Mate yet.
func (r *Runner) prepareZcp(ctx context.Context, v record.Version, mate string) error {
	bin, ok := r.zcpBin(v.Version)
	if !ok {
		return &ClassedError{ClassTransient, fmt.Errorf("zcp %s not staged", v.Version)}
	}
	if r.Smoke != nil {
		sctx, cancel := context.WithTimeout(ctx, r.T.Smoke)
		err := r.Smoke(sctx, bin, mate)
		timedOut := sctx.Err() != nil
		cancel()
		if err != nil {
			// a smoke cut by its timeout or exiting 75 says the environment failed, not the binary
			class := ClassBad
			if timedOut || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, ErrEnv) {
				class = ClassTransient
			}
			return &ClassedError{class, fmt.Errorf("zcp %s smoke: %w", v.Version, err)}
		}
	}
	trial := v
	r.rec.ZcpTrial = &trial
	if err := r.save(); err != nil {
		return &ClassedError{ClassTransient, err}
	}
	if err := symlink(bin, filepath.Join(r.Cfg.Dir, "zcp-work")); err != nil {
		return err
	}
	if err := r.restartWork(ctx); err != nil {
		return &ClassedError{ClassTransient, err}
	}
	// Type=notify: active means READY=1 was sent. It must stay active (no restart loop).
	end := time.Now().Add(r.T.ZcpReady)
	for time.Now().Before(end) {
		st, _ := r.SD.State(ctx, WorkUnit)
		if st.Active == "active" {
			time.Sleep(r.T.Guard)
			if st2, _ := r.SD.State(ctx, WorkUnit); st2.Active == "active" && st2.MainPID == st.MainPID {
				return nil
			}
		}
		if st.Active == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return &ClassedError{ClassBad, fmt.Errorf("zcp %s: the worker never reported ready", v.Version)}
}

// restartWork starts the worker on the binary its link names now, whatever delay it waited out: the count
// the delay grows by starts over.
func (r *Runner) restartWork(ctx context.Context) error {
	_ = r.SD.ResetFailed(ctx, WorkUnit)
	if err := r.SD.Restart(ctx, WorkUnit); err != nil {
		return err
	}
	r.workEnds = 0
	return nil
}

// workDelay is the worker's restart delay: from the unit's 3 s it grows to 5 min in six restarts, so a
// worker that ends at every start does not spin. The loader keeps it as a drop-in beside the unit, since a
// loader release reaches every container and mate-boot, which writes the unit, does not.
const workDelay = `# Written by mate-loader. Do not edit: it is rewritten when it differs.
[Service]
RestartSteps=6
RestartMaxDelaySec=5min
`

// ensureDelay writes the drop-in when it differs and has systemd read it (also one a run that died before the
// reload left behind); the running worker goes on.
func (r *Runner) ensureDelay(ctx context.Context) error {
	if r.Cfg.UnitDir == "" {
		return nil
	}
	p := filepath.Join(r.Cfg.UnitDir, WorkUnit+".d", "restart-delay.conf")
	if cur, err := os.ReadFile(p); err == nil && string(cur) == workDelay {
		if st, _ := r.SD.State(ctx, WorkUnit); !st.Stale && st.Steps > 0 {
			return nil
		}
		return r.SD.Reload(ctx)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := record.WriteAtomic(p, []byte(workDelay), 0o644); err != nil {
		return err
	}
	if err := r.SD.Reload(ctx); err != nil {
		_ = os.Remove(p) // the next run writes and reloads again
		return err
	}
	return nil
}

const (
	// workSettled is how long the worker stays up before its earlier ends no longer count.
	workSettled = time.Hour
	// workEndsShown is the ends by itself from which HQ is told: one or two are a restart, not a worker that keeps ending.
	workEndsShown = 3
)

// readWorkEnds is how often the worker ended by itself since it last stayed up for workSettled, 0 below
// workEndsShown. A failed unit is one systemd gave up on, told at once.
func (r *Runner) readWorkEnds(ctx context.Context, st systemd.State) int {
	ends := st.Restarts
	if st.Waiting {
		ends++
	}
	switch {
	case st.Active == "failed":
		return ends + 1
	case st.Active == "active" && !st.Since.IsZero() && r.now().Sub(st.Since) >= workSettled:
		if st.Restarts > 0 {
			_ = r.SD.ResetFailed(ctx, WorkUnit)
		}
		return 0
	case ends < workEndsShown:
		return 0
	}
	return ends
}

// revertWork points the worker back at the committed zcp.
func (r *Runner) revertWork(ctx context.Context) {
	if c, ok := r.rec.Committed["zcp"]; ok {
		if bin, ok := r.zcpBin(c.Version); ok {
			_ = symlink(bin, filepath.Join(r.Cfg.Dir, "zcp-work"))
		}
	}
	_ = r.restartWork(ctx)
	if r.rec.ZcpTrial != nil {
		r.rec.ZcpTrial = nil
		_ = r.save()
	}
}

// switchZcp is a zcp step alone: no server is touched.
func (r *Runner) switchZcp(ctx context.Context, v record.Version) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.prepareZcp(ctx, v, r.rec.Committed["mate"].Version); err != nil {
		r.revertWork(ctx)
		r.rec.MarkFailed("zcp", v.Version, ClassOf(err), err.Error(), r.now())
		_ = r.save()
		return err
	}
	r.rec.Attempt = &record.Attempt{Seq: r.rec.Seq + 1, BootID: r.BootID(), Pair: map[string]record.Version{"zcp": v}, Kind: "zcp"}
	r.rec.Seq++
	r.rec.Commit()
	r.rec.Attempt = nil
	if err := r.save(); err != nil {
		return err
	}
	r.links()
	r.logf("zcp %s committed (generation %d)", v.Version, r.rec.ZcpGen)
	return nil
}

// ensureWork keeps the worker running on the committed zcp (section 7, boot).
func (r *Runner) ensureWork(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureDelay(ctx); err != nil {
		r.logf("the worker's restart delay: %v; the next run writes it", err)
	}
	if _, ok := r.rec.Committed["zcp"]; !ok {
		return
	}
	r.links()
	// an imported zcp is the crossing zcp itself (zcp cross-loader imports only its own binary), which
	// has the work verb: the worker runs on it from the crossing on (review 12-13: side work stopped
	// until the next zcp release)
	if _, ok := r.Stage.Has("zcp", r.rec.Committed["zcp"].Version); !ok {
		if st, _ := r.SD.State(ctx, WorkUnit); st.Active == "active" || st.Active == "activating" {
			_ = r.SD.Stop(ctx, WorkUnit)
		}
		return
	}
	st, _ := r.SD.State(ctx, WorkUnit)
	if r.workEnds = r.readWorkEnds(ctx, st); r.workEnds > 0 {
		r.logf("%s ended by itself %d times", WorkUnit, r.workEnds)
	}
	if st.Active != "active" && st.Active != "activating" {
		_ = r.SD.Start(ctx, WorkUnit)
	}
}
