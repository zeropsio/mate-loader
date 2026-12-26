package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/systemd"
)

func (w *world) logText() string { w.mu.Lock(); defer w.mu.Unlock(); return strings.Join(w.logs, "\n") }

func TestBirth(t *testing.T) {
	w := newWorld(t)
	w.hqOffers("unknown", map[string]Offer{"mate": w.offer("mate", "1.0.0", nil), "zcp": w.offer("zcp", "9.0.0", nil)})
	w.runOnce()
	r := w.rec()
	if r.Committed["mate"].Version != "1.0.0" || r.Committed["zcp"].Version != "9.0.0" || r.Phase != record.Idle {
		t.Fatalf("committed %+v phase %s\n%s", r.Committed, r.Phase, w.logText())
	}
	if p := w.serving(); p == nil || p.version != "1.0.0" || !p.committed {
		t.Fatalf("serving %+v", p)
	}
	if l, _ := os.Readlink(w.runner.Cfg.ZcpLink); !strings.HasSuffix(l, "zcp/9.0.0/zcp") {
		t.Fatalf("zcp link %q", l)
	}
	if _, err := os.Stat(filepath.Join(w.run, "zcp-release")); err == nil {
		t.Fatal("a release marker was written (revision 7 D9 deleted the hold)")
	}
	s := w.state()
	if s.Committed["mate"].Version != "1.0.0" || s.ZcpGeneration != 1 || s.Phase != "idle" {
		t.Fatalf("state %+v", s)
	}
	// the birth's zcp smoke read state.json, which commits no Mate yet; it is given the candidate
	if len(w.smokeMate) != 1 || w.smokeMate[0] != "1.0.0" {
		t.Fatalf("zcp smoke beside %q, want the candidate 1.0.0", w.smokeMate)
	}
}

