package watch

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func restoreBox(t *testing.T, o *Outbox) {
	t.Helper()
	data, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var saved Outbox
	if err = json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	*o = saved
}

func send(t *testing.T, o *Outbox, at time.Time, want ...int64) Batch {
	t.Helper()
	b, ok := o.Batch(at)
	var got []int64
	for _, i := range b.Items {
		got = append(got, i.Number)
	}
	if !ok || !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	return b
}

func pendingVisit(n int64, at time.Time) Visit {
	return Visit{Number: n, Way: "ssh", Address: visitPacket().Remote.Addr(), Began: at, Seen: at, Newest: n, Times: 1}
}

func TestOutboxFailed(t *testing.T) {
	var o Outbox
	at := visitStart
	o.Variables(1, at)
	o.Visit(pendingVisit(2, at), at)
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		b := send(t, &o, at, 1, 2)
		if _, ok := o.Batch(at); ok {
			t.Fatal("sent again before reply")
		}
		o.Failed(b, at)
		restoreBox(t, &o)
		at = at.Add(time.Duration(seconds) * time.Second)
		if next, ok := o.Next(); !ok || !next.Equal(at) {
			t.Fatalf("retry %v, want %v", next, at)
		}
		if _, ok := o.Batch(at.Add(-1)); ok {
			t.Fatal("early retry")
		}
	}
}

func TestOutboxRevision(t *testing.T) {
	var o Outbox
	at := visitStart
	v := pendingVisit(1, at)
	o.Visit(v, at)
	first := send(t, &o, at, 1)
	v.Times++
	v.Newest++
	o.Visit(v, at)
	second := send(t, &o, at, 1)
	restoreBox(t, &o)
	o.Kept(first, []int64{1})
	if len(o.Items) != 1 || first.Items[0].Revision >= second.Items[0].Revision || !strings.Contains(string(first.Body), `"times":1`) || !strings.Contains(string(second.Body), `"times":2`) {
		t.Fatal("old answer lost the new visit or the snapshot changed")
	}
	o.Kept(second, []int64{1})
	if len(o.Items) != 0 {
		t.Fatal("confirmed visit remains")
	}
}

func TestOutboxUnasked(t *testing.T) {
	var o Outbox
	o.Variables(1, visitStart)
	b := send(t, &o, visitStart, 1)
	o.Variables(2, visitStart)
	restoreBox(t, &o)
	o.Kept(b, []int64{1, 2})
	send(t, &o, visitStart, 2)
}

func TestOutboxStarts(t *testing.T) {
	var o Outbox
	at := visitStart
	o.Variables(1, at)
	o.Started(2, at, Missed{})
	o.Started(3, at, Missed{})
	restoreBox(t, &o)
	first := send(t, &o, at, 2, 3, 1)
	o.Visit(pendingVisit(4, at), at)
	second := send(t, &o, at, 2, 3, 4)
	o.Kept(first, []int64{1, 2, 3})
	o.Failed(second, at)
	o.Variables(5, at)
	send(t, &o, at, 5)
}

func TestOutboxBacklog(t *testing.T) {
	var o Outbox
	at := visitStart
	for n := int64(1); n <= 300; n++ {
		o.Variables(n, at)
	}
	for range 3 {
		b, ok := o.Batch(at)
		if !ok || len(b.Items) != 100 {
			t.Fatalf("batch size %d", len(b.Items))
		}
		o.Failed(b, at)
	}
	restoreBox(t, &o)
	at = at.Add(time.Minute)
	o.Visit(pendingVisit(301, at), at)
	send(t, &o, at, 301)
	if b, ok := o.Batch(at); !ok || len(b.Items) != 100 {
		t.Fatal("backlog did not follow")
	}
}

func TestOutboxRefused(t *testing.T) {
	var o Outbox
	var c Core
	at := visitStart
	o.Started(c.Number(), at, Missed{})
	o.Visit(pendingVisit(c.Number(), at), at)
	o.Variables(c.Number(), at)
	o.Refused(send(t, &o, at, 1, 2, 3), at, c.Number)
	restoreBox(t, &o)
	first := send(t, &o, at, 1)
	bad := send(t, &o, at, 2)
	last := send(t, &o, at, 3)
	o.Kept(first, []int64{1})
	o.Kept(last, []int64{3})
	o.Refused(bad, at, c.Number)
	gap := send(t, &o, at, 4).Items[0].Unwatched
	if gap == nil || gap.To.Sub(gap.From) < time.Second || gap.From.After(at) || gap.To.Before(at) || len(o.Items) != 1 {
		t.Fatalf("replacement %+v", gap)
	}
}

