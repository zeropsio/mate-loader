package watch

import (
	"container/heap"
	"encoding/json"
	"net/netip"
	"time"
)

const (
	visitInterval = 15 * time.Minute
	rememberFor   = 2 * time.Minute
	burst         = 5
	// remembered bounds the connections of a long run of tries; the ones over it are counted and not known again.
	remembered = 4096
)

type Visit struct {
	Separate    int64 `json:",omitempty"`
	Number      int64
	Way         string
	Address     netip.Addr
	Began, Seen time.Time
	Ended       *time.Time
	Newest      int64
	Times       int

	Standing, Untold bool
	Told             time.Time
	Credits          int
	Refilled         time.Time
	index            int
	listed           bool
}

// An unproved computer already has its own visit number, even if another
// connection from that address is still open.
type visitor struct {
	separate int64
	way      string
	address  netip.Addr
}

type connection struct {
	Computer           int64 `json:",omitempty"`
	Key                Key
	Address            netip.Addr
	Seq                *uint32
	First, Seen        time.Time
	Standing, Excluded bool
	listed             bool
}

type Core struct {
	vouch     func(*connection) bool
	Addresses Addresses
	Last      int64
	Visits    deadlines
	Ended     []Visit
	Excluded  []Key
	open      map[visitor]*Visit
	recent    map[Key]*connection
	sweep     time.Time
}

func (c *Core) Number() int64 {
	c.Last++
	return c.Last
}

func (c *Core) Skip(n int64) {
	if n > 0 {
		c.Last += n
	}
}

func (c *Core) AnotherStart() {
	for _, v := range c.Visits {
		c.Ended = append(c.Ended, v.end())
	}
	*c = Core{Last: c.Last, Ended: c.Ended}
}

func (v *Visit) end() Visit {
	seen := v.Seen
	v.Ended = &seen
	v.Standing = false
	v.Untold = false
	return *v
}

func unmapped(k Key) Key {
	return Key{
		Remote: netip.AddrPortFrom(k.Remote.Addr().Unmap(), k.Remote.Port()),
		Local:  netip.AddrPortFrom(k.Local.Addr().Unmap(), k.Local.Port()),
	}
}

func (c *Core) Known(k Key) {
	c.Excluded = append(c.Excluded, unmapped(k))
}

// Known has no clock. Start the two minutes at the next timed observation.
func (c *Core) remember(at time.Time) {
	if c.recent == nil {
		c.recent = make(map[Key]*connection)
	}
	for _, k := range c.Excluded {
		c.recent[k] = &connection{Key: k, Excluded: true, Seen: at}
	}
	c.Excluded = nil
	if !at.Before(c.sweep) {
		c.forget(at, false)
	}
}

func (c *Core) Opened(s SYN, at time.Time) (*Visit, bool) {
	c.remember(at)
	return c.meet(s.Key, &s.Seq, at)
}

// Keep the previous look intact until every key has been matched.
func (c *Core) Standing(keys []Key, at time.Time) (fresh []Visit) {
	c.remember(at)
	for _, k := range keys {
		if v, newConn := c.meet(k, nil, at); newConn {
			fresh = append(fresh, *v)
		}
	}
	for _, v := range c.Visits {
		v.Standing = v.listed
		v.listed = false
	}
	c.forget(at, true)
	heap.Init(&c.Visits)
	return fresh
}

func (c *Core) forget(at time.Time, look bool) {
	for k, r := range c.recent {
		if look {
			r.Standing = r.listed
			r.listed = false
		}
		if r.expired(at) {
			delete(c.recent, k)
		}
	}
	c.sweep = at.Add(time.Minute)
}

func (r *connection) expired(at time.Time) bool {
	return !r.Standing && at.Sub(r.Seen) >= rememberFor
}

func (c *Core) meet(k Key, seq *uint32, at time.Time) (*Visit, bool) {
	if Way(k.Local.Port()) == "" {
		return nil, false
	}
	k = unmapped(k)
	r := c.recent[k]
	fresh := r == nil || r.expired(at)
	if !fresh && seq != nil {
		if r.Seq == nil {
			fresh = at.After(r.First)
		} else {
			fresh = *seq != *r.Seq
		}
	}
	if fresh {
		r = &connection{Key: k, Address: c.Addresses.Told(k.Remote.Addr()), First: at, Seen: at}
		if c.vouch != nil {
			r.Excluded = c.vouch(r)
		}
		if len(c.recent) < remembered || r.Computer != 0 {
			c.recent[k] = r
		}
	}
	if seq != nil {
		r.Seq = seq
	} else {
		r.listed = true
	}
	if at.After(r.Seen) {
		r.Seen = at
	}
	if r.Excluded {
		return nil, false
	}

	var n int64
	if fresh {
		n = c.Number()
	}
	return c.visit(r, at, seq == nil, n), fresh
}