func TestLocalFirstWithHQDown(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	w.hq.err = errors.New("hq down")
	w.runOnce()
	if p := w.serving(); p == nil || p.version != "1.0.0" {
		t.Fatalf("not serving: %s", w.logText())
	}
	if r := w.rec(); r.LastAskErr == "" || len(r.Failed) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestUpdateAuto(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	old := w.serving()
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	p := w.serving()
	if p == nil || p.version != "1.1.0" || p.slot == old.slot || !p.committed {
		t.Fatalf("serving %+v\n%s", p, w.logText())
	}
	if !old.gone || old.exit == "" {
		t.Fatalf("old not fenced out: %+v", old)
	}
	r := w.rec()
	if r.Committed["mate"].Version != "1.1.0" || r.Previous["mate"].Version != "1.0.0" || r.Phase != record.Idle {
		t.Fatalf("%+v", r)
	}
}

// A run that commits a Mate reports it to HQ after the switch, with the committed version in the body;
// a run that commits nothing sends no second ask.
func TestCommitReportedAfterSwitch(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	w.hq.mu.Lock()
	body, asked := w.hq.body, w.hq.asked
	w.hq.mu.Unlock()
	if body.Committed["mate"] != "1.1.0" || body.Serving == nil || *body.Serving != "1.1.0" {
		t.Fatalf("last ask %+v after %d asks: the commit not reported\n%s", body, asked, w.logText())
	}
	if r := w.rec(); !r.LastAsk.Before(body.ObservedAt) {
		t.Fatalf("lastAsk %v moved by the report (%v)", r.LastAsk, body.ObservedAt)
	}
	w.runOnce()
	w.hq.mu.Lock()
	again := w.hq.asked - asked
	w.hq.mu.Unlock()
	if again != 1 {
		t.Fatalf("a run committing nothing asked %d times, want discovery's one", again)
	}
}

// HQ still offering the loader version good already runs linked it as next again, and the
// state's available named it; good is the bootstrap's, in loader/boot.json
func TestLoaderOfferNoNewerThanGoodIsNotStaged(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	os.MkdirAll(filepath.Join(w.dir, "loader"), 0o755)
	os.WriteFile(filepath.Join(w.dir, "loader", "boot.json"), []byte(`{"good":{"version":"1.0.2","sha256":"aa"}}`), 0o644)
	next := filepath.Join(w.dir, "loader", "next")
	for _, v := range []string{"1.0.2", "1.0.1"} {
		w.hqOffers("auto", map[string]Offer{"loader": w.offer("loader", v, nil)})
		w.runOnce()
		if _, err := os.Lstat(next); err == nil {
			t.Fatalf("loader %s staged as next over good 1.0.2\n%s", v, w.logText())
		}
		if a := w.state().Available["loader"]; a != "" {
			t.Fatalf("available loader %q under good 1.0.2", a)
		}
	}
	w.hqOffers("auto", map[string]Offer{"loader": w.offer("loader", "1.0.3", nil)})
	w.runOnce()
	if _, err := os.Lstat(next); err != nil {
		t.Fatalf("a newer loader was not staged\n%s", w.logText())
	}
}

// lead 12-14: a loader the run armed reported itself a timer period after its promotion; the run that arms
// it asks for a run right after it (the wake counter past the run's, the wake service started).
func TestLoaderArmedAsksForARunAfterThisOne(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	os.MkdirAll(filepath.Join(w.dir, "loader"), 0o755)
	os.WriteFile(filepath.Join(w.dir, "loader", "boot.json"), []byte(`{"good":{"version":"1.0.2","sha256":"aa"}}`), 0o644)
	w.hqOffers("auto", map[string]Offer{"loader": w.offer("loader", "1.0.3", nil)})
	w.runOnce()
	if _, err := os.Lstat(filepath.Join(w.dir, "loader", "next")); err != nil {
		t.Fatalf("loader 1.0.3 not armed\n%s", w.logText())
	}
	if !slices.Contains(w.sd.Calls, "start mate-loader-wake.service") || ReadWake(w.dir) <= w.rec().WakeConsumed {
		t.Fatalf("no run asked after the arming run: calls %v, wake %d consumed %d", w.sd.Calls, ReadWake(w.dir), w.rec().WakeConsumed)
	}
	// the bootstrap dropped it (rejected before): the next run arms it again and asks for no run
	os.Remove(filepath.Join(w.dir, "loader", "next"))
	w.sd.Calls = nil
	w.runOnce()
	if _, err := os.Lstat(filepath.Join(w.dir, "loader", "next")); err != nil || slices.Contains(w.sd.Calls, "start mate-loader-wake.service") {
		t.Fatalf("a loader armed again asked for a run again: calls %v\n%s", w.sd.Calls, w.logText())
	}
}

// a loader update request ended "failed: version 1.2.14 not reached" while mate-boot promoted
// 1.2.14 the same minute. A staged loader's receipt waits for the bootstrap's good, then says committed.
func TestLoaderRequestWaitsForThePromotion(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	os.MkdirAll(filepath.Join(w.dir, "loader"), 0o755)
	boot := filepath.Join(w.dir, "loader", "boot.json")
	os.WriteFile(boot, []byte(`{"good":{"version":"1.0.2","sha256":"aa"}}`), 0o644)
	w.hqOffers("auto", map[string]Offer{"loader": w.offer("loader", "1.0.3", nil)})
	w.request("l1", "update", map[string]string{"loader": "1.0.3"}, nil)
	w.runOnce()
	if s := w.state(); len(s.Requests) != 1 || s.Requests[0].Done || s.Requests[0].Outcome["loader"].State != "waiting" {
		t.Fatalf("staged: %+v\n%s", s.Requests, w.logText())
	}
	os.WriteFile(boot, []byte(`{"good":{"version":"1.0.3","sha256":"ab"}}`), 0o644)
	w.runOnce()
	if s := w.state(); len(s.Requests) != 1 || !s.Requests[0].Done || s.Requests[0].Outcome["loader"].State != "committed" {
		t.Fatalf("promoted: %+v\n%s", s.Requests, w.logText())
	}
}

// with the loader missing from the record's committed, every loader offer counted as a birth
// and was installed under the organisation's hold
func TestLoaderHeldUnderHold(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	os.MkdirAll(filepath.Join(w.dir, "loader"), 0o755)
	os.WriteFile(filepath.Join(w.dir, "loader", "boot.json"), []byte(`{"good":{"version":"1.0.2","sha256":"aa"}}`), 0o644)
	w.hqOffers("hold", map[string]Offer{"loader": w.offer("loader", "1.0.3", nil)})
	w.runOnce()
	if _, err := os.Lstat(filepath.Join(w.dir, "loader", "next")); err == nil {
		t.Fatalf("loader staged under a hold\n%s", w.logText())
	}
	if !strings.Contains(w.rec().Waiting["loader"], "held") || w.state().Available["loader"] != "1.0.3" {
		t.Fatalf("waiting %v available %v", w.rec().Waiting, w.state().Available)
	}
}

func TestHoldThenUpdateRequest(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if w.serving().version != "1.0.0" || !strings.Contains(w.rec().Waiting["mate"], "held") {
		t.Fatalf("hold ignored: %+v", w.rec().Waiting)
	}
	if a := w.state().Available["mate"]; a != "1.1.0" {
		t.Fatalf("available under a hold %q: the web's Update needs the version", a)
	}
	w.request("req-1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	if w.serving().version != "1.1.0" {
		t.Fatalf("request ignored\n%s", w.logText())
	}
	if a := w.state().Available; len(a) != 0 {
		t.Fatalf("available after the commit %v", a)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "inbox", "req-1.json")); !os.IsNotExist(err) {
		t.Fatal("request file not taken")
	}
	s := w.state()
	var got *StateRequest
	for i := range s.Requests {
		if s.Requests[i].ID == "req-1" {
			got = &s.Requests[i]
		}
	}
	if got == nil || !got.Done || got.Outcome["mate"].State != "committed" || got.Outcome["mate"].Version != "1.1.0" {
		t.Fatalf("receipt %+v", got)
	}
	// the same id again is the same request
	w.request("req-1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	if n := len(w.rec().Receipts); n != 1 {
		t.Fatalf("receipts %d", n)
	}
}

