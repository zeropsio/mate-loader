package run

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/systemd"
)

// today's updater layout: an npm prefix per Mate version, a zcp binary per version
func (w *world) legacyStore(mate, zcp string) (matePath, zcpPath, zcpSum string) {
	return w.legacyStoreC(mate, zcp, 1)
}

func (w *world) legacyStoreC(mate, zcp string, contract int) (matePath, zcpPath, zcpSum string) {
	extra := ""
	if contract > 0 {
		extra = fmt.Sprintf(`,"mate":{"contract":%d}`, contract)
	}
	home := filepath.Join(filepath.Dir(w.dir), "home")
	matePath = filepath.Join(home, "mate", "versions", mate)
	pkg := filepath.Join(matePath, "node_modules", "zerops-mate")
	os.MkdirAll(filepath.Join(pkg, "dist"), 0o755)
	os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"name":"zerops-mate","version":"`+mate+`","bin":{"mate":"./dist/bin.mjs"}`+extra+`}`), 0o644)
	os.WriteFile(filepath.Join(pkg, "dist", "bin.mjs"), []byte("#!/usr/bin/env node\n"), 0o755)
	os.MkdirAll(filepath.Join(matePath, "node_modules", "hoisted-dep"), 0o755) // npm hoists dependencies beside the package
	os.WriteFile(filepath.Join(matePath, "node_modules", "hoisted-dep", "index.js"), []byte("module.exports = 1\n"), 0o644)
	os.MkdirAll(filepath.Join(matePath, "node_modules", ".bin"), 0o755)
	os.Symlink("../zerops-mate/dist/bin.mjs", filepath.Join(matePath, "node_modules", ".bin", "mate"))
	zcpPath = filepath.Join(home, "zcp", "versions", zcp, "zcp")
	os.MkdirAll(filepath.Dir(zcpPath), 0o755)
	body := []byte("#!/bin/sh\necho " + zcp + "\n")
	os.WriteFile(zcpPath, body, 0o755)
	s := sha256.Sum256(body)
	return matePath, zcpPath, hex.EncodeToString(s[:])
}

func (w *world) writeImport(v map[string]any) {
	os.MkdirAll(w.dir, 0o755)
	b, _ := json.Marshal(v)
	os.WriteFile(filepath.Join(w.dir, "import.json"), b, 0o644)
}

func (w *world) offlineRun() {
	w.t.Helper()
	w.runner = w.newRunner()
	w.runner.Cfg.Origin, w.runner.Cfg.OriginErr = "", fmt.Errorf("test: offline")
	if err := w.runner.Run(context.Background()); err != nil {
		w.t.Fatalf("run: %v\nlogs: %s", err, strings.Join(w.logs, "\n"))
	}
}

func crossing(w *world, zcpSum string) { crossingC(w, zcpSum, 1, "hold", true) }

func crossingC(w *world, zcpSum string, contract int, policy string, pinned bool) {
	var pin any
	if pinned {
		pin = map[string]any{"reason": "dev build", "until": time.Now().Add(time.Hour).UTC()}
	}
	mp, zp, sum := w.legacyStoreC("0.16.700", "9.427.0", contract)
	if zcpSum == "" {
		zcpSum = sum
	}
	w.writeImport(map[string]any{"schema": 1, "from": "zcp-updater",
		"committed": map[string]any{
			"mate": map[string]string{"version": "0.16.700", "sha256": "npm", "path": mp},
			"zcp":  map[string]string{"version": "9.427.0", "sha256": zcpSum, "path": zp}},
		"failed":   []map[string]any{{"component": "mate", "version": "0.16.701", "class": "bad-artifact", "why": "migrations", "at": time.Now().UTC()}},
		"pin":      pin,
		"requests": []map[string]any{{"id": "r-imp", "kind": "restart"}},
		"policy":   map[string]any{"state": policy, "revision": 3}})
}

func TestCrossingImportsAndTakesThePort(t *testing.T) {
	w := newWorld(t)
	crossing(w, "")
	w.legacy = "idle"
	w.sd.SetState(LegacyUnit, systemd.State{Active: "active", MainPID: 50})
	w.offlineRun()

	if _, err := os.Stat(filepath.Join(w.dir, "import.json")); !os.IsNotExist(err) {
		t.Fatal("import.json not removed")
	}
	rec := w.rec()
	if rec.Committed["mate"].Version != "0.16.700" || rec.Committed["zcp"].Version != "9.427.0" {
		t.Fatalf("committed %v", rec.Committed)
	}
	if _, ok := rec.Failed["mate@0.16.701"]; !ok {
		t.Fatalf("failed mark not imported: %v", rec.Failed)
	}
	if rec.Pin == nil || rec.Pin.Reason != "dev build" {
		t.Fatalf("pin %v", rec.Pin)
	}
	if rec.Policy.State != "hold" || rec.Policy.Revision != 3 || w.runner.policy() != "hold" {
		t.Fatalf("policy %+v", rec.Policy)
	}
	for _, f := range []string{"versions/mate/0.16.700/package/package.json", "versions/mate/0.16.700/package/dist/bin.mjs", "versions/mate/0.16.700/.imported", "versions/zcp/9.427.0/zcp"} {
		if _, err := os.Stat(filepath.Join(w.dir, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if st, _ := w.sd.State(context.Background(), LegacyUnit); st.Active == "active" || !called(w, "stop "+LegacyUnit) {
		t.Fatalf("legacy unit not stopped: %v", w.sd.Calls)
	}
	if p := w.serving(); p == nil || p.version != "0.16.700" || p.id == "" {
		t.Fatalf("serving %+v; logs %v", p, w.logs)
	}
	if target, _ := os.Readlink(w.runner.Cfg.ZcpLink); !strings.HasSuffix(target, "versions/zcp/9.427.0/zcp") {
		t.Fatalf("zcp link %q", target)
	}
	// the imported request was taken in (and settled as a restart of the serving Mate)
	found := false
	for _, rc := range rec.Receipts {
		found = found || rc.ID == "r-imp"
	}
	for _, q := range rec.Requests {
		found = found || q.ID == "r-imp"
	}
	if !found {
		t.Fatalf("imported request lost: %+v %+v", rec.Requests, rec.Receipts)
	}

	// a second run is the same container: nothing re-imported, the Mate still serves
	before := w.serving().pid
	w.offlineRun()
	if p := w.serving(); p == nil || p.pid != before && p.version != "0.16.700" {
		t.Fatalf("second run: %+v", p)
	}
}

func TestCrossingWaitsForBusyServer(t *testing.T) {
	w := newWorld(t)
	crossing(w, "")
	w.legacy = "busy"
	w.sd.SetState(LegacyUnit, systemd.State{Active: "active", MainPID: 50})
	w.offlineRun()
	if called(w, "stop "+LegacyUnit) || w.serving() != nil {
		t.Fatalf("busy legacy server was stopped or a slot started: %v", w.sd.Calls)
	}
	// the crossing's busy wait has the one shape zcp mate force reads
	if s := w.state(); s.Waiting["mate"] != BusyPrefix+"a turn is running" {
		t.Fatalf("waiting %v", s.Waiting)
	}
	// it turns idle: the next run takes the port
	w.legacy = "idle"
	w.offlineRun()
	if p := w.serving(); p == nil || p.version != "0.16.700" {
		t.Fatalf("after idle: %+v %v", p, w.logs)
	}
}

func TestImportRefusesWrongZcpSum(t *testing.T) {
	w := newWorld(t)
	crossing(w, strings.Repeat("0", 64))
	w.offlineRun()
	rec := w.rec()
	if _, ok := rec.Committed["zcp"]; ok {
		t.Fatalf("zcp with a wrong sum imported: %v", rec.Committed)
	}
	if rec.Committed["mate"].Version != "0.16.700" || w.serving() == nil {
		t.Fatalf("mate not imported or not serving: %v %v", rec.Committed, w.logs)
	}
}

func called(w *world, c string) bool {
	for _, x := range w.sd.Called() {
		if x == c {
			return true
		}
	}
	return false
}

// a Mate from before the loader cannot start in a slot: today's server keeps the port until a loader
// Mate is staged, then the port goes to it directly
func TestCrossingFromPreLoaderMate(t *testing.T) {
	w := newWorld(t)
	crossingC(w, "", 0, "auto", false)
	w.legacy = "idle"
	w.sd.SetState(LegacyUnit, systemd.State{Active: "active", MainPID: 50})
	w.offlineRun()
	if called(w, "stop "+LegacyUnit) || w.serving() != nil {
		t.Fatalf("offline: today's server was stopped or a pre-loader Mate started: %v %v", w.sd.Called(), w.logs)
	}
	if s := w.state(); !strings.Contains(s.Waiting["mate"], "crossing") {
		t.Fatalf("waiting %v", s.Waiting)
	}
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "0.17.0", nil)})
	w.runOnce()
	if !called(w, "stop "+LegacyUnit) {
		t.Fatalf("legacy not stopped: %v", w.logs)
	}
	if p := w.serving(); p == nil || p.version != "0.17.0" || !p.committed {
		t.Fatalf("serving %+v; logs %v", p, w.logs)
	}
	if r := w.rec(); r.Committed["mate"].Version != "0.17.0" || r.Previous["mate"].Version != "0.16.700" {
		t.Fatalf("%+v", r.Committed)
	}
	// later runs never try the pre-loader Mate
	w.offlineRun()
	if p := w.serving(); p == nil || p.version != "0.17.0" {
		t.Fatalf("after: %+v", p)
	}
}

// zcp's import on a test environment carried "at":"" (an undated rollback mark): the fold must take what parses,
// date the mark itself and not keep the whole file back forever
func TestImportUndatedMarkFolds(t *testing.T) {
	w := newWorld(t)
	mp, zp, sum := w.legacyStore("0.16.700", "9.427.0")
	w.writeImport(map[string]any{"schema": 1, "from": "zcp-updater",
		"committed": map[string]any{
			"mate": map[string]string{"version": "0.16.700", "sha256": "npm", "path": mp},
			"zcp":  map[string]string{"version": "9.427.0", "sha256": sum, "path": zp}},
		"failed": []map[string]any{{"component": "mate", "version": "0.16.701", "class": "", "why": "rolled back", "at": ""}},
		"pin":    map[string]any{"reason": "x", "until": ""}})
	w.offlineRun()
	rec := w.rec()
	if rec.Committed["mate"].Version != "0.16.700" || rec.Committed["zcp"].Version != "9.427.0" {
		t.Fatalf("not folded: %v; logs %v", rec.Committed, w.logs)
	}
	m, ok := rec.Failed["mate@0.16.701"]
	if !ok || m.At.IsZero() || m.Class != ClassBad {
		t.Fatalf("mark %+v %v", m, ok)
	}
	if rec.Pin != nil {
		t.Fatalf("unreadable pin kept: %+v", rec.Pin)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "import.json")); err == nil {
		t.Fatalf("import.json kept")
	}
}

// F13: an npm-installed Mate keeps its hoisted dependencies: they go to package/node_modules, where
// Node's resolution from the package finds them first.
func TestImportKeepsHoistedDependencies(t *testing.T) {
	w := newWorld(t)
	crossing(w, "")
	w.offlineRun()
	dep := filepath.Join(w.dir, "versions", "mate", "0.16.700", "package", "node_modules", "hoisted-dep", "index.js")
	if _, err := os.Stat(dep); err != nil {
		t.Fatalf("hoisted dependency not imported: %v\n%s", err, w.logText())
	}
}

// a zcp that does not answer its capabilities leaves the import repeatable (import.json
// kept, zcp not committed with a mark that names none), while the imported Mate serves.
func TestImportKeptWhenCapabilitiesFail(t *testing.T) {
	w := newWorld(t)
	crossing(w, "")
	w.runner = w.newRunner()
	w.runner.Cfg.Origin, w.runner.Cfg.OriginErr = "", fmt.Errorf("test: offline")
	w.runner.Capabilities = func(string) ([]string, error) { return nil, errors.New("test: no answer") }
	if err := w.runner.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := w.rec()
	if _, ok := rec.Committed["zcp"]; ok {
		t.Fatalf("zcp imported without its capabilities: %v", rec.Committed)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "import.json")); err != nil {
		t.Fatalf("import.json not kept: %v", err)
	}
	if rec.Committed["mate"].Version != "0.16.700" || w.serving() == nil {
		t.Fatalf("mate not imported or not serving: %v %v", rec.Committed, w.logs)
	}
}

// an import.json that does not read is an incomplete import: the run ends after local
// first, nothing is born or discovered over it, and the next run reads it again.
func TestImportUnreadableEndsTheRun(t *testing.T) {
	w := newWorld(t)
	crossing(w, "")
	p := filepath.Join(w.dir, "import.json")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
	w.offlineRun()
	if !strings.Contains(w.logText(), "import incomplete") || len(w.rec().Committed) != 0 {
		t.Fatalf("committed %v\n%s", w.rec().Committed, w.logText())
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("import.json not kept: %v", err)
	}
}

// a request the import cannot put in the inbox keeps import.json for the next run.
func TestImportInboxCopyFailureKeepsTheImport(t *testing.T) {
	w := newWorld(t)
	crossing(w, "")
	inbox := filepath.Join(w.dir, "inbox")
	if err := os.RemoveAll(inbox); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inbox, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.offlineRun()
	if _, err := os.Stat(filepath.Join(w.dir, "import.json")); err != nil {
		t.Fatalf("import.json not kept: %v\n%s", err, w.logText())
	}
	if !strings.Contains(w.logText(), "import incomplete") {
		t.Fatalf("the run went on over a lost request\n%s", w.logText())
	}
}
