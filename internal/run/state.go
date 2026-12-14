package run

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
)

// State is C2, the public projection every reader uses.
type State struct {
	Schema        int                       `json:"schema"`
	Phase         string                    `json:"phase"`
	Committed     map[string]record.Version `json:"committed"`
	ZcpGeneration int64                     `json:"zcpGeneration"`
	Available     map[string]string         `json:"available,omitempty"`
	// Offer is per component the version an attended update installs now, recovery from a dev build
	// whose pin ended included; {} when none. The browser shows Update when it is not empty and holds
	// no rule of its own.
	Offer         map[string]string `json:"offer"`
	Policy        string            `json:"policy"`
	LastAsk       *time.Time        `json:"lastAsk,omitempty"`
	LastAskError  string            `json:"lastAskError,omitempty"`
	LastDiscovery *time.Time        `json:"lastDiscovery,omitempty"`
	Waiting       map[string]string `json:"waiting,omitempty"`
	// Failed holds per component the newest marked version that is newer than committed and still not
	// eligible, so a page can say "0.99.28 failed its check; staying on 0.99.25".
	Failed       map[string]StateFailed `json:"failed,omitempty"`
	Requests     []StateRequest         `json:"requests"`
	Capabilities map[string][]string    `json:"capabilities,omitempty"`
	Pin          *record.Pin            `json:"pin"`
	Abandoned    *record.Abandoned      `json:"abandoned"`
	Enabled      bool                   `json:"enabled"`
	// Serving is the committed Mate version while idle and a server is ready (a slot unit active, or
	// today's server up), else null: the same value C6 sends.
	Serving *string `json:"serving"`
}

// StateFailed is one component's failed version in C2. Until is the end of a transient mark's back-off,
// absent for a permanent one (bad-artifact).
type StateFailed struct {
	Version string     `json:"version"`
	Why     string     `json:"why"`
	Class   string     `json:"class"`
	At      time.Time  `json:"at"`
	Until   *time.Time `json:"until,omitempty"`
}

// StateRequest is one request with its receipt.
type StateRequest struct {
	ID      string                    `json:"id"`
	Kind    string                    `json:"kind"`
	Targets []string                  `json:"targets"`
	At      time.Time                 `json:"at"`
	Done    bool                      `json:"done"`
	Outcome map[string]record.Outcome `json:"outcome"`
	// Resolved is the version the loader chose per component; Result is pending until done, then
	// committed, failed, partial (some of each), held or done (a request with no component).
	Resolved map[string]string `json:"resolved,omitempty"`
	Result   string            `json:"result"`
}

func result(rc record.Receipt) string {
	if !rc.Done {
		return "pending"
	}
	n := map[string]int{}
	for _, o := range rc.Outcomes {
		n[o.State]++
	}
	switch {
	case n["failed"] > 0 && n["committed"] > 0:
		return "partial"
	case n["failed"] > 0:
		return "failed"
	case n["held"] > 0:
		return "held"
	case n["committed"] > 0:
		return "committed"
	}
	return "done"
}

func tp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Project builds C2 from the record.
func (r *Runner) Project() State {
	rec := r.rec
	committed := map[string]record.Version{}
	for c, v := range rec.Committed {
		committed[c] = v
	}
	if v, ok := r.committedOf("loader"); ok {
		committed["loader"] = v // G1: the bootstrap's good loader
	}
	s := State{Schema: 1, Phase: string(rec.Phase), Committed: committed, ZcpGeneration: rec.ZcpGen,
		Policy: rec.Policy.State, LastAsk: tp(rec.LastAsk), LastAskError: rec.LastAskErr,
		LastDiscovery: tp(rec.LastDiscovery), Waiting: rec.Waiting, Requests: []StateRequest{},
		Abandoned: rec.Abandoned, Enabled: !rec.Disabled}
	if rec.Pin.Active(r.now()) {
		s.Pin = rec.Pin
	}
	for c, v := range rec.Available {
		if cur, have := r.committedOf(c); have && !newer(v, cur.Version) {
			continue // committed since; noteAvailable decided the rest (E4: one rule)
		}
		if ok, _ := rec.Eligible(c, v, r.now()); !ok {
			continue // marked after its discovery (a judged-down candidate): never offered as an Update
		}
		if s.Available == nil {
			s.Available = map[string]string{}
		}
		s.Available[c] = v
	}
	s.Offer = r.offerNow()
	s.Failed = r.failedNow()
	if s.Policy == "" {
		s.Policy = "unknown"
	}
	pending := map[string]record.Request{}
	for _, q := range rec.Requests {
		pending[q.ID] = q
	}
	for _, rc := range rec.Receipts {
		sr := StateRequest{ID: rc.ID, Kind: rc.Kind, At: rc.At, Done: rc.Done, Outcome: rc.Outcomes, Targets: []string{},
			Resolved: rc.Resolved, Result: result(rc)}
		if q, ok := pending[rc.ID]; ok {
			for c := range q.Targets {
				sr.Targets = append(sr.Targets, c)
			}
		} else {
			for c := range rc.Outcomes {
				sr.Targets = append(sr.Targets, c)
			}
		}
		s.Requests = append(s.Requests, sr)
	}
	if c, ok := rec.Committed["zcp"]; ok && r.Stage != nil {
		if st, ok := r.Stage.Has("zcp", c.Version); ok && len(st.Manifest.Capabilities) > 0 {
			s.Capabilities = map[string][]string{"zcp": st.Manifest.Capabilities}
		}
	}
	return s
}

// failedNow is C2's failed: per component the newest marked version newer than committed that is not
// eligible at now.
func (r *Runner) failedNow() map[string]StateFailed {
	var out map[string]StateFailed
	now := r.now()
	for key, m := range r.rec.Failed {
		comp, ver, ok := strings.Cut(key, "@")
		if !ok {
			continue
		}
		if cur, have := r.committedOf(comp); have && !newer(ver, cur.Version) {
			continue
		}
		if yes, _ := r.rec.Eligible(comp, ver, now); yes {
			continue
		}
		if prev, have := out[comp]; have && !newer(ver, prev.Version) {
			continue
		}
		f := StateFailed{Version: ver, Why: m.Why, Class: m.Class, At: m.At}
		if !m.Permanent() {
			until := m.NextAt
			f.Until = &until
		}
		if out == nil {
			out = map[string]StateFailed{}
		}
		out[comp] = f
	}
	return out
}

func (r *Runner) writeState() error {
	s := r.Project()
	s.Serving = r.servingVersion()
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	return record.WriteAtomic(filepath.Join(r.Cfg.Dir, "state.json"), b, 0o644)
}
