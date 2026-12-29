package run

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
)

// inboxReq is C4's file; targets is an object (component -> version, "" = newest offered).
type inboxReq struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`
	Targets json.RawMessage   `json:"targets"`
	Dev     map[string]string `json:"dev"` // before revision 7: component -> path
	// Artifacts is C4 revision 7's dev grammar: component -> {path, version}.
	Artifacts map[string]struct {
		Path    string `json:"path"`
		Version string `json:"version"`
	} `json:"artifacts"`
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

var kinds = map[string]bool{"update": true, "restart": true, "dev": true, "pin": true, "pin-end": true, "hold-local": true, "release-local": true,
	"off": true, "on": true, "wake": true}

// parseTargets reads C4's targets object; versions are normalised once here (a leading v is
// dropped), so failure keys, offers and receipts compare one form. A list or any other shape is an
// error (revision 7: one grammar).
func parseTargets(raw json.RawMessage) (map[string]string, error) {
	out := map[string]string{}
	if len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("targets must be an object of component to version")
	}
	for k, v := range m {
		out[k] = normVersion(v)
	}
	return out, nil
}

func normVersion(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 1 && (v[0] == 'v' || v[0] == 'V') && v[1] >= '0' && v[1] <= '9' {
		return v[1:]
	}
	return v
}

func (r *Runner) known(id string) bool {
	for _, q := range r.rec.Requests {
		if q.ID == id {
			return true
		}
	}
	for _, rc := range r.rec.Receipts {
		if rc.ID == id {
			return true
		}
	}
	return false
}

// intake moves inbox files into the record; a file is removed only after the record holds it. An
// unreadable file, an unknown kind or a bad shape gets a failed receipt (its id, or the file's name),
// never a silent drop (revision 7 D9); a duplicate is dropped.
func (r *Runner) intake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir := filepath.Join(r.Cfg.Dir, "inbox")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	// arrival order: a writer renames a file it has just written, so its mtime is when it arrived (ids
	// are random uuids, and a pin then a pin-end must leave no pin); the name breaks a tie
	mtime := map[string]time.Time{}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil {
			mtime[e.Name()] = fi.ModTime()
		}
	}
	sort.SliceStable(ents, func(i, j int) bool {
		a, b := mtime[ents[i].Name()], mtime[ents[j].Name()]
		if !a.Equal(b) {
			return a.Before(b)
		}
		return ents[i].Name() < ents[j].Name()
	})
	var take []string
	now := r.now()
	// the pin as the requests before this one leave it: a pin then a dev request in one batch is pinned
	pin := r.rec.Pin
	offer := r.offerNow()
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, ".") && !e.IsDir() && now.Sub(mtime[name]) > 10*time.Minute {
			// a writer's temp file left by a kill before its rename keeps the inbox not empty, so the path
			// unit would wake a run after every run (review 12-13)
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(dir, name)
		b, err := os.ReadFile(p)
		var in inboxReq
		refuse := ""
		switch {
		case err != nil:
			refuse = "unreadable: " + err.Error()
		case json.Unmarshal(b, &in) != nil:
			refuse = "not a C4 request (bad JSON)"
		case !kinds[in.Kind]:
			refuse = "unknown kind " + strconv.Quote(in.Kind)
		}
		if in.ID == "" {
			in.ID = strings.TrimSuffix(name, ".json")
		}
		if r.known(in.ID) {
			_ = os.Remove(p)
			continue
		}
		targets, terr := parseTargets(in.Targets)
		if refuse == "" && terr != nil {
			refuse = terr.Error()
		}
		if refuse != "" {
			r.logf("inbox: %s refused: %s", name, refuse)
			rc := r.rec.Receipt(in.ID, in.Kind, now)
			rc.Done = true
			rc.Outcomes["request"] = record.Outcome{State: "failed", Why: refuse, At: now}
			take = append(take, p)
			continue
		}
		q := record.Request{ID: in.ID, Kind: in.Kind, Targets: targets, Dev: in.Dev, At: now, Reason: in.Reason, Until: in.Until}
		switch q.Kind {
		case "update":
			// the named version, else the offer known now, which each discovery decides again until the
			// update starts (executeRequests)
			if r.Cfg.OriginErr != nil {
				// the origin does not read: admission waits undecided, and the first run that reads it
				// decides (refuseStale), never refused as stale for an origin it was never admitted for
				break
			}
			q.Decision = &record.Decision{Origin: r.Cfg.Origin}
			for comp, v := range q.Targets {
				q.Decide(comp, cmp.Or(v, offer[comp]))
			}
		case "pin-end":
			pin = nil
		case "hold-local":
			if q.Until.IsZero() || q.Until.Sub(now) > 30*time.Minute {
				q.Until = now.Add(30 * time.Minute)
			}
		case "pin":
			if q.Until.IsZero() {
				q.Until = now.Add(24 * time.Hour)
			}
			if q.Until.Sub(now) > 7*24*time.Hour {
				q.Until = now.Add(7 * 24 * time.Hour)
			}
			pin = &record.Pin{Reason: q.Reason, Until: q.Until}
		case "dev":
			why := ""
			if q.Dev == nil {
				q.Dev = map[string]string{}
			}
			for comp, a := range in.Artifacts {
				q.Dev[comp] = a.Path
				if v := normVersion(a.Version); v != "" {
					if q.DevVersion == nil {
						q.DevVersion = map[string]string{}
					}
					q.DevVersion[comp] = v
				}
			}
			q.Decision = &record.Decision{Origin: r.Cfg.Origin}
			if pin.Active(now) {
				p := *pin
				q.Decision.Pin = &p
			}
			for comp, path := range q.Dev {
				if !slices.Contains(Components, comp) {
					why = "dev: unknown component " + strconv.Quote(comp)
				}
				q.Targets[comp] = DevName(comp, path, q.DevVersion[comp])
				q.Decide(comp, q.Targets[comp])
			}
			switch {
			case r.Cfg.Production || r.Cfg.OriginErr != nil:
				// an unreadable environment store may be production's: a dev build needs an affirmed non-production HQ
				why = "dev builds are refused against production or an unreadable environment"
			case len(q.Dev) == 0:
				why = "dev request names no artifact"
			case !pin.Active(now):
				// a dev build is installed under a pin only: without one the next run would
				// take it back to the newest release
				why = "dev builds need an active pin: pin first (zcp mate pin --reason ...), then push the build"
			}
			if why != "" {
				rc := r.rec.Receipt(q.ID, q.Kind, now)
				rc.Done = true
				rc.Outcomes["dev"] = record.Outcome{State: "failed", Why: why, At: now}
				take = append(take, p)
				continue
			}
		}
		r.rec.Requests = append(r.rec.Requests, q)
		r.rec.Receipt(q.ID, q.Kind, now)
		take = append(take, p)
	}
	r.settleLocal()
	if len(take) == 0 {
		return
	}
	if err := r.save(); err != nil {
		r.logf("inbox: %v; files kept", err)
		return
	}
	for _, p := range take {
		_ = os.Remove(p)
	}
}

// settleLocal settles the requests that need no switch: pin, pin-end, hold-local, release-local.
func (r *Runner) settleLocal() {
	now := r.now()
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		done := true
		switch q.Kind {
		case "pin":
			reason := q.Reason
			if reason == "" {
				reason = "unspecified"
			}
			r.rec.Pin = &record.Pin{Reason: reason, Until: q.Until}
		case "pin-end":
			r.rec.Pin = nil
		case "release-local":
			// durable until a server serves again (settleReleased)
			r.dropKind("hold-local")
			r.rec.Receipt(q.ID, q.Kind, now)
			continue
		case "off":
			r.rec.Disabled = true // settled once nothing serves (settleOff)
			r.dropKind("on")
			continue
		case "on":
			r.rec.Disabled = false // settled once a server serves (settleReleased)
			r.dropKind("off")
			r.rec.Receipt(q.ID, q.Kind, now)
			continue
		case "wake":
			// a run was asked for and this is it
		default:
			done = false
		}
		if done {
			rc := r.rec.Receipt(q.ID, q.Kind, now)
			rc.Done = true
			rc.Outcomes[q.Kind] = record.Outcome{State: "committed", At: now}
			r.dropRequest(q.ID)
		}
	}
}

// holdLocal is the active maintenance hold's reason, "" when none.
func (r *Runner) holdLocal() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		if q.Kind != "hold-local" {
			continue
		}
		if now.Before(q.Until) {
			return q.Reason
		}
		rc := r.rec.Receipt(q.ID, q.Kind, now)
		rc.Done = true
		rc.Outcomes["hold-local"] = record.Outcome{State: "committed", Why: "expired", At: now}
		r.dropRequest(q.ID)
	}
	return ""
}

// heldLocal marks each active hold's receipt done once its run has stopped the server: the
// hold itself stays until release-local or its end.
func (r *Runner) heldLocal() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, q := range r.rec.Requests {
		if q.Kind == "hold-local" {
			rc := r.rec.Receipt(q.ID, q.Kind, now)
			if !rc.Done {
				rc.Done = true
				rc.Outcomes["hold-local"] = record.Outcome{State: "held", Why: "server stopped", At: now}
			}
		}
	}
}

// settleReleased finishes release-local and on requests at the end of a run: committed when a
// server serves again, failed when none does. They stay in the record until then, so a run that dies
// leaves them for the next one. Called under r.mu.
func (r *Runner) settleReleased() {
	if r.rec.Disabled {
		return
	}
	now := r.now()
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var o *record.Outcome
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		if q.Kind != "release-local" && q.Kind != "on" {
			continue
		}
		if o == nil {
			o = &record.Outcome{State: "committed", At: now}
			if s := r.serving(ctx); s != "" {
				o.Why = "serving slot " + s
			} else {
				o.State, o.Why = "failed", "no server serves after the "+q.Kind
			}
		}
		rc := r.rec.Receipt(q.ID, q.Kind, now)
		rc.Done = true
		rc.Outcomes[q.Kind] = *o
		r.dropRequest(q.ID)
	}
}

// disabled says whether an off request holds (durable in the record).
func (r *Runner) disabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Disabled
}

// settleOff marks off receipts done once nothing serves; the record stays disabled until on.
func (r *Runner) settleOff() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		if q.Kind == "off" {
			rc := r.rec.Receipt(q.ID, q.Kind, now)
			rc.Done = true
			rc.Outcomes["off"] = record.Outcome{State: "committed", Why: "stopped; no server starts until on", At: now}
			r.dropRequest(q.ID)
		}
	}
}

// notHeld leaves kind's receipts undecided with why; the next run tries again.
func (r *Runner) notHeld(kind string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, q := range r.rec.Requests {
		if q.Kind == kind {
			rc := r.rec.Receipt(q.ID, q.Kind, now)
			rc.Outcomes[kind] = record.Outcome{State: "waiting", Why: "the server did not stop: " + err.Error(), At: now}
		}
	}
}

func (r *Runner) dropKind(kind string) {
	now := r.now()
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		if q.Kind == kind {
			rc := r.rec.Receipt(q.ID, q.Kind, now)
			rc.Done = true
			rc.Outcomes[kind] = record.Outcome{State: "committed", Why: "released", At: now}
			r.dropRequest(q.ID)
		}
	}
}

func (r *Runner) dropRequest(id string) {
	out := r.rec.Requests[:0]
	for _, q := range r.rec.Requests {
		if q.ID != id {
			out = append(out, q)
		}
	}
	r.rec.Requests = out
}

// DevName is the version a dev artifact is staged under (Stage.StageLocal): the one the request names,
// else the file name after "<comp>-" and before a release asset's "-linux-<arch>".
func DevName(comp, path, named string) string {
	if named != "" {
		return named
	}
	base := filepath.Base(path)
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".tgz"), ".tar.gz")
	base = strings.TrimSuffix(strings.TrimSuffix(base, "-linux-amd64"), "-linux-arm64")
	return strings.TrimPrefix(base, comp+"-")
}

// request is the pending request id, nil when it is gone; called under r.mu.
func (r *Runner) request(id string) *record.Request {
	for i := range r.rec.Requests {
		if r.rec.Requests[i].ID == id {
			return &r.rec.Requests[i]
		}
	}
	return nil
}

// refuseStale executes the one comparison of each decided request: one admitted for another HQ origin
// than the container's now fails as stale, never decided again for the new one. An
// update or dev request with no decision (recorded before decisions existed, or admitted while the
// origin did not read) is decided here, at the first run that reads the origin. An unreadable origin
// compares nothing: nothing is asked or staged until it reads again.
func (r *Runner) refuseStale() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Cfg.OriginErr != nil {
		return
	}
	now := r.now()
	changed := false
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		if q.Kind != "update" && q.Kind != "dev" {
			continue
		}
		if q.Decision == nil {
			p := r.request(q.ID)
			p.Decision = &record.Decision{Origin: r.Cfg.Origin, Targets: maps.Clone(q.Targets)}
			changed = true
			continue
		}
		if q.Decision.Origin == r.Cfg.Origin {
			continue
		}
		rc := r.rec.Receipt(q.ID, q.Kind, now)
		rc.Done = true
		why := "stale: admitted for " + cmp.Or(q.Decision.Origin, "no origin") + ", the container now asks " + r.Cfg.Origin
		for comp := range q.Targets {
			rc.Outcomes[comp] = record.Outcome{State: "failed", Why: why, Version: r.rec.Committed[comp].Version, At: now}
		}
		r.logf("request %s: %s", q.ID, why)
		r.dropRequest(q.ID)
		changed = true
	}
	if changed {
		_ = r.save()
	}
}

// settleRequests writes update outcomes per target after the switches from each request's decision:
// committed once the decided version is committed, failed with a mark or when it was not reached,
// waiting otherwise. An ended target leaves the request, its outcome stays in the receipt. due is unused by the decision; kept for the call site.
func (r *Runner) settleRequests(due map[string]string) {
	now := r.now()
	for _, q := range append([]record.Request(nil), r.rec.Requests...) {
		if q.Kind != "update" && q.Kind != "dev" {
			continue
		}
		rc := r.rec.Receipt(q.ID, q.Kind, now)
		done := true
		for comp := range q.Targets {
			if q.Decision == nil {
				// admitted while the origin did not read: nothing is decided until it reads
				rc.Outcomes[comp] = record.Outcome{State: "waiting", Why: "the environment store does not read; the request is decided once it does", At: now}
				done = false
				continue
			}
			target := q.Target(comp)
			if target != "" {
				if rc.Resolved == nil {
					rc.Resolved = map[string]string{}
				}
				rc.Resolved[comp] = target
			}
			want := target
			c, _ := r.committedOf(comp) // the loader's is the bootstrap's good one
			o := record.Outcome{Version: c.Version, At: now}
			if target != "" && target == c.Version && (q.Kind != "dev" || q.Decision == nil || q.Decision.Channel[comp] != "") {
				// the decided version is committed: settled from the record, with no discovery and whatever
				// the component waits on for another version (a dev build committed by an earlier wake)
				o.State = "committed"
			} else if !r.discovered {
				// F4: nothing was discovered (HQ gave no answer, GitHub not read): nothing is known
				o.State, o.Why = "waiting", "no release source answered: "+r.rec.LastAskErr
				done = false
			} else if m, failed := r.failedOn(comp, target, c.Version); failed {
				// before the waiting reason: a judged-down target is this request's end, not a wait
				// (found in testing: zcp mate update --wait sat 20 min on "marked bad")
				o.State, o.Why = "failed", m
			} else if why := r.rec.Waiting[comp]; why != "" && !strings.HasPrefix(why, "stage:") {
				o.State, o.Why = "waiting", why
				done = false
			} else if comp == "loader" && target != "" && target != c.Version && r.loaderNext() == target {
				// found in testing: a loader request ended "not reached" while mate-boot promoted it the same
				// minute; a staged loader is the bootstrap's to try and promote, so the receipt waits for it
				o.State, o.Why = "waiting", "loader "+target+" is staged as next; the bootstrap tries it, then promotes it"
				done = false
			} else if want != "" && want != c.Version {
				o.State, o.Why = "failed", "version "+want+" not reached"
			} else {
				// discovered and nothing was decided: nothing was offered for it
				o.State, o.Why = "committed", "nothing newer is offered"
			}
			rc.Outcomes[comp] = o
			if o.State != "waiting" {
				// a component ends once: while another still waits, a later release or a dev build installed
				// since is not this request's to touch
				delete(q.Targets, comp)
			}
		}
		if done {
			rc.Done = true
			r.dropRequest(q.ID)
		}
	}
	_ = r.save()
}

// loaderNext is the version loader/next points at (versions/loader/<v>/mate-loader), "" without one.
func (r *Runner) loaderNext() string {
	t, err := os.Readlink(filepath.Join(r.Cfg.Dir, "loader", "next"))
	if err != nil {
		return ""
	}
	return filepath.Base(filepath.Dir(t))
}

// failedOn reports the failure mark of the version a target resolved to, when it is not the committed
// one. Only that version's mark: another attempt's failure (a dev artifact's, say) is not this
// request's outcome (found in testing: an update got a dev attempt's bad-artifact without trying).
func (r *Runner) failedOn(comp, target, committed string) (string, bool) {
	if target == "" || target == committed {
		return "", false
	}
	m, ok := r.rec.Failed[comp+"@"+target]
	if !ok || !m.Permanent() && time.Since(m.At) >= time.Hour {
		return "", false
	}
	return target + ": " + m.Why, true
}

// updateIDs are the pending update requests naming comp, oldest first: a copy, so a request failed
// on the way leaves the walk intact.
func (r *Runner) updateIDs(comp string) []string {
	var ids []string
	for _, q := range r.rec.Requests {
		if _, ok := q.Targets[comp]; ok && q.Kind == "update" {
			ids = append(ids, q.ID)
		}
	}
	return ids
}

// failWithdrawn fails every update request that named a version of comp HQ withdrew: the request ends
// there and never moves to another version, at discovery and at the switch alike. One for the newest
// stays: allowed refuses the withdrawn version and the next discovery decides (executeRequests).
func (r *Runner) failWithdrawn(comp string) {
	cur, have := r.committedOf(comp)
	for _, id := range r.updateIDs(comp) {
		q := r.request(id)
		if q == nil || q.Decision == nil || q.Newest(comp) {
			continue
		}
		// a committed target stays committed and settles from its record
		if t := q.Target(comp); t != "" && !(have && t == cur.Version) && slices.Contains(r.rec.Withdrawn, comp+"@"+t) {
			r.failTarget(q, comp, "HQ withdrew "+comp+" "+t+"; the request does not move to another version")
		}
	}
}

// failTarget settles one target of q failed with why and takes it out of the request; a request with
// no targets left is done.
func (r *Runner) failTarget(q *record.Request, comp, why string) {
	now := r.now()
	rc := r.rec.Receipt(q.ID, q.Kind, now)
	rc.Outcomes[comp] = record.Outcome{State: "failed", Why: why, Version: r.rec.Committed[comp].Version, At: now}
	delete(q.Targets, comp)
	if len(q.Targets) == 0 {
		rc.Done = true
		r.dropRequest(q.ID)
	}
	_ = r.save()
}

// stageDev places every pending dev request's local artifacts (C4 dev, off production; refused at
// intake on production) and adds them to what this run applies, over any offer; a person's dev
// request is not subject to the hold. An artifact that cannot be placed fails its target.
func (r *Runner) stageDev(ctx context.Context, staged map[string]Staged) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Cfg.OriginErr != nil {
		return // refuseStale compared nothing: nothing is staged until the origin reads again
	}
	// a stable copy of the ids: a failed target drops its request from the slice (review 12-14: panic)
	var ids []string
	for _, q := range r.rec.Requests {
		if q.Kind == "dev" {
			ids = append(ids, q.ID)
		}
	}
	for _, id := range ids {
		q := r.request(id)
		if q == nil {
			continue
		}
		for _, comp := range slices.Sorted(maps.Keys(q.Dev)) {
			if q = r.request(id); q == nil {
				break
			}
			if _, open := q.Targets[comp]; !open {
				continue
			}
			if q.Decision == nil {
				q.Decision = &record.Decision{Origin: r.Cfg.Origin, Targets: maps.Clone(q.Targets)}
			}
			want := q.Target(comp)
			staged0 := q.Decision.Channel[comp] != ""
			if c, ok := r.rec.Committed[comp]; ok && want == c.Version {
				if staged0 {
					continue // this request's build is committed: settled from the record
				}
				// a committed version's files are what a revert returns to: never replaced in place
				r.failTarget(q, comp, "dev "+comp+" "+c.Version+" is the committed version; push the build under a new version")
				continue
			}
			if staged0 {
				// staged by an earlier wake: the decided build is on disk, not placed again
				if st, ok := r.Stage.Has(comp, want); ok {
					staged[comp] = st
					continue
				}
			}
			st, err := r.Stage.StageLocal(ctx, comp, q.Dev[comp], q.DevVersion[comp])
			if err != nil {
				r.logf("dev %s: %v", comp, err)
				r.failTarget(q, comp, err.Error())
				continue
			}
			if q.Decision.Channel == nil {
				q.Decision.Channel = map[string]string{}
			}
			q.Decision.Channel[comp] = cmp.Or(st.Manifest.Channel, "stable")
			q.Targets[comp] = st.Manifest.Version
			q.Decide(comp, st.Manifest.Version)
			staged[comp] = st
		}
	}
	_ = r.save()
}
