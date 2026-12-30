package watch

import (
	"encoding/json"
	"slices"
	"time"
)

type Missed struct {
	Unknown bool
	From    *time.Time
}

type visitReport struct {
	Way     string     `json:"way"`
	Address string     `json:"address"`
	Began   time.Time  `json:"began"`
	Seen    time.Time  `json:"seen"`
	Ended   *time.Time `json:"ended,omitempty"`
	Newest  int64      `json:"newest"`
	Times   int        `json:"times"`
}

type startReport struct {
	At         time.Time       `json:"at"`
	MissedFrom json.RawMessage `json:"missedFrom,omitempty"`
}

type span struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type reportItem struct {
	Number    int64        `json:"number"`
	Visit     *visitReport `json:"visit,omitempty"`
	Started   *startReport `json:"started,omitempty"`
	Variables bool         `json:"variables,omitempty"`
	Unwatched *span        `json:"unwatched,omitempty"`
}

type Item struct {
	reportItem
	Covers   int64 `json:",omitempty"`
	Revision int64
	At       time.Time
	Tries    int
	Tried    time.Time
	Due      time.Time
	Limit    int
	Aside    bool
	Slow     bool
	flights  int
}

type Outbox struct {
	Highest    int64
	announce   func(closing)
	Container  string
	Items      []*Item
	Generation int64
	Sequence   int64
	Overflow   int64
	LastSent   time.Time
}

type Batch struct {
	Items      []Item
	Body       []byte
	generation int64
}

// Until HQ keeps the replacement, the earliest item it covers still waits.
func (i *Item) first() int64 {
	if i.Covers != 0 {
		return i.Covers
	}
	return i.Number
}

func (o *Outbox) put(r reportItem, at time.Time) *Item {
	if o.announce != nil && r.Visit == nil {
		kind := "variables"
		if r.Started != nil {
			kind = "started"
		} else if r.Unwatched != nil {
			kind = "unwatched"
		}
		o.announce(closing{Number: r.Number, Kind: kind, At: at})
	}
	o.Sequence++
	i := &Item{reportItem: r, Revision: o.Sequence, At: at, Due: at}
	for j, old := range o.Items {
		if old.Number == i.Number {
			o.Items[j] = i
			return i
		}
	}
	o.Items = append(o.Items, i)
	return i
}

func (o *Outbox) Visit(v Visit, at time.Time) {
	r := &visitReport{v.Way, v.Address.String(), v.Began.UTC(), v.Seen.UTC(), nil, v.Newest, v.Times}
	if v.Ended != nil {
		end := v.Ended.UTC()
		r.Ended = &end
	}
	o.put(reportItem{Number: v.Number, Visit: r}, at)
}

func (o *Outbox) Started(n int64, at time.Time, missed Missed) {
	s := &startReport{At: at.UTC()}
	if !missed.Unknown {
		s.MissedFrom = json.RawMessage("null")
		if missed.From != nil {
			s.MissedFrom, _ = missed.From.UTC().MarshalJSON()
		}
	}
	o.put(reportItem{Number: n, Started: s}, at)
}

func (o *Outbox) Variables(n int64, at time.Time) {
	o.put(reportItem{Number: n, Variables: true}, at)
}

func (o *Outbox) Unwatched(n int64, from, to, at time.Time) *Item {
	return o.put(reportItem{Number: n, Unwatched: &span{from.UTC(), to.UTC()}}, at)
}

const (
	maxItems   = 100
	maxBody    = 60 << 10
	maxPending = 500
)

func (i *Item) backoff() time.Duration {
	if i.Slow {
		return 10 * time.Minute
	}
	return min(time.Second<<min(i.Tries-1, 6), time.Minute)
}

// If starts fill the request, only a reply can make room for more.
func (o *Outbox) starts() ([]*Item, int) {
	var starts []*Item
	limit := maxItems
	for _, i := range o.Items {
		if i.Started == nil || i.Aside {
			continue
		}
		if i.Limit > 0 {
			limit = min(limit, i.Limit)
		}
		if len(starts) >= limit {
			break
		}
		starts = append(starts, i)
	}
	return starts, limit
}