func TestOutboxRefusedGap(t *testing.T) {
	var o Outbox
	var c Core
	at := visitStart
	o.Unwatched(c.Number(), at.Add(-time.Hour), at, at)
	o.Refused(send(t, &o, at, 1), at, c.Number)
	restoreBox(t, &o)
	if next, ok := o.Next(); !ok || !next.Equal(at.Add(10*time.Minute)) {
		t.Fatalf("retry %v", next)
	}
	at = at.Add(10 * time.Minute)
	o.Failed(send(t, &o, at, 1), at)
	if next, ok := o.Next(); !ok || !next.Equal(at.Add(10*time.Minute)) {
		t.Fatalf("retry after failure %v", next)
	}
}

func TestOutboxTooLarge(t *testing.T) {
	var o Outbox
	var c Core
	at := visitStart
	for range 4 {
		o.Variables(c.Number(), at)
	}
	o.TooLarge(send(t, &o, at, 1, 2, 3, 4), at, c.Number)
	restoreBox(t, &o)
	o.TooLarge(send(t, &o, at, 1, 2), at, c.Number)
	o.TooLarge(send(t, &o, at, 1), at, c.Number)
	if send(t, &o, at, 5).Items[0].Unwatched == nil {
		t.Fatal("oversized item was lost")
	}
	send(t, &o, at, 2)
	send(t, &o, at, 3, 4)
}

func TestOutboxBytes(t *testing.T) {
	var o Outbox
	for n := int64(1); n <= 4; n++ {
		v := pendingVisit(n, visitStart)
		v.Way = strings.Repeat("x", 24000)
		o.Visit(v, visitStart)
	}
	restoreBox(t, &o)
	b := send(t, &o, visitStart, 1, 2)
	if len(b.Body) > 60*1024 {
		t.Fatal("body exceeds limit")
	}
	send(t, &o, visitStart, 3, 4)
}

func TestOutboxOverflow(t *testing.T) {
	var o Outbox
	var c Core
	at := visitStart
	o.Visit(pendingVisit(c.Number(), at), at)
	for j := range 700 {
		now := at.Add(time.Duration(j) * time.Second)
		v := pendingVisit(c.Number(), now)
		o.Visit(v.end(), now)
		o.Lost(now, c.Number)
		if j == 550 {
			restoreBox(t, &o)
		}
	}
	if len(o.Items) != 500 {
		t.Fatalf("%d pending", len(o.Items))
	}
	var gaps, open int
	for _, i := range o.Items {
		if g := i.Unwatched; g != nil {
			gaps++
			if !g.From.Equal(at) || !g.To.Equal(at.Add(201*time.Second)) {
				t.Fatalf("gap %+v", g)
			}
		} else if i.Visit.Ended == nil && i.Number == 1 {
			open++
		}
	}
	if gaps != 1 || open != 1 {
		t.Fatalf("%d gaps, %d open", gaps, open)
	}
}

func TestOutboxVariablesOverflow(t *testing.T) {
	var o Outbox
	var c Core
	for range 502 {
		o.Variables(c.Number(), visitStart)
	}
	restoreBox(t, &o)
	o.Lost(visitStart, c.Number)
	if len(o.Items) != 500 || o.Items[0].Number != 3 {
		t.Fatal("old changes did not merge")
	}
}

func TestOutboxMoved(t *testing.T) {
	var o Outbox
	at := visitStart
	o.Variables(1, at)
	old := send(t, &o, at, 1)
	o.Moved(at)
	restoreBox(t, &o)
	current := send(t, &o, at, 1)
	o.Kept(old, []int64{1})
	if len(o.Items) != 1 || o.Items[0].Tries != 1 {
		t.Fatal("old origin confirmed the new request")
	}
	o.Kept(current, []int64{1})
	if len(o.Items) != 0 {
		t.Fatal("new origin did not confirm")
	}
}

func TestOutboxQuiet(t *testing.T) {
	o := Outbox{Container: "test"}
	o.Variables(1, visitStart)
	o.Kept(send(t, &o, visitStart, 1), []int64{1})
	restoreBox(t, &o)
	at := visitStart.Add(4 * time.Minute)
	if o.Quiet(at.Add(-1)) || !o.Quiet(at) {
		t.Fatal("wrong silence interval")
	}
	if string(o.Empty(at).Body) != `{"container":"test","items":[]}` || o.Quiet(at) {
		t.Fatal("empty report did not reset silence")
	}
}

