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

	"github.com/zeropsio/mate-loader/internal/gate"
	"github.com/zeropsio/mate-loader/internal/record"
)

// Revision 7, the critical audit (12-13): each test failed before its fix.

// a healthy HQ keeps release selection however long its catalog is unchanged; GitHub
// is read only when HQ gives no usable answer.
func TestHealthyHQNeverYieldsToGitHub(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", nil)
	w.runOnce()
	rec := w.rec()
	rec.LastDiscovery = time.Now().Add(-25 * time.Hour) // the catalog "unchanged" a day
	(record.Store{Dir: w.dir}).Save(rec)
	idx := &fakeIndex{w: w, offers: map[string]Offer{"mate": w.offer("mate", "1.0.1", nil)}}
	w.runner = w.newRunner()
	w.runner.Index = idx
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if idx.reads != 0 || w.serving().version != "1.0.0" {
		t.Fatalf("GitHub read %d times beside a healthy HQ; serving %s", idx.reads, w.serving().version)
	}
}

// D2: HQ's bucket URL first, then GitHub's URL of the same tag (checked against the same sha256).
func TestHQOfferFallsBackToGitHubTag(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	o := w.offer("mate", "1.1.0", nil)
	o.URLs = []string{"https://bucket.test/m"}
	w.hqOffers("auto", map[string]Offer{"mate": o})
	w.runner = w.newRunner()
	w.runner.Index = &fakeIndex{w: w}
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	u := w.stage.urls["mate@1.1.0"]
	if len(u) != 2 || u[0] != "https://bucket.test/m" || u[1] != "https://github.test/1.1.0" {
		t.Fatalf("urls %v", u)
	}
}

// F6: a request naming a version HQ does not offer settles failed and is dropped; it never blocks
// later automatic updates.
func TestUnofferedRequestedVersionFails(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.request("u1", "update", map[string]string{"mate": "1.0.5"}, nil)
	w.runOnce()
	s := w.state()
	if len(s.Requests) != 1 || !s.Requests[0].Done || s.Requests[0].Outcome["mate"].State != "failed" {
		t.Fatalf("%+v", s.Requests)
	}
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.runOnce()
	if w.serving().version != "1.2.0" {
		t.Fatalf("automatic update blocked: serving %s\n%s", w.serving().version, w.logText())
	}
}

// an update request settled after a dev attempt's failure got that failure as its own
// outcome (a mark on any newer version counted). Only the mark of the version it resolved to counts.
func TestUpdateReceiptIgnoresAnotherVersionsMark(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.runOnce()
	rec := w.rec()
	rec.Failed = map[string]record.Mark{"mate@1.2.0-dev.1-linux-amd64": {Class: ClassBad, Why: "the package says another version", At: time.Now()}}
	(record.Store{Dir: w.dir}).Save(rec)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.request("u1", "update", map[string]string{"mate": "1.1.0"}, nil)
	w.runOnce()
	s := w.state()
	if len(s.Requests) != 1 || s.Requests[0].Outcome["mate"].State != "committed" || s.Requests[0].Outcome["mate"].Version != "1.1.0" {
		t.Fatalf("receipt %+v\n%s", s.Requests, w.logText())
	}
}

// zcp mate update --wait sat its whole bound because the newest offered Mate was marked
// bad and the receipt kept waiting on that reason. A judged-down target ends the request failed.
func TestUpdateReceiptFailsOnAJudgedDownNewest(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.runOnce()
	rec := w.rec()
	rec.Failed = map[string]record.Mark{"mate@1.1.0": {Class: ClassBad, Why: "the package says another version", At: time.Now().Add(-2 * time.Hour)}}
	(record.Store{Dir: w.dir}).Save(rec)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	s := w.state()
	if len(s.Requests) != 1 || !s.Requests[0].Done || s.Requests[0].Outcome["mate"].State != "failed" {
		t.Fatalf("receipt %+v\n%s", s.Requests, w.logText())
	}
}

