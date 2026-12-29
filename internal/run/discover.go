package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/version"
)

// Components the loader installs.
var Components = []string{"mate", "zcp", "loader"}

// candidate is one verified offer.
type candidate struct {
	m     release.Manifest
	offer Offer
}

func (r *Runner) expect(comp string, dev bool) release.Expect {
	return release.Expect{Component: comp, Repository: r.repoOf(comp), OS: r.Cfg.OS, Arch: r.Cfg.Arch, AllowDev: dev}
}

// repoOf is comp's fixed repository; a test channel (off production only) overrides it.
func (r *Runner) repoOf(comp string) string {
	if v := r.Cfg.Repos[comp]; v != "" {
		return v
	}
	return repoOf(comp)
}

func repoOf(comp string) string {
	switch comp {
	case "mate":
		return "zeropsio/mate"
	case "zcp":
		return "zeropsio/zcp"
	}
	return "zeropsio/mate-loader"
}

// discoverGuarded asks HQ, falls back to GitHub's latest releases, and stages what may be installed, while a
// guard restarts the committed Mate whenever nothing serves (section 7).
func (r *Runner) discoverGuarded(ctx context.Context) map[string]Staged {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(r.T.Guard):
			}
			r.mu.Lock()
			if r.serving(ctx) == "" {
				r.coldLocked(ctx, "guard")
			}
			r.mu.Unlock()
		}
	}()
	defer func() { close(stop); <-done }()
	cands := r.discover(ctx)
	return r.stageAllowed(ctx, cands)
}

// discover returns the verified offer per component from HQ; GitHub's latest releases only when HQ
// gave no usable answer (revision 7 D2: a healthy HQ owns release selection, however long its catalog
// is unchanged). An HQ offer also carries GitHub's URL of the same tag, tried after HQ's bucket and
// checked against the same sha256. Network reads run without r.mu, so the guard can restart a crashed
// server meanwhile (F1).
func (r *Runner) discover(ctx context.Context) map[string]candidate {
	out := map[string]candidate{}
	usable := false
	if r.Cfg.OriginErr != nil || r.Cfg.Origin == "" || r.HQ == nil {
		r.mu.Lock()
		r.rec.LastAskErr = fmt.Sprint("no HQ origin: ", r.Cfg.OriginErr)
		r.mu.Unlock()
	} else {
		r.mu.Lock()
		body := r.askBody(ctx)
		r.mu.Unlock()
		actx, cancel := context.WithTimeout(ctx, r.T.Ask)
		ans, err := r.HQ.Ask(actx, r.Cfg.Origin, r.Cfg.Key, body)
		cancel()
		r.mu.Lock()
		now := r.now()
		r.rec.LastAsk = now
		if err != nil {
			r.rec.LastAskErr = err.Error()
		} else {
			usable = true
			r.discovered = true
			r.rec.LastAskErr = ""
			r.bindPolicy(ans.Policy, now)
			r.rec.Withdrawn = ans.Withdrawn
			r.rec.LastDiscovery = now
			for comp, o := range ans.Components {
				m, err := release.Check(o.Release, r.expect(comp, false))
				if err != nil {
					r.logf("HQ's %s refused: %v", comp, err)
					continue
				}
				if r.Index != nil {
					o.URLs = append(append([]string(nil), o.URLs...), r.Index.URLs(m)...)
				}
				out[comp] = candidate{m, o}
			}
		}
		r.mu.Unlock()
	}
	if usable || r.Index == nil {
		return out
	}
	r.mu.Lock()
	view := *r.rec // the reader's fields only: next slot, backoff, last discovery
	now := r.now()
	r.mu.Unlock()
	latest, err := r.Index.Read(ctx, &view, r.Cfg.Project, now)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.NextIndexAt, r.rec.IndexBackoff = view.NextIndexAt, view.IndexBackoff
	if view.LastDiscovery.After(r.rec.LastDiscovery) {
		r.rec.LastDiscovery = view.LastDiscovery
	}
	if len(latest) > 0 {
		r.discovered = true
	}
	for comp, raw := range latest {
		if comp == release.Loader {
			continue // GitHub repairs the Mate or zcp; the loader comes only through HQ
		}
		m, err := release.Check(raw, r.expect(comp, false))
		if err != nil {
			r.logf("github's %s refused: %v", comp, err)
			continue
		}
		out[comp] = candidate{m, Offer{Release: raw, URLs: r.Index.URLs(m)}}
	}
	if err != nil && !errors.Is(err, ErrNotDue) {
		r.logf("github: %v", err)
	}
	return out
}

