package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/zeropsio/mate-loader/internal/record"
)

// A drop-in changes a unit that mate-boot wrote. The loader keeps these settings because a loader release
// reaches every container, and a new mate-boot does not.
const dropInHead = "# Written by mate-loader. Do not edit: it is rewritten when it differs.\n[Service]\n"

// dropIns are the settings by their path in the unit directory.
var dropIns = map[string]string{
	// The delay grows from the unit's 3 s to 5 min in six restarts, so a worker that ends at every start does not spin.
	WorkUnit + ".d/restart-delay.conf": dropInHead + "RestartSteps=6\nRestartMaxDelaySec=5min\n",
	// The agents and their commands run in the server's unit. Under systemd's default, one command that is killed
	// for memory stops the server and every other turn. While the kernel looks for memory, nothing in the container
	// runs: with 60 processes at the RAM limit the server was still for up to 59 s, and the unit's watchdog ends it at 60 s.
	"mate-server@.service.d/out-of-memory.conf": dropInHead + "OOMPolicy=continue\nWatchdogSec=180\n",
}

// ensureDropIns writes the drop-ins that differ and has systemd read them. Running units go on.
func (r *Runner) ensureDropIns(ctx context.Context) error {
	if r.Cfg.UnitDir == "" {
		return nil
	}
	var wrote []string
	var errs []error
	for name, text := range dropIns {
		p := filepath.Join(r.Cfg.UnitDir, name)
		if cur, err := os.ReadFile(p); err == nil && string(cur) == text {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := record.WriteAtomic(p, []byte(text), 0o644); err != nil {
			errs = append(errs, err)
			continue
		}
		wrote = append(wrote, p)
	}
	if len(wrote) == 0 && !r.dropInsUnread(ctx) {
		return errors.Join(errs...)
	}
	if err := r.SD.Reload(ctx); err != nil {
		for _, p := range wrote {
			_ = os.Remove(p) // the next run writes and reloads again
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// dropInsUnread reports drop-ins that an earlier run wrote and systemd has not read, because the run ended
// before its reload.
func (r *Runner) dropInsUnread(ctx context.Context) bool {
	if st, err := r.SD.State(ctx, WorkUnit); err == nil && (st.Stale || st.Steps == 0) {
		return true
	}
	for _, s := range []string{"a", "b"} {
		if st, err := r.SD.State(ctx, SlotUnit(s)); err == nil && (st.Stale || st.OOMPolicy == "stop") {
			return true
		}
	}
	return false
}