func TestWrongPackageIsBadAndPointsBack(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.wrongVersion["1.1.0"] = "1.0.9"
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if p := w.serving(); p == nil || p.version != "1.0.0" {
		t.Fatalf("not back: %+v\n%s", p, w.logText())
	}
	r := w.rec()
	if m := r.Failed["mate@1.1.0"]; m.Class != ClassBad || r.Committed["mate"].Version != "1.0.0" || r.Phase != record.Idle {
		t.Fatalf("%+v", r)
	}
	if len(w.abandons) != 1 {
		t.Fatalf("abandons %v", w.abandons)
	}
	// never again
	w.runOnce()
	if w.serving().version != "1.0.0" {
		t.Fatal("bad artifact tried again")
	}
}

// C2 after a judged-down candidate: failed names it (permanent, no until) and available no longer
// offers it as an Update (a rehearsal page read "available" for a version after its rollback).
func TestWrongPackageInC2Failed(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.wrongVersion["1.1.0"] = "1.0.9"
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	s := w.state()
	f, ok := s.Failed["mate"]
	if !ok || f.Version != "1.1.0" || f.Class != ClassBad || f.Until != nil || f.Why == "" {
		t.Fatalf("failed %+v\n%s", s.Failed, w.logText())
	}
	if a := s.Available["mate"]; a != "" {
		t.Fatalf("available %q: a judged-down version is offered as an Update", a)
	}
}

// C3: a candidate is judged by its unit turning active (READY after 'R' on fd 5), never by a
// readiness answer alone; a unit that stays activating past the start timeout is not committed.
func TestCandidateJudgedByReady(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.neverReady["1.1.0"] = true
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if c := w.rec().Committed["mate"]; c.Version != "1.0.0" {
		t.Fatalf("committed %+v without READY\n%s", w.rec().Committed["mate"], w.logText())
	}
	if s := w.serving(); s == nil || s.version != "1.0.0" {
		t.Fatalf("serving %+v\n%s", s, w.logText())
	}
}

