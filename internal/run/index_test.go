package run

import (
	"context"
	"encoding/json"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
)

// fakeIndex plays GitHub's releases/latest/download/release.json per component.
type fakeIndex struct {
	w      *world
	offers map[string]Offer
	err    error
	delay  time.Duration
	reads  int
}

func (f *fakeIndex) Read(ctx context.Context, rec *record.Record, project string, now time.Time) (map[string]json.RawMessage, error) {
	f.reads++
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]json.RawMessage{}
	for c, o := range f.offers {
		out[c] = o.Release
	}
	return out, nil
}

func (f *fakeIndex) URLs(m release.Manifest) []string {
	return []string{"https://github.test/" + m.Version}
}
