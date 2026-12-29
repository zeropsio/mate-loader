// Package record is the loader's one authority: which versions are committed, the attempt in
// flight, requests and their receipts, failure marks, the stored policy and the discovery clock.
// Every effect is preceded by a durable write (temp, fsync, rename, fsync of the directory). Space
// for the write is reserved, so a full disk fails a stage, never a record write.
package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Schema is the record shape this loader writes. A loader reads every shape up to its own; a newer
// shape (left by a promoted loader the bootstrap fell back from) is read for its committed pair only.
const Schema = 1

// Phase of the attempt in flight. The transition table is in Next.
type Phase string

const (
	Idle       Phase = "idle"
	Starting   Phase = "starting"   // candidate started, waiting for prepared
	Exiting    Phase = "exiting"    // fenced exit sent to the old server
	Go         Phase = "go"         // go written to the candidate; it runs dark
	Committing Phase = "committing" // irreversible: the new pair is committed, the commit is repeated until acknowledged
)

// Event moves a phase.
type Event string

const (
	EvStart    Event = "start"    // a handover begins (idle -> starting)
	EvPrepared Event = "prepared" // candidate prepared, old exits (starting -> exiting)
	EvOldGone  Event = "old-gone" // old server's cgroup empty, go sent (exiting -> go)
	EvJudged   Event = "judged"   // judge passed (go -> committing)
	EvAcked    Event = "acked"    // commit acknowledged (committing -> idle)
	EvAbandon  Event = "abandon"  // before committing only (starting|exiting|go -> idle)
	EvCold     Event = "cold"     // a cold start of the committed version (idle -> go, no exiting)
)

var table = map[Phase]map[Event]Phase{
	Idle:       {EvStart: Starting, EvCold: Go},
	Starting:   {EvPrepared: Exiting, EvAbandon: Idle},
	Exiting:    {EvOldGone: Go, EvAbandon: Idle},
	Go:         {EvJudged: Committing, EvAbandon: Idle},
	Committing: {EvAcked: Idle},
}

// Next is the one transition table; a pair not in it is refused.
func Next(p Phase, e Event) (Phase, error) {
	if n, ok := table[p][e]; ok {
		return n, nil
	}
	return p, fmt.Errorf("record: %s does not follow %s", e, p)
}

// Version is one committed or attempted artifact.
type Version struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// Attempt identifies one start: a server refuses exit, commit or abandon for another attempt.
type Attempt struct {
	Seq       int64              `json:"seq"`
	BootID    string             `json:"bootId"`
	Slot      string             `json:"slot"`   // "a" or "b"
	Pair      map[string]Version `json:"pair"`   // what this attempt commits (mate and zcp when switched together)
	Kind      string             `json:"kind"`   // "handover", "cold", "restart"
	OldPID    int                `json:"oldPid"` // the server the fenced exit went to
	OldBootID string             `json:"oldBootId"`
}

// Mark is a failure of one artifact. bad-artifact is permanent; the others back off.
type Mark struct {
	Class  string    `json:"class"` // bad-artifact, transient, no-space, timeout
	Why    string    `json:"why"`
	At     time.Time `json:"at"`
	Tries  int       `json:"tries"`
	NextAt time.Time `json:"nextAt"`
}

// Permanent reports whether the mark forbids the artifact forever.
func (m Mark) Permanent() bool { return m.Class == "bad-artifact" }

// Policy is HQ's stored answer, bound to where it came from.
type Policy struct {
	State    string    `json:"state"` // hold, auto, pool; "" none stored
	Origin   string    `json:"origin"`
	Org      string    `json:"org"`
	Project  string    `json:"project"`
	KeyGen   string    `json:"keyGen"`
	Revision int64     `json:"revision"`
	BoundAt  time.Time `json:"boundAt"` // last bound answer (hold, auto, pool): the detached clock
}