func TestBusyDrainWaits(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.busy = true
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	r := w.rec()
	if w.serving().version != "1.0.0" || !strings.Contains(r.Waiting["mate"], "turn") || r.Phase != record.Idle || len(r.Failed) != 0 {
		t.Fatalf("%+v", r)
	}
	w.busy = false
	w.runOnce()
	if w.serving().version != "1.1.0" {
		t.Fatal("not switched after the drain allowed it")
	}
}

func TestDowngradeAndWithdrawnRefused(t *testing.T) {
	w := newWorld(t)
	w.installed("1.1.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.0.0", nil)})
	w.runOnce()
	if w.serving().version != "1.1.0" || len(w.stage.calls) != 0 {
		t.Fatalf("downgrade staged %v", w.stage.calls)
	}
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.hq.ans.Withdrawn = []string{"mate@1.2.0"}
	w.runOnce()
	if w.serving().version != "1.1.0" {
		t.Fatal("withdrawn installed")
	}
}

// A release.json naming another repository or component is refused before any download.
func TestForeignReleaseRefused(t *testing.T) {
	for name, o := range map[string]func(w *world) Offer{
		"repository": func(w *world) Offer {
			var r release.Release
			json.Unmarshal(w.releaseJSON("mate", "1.1.0", nil, "stable"), &r)
			r.Repository = "someone/mate"
			b, _ := json.Marshal(r)
			return Offer{Release: b, URLs: []string{"https://bucket.test/x"}}
		},
		"component": func(w *world) Offer { return Offer{Release: w.releaseJSON("zcp", "9.9.9", nil, "stable")} },
		"dev channel": func(w *world) Offer {
			return Offer{Release: w.releaseJSON("mate", "1.1.0", nil, "dev"), URLs: []string{"https://bucket.test/x"}}
		},
	} {
		w := newWorld(t)
		w.installed("1.0.0", "9.0.0", true)
		w.hqOffers("auto", map[string]Offer{"mate": o(w)})
		w.runOnce()
		if w.serving().version != "1.0.0" || len(w.stage.calls) != 0 {
			t.Fatalf("%s: foreign release accepted\n%s", name, w.logText())
		}
	}
}

func TestRestartRequest(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	old := w.serving()
	w.hq.err = errors.New("down")
	w.request("r1", "restart", nil, nil)
	w.runOnce()
	p := w.serving()
	if p == nil || p == old || p.version != "1.0.0" || !p.committed {
		t.Fatalf("%+v\n%s", p, w.logText())
	}
	s := w.state()
	if len(s.Requests) != 1 || !s.Requests[0].Done || s.Requests[0].Outcome["mate"].State != "committed" {
		t.Fatalf("%+v", s.Requests)
	}
}

func TestHoldLocalStops(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.request("h1", "hold-local", nil, map[string]any{"reason": "maintenance"})
	w.runOnce()
	if st, _ := w.sd.State(context.Background(), SlotUnit("a")); st.Active == "active" {
		t.Fatal("server still active under hold-local")
	}
	w.request("h2", "release-local", nil, nil)
	w.hq.err = errors.New("down")
	w.runOnce()
	if w.serving() == nil {
		t.Fatalf("not started after release\n%s", w.logText())
	}
	got := map[string]string{}
	for _, q := range w.state().Requests {
		if q.Done {
			got[q.ID] = q.Outcome[q.Kind].State
		}
	}
	if got["h1"] == "" || got["h2"] != "committed" {
		t.Fatalf("receipts %+v", w.state().Requests)
	}
}

func TestGuardDuringStaging(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.stage.delay = 600 * time.Millisecond
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	p := w.serving()
	go func() { time.Sleep(200 * time.Millisecond); w.end(p, "failed") }()
	w.runOnce()
	if !strings.Contains(w.logText(), "guard: committed mate 1.0.0 serving") {
		t.Fatalf("guard did not start it\n%s", w.logText())
	}
	if w.serving().version != "1.1.0" {
		t.Fatal("update after the guard")
	}
}