// devBuild says whether comp@v is a dev build: its staged manifest's channel (review 12-14: never
// guessed from the version name). Only a version with no manifest (imported from today's updater, or
// gone from disk) falls back to the name: a "-dev" pre-release or a name that is no version.
func (r *Runner) devBuild(comp, v string) bool {
	if r.Stage != nil {
		if st, ok := r.Stage.Has(comp, v); ok && !st.Imported && st.Manifest.Version != "" {
			return st.Manifest.Channel == "dev"
		}
	}
	_, err := version.Parse(v)
	return err != nil || strings.Contains(v, "-dev")
}

func newer(a, b string) bool {
	c, err := version.Compare(a, b)
	return err == nil && c > 0
}

// bindPolicy stores HQ's bound answer (hold or auto) with the origin and key it was given for; HQ
// answers from one database, so its last answer is the truth (revision 7: no revision comparison, no
// pool). unknown keeps the stored policy.
func (r *Runner) bindPolicy(p AskPolicy, now time.Time) {
	switch p.State {
	case "hold", "auto":
		r.rec.Policy = record.Policy{State: p.State, Origin: r.Cfg.Origin, Org: p.Org, Project: p.Project, KeyGen: r.Cfg.KeyGen, Revision: p.Revision, BoundAt: now}
		r.rec.Claimed = true
	}
}

// policy is what decides automatic installs now: the stored state if it is bound to this origin and
// key; a hold survives a key change; a container once claimed and now unbound is held; a container
// never claimed installs automatically.
func (r *Runner) policy() string {
	p := r.rec.Policy
	if (p.State == "hold" || p.State == "auto") && p.Origin == r.Cfg.Origin && p.KeyGen == r.Cfg.KeyGen {
		return p.State
	}
	if p.State == "hold" || r.rec.Claimed {
		return "hold"
	}
	return "auto"
}

// askBody is C6's body; called under r.mu.
func (r *Runner) askBody(ctx context.Context) AskBody {
	b := AskBody{Protocol: 1, Project: r.Cfg.Project, Service: r.Cfg.Service, Committed: map[string]string{},
		Phase: string(r.rec.Phase), Attempt: r.rec.Seq, Waiting: r.rec.Waiting, Receipts: r.rec.Receipts, ObservedAt: r.now().UTC()}
	for _, c := range Components {
		if v, ok := r.committedOf(c); ok {
			b.Committed[c] = v.Version
		}
	}
	b.Serving = r.servingVersion()
	keys := make([]string, 0, len(r.rec.Failed))
	for key := range r.rec.Failed {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, c := r.rec.Failed[keys[i]].At, r.rec.Failed[keys[j]].At
		if !a.Equal(c) {
			return a.Before(c)
		}
		return keys[i] < keys[j]
	})
	for _, key := range keys {
		m := r.rec.Failed[key]
		comp, ver, _ := strings.Cut(key, "@")
		b.Failures = append(b.Failures, AskFailed{Component: comp, Version: ver, Class: m.Class, Why: m.Why})
	}
	if r.workEnds > 0 {
		b.Crashing = map[string]int{strings.TrimSuffix(WorkUnit, ".service"): r.workEnds}
	}
	return b
}

