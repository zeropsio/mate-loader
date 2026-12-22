package run

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
)

// The ports the orchestrator consumes; internal/stage, internal/hqask and internal/ghlatest implement
// them and cmd/mate-loader wires them. Fakes in run's tests implement them too.

// Offer is one component a source names: its release.json and where its bytes are (HQ's bucket
// first, GitHub by tag second). The key is never sent to a URL.
type Offer struct {
	Release   json.RawMessage
	URLs      []string          // where the resolved asset downloads from, in order
	AssetURLs map[string]string // HQ's presigned URL per asset name (C6 assets); tried first
}

// Staged is a verified artifact on disk.
type Staged struct {
	Manifest release.Manifest
	Dir      string // versions/<component>/<version>
	Imported bool   // taken over from today's updater: no manifest, no capabilities
}

// Error classes a stage or a judge reports; they map onto record.Mark classes.
const (
	ClassBad       = "bad-artifact" // wrong sha256, size, release.json, judge: permanent
	ClassTransient = "transient"
	ClassNoSpace   = "no-space"
	ClassTimeout   = "timeout"
)

// ClassedError carries the class with the error.
type ClassedError struct {
	Class string
	Err   error
}

func (e *ClassedError) Error() string { return e.Class + ": " + e.Err.Error() }
func (e *ClassedError) Unwrap() error { return e.Err }

// ClassOf is the class of err, transient when unclassed.
func ClassOf(err error) string {
	var ce *ClassedError
	if errors.As(err, &ce) {
		return ce.Class
	}
	return ClassTransient
}

// Stager places verified artifacts. Stage checks the offer's release.json against Expect first, then takes the
// host's own copy when that is the release, else downloads from each URL in turn, checks size and sha256, extracts, writes release.json, manifest.json
// and .verified, and renames into place; an already verified artifact returns at once.
type Stager interface {
	Stage(ctx context.Context, comp string, offer Offer, want release.Expect) (Staged, error)
	// Has returns the staged artifact of comp@version, if verified on disk.
	Has(comp, version string) (Staged, bool)
	// StageLocal places a dev artifact from a local path (C4 dev requests, never production).
	// version is the one the request names; empty takes it from the file name.
	StageLocal(ctx context.Context, comp, path, version string) (Staged, error)
	// Prune removes artifacts not in keep (component -> versions).
	Prune(keep map[string][]string) error
}

// AskBody is C6's request body (revision 7: committed with the loader, what actually serves and when
// it was observed; no report counter, no index generation).
type AskBody struct {
	Protocol   int               `json:"protocol"`
	Project    string            `json:"project"`
	Service    string            `json:"service"`
	Committed  map[string]string `json:"committed"`
	Serving    *string           `json:"serving"` // the Mate version a slot serves now, null when none
	ObservedAt time.Time         `json:"observedAt"`
	Phase      string            `json:"phase"`
	Attempt    int64             `json:"attempt"`
	Waiting    map[string]string `json:"waiting,omitempty"`
	Failures   []AskFailed       `json:"failures,omitempty"` // oldest first
	Receipts   []record.Receipt  `json:"receipts,omitempty"`
	Crashing   map[string]int    `json:"crashing,omitempty"` // a side job that keeps ending by itself -> how often
}

// AskFailed is one failure mark reported to HQ.
type AskFailed struct {
	Component string `json:"component"`
	Version   string `json:"version"`
	Class     string `json:"class"`
	Why       string `json:"why"`
}

// AskPolicy is C6's policy.
type AskPolicy struct {
	State    string `json:"state"` // hold, auto, unknown (revision 7: pool is deleted)
	Org      string `json:"org"`
	Project  string `json:"project"`
	Revision int64  `json:"revision"`
}

// Answer is C6's answer, decoded.
type Answer struct {
	Policy     AskPolicy
	Components map[string]Offer
	Withdrawn  []string
}

// ErrKeyRefused is HQ's 401/403: the loader keeps its stored policy.
var ErrKeyRefused = errors.New("hq refused the key")

// Asker asks HQ (C6). An error other than ErrKeyRefused is "no answer".
type Asker interface {
	Ask(ctx context.Context, origin, key string, body AskBody) (Answer, error)
}

// ErrNotDue is returned by an IndexReader asked before the record's nextIndexAt.
var ErrNotDue = errors.New("github: not due")

// IndexReader reads GitHub's latest stable release.json of each component (section 4, revision 6) and
// on 403/429 returns an error after setting the record's backoff fields. It sets rec.NextIndexAt
// (hourly, spread by project) itself. A component with no readable release is left out.
type IndexReader interface {
	Read(ctx context.Context, rec *record.Record, project string, now time.Time) (map[string]json.RawMessage, error)
	// URLs gives the GitHub download URLs for a manifest's asset.
	URLs(m release.Manifest) []string
}