// A worker that keeps ending by itself waits longer between its starts (the drop-in, written once) and is
// told to HQ until it stays up; a zcp the loader installs starts at once with the count set back.
func TestAWorkerThatKeepsEndingIsSlowedAndTold(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	calls := func(c string) (n int) {
		for _, x := range w.sd.Called() {
			if x == c {
				n++
			}
		}
		return n
	}
	up := func(restarts int, since time.Duration) {
		w.sd.SetState(WorkUnit, systemd.State{Steps: 6, Active: "active", MainPID: 7, Restarts: restarts, Since: time.Now().Add(-since)})
	}
	told := func() int { w.hq.mu.Lock(); defer w.hq.mu.Unlock(); return w.hq.body.Crashing["zcp-work"] }

	starts := calls("start " + WorkUnit)
	w.sd.SetState(WorkUnit, systemd.State{Steps: 6, Active: "activating", Restarts: 8, Waiting: true})
	w.runOnce()
	if b, _ := os.ReadFile(filepath.Join(w.dir, "units", WorkUnit+".d", "restart-delay.conf")); !strings.Contains(string(b), "RestartMaxDelaySec=5min") {
		t.Fatalf("drop-in %q", b)
	}
	if told() != 9 || calls("start "+WorkUnit) != starts || calls("restart "+WorkUnit) != 0 {
		t.Fatalf("told %d, calls %v: a waiting worker is told and left to its delay", told(), w.sd.Called())
	}
	up(9, 10*time.Minute)
	w.runOnce()
	if told() != 9 || calls("daemon-reload") != 1 {
		t.Fatalf("told %d, %d reloads", told(), calls("daemon-reload"))
	}
	w.sd.SetState(WorkUnit, systemd.State{Steps: 6, Active: "active", MainPID: 7, Stale: true})
	w.runOnce()
	w.sd.SetState(WorkUnit, systemd.State{Active: "active", MainPID: 7})
	w.runOnce()
	if calls("daemon-reload") != 3 {
		t.Fatalf("%d reloads: a drop-in systemd has not read is reloaded", calls("daemon-reload"))
	}
	up(9, 10*time.Minute)
	w.hqOffers("auto", map[string]Offer{"zcp": w.offer("zcp", "9.1.0", nil)})
	w.runOnce()
	if told() != 0 || calls("reset-failed "+WorkUnit) != 1 || calls("restart "+WorkUnit) != 1 {
		t.Fatalf("told %d after the repair, calls %v", told(), w.sd.Called())
	}
	up(2, time.Minute)
	w.runOnce()
	if told() != 0 {
		t.Fatalf("two ends told as %d", told())
	}
	up(9, 2*time.Hour)
	w.runOnce()
	if told() != 0 || calls("reset-failed "+WorkUnit) != 2 {
		t.Fatalf("told %d once it stayed up, calls %v", told(), w.sd.Called())
	}
	w.sd.SetState(WorkUnit, systemd.State{Steps: 6, Active: "failed"})
	w.runOnce()
	if told() != 1 || calls("start "+WorkUnit) != starts+1 {
		t.Fatalf("a failed worker: told %d, calls %v", told(), w.sd.Called())
	}
}

// One agent command that is killed for memory must not stop the server: the setting reaches a server that is
// already running, before the run starts any slot, and again when systemd has not read it.
func TestACommandKilledForMemoryLeavesTheServer(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.sd.SetState(WorkUnit, systemd.State{Steps: 6, Active: "active", MainPID: 7})
	w.runOnce()
	calls := w.sd.Called()
	if b, _ := os.ReadFile(filepath.Join(w.dir, "units", "mate-server@.service.d", "out-of-memory.conf")); !strings.Contains(string(b), "[Service]\nOOMPolicy=continue\nWatchdogSec=180\n") {
		t.Fatalf("drop-in %q", b)
	}
	reload, start := slices.Index(calls, "daemon-reload"), slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "start mate-server@") })
	if reload < 0 || start < 0 || reload > start {
		t.Fatalf("calls %v: systemd reads the drop-in before a slot starts", calls)
	}
	reloads := func() (n int) {
		for _, c := range w.sd.Called() {
			if c == "daemon-reload" {
				n++
			}
		}
		return n
	}
	w.sd.SetState(WorkUnit, systemd.State{Steps: 6, Active: "active", MainPID: 7})
	w.runOnce()
	if reloads() != 1 {
		t.Fatalf("%d reloads: a drop-in systemd holds is not reloaded", reloads())
	}
	slot := SlotUnit(w.serving().slot)
	st, _ := w.sd.State(context.Background(), slot)
	st.OOMPolicy = "stop"
	w.sd.SetState(slot, st)
	w.runOnce()
	if reloads() != 2 {
		t.Fatalf("%d reloads: a drop-in systemd has not read is reloaded", reloads())
	}
}

