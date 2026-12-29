package run

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/mate-loader/internal/record"
)

// devMate writes a pin and a dev request for a Mate build of version v.
func devMate(w *world, id, v string) {
	p := filepath.Join(w.t.TempDir(), "mate-"+v+"-linux-amd64.tgz")
	os.WriteFile(p, []byte(v), 0o644)
	w.pinned()
	w.request(id, "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p, "version": v}}})
}

// withoutPins drops the receipts of the pins pinned wrote.
func withoutPins(rs []StateRequest) []StateRequest {
	var out []StateRequest
	for _, r := range rs {
		if r.Kind != "pin" {
			out = append(out, r)
		}
	}
	return out
}

func receipt(w *world, id string) StateRequest {
	for _, r := range w.state().Requests {
		if r.ID == id {
			return r
		}
	}
	return StateRequest{}
}

// Auditor 12-14 #1: a dev request with no active pin is refused at intake.
func TestDevRequestWithoutAPinIsRefused(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	p := filepath.Join(t.TempDir(), "mate-1.1.0-dev.1-linux-amd64.tgz")
	os.WriteFile(p, []byte("x"), 0o644)
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p, "version": "1.1.0-dev.1"}}})
	w.hq.err = errors.New("down")
	w.runOnce()
	rc := receipt(w, "d1")
	if rc.Result != "failed" || !strings.Contains(rc.Outcome["dev"].Why, "pin") || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v\n%s", rc, w.logText())
	}
}

// an update to the newest that waits on a busy Mate installs what is offered when it starts: a release
// in the meantime moves it, with one receipt and nothing of the older version.
func TestWaitingUpdateTakesTheNewest(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	w.busy = true
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "pending" || rc.Resolved["mate"] != "1.1.0" {
		t.Fatalf("busy: receipt %+v\n%s", rc, w.logText())
	}
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "pending" || rc.Resolved["mate"] != "1.2.0" || w.serving().version != "1.0.0" {
		t.Fatalf("busy, 1.2.0 offered: receipt %+v\n%s", rc, w.logText())
	}
	w.busy = false
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "committed" || rc.Outcome["mate"].Version != "1.2.0" || w.serving().version != "1.2.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
}

// a component that ended while another waits is done: neither a later release nor a dev build pushed
// since is the request's to touch.
func TestEndedTargetLeavesTheWaitingUpdate(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.busy = true
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil), "zcp": w.offer("zcp", "9.1.0", nil)})
	w.request("u1", "update", map[string]string{"mate": "", "zcp": ""}, nil)
	w.runOnce()
	if v := w.rec().Committed["zcp"].Version; v != "9.1.0" || receipt(w, "u1").Result != "pending" {
		t.Fatalf("zcp %s receipt %+v\n%s", v, receipt(w, "u1"), w.logText())
	}
	p := filepath.Join(t.TempDir(), "zcp-dev")
	os.WriteFile(p, []byte("x"), 0o644)
	w.pinned()
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"zcp": map[string]string{"path": p, "version": "9.2.0-dev.1"}}})
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil), "zcp": w.offer("zcp", "9.2.0", nil)})
	w.runOnce()
	w.busy = false
	w.runOnce()
	rc := receipt(w, "u1")
	if v := w.rec().Committed["zcp"].Version; v != "9.2.0-dev.1" || rc.Result != "committed" || rc.Outcome["zcp"].Version != "9.1.0" || w.serving().version != "1.2.0" {
		t.Fatalf("zcp %s receipt %+v serving %+v\n%s", v, rc, w.serving(), w.logText())
	}
}

// a release staged while the Mate is busy leaves only itself and what runs on disk.
func TestSupersededStagedVersionIsPruned(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.busy = true
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	for _, v := range []string{"1.1.0", "1.2.0"} {
		w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", v, nil)})
		w.runOnce()
		k := w.stage.pruned
		if len(k) != 1 || !slices.Contains(k["mate"], "1.0.0") || !slices.Contains(k["mate"], v) || slices.Contains(k["mate"], "1.1.0") != (v == "1.1.0") {
			t.Fatalf("%s staged: kept %v\n%s", v, k, w.logText())
		}
	}
}

// a named version never moves: once another is offered in its place the request fails and says so.
func TestWaitingUpdateToANamedVersionNeverMoves(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.busy = true
	w.request("u1", "update", map[string]string{"mate": "1.1.0"}, nil)
	w.runOnce()
	w.busy = false
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "failed" || !strings.Contains(rc.Outcome["mate"].Why, "1.1.0 is not offered") || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
}

