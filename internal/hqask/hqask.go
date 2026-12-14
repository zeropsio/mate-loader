// Package hqask asks HQ which versions a container should run (design §4, C6). HQ is a carrier:
// what it offers is checked by the orchestrator (release.Check) and by sha256 when staged, never
// here; binding the policy is the orchestrator's (internal/run). The project key goes to HQ's origin only: redirects are not followed, and the
// bucket URLs HQ names are fetched without it (internal/stage).
package hqask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

// Path is C6's route.
const Path = "/api/mate/versions"

// Budget is C6's 10 s.
const Budget = 10 * time.Second

// maxAnswer bounds what is read of an answer.
const maxAnswer = 8 << 20

// Production is HQ's origin when the live environment names none (§4).
const Production = "https://mate-hq.zerops.io"

// Client asks HQ. The zero value is usable.
type Client struct {
	HTTP *http.Client // nil: a client that follows no redirect
	// AllowHTTP accepts an http:// origin (tests and a loopback dev HQ only).
	AllowHTTP bool
}

var _ run.Asker = (*Client)(nil)

// ErrNoAnswer wraps every failure that is not a key refusal: 5xx, timeouts, garbage.
var ErrNoAnswer = errors.New("hq: no answer")

type wireComponent struct {
	Release json.RawMessage   `json:"release"`
	URL     string            `json:"url"`
	Assets  map[string]string `json:"assets"`
}

type wireAnswer struct {
	Protocol   int                      `json:"protocol"`
	Policy     run.AskPolicy            `json:"policy"`
	Components map[string]wireComponent `json:"components"`
	Withdrawn  []string                 `json:"withdrawn"`
}

func noAnswer(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrNoAnswer, fmt.Sprintf(format, a...))
}

// Ask posts body to origin's C6 route. 401/403 is run.ErrKeyRefused (keep the stored policy);
// anything else that is not a well-formed 200 is ErrNoAnswer.
func (c *Client) Ask(ctx context.Context, origin, key string, body run.AskBody) (run.Answer, error) {
	u, err := url.Parse(strings.TrimRight(origin, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(c.AllowHTTP && u.Scheme == "http")) {
		return run.Answer{}, noAnswer("origin %q is not an https origin", origin)
	}
	if body.Protocol == 0 {
		body.Protocol = 1
	}
	b, err := json.Marshal(body)
	if err != nil {
		return run.Answer{}, noAnswer("body: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, Budget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.Scheme+"://"+u.Host+Path, bytes.NewReader(b))
	if err != nil {
		return run.Answer{}, noAnswer("%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Project "+key)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	nc := *hc
	nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := nc.Do(req)
	if err != nil {
		return run.Answer{}, noAnswer("%s: %v", u.Host, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return run.Answer{}, fmt.Errorf("%w: http %d", run.ErrKeyRefused, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return run.Answer{}, noAnswer("http %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return run.Answer{}, noAnswer("read: %v", err)
	}
	if len(raw) > maxAnswer {
		return run.Answer{}, noAnswer("answer over %d bytes", maxAnswer)
	}
	var w wireAnswer
	if err := json.Unmarshal(raw, &w); err != nil {
		return run.Answer{}, noAnswer("answer unreadable: %v", err)
	}
	if w.Protocol != 1 {
		return run.Answer{}, noAnswer("protocol %d", w.Protocol)
	}
	switch w.Policy.State {
	case "hold", "auto", "unknown":
	default:
		return run.Answer{}, noAnswer("policy state %q", w.Policy.State)
	}
	a := run.Answer{Policy: w.Policy, Withdrawn: w.Withdrawn, Components: map[string]run.Offer{}}
	for comp, wc := range w.Components {
		if !slices.Contains(release.Components, comp) || len(wc.Release) == 0 {
			continue
		}
		o := run.Offer{Release: wc.Release}
		if c.okURL(wc.URL) {
			o.URLs = []string{wc.URL}
		}
		for name, u := range wc.Assets {
			if c.okURL(u) {
				if o.AssetURLs == nil {
					o.AssetURLs = map[string]string{}
				}
				o.AssetURLs[name] = u
			}
		}
		a.Components[comp] = o
	}
	return a, nil
}

func (c *Client) okURL(raw string) bool {
	pu, err := url.Parse(raw)
	return err == nil && (pu.Scheme == "https" || (c.AllowHTTP && pu.Scheme == "http")) && pu.Host != ""
}