// A command's shell gets a score that the kernel prefers over the server, once, and the rest of the file stays.
func TestCommandsGiveMemoryBackBeforeTheServer(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	p := filepath.Join(w.dir, "zshenv")
	w.runner.Cfg.ShellEnv = p
	if err := w.runner.ensureCommandScore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Fatal("a container without zsh got its file")
	}
	for _, before := range []string{"export A=1", "export A=1\n" + scoreBegin + "an older line\n" + scoreEnd} {
		if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := w.runner.ensureCommandScore(); err != nil {
				t.Fatal(err)
			}
		}
		if b, _ := os.ReadFile(p); string(b) != "export A=1\n"+commandScore {
			t.Fatalf("%q", b)
		}
	}
}

// A start that fails once, as when memory ran out, is tried again in the same run.
func TestAFailedStartIsTriedAgainInTheRun(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	w.hqOffers("auto", nil)
	w.noPrepare["1.0.0"] = true
	w.sd.OnStart = func(unit string) {
		w.onStart(unit)
		if unit != WorkUnit {
			w.noPrepare["1.0.0"] = false
		}
	}
	w.runner = w.newRunner()
	w.runner.T.Guard = 400 * time.Millisecond // discovery ends first, so the guard does not start it
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.serving() == nil {
		t.Fatal("nothing serves until the next run")
	}
}

// A restart asked for while nothing serves is answered by the last try, not by a failed one before it.
func TestARestartIsAnsweredAfterTheLastTry(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	w.hqOffers("auto", nil)
	w.request("r1", "restart", nil, nil)
	w.noPrepare["1.0.0"] = true
	starts := 0
	w.sd.OnStart = func(unit string) {
		if unit != WorkUnit {
			if starts++; starts == 3 {
				w.noPrepare["1.0.0"] = false
			}
		}
		w.onStart(unit)
	}
	w.runner = w.newRunner()
	w.runner.T.Guard = 400 * time.Millisecond
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := w.state()
	if w.serving() == nil || len(s.Requests) != 1 || s.Requests[0].Outcome["mate"].State != "committed" {
		t.Fatalf("starts %d, receipts %+v", starts, s.Requests)
	}
}

func TestZcpAloneAndWorkerFailure(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"zcp": w.offer("zcp", "9.1.0", nil)})
	srv := w.serving()
	w.runOnce()
	r := w.rec()
	if r.Committed["zcp"].Version != "9.1.0" || r.ZcpGen != 1 || w.serving() != srv {
		t.Fatalf("%+v gen %d\n%s", r.Committed, r.ZcpGen, w.logText())
	}
	w.workFail["9.2.0"] = true
	w.hqOffers("auto", map[string]Offer{"zcp": w.offer("zcp", "9.2.0", nil)})
	w.runOnce()
	r = w.rec()
	if r.Committed["zcp"].Version != "9.1.0" || r.Failed["zcp@9.2.0"].Class == "" {
		t.Fatalf("%+v %+v", r.Committed, r.Failed)
	}
	if l, _ := os.Readlink(filepath.Join(w.dir, "zcp-work")); !strings.Contains(l, "9.1.0") {
		t.Fatalf("worker not back: %s", l)
	}
}

func TestZcpFirstThenMate(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{
		"mate": w.offer("mate", "1.1.0", map[string]string{"zcp": "9.1.0"}),
		"zcp":  w.offer("zcp", "9.1.0", nil)})
	w.runOnce()
	r := w.rec()
	if r.Committed["mate"].Version != "1.1.0" || r.Committed["zcp"].Version != "9.1.0" {
		t.Fatalf("%+v\n%s", r.Committed, w.logText())
	}
}