// an update to the newest committed by a run that died before its receipt settles on that version: a
// release since is the next press's, never a second switch of this one.
func TestCommittedNewestDoesNotMoveOn(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	rec := w.rec()
	q := record.Request{ID: "u1", Kind: "update", Targets: map[string]string{"mate": ""}, Decision: &record.Decision{Origin: "https://hq.test"}}
	q.Decide("mate", "1.0.0")
	rec.Requests = append(rec.Requests, q)
	rec.Receipt("u1", "update", rec.LastAsk)
	(record.Store{Dir: w.dir}).Save(rec)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "committed" || rc.Outcome["mate"].Version != "1.0.0" || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
}

// intake stores the decision: origin, the version offered at the press, the dev pin.
func TestIntakeStoresTheDecision(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if o := w.state().Offer; o["mate"] != "1.1.0" {
		t.Fatalf("offer %v", o)
	}
	w.busy = true // the drain says busy: the request stays pending with its decision
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	rec := w.rec()
	if len(rec.Requests) != 1 || rec.Requests[0].Decision == nil || rec.Requests[0].Decision.Origin != "https://hq.test" ||
		rec.Requests[0].Decision.Targets["mate"] != "1.1.0" {
		t.Fatalf("decision %+v\n%s", rec.Requests, w.logText())
	}
}

// a request admitted for one HQ origin is refused as stale once the container asks
// another, never decided again for the new one.
func TestRequestForAnotherOriginIsStale(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.busy = true
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	w.busy = false
	w.runner = w.newRunner()
	w.runner.Cfg.Origin = "https://other.test"
	if err := w.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	rc := receipt(w, "u1")
	if rc.Result != "failed" || !strings.Contains(rc.Outcome["mate"].Why, "stale") || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
}

// HQ withdraws the named release and offers an intermediate one: the request fails
// with a receipt and never moves to the intermediate version.
func TestWithdrawnNamedVersionFailsAndNeverMoves(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.runOnce()
	w.busy = true
	w.request("u1", "update", map[string]string{"mate": "1.2.0"}, nil)
	w.runOnce()
	w.busy = false
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.hq.ans.Withdrawn = []string{"mate@1.2.0"}
	w.runOnce()
	rc := receipt(w, "u1")
	if rc.Result != "failed" || !strings.Contains(rc.Outcome["mate"].Why, "withdrew") || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
	if o := w.state().Offer; o["mate"] != "1.1.0" {
		t.Fatalf("offer %v: the intermediate release is the next press's", o)
	}
}

// a dev build committed by a run that did not settle its
// receipt settles committed from its decision on the next wake, with no discovery, never refused as a
// push of the committed version.
func TestCommittedDevBuildSettlesFromItsDecision(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	devMate(w, "d1", "1.1.0-dev.1")
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.1.0-dev.1" {
		t.Fatalf("serving %+v\n%s", sv, w.logText())
	}
	// the run died after the commit, before its receipt: the request is pending again
	rec := w.rec()
	ch := map[string]string{"mate": "dev"}
	rec.Requests = append(rec.Requests, record.Request{ID: "d1", Kind: "dev", Targets: map[string]string{"mate": "1.1.0-dev.1"},
		Dev: map[string]string{"mate": "/gone"}, Decision: &record.Decision{Origin: "https://hq.test", Targets: map[string]string{"mate": "1.1.0-dev.1"}, Channel: ch}})
	for i := range rec.Receipts {
		if rec.Receipts[i].ID == "d1" {
			rec.Receipts[i].Done, rec.Receipts[i].Outcomes = false, map[string]record.Outcome{}
		}
	}
	(record.Store{Dir: w.dir}).Save(rec)
	w.runOnce()
	rc := receipt(w, "d1")
	if rc.Result != "committed" || rc.Outcome["mate"].Version != "1.1.0-dev.1" {
		t.Fatalf("receipt %+v\n%s", rc, w.logText())
	}
}

// a failing dev request ahead of another drops itself from the slice stageDev walks
// (index out of range); the other is still staged.
func TestFailingDevRequestBeforeAnother(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.pinned()
	w.request("d0", "dev", nil, map[string]any{"artifacts": map[string]any{"zcp": map[string]string{"path": "/nonexistent/zcp", "version": "9.1.0-dev.1"}}})
	devMate(w, "d1", "1.1.0-dev.1")
	w.runOnce()
	if receipt(w, "d0").Result != "failed" || receipt(w, "d1").Result != "committed" {
		t.Fatalf("receipts %+v\n%s", w.state().Requests, w.logText())
	}
}

// Held pin-end: a held container's dev build whose pin ended stays (no automatic
// install), offers the release below it, and an attended update takes it.
func TestHeldPinEndOffersTheRecovery(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	devMate(w, "d1", "1.2.0-dev.1")
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.2.0-dev.1" {
		t.Fatalf("dev: serving %+v\n%s", sv, w.logText())
	}
	if o := w.state().Offer; len(o) != 0 {
		t.Fatalf("pinned: offer %v", o)
	}
	w.request("e1", "pin-end", nil, nil)
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.2.0-dev.1" {
		t.Fatalf("held: serving %+v\n%s", sv, w.logText())
	}
	s := w.state()
	if s.Offer["mate"] != "1.1.0" || s.Available["mate"] != "" {
		t.Fatalf("held pin ended: offer %v available %v", s.Offer, s.Available)
	}
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.1.0" || receipt(w, "u1").Result != "committed" {
		t.Fatalf("update: serving %+v receipt %+v\n%s", sv, receipt(w, "u1"), w.logText())
	}
}