// allowed says whether comp@m may be installed now and why not.
func (r *Runner) allowed(comp string, m release.Manifest) (bool, string) {
	now := r.now()
	cur, have := r.committedOf(comp)
	if have {
		// a dev build with no pin goes back to the newest release, whatever its number (design B4, K1)
		if !newer(m.Version, cur.Version) && (!r.devBuild(comp, cur.Version) || r.rec.Pin.Active(now)) {
			return false, ""
		}
	}
	if slices.Contains(r.rec.Withdrawn, comp+"@"+m.Version) {
		return false, "withdrawn"
	}
	if ok, why := r.rec.Eligible(comp, m.Version, now); !ok {
		return false, why
	}
	if !have {
		return true, "" // birth
	}
	if r.requestedFor(comp, m.Version) != nil {
		return true, "" // a person's request admits only the version its decision names
	}
	if r.rec.Pin.Active(now) {
		return false, "pinned: " + r.rec.Pin.Reason
	}
	if r.policy() == "auto" {
		return true, ""
	}
	return false, "held by the organisation"
}

// requestedFor is the oldest pending update request whose stored decision names comp@v; a request
// not decided yet (admitted while the origin did not read) names nothing.
func (r *Runner) requestedFor(comp, v string) *record.Request {
	for i := range r.rec.Requests {
		q := &r.rec.Requests[i]
		if q.Kind != "update" || q.Decision == nil {
			continue
		}
		if _, ok := q.Targets[comp]; ok && v != "" && q.Decision.Targets[comp] == v {
			return q
		}
	}
	return nil
}

// stageAllowed stages every allowed candidate; the waiting map says why the others wait.
func (r *Runner) stageAllowed(ctx context.Context, cands map[string]candidate) map[string]Staged {
	out := map[string]Staged{}
	for _, comp := range Components {
		c, ok := cands[comp]
		r.mu.Lock()
		delete(r.rec.Waiting, comp)
		r.noteAvailable(comp, c, ok, len(cands) > 0)
		if !ok {
			if len(cands) > 0 {
				r.executeRequests(comp, "")
			}
			r.mu.Unlock()
			continue
		}
		r.executeRequests(comp, c.m.Version)
		yes, why := r.allowed(comp, c.m)
		if !yes {
			if why != "" {
				r.setWaiting(comp, why)
			}
			r.mu.Unlock()
			continue
		}
		r.mu.Unlock()
		s, err := r.Stage.Stage(ctx, comp, c.offer, r.expect(comp, false))
		r.mu.Lock()
		if err != nil {
			r.rec.MarkFailed(comp, c.m.Version, ClassOf(err), err.Error(), r.now())
			r.setWaiting(comp, "stage: "+err.Error())
		} else {
			out[comp] = s
		}
		_ = r.save()
		r.mu.Unlock()
	}
	return out
}

// committedOf is the committed version of comp: the record's for mate and zcp, the bootstrap's good
// loader (loader/boot.json, mate-boot's) for the loader, so an offered loader no newer than good is
// never staged (found in testing: the promoted version was linked again, an older one would have been tried).
func (r *Runner) committedOf(comp string) (record.Version, bool) {
	if comp != "loader" {
		v, ok := r.rec.Committed[comp]
		return v, ok
	}
	var b struct {
		Good struct {
			Version string `json:"version"`
			SHA256  string `json:"sha256"`
		} `json:"good"`
	}
	raw, err := os.ReadFile(filepath.Join(r.Cfg.Dir, "loader", "boot.json"))
	if err != nil || json.Unmarshal(raw, &b) != nil || b.Good.Version == "" {
		return record.Version{}, false
	}
	return record.Version{Version: b.Good.Version, SHA256: b.Good.SHA256}, true
}

// noteAvailable keeps C2's available: the offered version a press would install (newer than committed,
// not marked failed, not withdrawn), whatever the policy or a pin says. An empty discovery keeps it.
func (r *Runner) noteAvailable(comp string, c candidate, ok, discovered bool) {
	if !discovered {
		return
	}
	if r.rec.Available == nil {
		r.rec.Available = map[string]string{}
	}
	delete(r.rec.Available, comp)
	if !ok {
		return
	}
	if r.offered == nil {
		r.offered = map[string]string{}
	}
	r.offered[comp] = c.m.Version
	if cur, have := r.committedOf(comp); have && !newer(c.m.Version, cur.Version) && (c.m.Version == cur.Version || !r.devBuild(comp, cur.Version)) {
		// kept below a committed dev build: the way back to the release, offered once no pin holds
		return
	}
	if slices.Contains(r.rec.Withdrawn, comp+"@"+c.m.Version) {
		return
	}
	if yes, _ := r.rec.Eligible(comp, c.m.Version, r.now()); !yes {
		return
	}
	r.rec.Available[comp] = c.m.Version
}

