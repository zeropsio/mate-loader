// Package server is the loader's client of the server's loopback protocol 3 (C3c).
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Readiness is GET /api/mate/update/readiness, the fields the loader reads.
type Readiness struct {
	Protocol int      `json:"protocol"`
	Loader   int      `json:"loader"`
	Version  string   `json:"version"`
	BootID   string   `json:"bootId"`
	Phase    string   `json:"phase"` // candidate | committed
	Attempt  string   `json:"attempt"`
	Schema   int      `json:"schema"`
	Ready    bool     `json:"ready"` // no turn runs, nothing in flight
	Blockers []string `json:"blockers,omitempty"`
	Exit     *struct {
		Attempt string `json:"attempt"`
	} `json:"exit"`
}

// Client talks to 127.0.0.1:<port>.
type Client struct {
	Base string // http://127.0.0.1:3773
	HTTP *http.Client
}

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// Error is a non-2xx answer.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return fmt.Sprintf("server answered %d: %s", e.Status, e.Body) }

func (c Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return &Error{Status: resp.StatusCode, Body: string(bytes.TrimSpace(b))}
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("server %s: %w", path, err)
		}
	}
	return nil
}

func (c Client) Readiness(ctx context.Context) (Readiness, error) {
	var r Readiness
	err := c.do(ctx, "GET", "/api/mate/update/readiness", nil, &r)
	return r, err
}

// DrainAnswer is today's drain answer.
type DrainAnswer struct {
	Drained  bool     `json:"drained"`
	BootID   string   `json:"bootId"`
	Blockers []string `json:"blockers,omitempty"`
}

// Drain asks the serving server to close admission now (today's body plus requestId). Drained false
// is "not now": the server wakes the loader when it turns idle.
// An operator's force is the Mate's own (zcp mate force drains it, then wakes the loader): never sent here.
func (c Client) Drain(ctx context.Context, version string, automatic bool, requestID string) (DrainAnswer, error) {
	var a DrainAnswer
	// C3c: today's body (version, deadlineMs, automatic; the server refuses a body without them
	// with a bare 400) plus requestId
	body := map[string]any{"version": version, "deadlineMs": LegacyDeadlineMs, "automatic": automatic}
	if requestID != "" {
		body["requestId"] = requestID
	}
	err := c.do(ctx, "POST", "/api/mate/update/drain", body, &a)
	return a, err
}

// LegacyDeadlineMs is the one deadline today's drain route accepts.
const LegacyDeadlineMs = 600000

// LegacyDrain is today's drain (protocol 1, before the loader): version and deadlineMs, held open
// until the server is idle or the deadline passes. The crossing uses it once.
func (c Client) LegacyDrain(ctx context.Context, version string, deadline time.Duration) (DrainAnswer, error) {
	var a DrainAnswer
	// today's route accepts only deadlineMs 600000 (z3 mateUpdateHttp.ts DrainInput, a literal: anything
	// else is a bare 400); deadline bounds how long this call waits, through its context
	// not automatic: the crossing changes no version (it imports the running ones), so an organisation's
	// hold is not asked; today's server still waits for its work (review 12-13: a held Mate never crossed)
	body := map[string]any{"version": version, "deadlineMs": LegacyDeadlineMs, "automatic": false}
	if deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deadline)
		defer cancel()
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{} // held open up to the deadline; ctx bounds it
	}
	err := c.do(ctx, "POST", "/api/mate/update/drain", body, &a)
	return a, err
}

// Cancel ends a drain without an exit (today's route; the loader uses it when a switch is given up
// before the fenced exit).
func (c Client) Cancel(ctx context.Context) error {
	return c.do(ctx, "POST", "/api/mate/update/cancel", map[string]any{}, nil)
}

// Exit is the fenced exit: the serving server exits only if bootId is its own.
func (c Client) Exit(ctx context.Context, bootID, attempt string) error {
	return c.do(ctx, "POST", "/api/mate/update/exit", map[string]any{"protocol": 3, "bootId": bootID, "attempt": attempt}, nil)
}

func (c Client) Commit(ctx context.Context, attempt string) error {
	return c.do(ctx, "POST", "/api/mate/update/commit", map[string]any{"protocol": 3, "attempt": attempt}, nil)
}

func (c Client) Abandon(ctx context.Context, attempt string) error {
	return c.do(ctx, "POST", "/api/mate/update/abandon", map[string]any{"protocol": 3, "attempt": attempt}, nil)
}
