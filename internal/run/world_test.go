package run

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/gate"
	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/server"
	"github.com/zeropsio/mate-loader/internal/systemd"
)

// world plays systemd, the slot processes behind the gate, the server's loopback protocol, the
// worker, HQ and the stage, so the orchestrator runs unchanged against it.
type world struct {
	smokeMate []string // the Mate version each zcp smoke was given
	t         *testing.T
	dir, run  string
	sd        *systemd.Fake
	srv       *httptest.Server

	mu      sync.Mutex
	cur     *proc
	procs   map[int]*proc
	nextPid int
	boots   int
	bootID  string

	wrongVersion map[string]string
	neverReady   map[string]bool // version: the unit stays activating (no 'R' on fd 5)
	noPrepare    map[string]bool
	workFail     map[string]bool
	busy         bool
	refuseExit   bool
	hangExit     bool // the old server answers its exit but its process stays
	// cutExit: the old server's answer to its exit never arrives, the line broken: "gone" it latched
	// the exit and its process ends (a Mate that ends before its answer left), "stays" it serves on
	// without latching, "silent" its process stays and nothing on the port answers any more.
	cutExit    string
	smokeErr   error  // what zcp's private smoke answers
	legacy     string // today's server on the port: "idle", "busy", "" none
	commits    []string
	abandons   []string
	failCommit map[string]bool  // version: a candidate's commit answers 500 (a committed one is open at go)
	drains     []map[string]any // the drain bodies the serving Mate was sent

	stage  *fakeStage
	hq     *fakeHQ
	runner *Runner
	logs   []string
}

type proc struct {
	slot, id, kind, version, boot string
	pid                           int
	committed, gone               bool
	exit                          string
}

func newWorld(t *testing.T) *world {
	d, err := os.MkdirTemp("/tmp", "lw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	w := &world{t: t, dir: filepath.Join(d, "lib"), run: filepath.Join(d, "run"), procs: map[int]*proc{}, nextPid: 100, bootID: "boot0000aaaa",
		wrongVersion: map[string]string{}, neverReady: map[string]bool{}, noPrepare: map[string]bool{}, workFail: map[string]bool{}}
	w.sd = &systemd.Fake{OnStart: w.onStart}
	w.srv = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.srv.Close)
	w.stage = &fakeStage{w: w, staged: map[string]Staged{}, fail: map[string]error{}}
	w.hq = &fakeHQ{}
	w.runner = w.newRunner()
	return w
}

func (w *world) newRunner() *Runner {
	return &Runner{
		Cfg: Config{Dir: w.dir, RunDir: w.run, ZcpLink: filepath.Join(w.dir, "bin", "zcp"), UnitDir: filepath.Join(w.dir, "units"), Project: "p1", Service: "s1",
			Origin: "https://hq.test", Key: "key", KeyGen: "k1", OS: "linux", Arch: "amd64"},
		Store: record.Store{Dir: w.dir}, SD: w.sd, Server: server.Client{Base: w.srv.URL, HTTP: &http.Client{Timeout: time.Second}},
		Stage: w.stage, HQ: w.hq,
		BootID:   func() string { w.mu.Lock(); defer w.mu.Unlock(); return w.bootID },
		PidAlive: w.alive,
		Smoke: func(_ context.Context, _, mate string) error {
			w.mu.Lock()
			w.smokeMate = append(w.smokeMate, mate)
			err := w.smokeErr
			w.mu.Unlock()
			return err
		},
		Log: func(f string, a ...any) { w.mu.Lock(); w.logs = append(w.logs, fmt.Sprintf(f, a...)); w.mu.Unlock() },
		T: Timeouts{Prepared: 3 * time.Second, Start: 2 * time.Second, Judge: 3 * time.Second, OldExit: 500 * time.Millisecond, ZcpReady: 2 * time.Second,
			Smoke: time.Second, Ask: time.Second, Drain: time.Second, Guard: 50 * time.Millisecond},
	}
}

func (w *world) alive(pid int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	p, ok := w.procs[pid]
	return ok && !p.gone
}

// end makes a process gone and its unit inactive.
func (w *world) end(p *proc, state string) {
	w.mu.Lock()
	p.gone = true
	if w.cur == p {
		w.cur = nil
	}
	w.mu.Unlock()
	w.sd.SetState(SlotUnit(p.slot), systemd.State{Active: state})
}