// zcp first, its worker failed: the Mate goes alone in the same run, and the person's
// request says which part failed, not "committed" at the old version.
func TestZcpFailsMateGoesAlone(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.workFail["9.1.0"] = true
	w.hqOffers("auto", map[string]Offer{
		"mate": w.offer("mate", "1.1.0", nil),
		"zcp":  w.offer("zcp", "9.1.0", nil)})
	w.request("req-z", "update", map[string]string{"mate": "", "zcp": ""}, nil)
	w.runOnce()
	r := w.rec()
	if r.Committed["mate"].Version != "1.1.0" || r.Committed["zcp"].Version != "9.0.0" || r.Failed["zcp@9.1.0"].Class == "" {
		t.Fatalf("%+v %+v\n%s", r.Committed, r.Failed, w.logText())
	}
	for _, q := range w.state().Requests {
		if q.ID == "req-z" {
			if !q.Done || q.Outcome["mate"].State != "committed" || q.Outcome["mate"].Version != "1.1.0" ||
				q.Outcome["zcp"].State != "failed" || !strings.HasPrefix(q.Outcome["zcp"].Why, "9.1.0") {
				t.Fatalf("receipt %+v", q)
			}
			return
		}
	}
	t.Fatal("no receipt")
}

func TestTogether(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{
		"mate": w.offer("mate", "1.1.0", map[string]string{"zcp": "9.1.0"}),
		"zcp":  w.offer("zcp", "9.1.0", map[string]string{"mate": "1.1.0"})})
	w.runOnce()
	r := w.rec()
	if r.Committed["mate"].Version != "1.1.0" || r.Committed["zcp"].Version != "9.1.0" || r.ZcpGen != 1 {
		t.Fatalf("%+v\n%s", r.Committed, w.logText())
	}
}

func TestResumeCommittingOtherBoot(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	w.stage.Stage(context.Background(), "mate", w.offer("mate", "1.1.0", nil), w.runner.expect("mate", false))
	rec := w.rec()
	rec.Seq = 5
	rec.Attempt = &record.Attempt{Seq: 5, BootID: "oldboot1", Slot: "b", Kind: "handover", Pair: map[string]record.Version{"mate": {Version: "1.1.0"}}}
	rec.Phase = record.Committing
	rec.Commit()
	(record.Store{Dir: w.dir}).Save(rec)
	w.hq.err = errors.New("down")
	w.runOnce()
	if p := w.serving(); p == nil || p.version != "1.1.0" || p.kind != "committed" {
		t.Fatalf("the migrated database must open with the new version: %+v\n%s", p, w.logText())
	}
}

func TestResumeExitingOldStillServes(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	old := w.serving()
	w.stage.Stage(context.Background(), "mate", w.offer("mate", "1.1.0", nil), w.runner.expect("mate", false))
	rec := w.rec()
	rec.Seq++
	rec.Attempt = &record.Attempt{Seq: rec.Seq, BootID: w.bootID, Slot: "b", Kind: "handover", OldPID: old.pid, OldBootID: old.boot, Pair: map[string]record.Version{"mate": {Version: "1.1.0"}}}
	rec.Phase = record.Exiting
	(record.Store{Dir: w.dir}).Save(rec)
	w.hq.err = errors.New("down")
	w.runOnce()
	if w.serving() != old || w.rec().Phase != record.Idle || len(w.rec().Failed) != 0 {
		t.Fatalf("%s", w.logText())
	}
}

func TestNotPreparedMarksTransient(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.noPrepare["1.1.0"] = true
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	r := w.rec()
	if w.serving().version != "1.0.0" || r.Failed["mate@1.1.0"].Class != ClassTransient {
		t.Fatalf("%+v\n%s", r.Failed, w.logText())
	}
}

