package run

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/mate-loader/internal/record"
)

// a person's update decided for a release HQ then stops offering ends failed, never
// committed on the old version.
func TestReceiptOfAWithdrawnResolvedReleaseFails(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.request("u1", "update", map[string]string{"mate": ""}, nil)
	w.runOnce()
	rec := w.rec()
	rec.Requests[0].Decide("mate", "1.1.0")
	(record.Store{Dir: w.dir}).Save(rec)
	w.hq.err = nil
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.0.0", nil)})
	w.runOnce()
	s := w.state()
	if len(s.Requests) != 1 || !s.Requests[0].Done || s.Requests[0].Outcome["mate"].State != "failed" {
		t.Fatalf("receipt %+v\n%s", s.Requests, w.logText())
	}
}

// a committed dev build with no pin goes back to the newest release even
// when its number is higher; under a pin it stays.
func TestDevBuildWithoutPinGoesBackToTheNewestRelease(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	devMate(w, "d1", "1.2.0-dev.1")
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.2.0-dev.1" {
		t.Fatalf("pinned: serving %+v\n%s", sv, w.logText())
	}
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.2.0-dev.1" {
		t.Fatalf("pinned, next wake: serving %+v\n%s", sv, w.logText())
	}
	w.request("e1", "pin-end", nil, nil)
	w.runOnce()
	if sv := w.serving(); sv == nil || sv.version != "1.1.0" {
		t.Fatalf("pin ended: serving %+v\n%s", sv, w.logText())
	}
}

// an unreadable environment store may be production's, so a dev request is refused.
func TestDevRequestRefusedWithAnUnreadableEnvironment(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	p := filepath.Join(t.TempDir(), "mate-1.0.1-dev.1-linux-amd64.tgz")
	os.WriteFile(p, []byte("x"), 0o644)
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p, "version": "1.0.1-dev.1"}}})
	w.runner = w.newRunner()
	w.runner.Cfg.Origin, w.runner.Cfg.OriginErr = "", errors.New("test: store unreadable")
	if err := w.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := w.state()
	if len(s.Requests) != 1 || s.Requests[0].Result != "failed" || !strings.Contains(s.Requests[0].Outcome["dev"].Why, "unreadable environment") || w.serving().version != "1.0.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", s.Requests, w.serving(), w.logText())
	}
}

// a dev push under the committed version never replaces the committed files.
func TestDevPushOfTheCommittedVersionIsRefused(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.1-dev.1", "9.0.0", true)
	w.hq.err = errors.New("down")
	p := filepath.Join(t.TempDir(), "mate-1.0.1-dev.1-linux-amd64.tgz")
	os.WriteFile(p, []byte("y"), 0o644)
	w.pinned()
	w.request("d1", "dev", nil, map[string]any{"artifacts": map[string]any{"mate": map[string]string{"path": p}}})
	w.runOnce()
	s := w.state()
	s.Requests = withoutPins(s.Requests)
	if len(s.Requests) != 1 || s.Requests[0].Outcome["mate"].State != "failed" || !strings.Contains(s.Requests[0].Outcome["mate"].Why, "committed version") {
		t.Fatalf("receipt %+v\n%s", s.Requests, w.logText())
	}
}

// the worker runs on an imported zcp (the crossing zcp, which has the work verb).
func TestWorkerRunsOnAnImportedZcp(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	dir := filepath.Join(w.dir, "versions", "zcp", "9.0.1")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "zcp"), []byte("bin"), 0o755)
	os.WriteFile(filepath.Join(dir, ImportedMark), []byte("zcp-updater\n"), 0o644)
	rec := w.rec()
	rec.Committed["zcp"] = record.Version{Version: "9.0.1"}
	(record.Store{Dir: w.dir}).Save(rec)
	w.hq.err = errors.New("down")
	w.runOnce()
	if st, _ := w.sd.State(t.Context(), WorkUnit); st.Active != "active" {
		t.Fatalf("worker %+v\n%s", st, w.logText())
	}
}