func (o *Outbox) eligible() (starts, waiting []*Item, limit int) {
	starts, limit = o.starts()
	for _, i := range starts {
		if i.flights == 0 {
			waiting = append(waiting, i)
		}
	}
	for _, i := range o.Items {
		if i.flights > 0 {
			continue
		}
		if i.Aside || i.Started == nil && len(starts) < limit && (i.Limit == 0 || len(starts) < i.Limit) {
			waiting = append(waiting, i)
		}
	}
	return starts, waiting, limit
}

func (o *Outbox) Next() (time.Time, bool) {
	_, waiting, _ := o.eligible()
	if len(waiting) == 0 {
		return time.Time{}, false
	}
	next := waiting[0].Due
	for _, i := range waiting[1:] {
		if i.Due.Before(next) {
			next = i.Due
		}
	}
	return next, true
}

func (o *Outbox) report() Batch {
	container, _ := json.Marshal(o.Container)
	body := append([]byte(`{"container":`), container...)
	return Batch{generation: o.Generation, Body: append(body, `,"items":[`...)}
}

func (o *Outbox) Batch(at time.Time) (Batch, bool) {
	items, waiting, limit := o.eligible()
	var first *Item
	for _, i := range waiting {
		if i.Due.After(at) {
			continue
		}
		if i.Tries == 0 {
			first = i
			break
		}
		if first == nil {
			first = i
		}
	}
	if first == nil {
		return Batch{}, false
	}
	if first.Aside {
		return o.send([]*Item{first}, at)
	}
	for _, i := range waiting {
		if i.Started != nil || i.Aside || i.Due.After(at) || (i.Tries == 0) != (first.Tries == 0) {
			continue
		}
		if i.Limit > 0 {
			limit = min(limit, i.Limit)
		}
		if len(items) >= limit {
			break
		}
		items = append(items, i)
	}
	return o.send(items, at)
}

func (o *Outbox) send(items []*Item, at time.Time) (Batch, bool) {
	b := o.report()
	for _, i := range items {
		row, err := json.Marshal(i.reportItem)
		size := len(b.Body) + len(row) + 2
		if len(b.Items) > 0 {
			size++
		}
		if err != nil || size > maxBody {
			break
		}
		if len(b.Items) > 0 {
			b.Body = append(b.Body, ',')
		}
		b.Body = append(b.Body, row...)
		i.flights++
		i.Tries++
		i.Tried = at
		i.Due = at.Add(i.backoff())
		b.Items = append(b.Items, *i)
	}
	if len(b.Items) == 0 {
		return Batch{}, false
	}
	b.Body = append(b.Body, ']', '}')
	o.LastSent = at
	return b, true
}

// Several requests can carry the same start. Any can confirm it, but only
// the latest attempt sets the next retry.
func (o *Outbox) answer(b Batch, keep func(*Item) bool, retry func(*Item)) {
	if b.generation != o.Generation {
		return
	}
	sent := make(map[int64]Item, len(b.Items))
	for _, i := range b.Items {
		sent[i.Number] = i
	}
	o.Items = slices.DeleteFunc(o.Items, func(i *Item) bool {
		old, ok := sent[i.Number]
		if !ok || old.Revision != i.Revision {
			return false
		}
		if i.flights > 0 {
			i.flights--
		}
		if keep != nil && keep(i) {
			return true
		}
		if retry != nil && old.Tries == i.Tries {
			retry(i)
		}
		return false
	})
}

func (o *Outbox) Kept(b Batch, numbers []int64) {
	if b.generation != o.Generation {
		return
	}
	for _, i := range b.Items {
		if slices.Contains(numbers, i.Number) {
			o.Highest = max(o.Highest, i.Number)
			if i.Visit != nil {
				o.Highest = max(o.Highest, i.Visit.Newest)
			}
		}
	}
	o.answer(b, func(i *Item) bool { return slices.Contains(numbers, i.Number) }, nil)
}