// Found in testing (a dev Mate committed and serving, its receipt pending for 15 min): the waiting
// reason was the newest offered version's bad mark. A request whose target is the committed version
// is committed; the newest's wait is not its own.
func TestReceiptOnTheCommittedTargetIgnoresTheNewestsWait(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.runOnce()
	rec := w.rec()
	rec.Failed = map[string]record.Mark{"mate@1.1.0": {Class: ClassBad, Why: "the package says another version", At: time.Now().Add(-2 * time.Hour)}}
	(record.Store{Dir: w.dir}).Save(rec)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	p := filepath.Join(t.TempDir(), "mate-1.0.1-dev.1-linux-amd64.tgz")
	os.WriteFile(p, []byte("x"), 0o644)
	w.pinned()
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p, "version": "1.0.1-dev.1"}}})
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.0.1-dev.1" {
		t.Fatalf("precondition: serving %+v\n%s", sv, w.logText())
	}
	s := w.state()
	s.Requests = withoutPins(s.Requests)
	if s.Waiting["mate"] == "" {
		t.Fatalf("precondition: the newest's wait is not set: %+v\n%s", s.Waiting, w.logText())
	}
	if len(s.Requests) != 1 || !s.Requests[0].Done || s.Requests[0].Outcome["mate"].State != "committed" {
		t.Fatalf("receipt %+v\n%s", s.Requests, w.logText())
	}
}

// F4: with nothing discovered (HQ down, GitHub not read) an update receipt never says committed.
func TestEmptyDiscoveryNeverCommitsReceipt(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	s := w.state()
	if len(s.Requests) != 1 || s.Requests[0].Done || s.Requests[0].Outcome["mate"].State != "waiting" {
		t.Fatalf("%+v", s.Requests)
	}
}

// F5: a restart that leaves nothing serving is failed, not committed.
func TestRestartReceiptFailsWithoutServer(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	os.RemoveAll(filepath.Join(w.dir, "versions", "mate", "1.0.0"))
	w.hq.err = errors.New("down")
	w.request("r1", "restart", nil, nil)
	w.runOnce()
	s := w.state()
	if len(s.Requests) != 1 || s.Requests[0].Outcome["mate"].State != "failed" {
		t.Fatalf("%+v", s.Requests)
	}
}

// F1: the guard restarts a crashed server while the GitHub read runs.
func TestGuardRunsDuringGitHubRead(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	p := w.serving()
	go func() { time.Sleep(200 * time.Millisecond); w.end(p, "failed") }()
	w.runner = w.newRunner()
	w.runner.Index = &fakeIndex{w: w, delay: 700 * time.Millisecond}
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.logText(), "guard: committed mate 1.0.0 serving") {
		t.Fatalf("guard blocked by the GitHub read\n%s", w.logText())
	}
}

// G1: committed.loader (bootstrap's good) in C2 and in the C6 ask body; C6 reports what serves and
// when it was observed.
func TestCommittedLoaderReported(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	os.MkdirAll(filepath.Join(w.dir, "loader"), 0o755)
	os.WriteFile(filepath.Join(w.dir, "loader", "boot.json"), []byte(`{"good":{"version":"1.0.7","sha256":"ab"}}`), 0o644)
	w.hqOffers("auto", nil)
	w.runOnce()
	b := w.hq.body
	if b.Committed["loader"] != "1.0.7" || b.Serving == nil || *b.Serving != "1.0.0" || b.ObservedAt.IsZero() {
		t.Fatalf("ask body %+v", b)
	}
	if w.state().Committed["loader"].Version != "1.0.7" {
		t.Fatalf("state %+v", w.state().Committed)
	}
}

// a tagged version in a request is normalised at the inbox.
func TestRequestVersionNormalised(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"zcp": w.offer("zcp", "9.1.0", nil)})
	w.request("u1", "update", map[string]string{"zcp": "v9.1.0"}, nil)
	w.runOnce()
	s := w.state()
	if w.rec().Committed["zcp"].Version != "9.1.0" || s.Requests[0].Outcome["zcp"].State != "committed" {
		t.Fatalf("%+v %+v", w.rec().Committed, s.Requests)
	}
}