// offerNow is C2's offer: per component the version an attended update installs now. It is the
// available one newer than committed, or the release below a committed dev build once no pin holds
// it (recovery after a held dev pin ends); a withdrawn or ineligible version is never offered.
func (r *Runner) offerNow() map[string]string {
	out := map[string]string{}
	now := r.now()
	for c, v := range r.rec.Available {
		if slices.Contains(r.rec.Withdrawn, c+"@"+v) {
			continue
		}
		if ok, _ := r.rec.Eligible(c, v, now); !ok {
			continue
		}
		if cur, have := r.committedOf(c); have && !newer(v, cur.Version) &&
			(v == cur.Version || !r.devBuild(c, cur.Version) || r.rec.Pin.Active(now)) {
			continue
		}
		out[c] = v
	}
	return out
}

// executeRequests carries out the oldest update request's decision for comp against this discovery's
// offer (offered, "" when HQ offers nothing for comp); called under r.mu. An update to the newest is
// decided here by every discovery until its version is committed: to the offer, or to the committed
// version when it has none and nothing newer is offered. A named version HQ withdrew fails with a
// receipt and never moves to another version; one no longer offered fails at once and never blocks
// later updates (F6).
func (r *Runner) executeRequests(comp, offered string) {
	cur, have := r.committedOf(comp)
	// one discovery, one offer: every admitted request is resolved against the same (queue-head finding)
	offer := r.offerNow()[comp]
	r.failWithdrawn(comp)
	for _, id := range r.updateIDs(comp) {
		q := r.request(id)
		if q == nil || q.Decision == nil {
			continue // admitted while the origin did not read: decided once it reads
		}
		t := q.Target(comp)
		// a committed decision is this update's end, whatever is offered since: it settles from the record
		if q.Newest(comp) && !(have && t == cur.Version) {
			next := offer
			if next == "" && offered != "" && (!have || newer(offered, cur.Version)) {
				// the newest offered is not installable (marked failed, withdrawn): decided to it, so the
				// receipt names why it ends (found in testing: --wait sat on a judged-down newest)
				next = offered
			}
			next = cmp.Or(next, t, cur.Version)
			if next == "" {
				continue // a birth with nothing offered: decided by a later discovery
			}
			if next != t {
				t = next
				q.Decide(comp, t)
				_ = r.save()
			}
		}
		switch {
		case have && t == cur.Version:
			// settles committed from the record
		case slices.Contains(r.rec.Withdrawn, comp+"@"+t):
			r.failTarget(q, comp, "HQ withdrew "+comp+" "+t)
		case offered == "":
			// nothing offered this time: the decision waits
		case offered != t:
			r.failTarget(q, comp, "version "+t+" is not offered (offered: "+offered+")")
		}
	}
}

// BusyPrefix starts the one shape of a wait on a busy Mate in state.json's waiting.mate, which zcp mate
// force reads: "busy: " and the Mate's first blocker.
const BusyPrefix = "busy: "

// waitBusy records that the loader waits on a busy Mate (a handover's, a restart's or the crossing's
// drain answered not now), the only writer of that shape; called under r.mu.
func (r *Runner) waitBusy(blockers []string) string {
	why := BusyPrefix + "the Mate named no blocker"
	if len(blockers) > 0 && blockers[0] != "" {
		why = BusyPrefix + blockers[0]
	}
	r.setWaiting("mate", why)
	return why
}

func (r *Runner) setWaiting(comp, why string) {
	if r.rec.Waiting == nil {
		r.rec.Waiting = map[string]string{}
	}
	r.rec.Waiting[comp] = why
}