func (w *world) onStart(unit string) {
	if unit == WorkUnit {
		t, _ := os.Readlink(filepath.Join(w.dir, "zcp-work"))
		v := filepath.Base(filepath.Dir(t))
		w.mu.Lock()
		fail := w.workFail[v]
		w.nextPid++
		pid := w.nextPid
		w.mu.Unlock()
		if fail {
			w.sd.SetState(unit, systemd.State{Active: "failed"})
		} else {
			w.sd.SetState(unit, systemd.State{Active: "active", MainPID: pid})
		}
		return
	}
	slot := strings.TrimSuffix(strings.TrimPrefix(unit, "mate-server@"), ".service")
	b, err := os.ReadFile(filepath.Join(w.run, "slot-"+slot))
	if err != nil {
		w.sd.SetState(unit, systemd.State{Active: "failed"})
		return
	}
	f := strings.Fields(string(b))
	ver := filepath.Base(f[1])
	w.mu.Lock()
	w.nextPid++
	w.boots++
	p := &proc{slot: slot, version: ver, pid: w.nextPid, boot: fmt.Sprintf("srv%d", w.boots)}
	w.procs[p.pid] = p
	noPrep := w.noPrepare[ver]
	w.mu.Unlock()
	w.sd.SetState(unit, systemd.State{Active: "activating", MainPID: p.pid}) // Type=notify: active only at READY
	conn, o, ok, err := gate.Dial(filepath.Join(w.run, "gate.sock"), slot, p.pid)
	if !ok || err != nil || o.ID != f[0] {
		w.end(p, "inactive")
		return
	}
	p.id, p.kind = o.ID, o.Kind
	if noPrep {
		conn.Close()
		w.end(p, "failed")
		return
	}
	fmt.Fprintf(conn, "prepared %s\n", o.ID)
	line, err := bufio.NewReader(conn).ReadString('\n')
	conn.Close()
	if err != nil || strings.TrimSpace(line) != "go "+o.ID {
		w.end(p, "inactive") // EOF: exit 0 touching nothing
		return
	}
	w.mu.Lock()
	p.committed = o.Kind == gate.Committed
	w.cur = p
	never := w.neverReady[ver]
	w.mu.Unlock()
	if !never { // migrations done: 'R' on fd 5, gate-exec sends READY=1
		w.sd.SetState(unit, systemd.State{Active: "active", MainPID: p.pid})
	}
}

// cut breaks the line under an answer not yet written: the asker reads a reset, no status.
func cut(rw http.ResponseWriter) {
	if hj, ok := rw.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			conn.Close()
		}
	}
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	if w.cutExit == "silent" && r.URL.Path == "/api/mate/update/readiness" {
		w.mu.Lock()
		p := w.cur
		w.mu.Unlock()
		if p != nil && p.exit == "" && p.kind != gate.Candidate {
			cut(rw)
			return
		}
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.mu.Lock()
	p := w.cur
	w.mu.Unlock()
	if p != nil {
		if st, _ := w.sd.State(context.Background(), SlotUnit(p.slot)); st.Active != "active" && st.Active != "activating" {
			p = nil // the real server answers on fd 3 before its READY
		}
	}
	if p == nil && w.legacy != "" && r.URL.Path == "/api/mate/update/drain" {
		if st, _ := w.sd.State(context.Background(), LegacyUnit); st.Active == "active" {
			if d, _ := body["deadlineMs"].(float64); d != 600000 { // z3's DrainInput: a literal, else a bare 400
				rw.WriteHeader(400)
				return
			}
			rw.WriteHeader(200)
			ans := map[string]any{"protocol": 1, "drained": w.legacy == "idle", "bootId": "old", "version": body["version"], "deadlineMs": body["deadlineMs"]}
			if w.legacy == "busy" {
				ans["blockers"] = []string{"a turn is running"}
			}
			json.NewEncoder(rw).Encode(ans)
			return
		}
	}
	if p == nil && w.legacy != "" && r.URL.Path == "/api/mate/update/cancel" {
		rw.WriteHeader(200)
		return
	}
	if p == nil {
		http.Error(rw, "connection refused", 502)
		return
	}
	reply := func(code int, v any) { rw.WriteHeader(code); json.NewEncoder(rw).Encode(v) }
	w.mu.Lock()
	defer w.mu.Unlock()
	switch r.URL.Path {
	case "/api/mate/update/readiness":
		v := p.version
		if wv, ok := w.wrongVersion[v]; ok {
			v = wv
		}
		phase := "candidate"
		if p.committed {
			phase = "committed"
		}
		var exit any
		if p.exit != "" {
			exit = map[string]string{"attempt": p.exit}
		}
		reply(200, map[string]any{"protocol": 2, "loader": 3, "version": v, "bootId": p.boot, "phase": phase, "attempt": p.id, "ready": !w.busy, "exit": exit})
	case "/api/mate/update/drain":
		w.drains = append(w.drains, body)
		if d, _ := body["deadlineMs"].(float64); d != 600000 || body["version"] == nil { // z3's DrainInput
			rw.WriteHeader(400)
			return
		}
		if w.busy {
			reply(200, map[string]any{"protocol": 1, "drained": false, "bootId": p.boot, "blockers": []string{"a turn is running"}})
			return
		}
		reply(200, map[string]any{"protocol": 1, "drained": true, "bootId": p.boot})
	case "/api/mate/update/cancel":
		reply(200, map[string]any{"reopened": true})
	case "/api/mate/update/exit":
		if w.cutExit != "" {
			if w.cutExit == "gone" {
				p.exit = fmt.Sprint(body["attempt"])
				go func() { time.Sleep(20 * time.Millisecond); w.end(p, "inactive") }()
			}
			cut(rw)
			return
		}
		if w.refuseExit || body["bootId"] != p.boot {
			reply(409, map[string]any{"why": "boot"})
			return
		}
		p.exit = fmt.Sprint(body["attempt"])
		if !w.hangExit {
			go func() { time.Sleep(20 * time.Millisecond); w.end(p, "inactive") }()
		}
		reply(200, map[string]any{"exiting": true})
	case "/api/mate/update/commit":
		if w.failCommit[p.version] && p.kind == gate.Candidate {
			reply(500, map[string]any{"why": "commit mark not written"})
			return
		}
		if body["attempt"] != p.id {
			reply(409, map[string]any{"why": "attempt"})
			return
		}
		p.committed = true
		w.commits = append(w.commits, p.id)
		reply(200, map[string]any{"committed": true})
	case "/api/mate/update/abandon":
		if body["attempt"] != p.id || p.committed {
			reply(409, map[string]any{"why": "attempt"})
			return
		}
		w.abandons = append(w.abandons, p.id)
		go func() { time.Sleep(20 * time.Millisecond); w.end(p, "inactive") }()
		reply(200, map[string]any{"abandoned": true})
	default:
		reply(404, nil)
	}
}