// D9: an unknown kind or an unreadable file gets a failed receipt, never a silent drop.
func TestUnknownKindGetsFailedReceipt(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.request("x1", "frobnicate", nil, nil)
	os.WriteFile(filepath.Join(w.dir, "inbox", "bad2.json"), []byte("{"), 0o644)
	w.runOnce()
	got := map[string]string{}
	for _, q := range w.state().Requests {
		for _, o := range q.Outcome {
			got[q.ID] = o.State
		}
	}
	if got["x1"] != "failed" || got["bad2"] != "failed" {
		t.Fatalf("%+v", w.state().Requests)
	}
}

// D1 nit: targets are an object only; a list is refused with a failed receipt.
func TestTargetListRefused(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.request("u1", "update", []string{"mate"}, nil)
	w.runOnce()
	if w.serving().version != "1.0.0" || w.state().Requests[0].Outcome["request"].State != "failed" {
		t.Fatalf("%+v", w.state().Requests)
	}
}

// F2: a commit the candidate never acknowledges must not leave it dark (admission closed until it
// crashes): the slot is stopped and the committed pair, which the record already names, is started
// as committed, open at go.
func TestUnacknowledgedCommitNotLeftDark(t *testing.T) {
	w := newWorld(t)
	w.failCommit = map[string]bool{"1.1.0": true}
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	p := w.serving()
	if p == nil || p.version != "1.1.0" || p.kind != gate.Committed {
		t.Fatalf("serving %+v (a dark candidate?)\n%s", p, w.logText())
	}
	if r := w.rec(); r.Phase != record.Idle || r.Committed["mate"].Version != "1.1.0" {
		t.Fatalf("record %s %+v", r.Phase, r.Committed)
	}
}

// F7: a dev request (off production) installs its local artifact, under hold too, and its receipt
// names the dev version committed; C4 revision 7: artifacts:{comp:{path,version}}.
func TestDevRequestInstallsArtifact(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", nil)
	p := filepath.Join(t.TempDir(), "mate-1.1.0-dev.1")
	os.WriteFile(p, []byte("x"), 0o644)
	w.pinned()
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p, "version": "1.1.0-dev.1"}}})
	w.runOnce()
	if s := w.serving(); s == nil || s.version != "1.1.0-dev.1" {
		t.Fatalf("serving %+v\n%s", s, w.logText())
	}
	st := w.state()
	st.Requests = withoutPins(st.Requests)
	if len(st.Requests) != 1 || st.Requests[0].Outcome["mate"].State != "committed" || st.Requests[0].Outcome["mate"].Version != "1.1.0-dev.1" {
		t.Fatalf("receipt %+v", st.Requests)
	}
}

// a dev request's artifacts.version was dropped at intake, so the file name's stem became the
// version (mate-<v>-linux-amd64.tgz -> "<v>-linux-amd64"). The version the request names is the one installed.
func TestDevRequestTakesItsNamedVersion(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", nil)
	p := filepath.Join(t.TempDir(), "mate-1.1.0-dev.1-linux-amd64")
	os.WriteFile(p, []byte("x"), 0o644)
	w.pinned()
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p, "version": "v1.1.0-dev.1"}}})
	w.runOnce()
	if s := w.serving(); s == nil || s.version != "1.1.0-dev.1" {
		t.Fatalf("serving %+v\n%s", s, w.logText())
	}
}

// F7: a missing artifact fails its receipt rather than settling as committed at the old version.
func TestDevRequestMissingArtifactFails(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", nil)
	w.pinned()
	w.request("d2", "dev", nil, map[string]any{"artifacts": map[string]any{"zcp": map[string]string{"path": "/nonexistent/zcp-9.1.0-dev.2"}}})
	w.runOnce()
	st := w.state()
	st.Requests = withoutPins(st.Requests)
	if len(st.Requests) != 1 || st.Requests[0].Outcome["zcp"].State != "failed" {
		t.Fatalf("receipt %+v", st.Requests)
	}
}