// Request is an attended ask: Update, restart, a dev install under a pin, a local hold.
type Request struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`              // update, restart, dev, hold-local, release-local
	Targets map[string]string `json:"targets,omitempty"` // component -> version as asked ("" newest); an update's is never rewritten
	Dev     map[string]string `json:"dev,omitempty"`     // component -> local artifact path (dev, under a pin)
	// DevVersion is the version a dev request names for its artifact (C4 revision 7); empty: from the name.
	DevVersion map[string]string `json:"devVersion,omitempty"`
	At         time.Time         `json:"at"`
	Until      time.Time         `json:"until,omitempty"` // hold-local's end
	Reason     string            `json:"reason,omitempty"`
	// Decision is what the loader decided for an update or dev request. A named version and a dev
	// build are decided once, at intake; an update to the newest again by each discovery (Newest).
	Decision *Decision `json:"decision,omitempty"`
}

// Decision is an update or dev request's decision. Targets is the resolved version per component
// ("" only for an update admitted before any offer was known: the run's first discovery resolves it). Channel is the staged manifest's channel of a dev build, set when it is staged. Pin is the pin
// a dev request was admitted under.
type Decision struct {
	Origin  string            `json:"origin"`
	Targets map[string]string `json:"targets"`
	Channel map[string]string `json:"channel,omitempty"`
	Pin     *Pin              `json:"pin,omitempty"`
}

// Target is the decided version of comp: the decision's, or for a request recorded before decisions
// existed, its targets.
func (q *Request) Target(comp string) string {
	if q.Decision != nil {
		return q.Decision.Targets[comp]
	}
	return q.Targets[comp]
}

// Newest says whether q is an update that asked for the newest version of comp: what it installs is
// the newest offered when it starts, so a release while it waits moves it and never fails it.
func (q *Request) Newest(comp string) bool {
	v, ok := q.Targets[comp]
	return ok && v == "" && q.Kind == "update"
}

// Decide stores comp's resolved version in the decision, beside what was asked; a request with no decision
// yet (recorded before decisions existed) gets one, never a nil dereference.
func (q *Request) Decide(comp, v string) {
	if q.Decision == nil {
		q.Decision = &Decision{}
	}
	if q.Decision.Targets == nil {
		q.Decision.Targets = map[string]string{}
	}
	q.Decision.Targets[comp] = v
}

// Outcome of one component in a receipt.
type Outcome struct {
	State   string    `json:"state"` // committed, failed, waiting
	Why     string    `json:"why,omitempty"`
	Version string    `json:"version,omitempty"`
	At      time.Time `json:"at"`
}

// Receipt answers a request; zcp, the server, the browser and HQ read the same one.
type Receipt struct {
	ID       string             `json:"id"`
	Kind     string             `json:"kind"`
	Done     bool               `json:"done"`
	Outcomes map[string]Outcome `json:"outcomes"`
	At       time.Time          `json:"at"`
	Resolved map[string]string  `json:"resolved,omitempty"` // component -> the version the loader chose
}

// Abandoned names the last candidate attempt ended before its commit: its server restores only
// that attempt's snapshot (C2, C3 revision 7).
type Abandoned struct {
	Attempt string    `json:"attempt"`
	At      time.Time `json:"at"`
}

// Pin keeps a dev build (reason required, 24 h default, 7 d max).
type Pin struct {
	Reason string    `json:"reason"`
	Until  time.Time `json:"until"`
}

// Active reports whether the pin holds at now.
func (p *Pin) Active(now time.Time) bool { return p != nil && now.Before(p.Until) }

// Record is the whole state.
type Record struct {
	Schema  int      `json:"schema"`
	Phase   Phase    `json:"phase"`
	Attempt *Attempt `json:"attempt,omitempty"`
	// ZcpTrial is the zcp the worker was pointed at before it is committed (audit F3): a run that
	Abandoned *Abandoned `json:"abandoned,omitempty"`
	Disabled  bool       `json:"disabled,omitempty"` // an off request: no slot runs until on
	// dies meanwhile leaves it, and the next run points the worker back and restarts it.
	ZcpTrial      *Version           `json:"zcpTrial,omitempty"`
	Seq           int64              `json:"seq"`
	Committed     map[string]Version `json:"committed"`
	Previous      map[string]Version `json:"previous"` // kept on disk for retention, never started automatically
	Requests      []Request          `json:"requests"`
	Receipts      []Receipt          `json:"receipts"`
	Failed        map[string]Mark    `json:"failed"` // "component@version"
	Policy        Policy             `json:"policy"`
	Pin           *Pin               `json:"pin,omitempty"`
	LastAsk       time.Time          `json:"lastAsk"`
	LastAskErr    string             `json:"lastAskErr,omitempty"`
	Withdrawn     []string           `json:"withdrawn,omitempty"`
	LastDiscovery time.Time          `json:"lastDiscovery"` // last successful discovery (HQ or index)
	NextIndexAt   time.Time          `json:"nextIndexAt"`
	IndexBackoff  time.Duration      `json:"indexBackoff"`
	WakeConsumed  uint64             `json:"wakeConsumed"`
	Waiting       map[string]string  `json:"waiting,omitempty"`   // component -> why it waits
	Available     map[string]string  `json:"available,omitempty"` // component -> the newest offered version newer than committed (C2), whatever policy says
	ZcpGen        int64              `json:"zcpGen"`              // bumps on every zcp commit: the server rotates idle sessions on it
	Claimed       bool               `json:"claimed"`             // the container has had a bound key once
}

// New is the record of an empty store.
func New() *Record {
	return &Record{Schema: Schema, Phase: Idle, Committed: map[string]Version{}, Previous: map[string]Version{}, Failed: map[string]Mark{}}
}

// Move applies e, or refuses it.
func (r *Record) Move(e Event) error {
	n, err := Next(r.Phase, e)
	if err != nil {
		return err
	}
	r.Phase = n
	return nil
}

// Commit makes the attempt's pair the committed one. It is called in the same write as Committing.
func (r *Record) Commit() {
	if r.Attempt == nil {
		return
	}
	for comp, v := range r.Attempt.Pair {
		if cur, ok := r.Committed[comp]; ok && cur != v {
			r.Previous[comp] = cur
		}
		r.Committed[comp] = v
		delete(r.Failed, comp+"@"+v.Version)
		if comp == "zcp" {
			r.ZcpGen++
			r.ZcpTrial = nil
		}
	}
}

// MarkFailed marks an artifact; the committed version is never marked (the rule of section 5).
func (r *Record) MarkFailed(comp, ver, class, why string, now time.Time) bool {
	if c, ok := r.Committed[comp]; ok && c.Version == ver {
		return false
	}
	key := comp + "@" + ver
	m := r.Failed[key]
	m.Class, m.Why, m.At = class, why, now
	m.Tries++
	if !m.Permanent() {
		d := time.Minute << min(m.Tries-1, 6)
		if d > time.Hour {
			d = time.Hour
		}
		m.NextAt = now.Add(d)
	}
	r.Failed[key] = m
	return true
}

// Eligible reports whether an artifact may be tried at now.
func (r *Record) Eligible(comp, ver string, now time.Time) (bool, string) {
	m, ok := r.Failed[comp+"@"+ver]
	if !ok {
		return true, ""
	}
	if m.Permanent() {
		return false, "marked bad: " + m.Why
	}
	if now.Before(m.NextAt) {
		return false, fmt.Sprintf("backing off after %s until %s", m.Why, m.NextAt.Format(time.RFC3339))
	}
	return true, ""
}

// Receipt returns the receipt of id, creating it.
func (r *Record) Receipt(id, kind string, now time.Time) *Receipt {
	for i := range r.Receipts {
		if r.Receipts[i].ID == id {
			return &r.Receipts[i]
		}
	}
	r.Receipts = append(r.Receipts, Receipt{ID: id, Kind: kind, Outcomes: map[string]Outcome{}, At: now})
	for len(r.Receipts) > 50 {
		drop := 0 // the oldest finished receipt; an open one only when none is finished (z3 F5)
		for i := 0; i < len(r.Receipts)-1; i++ {
			if r.Receipts[i].Done {
				drop = i
				break
			}
		}
		r.Receipts = append(r.Receipts[:drop], r.Receipts[drop+1:]...)
	}
	return &r.Receipts[len(r.Receipts)-1]
}

// Store is the record's file in the loader's directory.
type Store struct {
	Dir string
}

func (s Store) path() string    { return filepath.Join(s.Dir, "record.json") }
func (s Store) reserve() string { return filepath.Join(s.Dir, "record.reserve") }

// ErrNewerSchema is returned with the record when a newer loader wrote it.
var ErrNewerSchema = errors.New("record: written by a newer loader")

// Load reads the record; absent is a new record, unreadable is an error.
func (s Store) Load() (*Record, error) {
	b, err := os.ReadFile(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return New(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	r := New()
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("record unreadable: %w", err)
	}
	if r.Committed == nil {
		r.Committed = map[string]Version{}
	}
	if r.Previous == nil {
		r.Previous = map[string]Version{}
	}
	if r.Failed == nil {
		r.Failed = map[string]Mark{}
	}
	if r.Schema > Schema {
		return r, ErrNewerSchema
	}
	return r, nil
}

const reserveSize = 1 << 20

// EnsureReserve keeps the reserve file; call it at the start of each run.
func (s Store) EnsureReserve() error {
	if st, err := os.Stat(s.reserve()); err == nil && st.Size() >= reserveSize {
		return nil
	}
	return WriteAtomic(s.reserve(), make([]byte, reserveSize), 0o600)
}

// Save writes the record durably. On a full disk it gives up the reserve and writes again.
func (s Store) Save(r *Record) error {
	if r.Schema < Schema {
		r.Schema = Schema
	}
	b, err := json.MarshalIndent(r, "", " ")
	if err != nil {
		return fmt.Errorf("record: %w", err)
	}
	err = WriteAtomic(s.path(), b, 0o644)
	if errors.Is(err, syscall.ENOSPC) {
		_ = os.Remove(s.reserve())
		err = WriteAtomic(s.path(), b, 0o644)
	}
	if err != nil {
		return fmt.Errorf("record write: %w", err)
	}
	return nil
}

// WriteAtomic writes path through a temp file in its directory, fsyncs both and renames.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("temp in %s: %w", dir, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return fmt.Errorf("chmod %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("fsync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync %s: %w", dir, err)
	}
	return nil
}