func (o *Outbox) Failed(b Batch, at time.Time) {
	o.answer(b, nil, func(i *Item) { i.Due = at.Add(i.backoff()) })
}

func (o *Outbox) TooLarge(b Batch, at time.Time, number func() int64) {
	if len(b.Items) <= 1 {
		o.Refused(b, at, number)
		return
	}
	o.answer(b, nil, func(i *Item) {
		i.Limit = len(b.Items) / 2
		i.Aside = i.Limit == 1
		i.Due = at
	})
}

func (o *Outbox) Refused(b Batch, at time.Time, number func() int64) {
	var lost *Item
	o.answer(b, nil, func(i *Item) {
		i.Aside = true
		i.Due = at
		if len(b.Items) == 1 {
			if i.Unwatched != nil {
				i.Slow = true
				i.Due = at.Add(i.backoff())
			} else {
				lost = i
			}
		}
	})
	if lost == nil {
		return
	}
	from, to := lost.At, lost.At
	if v := lost.Visit; v != nil {
		from, to = v.Began, v.Seen
	}
	if s := lost.Started; s != nil && len(s.MissedFrom) > 0 {
		_ = json.Unmarshal(s.MissedFrom, &from)
	}
	if to.Sub(from) < time.Second {
		from = to.Add(-time.Second)
	}
	o.Items = slices.DeleteFunc(o.Items, func(i *Item) bool { return i == lost })
	o.Unwatched(number(), from, to, at).Covers = lost.first()
}

func (o *Outbox) Lost(at time.Time, number func() int64) {
	if len(o.Items) <= maxPending {
		return
	}
	var ended, variables []*Item
	var gap *Item
	for _, i := range o.Items {
		switch {
		case i.Visit != nil && i.Visit.Ended != nil:
			ended = append(ended, i)
		case i.Variables:
			variables = append(variables, i)
		case i.Number == o.Overflow:
			gap = i
		}
	}
	remove := make(map[*Item]bool)
	excess := len(o.Items) - maxPending
	if len(ended) > 0 {
		slices.SortStableFunc(ended, func(a, b *Item) int { return a.Visit.Began.Compare(b.Visit.Began) })
		from, to := ended[0].Visit.Began, ended[0].Visit.Seen
		n := int64(0)
		if gap != nil {
			from, to = gap.Unwatched.From, gap.Unwatched.To
			remove[gap] = true
			// A receiver may already have kept a sent interval under its number.
			if gap.Tries == 0 {
				n = gap.Number
			}
		} else {
			excess++
		}
		for _, i := range ended {
			if excess == 0 {
				break
			}
			if i.Visit.Began.Before(from) {
				from = i.Visit.Began
			}
			if i.Visit.Seen.After(to) {
				to = i.Visit.Seen
			}
			remove[i] = true
			excess--
		}
		if n == 0 {
			n = number()
		}
		if !from.Before(to) {
			to = from.Add(time.Second)
		}
		o.Overflow = n
		o.Items = slices.DeleteFunc(o.Items, func(i *Item) bool { return remove[i] })
		replacement := o.Unwatched(n, from, to, at)
		for i := range remove {
			replacement.Covers = min(replacement.first(), i.first())
		}
	}
	if excess > 0 && len(variables) > 1 {
		cut := min(excess, len(variables)-1)
		for _, i := range variables[:cut] {
			variables[cut].Covers = min(variables[cut].first(), i.first())
			remove[i] = true
		}
		o.Items = slices.DeleteFunc(o.Items, func(i *Item) bool { return remove[i] })
	}
}

func (o *Outbox) Moved(at time.Time) {
	o.Generation++
	o.Highest = 0
	for _, i := range o.Items {
		*i = Item{reportItem: i.reportItem, Covers: i.Covers, Revision: i.Revision, At: i.At, Due: at}
	}
}

func (o *Outbox) Quiet(at time.Time) bool { return at.Sub(o.LastSent) >= 4*time.Minute }

func (o *Outbox) Empty(at time.Time) Batch {
	b := o.report()
	b.Body = append(b.Body, ']', '}')
	o.LastSent = at
	return b
}