// F3: a run that died after pointing the worker at an unjudged zcp leaves it in the record; the next
// run points the worker back at the committed zcp and restarts it (before: the link moved, the
// active worker kept running the candidate, released).
func TestZcpTrialRevertedAfterCrash(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.runOnce()
	rec := w.rec()
	rec.ZcpTrial = &record.Version{Version: "9.1.0"}
	(record.Store{Dir: w.dir}).Save(rec)
	os.Remove(filepath.Join(w.dir, "zcp-work"))
	os.Symlink("/elsewhere/zcp", filepath.Join(w.dir, "zcp-work"))
	before := len(w.sd.Called())
	w.hq.err = errors.New("down")
	w.runOnce()
	if l, _ := os.Readlink(filepath.Join(w.dir, "zcp-work")); !strings.HasSuffix(l, "zcp/9.0.0/zcp") {
		t.Fatalf("zcp-work -> %q", l)
	}
	restarted := false
	for _, c := range w.sd.Called()[before:] {
		restarted = restarted || c == "restart "+WorkUnit
	}
	if !restarted || w.rec().ZcpTrial != nil {
		t.Fatalf("worker restarted %v, trial %+v", restarted, w.rec().ZcpTrial)
	}
}

// C2 revision 7: an abandoned candidate is named in state.json (the server restores only that
// attempt's snapshot), each receipt carries what the loader resolved and its result, and enabled.
func TestStateNamesAbandonedResolvedResult(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.wrongVersion["1.1.0"] = "7.7.7"
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	s := w.state()
	if s.Abandoned == nil || !strings.HasPrefix(s.Abandoned.Attempt, "2.") || s.Abandoned.At.IsZero() {
		t.Fatalf("abandoned %+v\n%s", s.Abandoned, w.logText())
	}
	if !s.Enabled {
		t.Fatal("enabled false")
	}
	delete(w.wrongVersion, "1.1.0")
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)})
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	s = w.state()
	if len(s.Requests) != 1 || s.Requests[0].Resolved["mate"] != "1.2.0" || s.Requests[0].Result != "committed" {
		t.Fatalf("requests %+v\n%s", s.Requests, w.logText())
	}
}

// a maintenance hold is "held" only on positive quiescence: a failed stop leaves the
// receipt undecided, the hold stays, and the next run tries again.
func TestHoldNeedsPositiveQuiescence(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.runOnce()
	slot := w.serving().slot
	w.sd.Fail = map[string]error{"stop " + SlotUnit(slot): errors.New("stop failed")}
	w.request("h1", "hold-local", nil, map[string]any{"reason": "maintenance"})
	w.runOnce()
	if st := w.state(); st.Requests[0].Done || st.Requests[0].Result == "held" {
		t.Fatalf("held while the server runs: %+v", st.Requests)
	}
	w.sd.Fail = nil
	w.runOnce()
	if st := w.state(); !st.Requests[0].Done || st.Requests[0].Result != "held" {
		t.Fatalf("not held after a good stop: %+v", st.Requests)
	}
}

// release-local is durable: a run that dies after accepting it leaves the request in the
// record, and the next run settles it.
func TestReleaseLocalDurable(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.request("h1", "hold-local", nil, map[string]any{"reason": "m"})
	w.runOnce()
	w.request("r1", "release-local", nil, nil)
	w.runner = w.newRunner()
	rec, _ := (record.Store{Dir: w.dir}).Load()
	w.runner.rec = rec
	w.runner.intake() // accepted, then the run dies
	if !slices.ContainsFunc(w.rec().Requests, func(q record.Request) bool { return q.ID == "r1" }) {
		t.Fatal("release-local accepted but not in the record")
	}
	w.runOnce()
	st := w.state()
	for _, q := range st.Requests {
		if q.ID == "r1" && (!q.Done || q.Result != "committed") {
			t.Fatalf("release-local %+v", q)
		}
	}
	if w.serving() == nil {
		t.Fatal("no server after the release")
	}
}

// off is durable: the server stops and no later run (wake, timer, reboot) starts it
// until on.
func up(w *world) bool {
	for _, s := range []string{"a", "b"} {
		if st, _ := w.sd.State(context.Background(), SlotUnit(s)); st.Active == "active" {
			return true
		}
	}
	return false
}

