package run

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// LegacyUnit is today's server unit (zcp's supervisor running the Mate); the crossing masks it and
// the loader's run takes the port from it (section 10, step 3).
const LegacyUnit = "zerops@mate.service"

// legacy hands the port over from today's server: a drain on its own protocol; drained or not
// answering, the unit is stopped and local first starts the committed Mate in slot a (2 to 7 s
// without the port, accepted). Busy: it keeps serving and the run waits for the next wake.
// false means the legacy server still holds the port.
func (r *Runner) legacy(ctx context.Context) bool {
	if !r.legacyUp(ctx) {
		return true
	}
	v := ""
	if c, ok := r.rec.Committed["mate"]; ok {
		v = c.Version
	}
	dctx, cancel := context.WithTimeout(ctx, r.T.Drain+5e9)
	d, err := r.Server.LegacyDrain(dctx, v, r.T.Drain)
	cancel()
	var ue *url.Error
	switch {
	case err == nil && d.Drained:
		r.logf("crossing: today's server drained")
	case err != nil && errors.As(err, &ue) && !ue.Timeout():
		r.logf("crossing: today's server does not answer (%v)", err)
	default:
		// drained false with no blockers is today's policy refusal (automatic updates not allowed:
		// no HQ answer, OFF, a pin), not work; blockers or a drain held open past its deadline is a busy Mate
		why := "today's server did not drain and named no work (its update policy said no)"
		if err != nil {
			why = err.Error()
		} else if len(d.Blockers) > 0 {
			why = strings.Join(d.Blockers, "; ")
		}
		_ = r.Server.Cancel(ctx)
		r.mu.Lock()
		if err == nil && len(d.Blockers) > 0 || err != nil && errors.As(err, &ue) && ue.Timeout() {
			r.waitBusy(d.Blockers)
		} else {
			r.setWaiting("mate", "crossing: today's server did not drain: "+why)
		}
		r.mu.Unlock()
		r.logf("crossing: waits: %s", why)
		return false
	}
	if err := r.SD.Stop(ctx, LegacyUnit); err != nil {
		r.logf("crossing: stop %s: %v", LegacyUnit, err)
		return false
	}
	r.legacyHeld = false
	return true
}

func (r *Runner) legacyUp(ctx context.Context) bool {
	st, err := r.SD.State(ctx, LegacyUnit)
	return err == nil && (st.Active == "active" || st.Active == "activating" || st.Active == "reloading")
}