// offer is HQ's offer of comp@v: its release.json and the asset's URL.
func (w *world) offer(comp, v string, floors map[string]string) Offer {
	return Offer{Release: w.releaseJSON(comp, v, floors, "stable"), URLs: []string{"https://bucket.test/" + comp + "/" + v}}
}

func (w *world) releaseJSON(comp, v string, floors map[string]string, channel string) json.RawMessage {
	r := release.Release{Schema: 1, Repository: repoOf(comp), Component: comp, Version: v, Channel: channel, Protocol: 1, Floors: floors,
		Assets: []release.Asset{{Name: comp + ".tgz", OS: "linux", Arch: "amd64", Size: 10, SHA256: strings.Repeat("ab", 32)}}}
	b, err := json.Marshal(r)
	if err != nil {
		w.t.Fatal(err)
	}
	return b
}

// installed stages and commits a pair as if a past run did, with the Mate serving in slot a.
func (w *world) installed(mate, zcp string, serving bool) {
	rec := record.New()
	for comp, v := range map[string]string{"mate": mate, "zcp": zcp} {
		s, err := w.stage.Stage(context.Background(), comp, w.offer(comp, v, nil), release.Expect{Component: comp})
		if err != nil {
			w.t.Fatal(err)
		}
		rec.Committed[comp] = record.Version{Version: v, SHA256: s.Manifest.SHA256}
	}
	rec.Claimed = false
	if err := (record.Store{Dir: w.dir}).Save(rec); err != nil {
		w.t.Fatal(err)
	}
	w.stage.calls = nil
	if serving {
		w.runner.Cfg.Origin, w.runner.Cfg.OriginErr = "", fmt.Errorf("test: offline")
		if err := w.runner.Run(context.Background()); err != nil {
			w.t.Fatal(err)
		}
		w.runner = w.newRunner()
		if w.serving() == nil {
			w.t.Fatalf("installed: nothing serves; logs %v", w.logs)
		}
	}
}

func (w *world) serving() *proc {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cur
}