func (c *Core) visit(r *connection, at time.Time, listed bool, n int64) *Visit {
	id := visitor{r.Computer, Way(r.Key.Local.Port()), r.Address}
	v := c.open[id]
	if v != nil && !v.Standing && at.Sub(v.Seen) >= visitInterval {
		heap.Remove(&c.Visits, v.index)
		c.Ended = append(c.Ended, v.end())
		v = nil
	}
	if v == nil {
		if c.open == nil {
			c.open = make(map[visitor]*Visit)
		}
		v = &Visit{Separate: r.Computer, Way: id.way, Address: id.address, Began: at, Seen: r.Seen, Standing: r.Standing, Credits: burst, index: -1}
		c.open[id] = v
	}
	if at.After(v.Seen) {
		v.Seen = at
	}
	if listed {
		v.listed = true
	}
	if n != 0 {
		v.Newest = n
		v.Times++
		if v.Times == 1 {
			v.Number = v.Newest
		}
		v.Untold = true
	}
	if v.index < 0 {
		heap.Push(&c.Visits, v)
	} else if !listed {
		heap.Fix(&c.Visits, v.index)
	}
	return v
}

func (v *Visit) deadline() time.Time {
	if v.Untold {
		if v.Credits == 0 {
			return v.Refilled.Add(time.Second)
		}
		return v.Seen
	}
	if v.Standing {
		return v.Told.Add(visitInterval)
	}
	return v.Seen.Add(visitInterval)
}

func (v *Visit) tell(at time.Time) {
	earned := at.Sub(v.Refilled) / time.Second
	if earned >= time.Duration(burst-v.Credits) {
		v.Credits = burst
		v.Refilled = at
	} else if earned > 0 {
		v.Credits += int(earned)
		v.Refilled = v.Refilled.Add(earned * time.Second)
	}
	v.Credits--
	v.Told = at
	v.Untold = false
}

func (c *Core) Next() (time.Time, bool) {
	if len(c.Ended) > 0 {
		return time.Time{}, true
	}
	if len(c.Visits) == 0 {
		return time.Time{}, false
	}
	return c.Visits[0].deadline(), true
}

func (c *Core) Due(at time.Time) []Visit {
	c.remember(at)
	reports := c.Ended
	c.Ended = nil
	for len(c.Visits) > 0 {
		v := c.Visits[0]
		if v.deadline().After(at) {
			break
		}
		if !v.Standing && at.Sub(v.Seen) >= visitInterval {
			heap.Pop(&c.Visits)
			delete(c.open, visitor{v.Separate, v.Way, v.Address})
			reports = append(reports, v.end())
		} else {
			v.tell(at)
			reports = append(reports, *v)
			heap.Fix(&c.Visits, 0)
		}
	}
	return reports
}

// A packet can make one visit due while thousands of others wait.
type deadlines []*Visit

func (q deadlines) Len() int { return len(q) }

func (q deadlines) Less(i, j int) bool { return q[i].deadline().Before(q[j].deadline()) }

func (q deadlines) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index = i
	q[j].index = j
}

func (q *deadlines) Push(x any) {
	v := x.(*Visit)
	v.index = len(*q)
	*q = append(*q, v)
}

func (q *deadlines) Pop() any {
	n := len(*q) - 1
	v := (*q)[n]
	(*q)[n] = nil
	*q = (*q)[:n]
	return v
}

// Only the observations need to survive a restart. Rebuild both indexes from them.
type savedCore struct {
	Last     int64
	Visits   deadlines
	Ended    []Visit
	Excluded []Key
	Recent   []*connection
}

func (c Core) MarshalJSON() ([]byte, error) {
	state := savedCore{
		Last: c.Last, Visits: c.Visits, Ended: c.Ended, Excluded: c.Excluded,
		Recent: make([]*connection, 0, len(c.recent)),
	}
	for _, r := range c.recent {
		state.Recent = append(state.Recent, r)
	}
	return json.Marshal(state)
}

func (c *Core) UnmarshalJSON(data []byte) error {
	var state savedCore
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	*c = Core{
		Last: state.Last, Visits: state.Visits, Ended: state.Ended, Excluded: state.Excluded,
		open:   make(map[visitor]*Visit, len(state.Visits)),
		recent: make(map[Key]*connection, len(state.Recent)),
	}
	for i, v := range c.Visits {
		v.index = i
		c.open[visitor{v.Separate, v.Way, v.Address}] = v
	}
	for _, r := range state.Recent {
		c.recent[r.Key] = r
	}
	return nil
}