// Revision 6 cut decision 8's repair override: a hold stays held, detached for a day or not, while
// a detached auto Mate takes GitHub's latest release.
func TestDetachedHoldStaysHeldAutoTakesGitHub(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", nil)
	w.runOnce()
	rec := w.rec()
	rec.Policy.BoundAt = time.Now().Add(-25 * time.Hour)
	(record.Store{Dir: w.dir}).Save(rec)
	w.hq.mu.Lock()
	w.hq.err = errors.New("detached")
	w.hq.mu.Unlock()
	idx := &fakeIndex{w: w, offers: map[string]Offer{"mate": w.offer("mate", "1.0.1", nil)}}
	w.runner = w.newRunner()
	w.runner.Index = idx
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.serving().version != "1.0.0" {
		t.Fatalf("release installed under a detached hold\n%s", w.logText())
	}

	w2 := newWorld(t)
	w2.installed("1.0.0", "9.0.0", true)
	w2.hqOffers("auto", nil)
	w2.runOnce()
	w2.hq.mu.Lock()
	w2.hq.err = errors.New("detached")
	w2.hq.mu.Unlock()
	w2.runner = w2.newRunner()
	w2.runner.Index = &fakeIndex{w: w2, offers: map[string]Offer{"mate": w2.offer("mate", "1.0.1", nil)}}
	w2.runner.Run(context.Background())
	if w2.serving().version != "1.0.1" {
		t.Fatalf("detached auto did not take GitHub's latest\n%s", w2.logText())
	}
}

func TestWakeCounter(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	Wake(w.dir)
	Wake(w.dir)
	w.hq.err = errors.New("down")
	w.runOnce()
	if w.rec().WakeConsumed != 2 {
		t.Fatalf("%d", w.rec().WakeConsumed)
	}
}

func TestDevRefusedOnProduction(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.request("d1", "dev", nil, map[string]any{"dev": map[string]string{"zcp": "/x"}})
	w.runner = w.newRunner()
	w.runner.Cfg.Production = true
	w.hq.err = errors.New("down")
	w.runner.Run(context.Background())
	s := w.state()
	if len(s.Requests) != 1 || s.Requests[0].Outcome["dev"].State != "failed" {
		t.Fatalf("%+v", s.Requests)
	}
}

var _ = systemd.State{}
var _ = slices.Contains[[]string]

// eight pin / pin-end requests within 0.4 s were applied in id order (random uuids), so the
// pin that stays could be any of them. A run applies requests in the order they arrived.
func TestIntakeKeepsArrivalOrder(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.1.0", true)
	until := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	w.request("ffff-pin", "pin", nil, map[string]any{"reason": "first", "until": until})
	w.request("0000-end", "pin-end", nil, nil)
	old := time.Now().Add(-time.Second)
	os.Chtimes(filepath.Join(w.dir, "inbox", "ffff-pin.json"), old, old)
	w.runOnce()
	if p := w.rec().Pin; p != nil {
		t.Fatalf("the later pin-end lost to the earlier pin: %+v", p)
	}
}

// GitHub, when HQ does not answer, fetches a repair of the Mate or zcp, never the loader;
// a loader update comes only through HQ (rare, proven on internal Mates first)
func TestGitHubNeverOffersTheLoader(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	os.MkdirAll(filepath.Join(w.dir, "loader"), 0o755)
	os.WriteFile(filepath.Join(w.dir, "loader", "boot.json"), []byte(`{"good":{"version":"1.0.2","sha256":"aa"}}`), 0o644)
	w.hqOffers("auto", nil)
	w.runOnce()
	w.hq.mu.Lock()
	w.hq.err = errors.New("hq down")
	w.hq.mu.Unlock()
	w.runner = w.newRunner()
	w.runner.Index = &fakeIndex{w: w, offers: map[string]Offer{"mate": w.offer("mate", "1.0.1", nil), "loader": w.offer("loader", "1.0.3", nil)}}
	w.runner.Run(context.Background())
	if _, err := os.Lstat(filepath.Join(w.dir, "loader", "next")); err == nil {
		t.Fatalf("GitHub's loader staged as next\n%s", w.logText())
	}
	if a := w.state().Available["loader"]; a != "" {
		t.Fatalf("available loader %q from GitHub", a)
	}
	if w.serving().version != "1.0.1" {
		t.Fatalf("GitHub's Mate repair was not taken\n%s", w.logText())
	}
}
