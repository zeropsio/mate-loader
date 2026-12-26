// Package systemd is the loader's seam to systemd: the real one runs systemctl, the fake records
// calls and plays unit states for the orchestrator's tests.
package systemd

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Unit states the orchestrator reads.
type State struct {
	Active   string // active, activating, inactive, failed, deactivating
	MainPID  int
	Restarts int       // automatic restarts since the unit was last started by hand or its count was reset
	Since    time.Time // when it was last active from, zero when it never was
	Waiting  bool      // it ended and waits out its restart delay: Restarts does not count that end yet
	Stale    bool      // systemd has not read the unit's files as they are now (it does not see a drop-in directory new since its last reload)
	Steps    int       // RestartSteps as systemd holds it, 0 when no restart delay grows

	OOMPolicy string // as systemd holds it: "stop" ends the unit when one of its processes is killed for memory
}

// Systemd is what the loader asks of systemd.
type Systemd interface {
	Start(ctx context.Context, unit string) error       // --no-block
	Stop(ctx context.Context, unit string) error        // waits
	Restart(ctx context.Context, unit string) error     // --no-block
	ResetFailed(ctx context.Context, unit string) error // also sets the count of automatic restarts back to none
	Reload(ctx context.Context) error                   // daemon-reload
	State(ctx context.Context, unit string) (State, error)
}

// Real runs systemctl.
type Real struct{ Bin string }

func (r Real) run(ctx context.Context, args ...string) (string, error) {
	bin := r.Bin
	if bin == "" {
		bin = "systemctl"
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (r Real) Start(ctx context.Context, u string) error {
	_, err := r.run(ctx, "start", "--no-block", u)
	return err
}
func (r Real) Stop(ctx context.Context, u string) error { _, err := r.run(ctx, "stop", u); return err }
func (r Real) Restart(ctx context.Context, u string) error {
	_, err := r.run(ctx, "restart", "--no-block", u)
	return err
}
func (r Real) ResetFailed(ctx context.Context, u string) error {
	_, err := r.run(ctx, "reset-failed", u)
	return err
}
func (r Real) Reload(ctx context.Context) error {
	_, err := r.run(ctx, "daemon-reload")
	return err
}
func (r Real) State(ctx context.Context, u string) (State, error) {
	out, err := r.run(ctx, "show", "--timestamp=unix", "-p", "ActiveState", "-p", "MainPID", "-p", "NRestarts", "-p", "ActiveEnterTimestamp", "-p", "SubState", "-p", "NeedDaemonReload", "-p", "RestartSteps", "-p", "OOMPolicy", u)
	if err != nil {
		return State{}, err
	}
	return ParseShow(out), nil
}

// ParseShow reads the "systemctl show" output State asks for.
func ParseShow(out string) State {
	var s State
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			s.Active = v
		case "MainPID":
			s.MainPID, _ = strconv.Atoi(v)
		case "NRestarts":
			s.Restarts, _ = strconv.Atoi(v)
		case "SubState":
			s.Waiting = v == "auto-restart"
		case "RestartSteps":
			s.Steps, _ = strconv.Atoi(v)
		case "OOMPolicy":
			s.OOMPolicy = v
		case "NeedDaemonReload":
			s.Stale = v == "yes"
		case "ActiveEnterTimestamp": // "@<seconds>", empty when it was never active
			if at, err := strconv.ParseInt(strings.TrimPrefix(v, "@"), 10, 64); err == nil && at > 0 {
				s.Since = time.Unix(at, 0)
			}
		}
	}
	return s
}

// Fake records calls; OnStart lets a test play what a start does (e.g. a fake shim dialing the gate).
type Fake struct {
	mu      sync.Mutex
	Calls   []string
	States  map[string]State
	OnStart func(unit string)
	Fail    map[string]error // "start mate-server@a" -> error
}

func (f *Fake) call(c string) error {
	f.mu.Lock()
	f.Calls = append(f.Calls, c)
	err := f.Fail[c]
	f.mu.Unlock()
	return err
}

func (f *Fake) set(u, active string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.States == nil {
		f.States = map[string]State{}
	}
	s := f.States[u]
	s.Active = active
	if active != "active" {
		s.MainPID = 0
	}
	f.States[u] = s
}

// SetState sets a unit's state (a test playing a crash or a pid).
func (f *Fake) SetState(u string, s State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.States == nil {
		f.States = map[string]State{}
	}
	f.States[u] = s
}

func (f *Fake) Start(_ context.Context, u string) error {
	if err := f.call("start " + u); err != nil {
		return err
	}
	f.set(u, "active")
	if f.OnStart != nil {
		go f.OnStart(u)
	}
	return nil
}
func (f *Fake) Restart(ctx context.Context, u string) error {
	if err := f.call("restart " + u); err != nil {
		return err
	}
	f.set(u, "active")
	if f.OnStart != nil {
		go f.OnStart(u)
	}
	return nil
}
func (f *Fake) Stop(_ context.Context, u string) error {
	if err := f.call("stop " + u); err != nil {
		return err
	}
	f.set(u, "inactive")
	return nil
}
func (f *Fake) ResetFailed(_ context.Context, u string) error { return f.call("reset-failed " + u) }
func (f *Fake) Reload(context.Context) error                  { return f.call("daemon-reload") }
func (f *Fake) State(_ context.Context, u string) (State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.States[u]
	if !ok {
		return State{Active: "inactive"}, nil
	}
	return s, nil
}

// Called returns the calls so far.
func (f *Fake) Called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Calls...)
}