// lastAsk moves once per discovery; the switch's policy read does not move it.
func TestSwitchDoesNotMoveLastAsk(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	rec := w.rec()
	if w.serving().version != "1.1.0" || w.hq.asked < 2 || !rec.LastAsk.Equal(rec.LastDiscovery) {
		t.Fatalf("asked %d lastAsk %v lastDiscovery %v\n%s", w.hq.asked, rec.LastAsk, rec.LastDiscovery, w.logText())
	}
}

// Lead 12-14: an update pressed while the environment store does not read waits undecided, never
// refused as stale; the first run that reads the origin decides and executes it.
func TestUpdateWhileOriginUnreadableWaitsThenDecides(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runner = w.newRunner()
	w.runner.Cfg.Origin, w.runner.Cfg.OriginErr, w.runner.Cfg.Production = "", errors.New("store unreadable"), true
	if err := w.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rc := receipt(w, "u1"); rc.Result != "pending" || w.rec().Requests[0].Decision != nil {
		t.Fatalf("unreadable: receipt %+v requests %+v\n%s", rc, w.rec().Requests, w.logText())
	}
	w.runner = w.newRunner()
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "committed" || w.serving().version != "1.1.0" {
		t.Fatalf("readable: receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
}

// Auditor 12-14 #2: a request recorded before decisions existed, met by a run whose origin does not
// read, waits; it never panics on its missing decision.
func TestRequestWithoutADecisionNeverPanics(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	rec := w.rec()
	rec.Requests = append(rec.Requests, record.Request{ID: "old", Kind: "update", Targets: map[string]string{"mate": ""}})
	rec.Receipt("old", "update", rec.Requests[0].At)
	(record.Store{Dir: w.dir}).Save(rec)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runner = w.newRunner()
	w.runner.Cfg.OriginErr, w.runner.Cfg.Production = errors.New("store unreadable"), true
	if err := w.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rc := receipt(w, "old"); rc.Result != "pending" {
		t.Fatalf("receipt %+v\n%s", rc, w.logText())
	}
}

// two updates admitted before any offer are both resolved by the same
// discovery; when HQ then withdraws that release for a newer one, both move to it.
func TestEveryRequestIsDecidedByTheSameDiscovery(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{})
	w.runOnce()
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.request("u2", "update", map[string]string{"mate": ""}, nil)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.busy = true
	w.runOnce()
	for _, q := range w.rec().Requests {
		if q.Decision == nil || q.Decision.Targets["mate"] != "1.1.0" {
			t.Fatalf("%s decided %+v\n%s", q.ID, q.Decision, w.logText())
		}
	}
	w.busy = false
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.hq.ans.Withdrawn = []string{"mate@1.1.0"}
	w.runOnce()
	for _, id := range []string{"u1", "u2"} {
		if rc := receipt(w, id); rc.Result != "committed" || rc.Outcome["mate"].Version != "1.2.0" {
			t.Fatalf("%s receipt %+v\n%s", id, rc, w.logText())
		}
	}
	if w.serving().version != "1.2.0" {
		t.Fatalf("serving %+v", w.serving())
	}
}

// HQ withdraws the named release between discovery and the switch: the switch's answer fails the
// request in the same run, with nothing installed. An update to the newest installs nothing either and
// ends at the next discovery: failed when only the withdrawn release is offered, else on the newer one.
func TestSwitchWithdrawalFailsTheDecision(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	w.request("u1", "update", map[string]string{"mate": "1.1.0"}, nil)
	w.request("u2", "update", map[string]string{"mate": ""}, nil)
	withdrawn := w.hq.ans
	withdrawn.Withdrawn = []string{"mate@1.1.0"}
	w.hq.then = []Answer{w.hq.ans, withdrawn}
	w.runOnce()
	if rc := receipt(w, "u1"); rc.Result != "failed" || !strings.Contains(rc.Outcome["mate"].Why, "withdrew") || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
	if rc := receipt(w, "u2"); rc.Result != "pending" {
		t.Fatalf("newest at the switch: receipt %+v\n%s", rc, w.logText())
	}
	w.hq.ans = withdrawn
	w.request("u3", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	for _, id := range []string{"u2", "u3"} {
		if rc := receipt(w, id); rc.Result != "failed" || !strings.Contains(rc.Outcome["mate"].Why, "withdrew") {
			t.Fatalf("%s: only the withdrawn release is offered: receipt %+v\n%s", id, rc, w.logText())
		}
	}
}