func TestOffIsDurableUntilOn(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.runOnce()
	w.request("o1", "off", nil, nil)
	w.runOnce()
	if up(w) || w.state().Enabled {
		t.Fatalf("off: serving %+v enabled %v %+v\n%s", w.serving(), w.state().Enabled, w.state().Requests, w.logText())
	}
	w.request("w1", "wake", nil, nil)
	w.runOnce()
	w.runOnce()
	if up(w) {
		t.Fatal("a disabled Mate was started again")
	}
	w.request("n1", "on", nil, nil)
	w.runOnce()
	st := w.state()
	if !up(w) || !st.Enabled {
		t.Fatalf("on: serving %v enabled %v", w.serving(), st.Enabled)
	}
	for _, q := range st.Requests {
		if !q.Done || q.Result != "committed" {
			t.Fatalf("receipt %+v", q)
		}
	}
}

// the fallback loader never rewrites a newer record.
func TestNewerRecordIsReadOnly(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", false)
	p := filepath.Join(w.dir, "record.json")
	b, _ := os.ReadFile(p)
	var m map[string]any
	json.Unmarshal(b, &m)
	m["schema"] = 99
	m["futureField"] = "keep me"
	b, _ = json.Marshal(m)
	os.WriteFile(p, b, 0o644)
	w.hq.err = errors.New("down")
	w.runOnce()
	if after, _ := os.ReadFile(p); string(after) != string(b) {
		t.Fatalf("the newer record was rewritten:\n%s", after)
	}
}

// C2 names what serves, as C6 does, so zcp mate status reads it and infers nothing.
func TestStateNamesServing(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.runOnce()
	if s := w.state().Serving; s == nil || *s != "1.0.0" {
		t.Fatalf("serving %v", s)
	}
	w.request("o1", "off", map[string]string{}, nil)
	w.runOnce()
	if s := w.state().Serving; s != nil {
		t.Fatalf("serving %v after off", *s)
	}
}

// go only after the old server is positively gone (its pid ended and its unit inactive);
// on doubt the attempt stays exiting and nothing else starts, so two servers never own the database.
func TestNoGoWhileOldServerLives(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	old := w.serving()
	w.hangExit = true
	w.sd.Fail = map[string]error{"stop " + SlotUnit(old.slot): errors.New("stop timed out")}
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if s := w.serving(); s != old {
		t.Fatalf("go sent while the old server lives: serving %+v\n%s", s, w.logText())
	}
	if ph := w.rec().Phase; ph != record.Exiting {
		t.Fatalf("phase %s, want exiting\n%s", ph, w.logText())
	}
	w.runOnce() // still in doubt: still exiting, nothing cold-started beside it
	if ph := w.rec().Phase; ph != record.Exiting || w.serving() != old {
		t.Fatalf("phase %s serving %+v on the second run\n%s", ph, w.serving(), w.logText())
	}
	w.sd.Fail = nil
	w.hangExit = false
	w.end(old, "inactive")
	w.runOnce()
	if s := w.serving(); s == nil || s.version != "1.1.0" || w.rec().Phase != record.Idle {
		t.Fatalf("after the old server went: serving %+v phase %s\n%s", s, w.rec().Phase, w.logText())
	}
}

// an organisation hold set while a download runs wins: the policy and withdrawals are read
// again at the switch, for a Mate step and a zcp-only step alike.
func TestHoldDuringDownloadWins(t *testing.T) {
	for _, comp := range []string{"mate", "zcp"} {
		t.Run(comp, func(t *testing.T) {
			w := newWorld(t)
			w.installed("1.0.0", "9.0.0", true)
			v := map[string]string{"mate": "1.1.0", "zcp": "9.1.0"}[comp]
			w.hqOffers("auto", map[string]Offer{comp: w.offer(comp, v, nil)})
			w.stage.onStage = func() {
				w.hq.mu.Lock()
				w.hq.ans.Policy.State = "hold"
				w.hq.mu.Unlock()
			}
			w.runOnce()
			if c := w.rec().Committed[comp]; c.Version == v {
				t.Fatalf("%s %s switched under a hold set mid-download\n%s", comp, v, w.logText())
			}
			if why := w.state().Waiting[comp]; why == "" {
				t.Fatalf("no waiting reason for %s", comp)
			}
		})
	}
}