func (w *world) rec() *record.Record {
	r, err := (record.Store{Dir: w.dir}).Load()
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func (w *world) state() State {
	var s State
	b, err := os.ReadFile(filepath.Join(w.dir, "state.json"))
	if err != nil {
		w.t.Fatal(err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *world) runOnce() {
	w.t.Helper()
	w.runner = w.newRunner()
	if err := w.runner.Run(context.Background()); err != nil {
		w.t.Fatalf("run: %v\nlogs: %s", err, strings.Join(w.logs, "\n"))
	}
}

// pinned writes a pin request that arrives ahead of the next one (a dev request needs an active pin).
func (w *world) pinned() {
	id := fmt.Sprintf("pin-%d", time.Now().UnixNano())
	w.request(id, "pin", nil, map[string]any{"reason": "bench"})
	past := time.Now().Add(-time.Second)
	os.Chtimes(filepath.Join(w.dir, "inbox", id+".json"), past, past)
}

func (w *world) request(id, kind string, targets any, extra map[string]any) {
	m := map[string]any{"id": id, "kind": kind}
	if targets != nil {
		m["targets"] = targets
	}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	os.MkdirAll(filepath.Join(w.dir, "inbox"), 0o755)
	os.WriteFile(filepath.Join(w.dir, "inbox", id+".json"), b, 0o644)
}

type fakeStage struct {
	pruned  map[string][]string // the last Prune's keep
	w       *world
	mu      sync.Mutex
	staged  map[string]Staged
	fail    map[string]error
	delay   time.Duration
	calls   []string
	urls    map[string][]string // comp@version -> the offer's URLs as staged
	onStage func()              // runs as a download begins (a policy change mid-download)
}

func (s *fakeStage) Stage(ctx context.Context, comp string, o Offer, want release.Expect) (Staged, error) {
	m, err := release.Check(o.Release, want)
	if err != nil {
		return Staged{}, &ClassedError{ClassBad, err}
	}
	if s.onStage != nil {
		s.onStage()
	}
	s.mu.Lock()
	s.calls = append(s.calls, comp+"@"+m.Version)
	if s.urls == nil {
		s.urls = map[string][]string{}
	}
	s.urls[comp+"@"+m.Version] = o.URLs
	err = s.fail[comp+"@"+m.Version]
	d := s.delay
	s.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
	if err != nil {
		return Staged{}, err
	}
	dir := filepath.Join(s.w.dir, "versions", comp, m.Version)
	os.MkdirAll(dir, 0o755)
	if comp == "zcp" {
		os.WriteFile(filepath.Join(dir, "zcp"), []byte("#!/bin/sh\n"), 0o755)
	}
	if comp == "mate" {
		os.MkdirAll(filepath.Join(dir, "package"), 0o755)
		os.WriteFile(filepath.Join(dir, "package", "package.json"), []byte(`{"version":"`+m.Version+`","mate":{"contract":1}}`), 0o644)
	}
	st := Staged{Manifest: m, Dir: dir}
	s.mu.Lock()
	s.staged[comp+"@"+m.Version] = st
	s.mu.Unlock()
	return st, nil
}

func (s *fakeStage) Has(comp, v string) (Staged, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.staged[comp+"@"+v]
	if !ok {
		dir := filepath.Join(s.w.dir, "versions", comp, v)
		if _, err := os.Stat(filepath.Join(dir, ImportedMark)); err == nil {
			return Staged{Manifest: release.Manifest{Component: comp, Version: v}, Dir: dir, Imported: true}, true
		}
	}
	return st, ok
}

func (s *fakeStage) StageLocal(ctx context.Context, comp, path, named string) (Staged, error) {
	v := strings.TrimPrefix(filepath.Base(path), comp+"-")
	if named != "" {
		v = named
	}
	if _, err := os.Stat(path); err != nil {
		return Staged{}, &ClassedError{ClassTransient, err}
	}
	rel := s.w.releaseJSON(comp, v, nil, "dev")
	return s.Stage(ctx, comp, Offer{Release: rel}, release.Expect{Component: comp, Repository: "zeropsio/" + comp, OS: "linux", Arch: "amd64", AllowDev: true})
}
func (s *fakeStage) Prune(keep map[string][]string) error { s.pruned = keep; return nil }

type fakeHQ struct {
	mu    sync.Mutex
	ans   Answer
	err   error
	asked int
	body  AskBody  // the last ask's body
	then  []Answer // answers for the next asks, in order, before ans
}

func (h *fakeHQ) Ask(ctx context.Context, origin, key string, body AskBody) (Answer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked++
	h.body = body
	if len(h.then) > 0 {
		a := h.then[0]
		h.then = h.then[1:]
		return a, nil
	}
	return h.ans, h.err
}

func (w *world) hqOffers(policy string, offers map[string]Offer) {
	w.hq.mu.Lock()
	defer w.hq.mu.Unlock()
	w.hq.err = nil
	w.hq.ans = Answer{Policy: AskPolicy{State: policy, Org: "o1", Revision: 1}, Components: offers}
}
