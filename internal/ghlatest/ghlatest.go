// Package ghlatest reads each component's latest stable release on GitHub over TLS (design section 4,
// revision 6): https://github.com/<repo>/releases/latest/download/release.json, the asset then from
// releases/download/v<version>/. No index, no signature: GitHub marks latest only after every asset
// is up (C8). A run reads it when HQ gave no usable answer or HQ's catalog has not changed for 24 h; at
// most once an hour per Mate, on a slot spread by a hash of the project id, with a doubling backoff on
// 403 and 429 (GitHub's shared quota, row K7). The next eligible time is kept in the record
// (NextIndexAt), so it survives runs and boots.
package ghlatest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

// DefaultBase is the host releases download from.
const DefaultBase = "https://github.com"

// Backoff bounds on 403/429.
const (
	MinBackoff = time.Hour
	MaxBackoff = 24 * time.Hour
)

const maxAsset = 1 << 20

// Repos is the fixed repository of each component GitHub answers for: the Mate server and zcp only.
// GitHub, when HQ does not answer, exists to fetch a repair of either; a loader update comes only
// through HQ, rare and proven on internal Mates first. mate-loader stays public only so
// HQ's intake and zcp's release CI read it without a token.
var Repos = map[string]string{release.Mate: "zeropsio/mate", release.Zcp: "zeropsio/zcp"}

// Components are the components Read asks GitHub for, in order.
var Components = []string{release.Mate, release.Zcp}

// Reader reads GitHub. The zero value reads production's.
type Reader struct {
	HTTP *http.Client
	// Base is the host releases download from (DefaultBase when empty); a test carrier off production only.
	Base string
	// Repos overrides the repository per component (a test channel off production only).
	Repos map[string]string
	// Timeout bounds each request (30 s when zero).
	Timeout time.Duration
}

var _ run.IndexReader = (*Reader)(nil)

// ErrRateLimited is GitHub's 403 or 429; the record's backoff fields are already set.
var ErrRateLimited = errors.New("github: rate limited")

func (r *Reader) base() string {
	if r.Base == "" {
		return DefaultBase
	}
	return strings.TrimRight(r.Base, "/")
}

// Repo is comp's repository.
func (r *Reader) Repo(comp string) string {
	if v := r.Repos[comp]; v != "" {
		return v
	}
	return Repos[comp]
}

func (r *Reader) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return http.DefaultClient
}

// Slot is the project's offset within each hour.
func Slot(project string) time.Duration {
	h := fnv.New32a()
	h.Write([]byte(project))
	return time.Duration(h.Sum32()%3600) * time.Second
}

// NextSlot is the first of the project's hourly slots at least an hour after now: reads are at
// most hourly and the fleet's reads stay spread over the hour.
func NextSlot(project string, now time.Time) time.Time {
	t := now.Truncate(time.Hour).Add(Slot(project))
	for t.Before(now.Add(time.Hour)) {
		t = t.Add(time.Hour)
	}
	return t
}

type status struct {
	code  int
	retry time.Duration
}

func (s status) Error() string { return "http " + strconv.Itoa(s.code) }

// retryAfter reads Retry-After (seconds) or x-ratelimit-reset (unix seconds).
func retryAfter(h http.Header, now time.Time) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	if h.Get("X-Ratelimit-Remaining") == "0" {
		if s, err := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
			if d := time.Unix(s, 0).Sub(now); d > 0 {
				return d
			}
		}
	}
	return 0
}

// backoff records a 403/429 and returns ErrRateLimited.
func backoff(rec *record.Record, s status, now time.Time) error {
	b := rec.IndexBackoff * 2
	if b < MinBackoff {
		b = MinBackoff
	}
	if s.retry > b {
		b = s.retry
	}
	if b > MaxBackoff {
		b = MaxBackoff
	}
	rec.IndexBackoff = b
	if next := now.Add(b); next.After(rec.NextIndexAt) {
		rec.NextIndexAt = next
	}
	return fmt.Errorf("%w: http %d, next read after %s", ErrRateLimited, s.code, rec.NextIndexAt.Format(time.RFC3339))
}

// get fetches one URL; a 404 is (nil, nil).
func (r *Reader) get(ctx context.Context, u string, now time.Time) ([]byte, error) {
	to := r.Timeout
	if to == 0 {
		to = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("github %s: %w", u, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, nil
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, status{code: resp.StatusCode, retry: retryAfter(resp.Header, now)}
	default:
		return nil, fmt.Errorf("github %s: %w", u, status{code: resp.StatusCode})
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAsset+1))
	if err != nil {
		return nil, fmt.Errorf("github %s: %w", u, err)
	}
	if len(b) > maxAsset {
		return nil, fmt.Errorf("github %s: over %d bytes", u, maxAsset)
	}
	return b, nil
}

// Read reads every component's latest release.json. It sets rec.NextIndexAt (and IndexBackoff on
// 403/429); when at least one component answered it resets the backoff and sets LastDiscovery. A
// component whose release.json is missing or unreadable is left out with its reason in the error,
// which is returned beside what was read.
func (r *Reader) Read(ctx context.Context, rec *record.Record, project string, now time.Time) (map[string]json.RawMessage, error) {
	if now.Before(rec.NextIndexAt) {
		return nil, run.ErrNotDue
	}
	rec.NextIndexAt = NextSlot(project, now)
	out := map[string]json.RawMessage{}
	var errs []string
	for _, comp := range Components {
		u := r.base() + "/" + r.Repo(comp) + "/releases/latest/download/release.json"
		b, err := r.get(ctx, u, now)
		var s status
		if errors.As(err, &s) && (s.code == 403 || s.code == 429) {
			return out, backoff(rec, s, now)
		}
		switch {
		case err != nil:
			errs = append(errs, err.Error())
		case b == nil:
			errs = append(errs, comp+": no latest release.json")
		default:
			out[comp] = b
		}
	}
	if len(out) > 0 {
		rec.IndexBackoff = 0
		rec.LastDiscovery = now
	}
	if len(errs) > 0 {
		return out, errors.New("github: " + strings.Join(errs, "; "))
	}
	return out, nil
}

// URLs gives the GitHub download URL of a manifest's asset: the component's own release, tag v<version>.
func (r *Reader) URLs(m release.Manifest) []string {
	if m.Repository == "" || m.Asset == "" || m.Version == "" || strings.ContainsAny(m.Asset+m.Version, "/?#") {
		return nil
	}
	return []string{r.base() + "/" + m.Repository + "/releases/download/v" + m.Version + "/" + m.Asset}
}