func TestOutboxMissed(t *testing.T) {
	at := time.Date(2026, 1, 1, 1, 0, 0, 123456789, time.FixedZone("", 3600))
	from := at.Add(-time.Second)
	for _, tc := range []struct {
		name   string
		missed Missed
		field  string
	}{
		{"unknown", Missed{Unknown: true}, ""},
		{"none", Missed{}, `,"missedFrom":null`},
		{"since", Missed{From: &from}, `,"missedFrom":"2025-12-31T23:59:59.123456789Z"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Outbox{Container: "test"}
			o.Started(1, at, tc.missed)
			restoreBox(t, &o)
			want := `{"container":"test","items":[{"number":1,"started":{"at":"2026-01-01T00:00:00.123456789Z"` + tc.field + `}}]}`
			if got := string(send(t, &o, at, 1).Body); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func TestOutboxFresh(t *testing.T) {
	var o Outbox
	o.Variables(1, visitStart)
	o.Failed(send(t, &o, visitStart, 1), visitStart)
	restoreBox(t, &o)
	at := visitStart.Add(time.Minute)
	o.Visit(pendingVisit(2, at), at)
	send(t, &o, at, 2)
}

func TestOutboxStartInFlight(t *testing.T) {
	var o Outbox
	o.Started(1, visitStart, Missed{})
	restoreBox(t, &o)
	send(t, &o, visitStart, 1)
	o.Visit(pendingVisit(2, visitStart), visitStart)
	send(t, &o, visitStart, 1, 2)
}

func TestOutboxSingleRefusal(t *testing.T) {
	for _, kind := range []string{"started", "variables", "visit"} {
		t.Run(kind, func(t *testing.T) {
			var o Outbox
			var c Core
			at := visitStart
			from := at.Add(-time.Hour)
			switch kind {
			case "started":
				o.Started(c.Number(), at, Missed{From: &from})
			case "variables":
				o.Variables(c.Number(), at)
				from = at
			case "visit":
				v := pendingVisit(c.Number(), from)
				v.Seen = at
				o.Visit(v, at)
			}
			restoreBox(t, &o)
			o.Refused(send(t, &o, at, 1), at, c.Number)
			g := send(t, &o, at, 2).Items[0].Unwatched
			if g == nil || g.From.After(from) || g.To.Before(at) || g.To.Sub(g.From) < time.Second {
				t.Fatalf("gap %+v", g)
			}
		})
	}
}

func TestOutboxOpenSurvives(t *testing.T) {
	var o Outbox
	var c Core
	for j := range 501 {
		v := pendingVisit(c.Number(), visitStart)
		if j != 0 {
			v = v.end()
		}
		o.Visit(v, visitStart)
	}
	restoreBox(t, &o)
	o.Lost(visitStart, c.Number)
	if len(o.Items) != 500 || o.Items[0].Number != 1 || o.Items[0].Visit.Ended != nil {
		t.Fatal("expected the open visit and 499 other items")
	}
}

func TestOutboxFullOfStarts(t *testing.T) {
	var o Outbox
	for n := int64(1); n <= 100; n++ {
		o.Started(n, visitStart, Missed{})
	}
	o.Variables(101, visitStart)
	restoreBox(t, &o)
	b, ok := o.Batch(visitStart)
	if !ok || len(b.Items) != 100 {
		t.Fatal("expected a full batch of starts")
	}
	if _, ok := o.Next(); ok {
		t.Fatal("no room until a start gets an answer")
	}
	o.Failed(b, visitStart)
	if next, ok := o.Next(); !ok || !next.Equal(visitStart.Add(time.Second)) {
		t.Fatalf("next %v", next)
	}
}

func TestOutboxWiderGap(t *testing.T) {
	var o Outbox
	var c Core
	at := visitStart
	for range 499 {
		o.Variables(c.Number(), at)
	}
	add := func(at time.Time) {
		v := pendingVisit(c.Number(), at)
		o.Visit(v.end(), at)
		o.Lost(at, c.Number)
	}
	add(at)
	add(at.Add(time.Minute))
	restoreBox(t, &o)
	var old Batch
	for range 5 {
		old, _ = o.Batch(at.Add(time.Minute))
	}
	n := o.Overflow
	add(at.Add(2 * time.Minute))
	o.Kept(old, []int64{n})
	if n == o.Overflow {
		t.Fatal("a wider interval reused a sent number")
	}
	g := send(t, &o, at.Add(2*time.Minute), o.Overflow).Items[0].Unwatched
	if g == nil || !g.From.Equal(at) || !g.To.Equal(at.Add(2*time.Minute)) {
		t.Fatalf("gap %+v", g)
	}
}