// a Mate judged down marks the Mate only; the zcp beside it stays eligible, so a repaired
// Mate completes with the same zcp.
func TestBadMateDoesNotBlameZcp(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.wrongVersion["1.1.0"] = "1.0.9"
	together := func(m string) map[string]Offer { // floors make one step of both
		return map[string]Offer{"mate": w.offer("mate", m, map[string]string{"zcp": "9.1.0"}), "zcp": w.offer("zcp", "9.1.0", map[string]string{"mate": "1.1.0"})}
	}
	w.hqOffers("auto", together("1.1.0"))
	w.runOnce()
	if _, ok := w.rec().Failed["zcp@9.1.0"]; ok {
		t.Fatalf("zcp blamed for the Mate: %+v\n%s", w.rec().Failed, w.logText())
	}
	if w.rec().Failed["mate@1.1.0"].Class != ClassBad {
		t.Fatalf("mate not marked: %+v", w.rec().Failed)
	}
	w.hqOffers("auto", together("1.1.1"))
	w.runOnce()
	if r := w.rec(); r.Committed["mate"].Version != "1.1.1" || r.Committed["zcp"].Version != "9.1.0" {
		t.Fatalf("committed %+v\n%s", r.Committed, w.logText())
	}
}

// a smoke that times out or exits 75 (the environment) is transient, never a bad binary.
func TestTransientSmokeNotBad(t *testing.T) {
	for name, serr := range map[string]error{"timeout": context.DeadlineExceeded, "exit75": ErrEnv} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.installed("1.0.0", "9.0.0", true)
			w.smokeErr = serr
			w.hqOffers("auto", map[string]Offer{"zcp": w.offer("zcp", "9.1.0", nil)})
			w.runOnce()
			if c := w.rec().Failed["zcp@9.1.0"].Class; c != ClassTransient {
				t.Fatalf("class %q\n%s", c, w.logText())
			}
		})
	}
}

// an exit whose answer never arrived (the line broke) is no refusal by itself: a Mate that ends its
// process before its answer left is gone, and the switch goes on to the new version.
func TestExitWithoutAnswerFromAMateThatIsGoneSwitches(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.cutExit = "gone"
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if s := w.serving(); s == nil || s.version != "1.1.0" || w.rec().Phase != record.Idle {
		t.Fatalf("after a cut exit from a Mate that went: serving %+v phase %s\n%s", s, w.rec().Phase, w.logText())
	}
}

// a broken line from an old server that still serves, its exit not latched, is a refusal as today:
// the candidate is abandoned and the old server serves on.
func TestExitWithoutAnswerFromAMateThatServesOnIsRefused(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	old := w.serving()
	w.cutExit = "stays"
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if s := w.serving(); s != old || w.rec().Phase != record.Idle {
		t.Fatalf("after a cut exit from a Mate that serves on: serving %+v phase %s\n%s", s, w.rec().Phase, w.logText())
	}
	if !strings.Contains(w.state().Waiting["mate"], "serves on") {
		t.Fatalf("the refusal does not say the old server serves on: %q", w.state().Waiting["mate"])
	}
}

// a broken line, an old process that does not end and nothing that answers: the wait is bounded by
// the old server's exit time, it is a refusal, and it says what was seen.
func TestExitWithoutAnswerAndNoWordIsBoundedAndSaysWhatItSaw(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	old := w.serving()
	w.cutExit = "silent"
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	began := time.Now()
	w.runOnce()
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("the run took %s", took)
	}
	if s := w.serving(); s != old {
		t.Fatalf("serving %+v, want the old server\n%s", s, w.logText())
	}
	if !strings.Contains(w.state().Waiting["mate"], "still ran") {
		t.Fatalf("the refusal does not say what it saw: %q", w.state().Waiting["mate"])
	}
}
