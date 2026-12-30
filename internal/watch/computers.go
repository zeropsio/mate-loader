package watch

import (
	"net/netip"
	"slices"
	"time"
)

const (
	proofWindow = 10 * time.Second
	// A busy Mate starts a link slowly. A late proof is as good: whoever holds the address now held it then.
	lateProof = 30 * time.Second
)

type computer struct {
	Key    Key
	Number int64
	At     time.Time
}

func (w *owner) visit(v Visit, at time.Time) {
	w.announce(closing{Number: v.Newest, Kind: "visit", At: at, Visit: v.Number, Way: v.Way, Address: v.Address.String()})
}

func (w *owner) vouch(r *connection) bool {
	if !w.vouched || r.Key.Local.Port() != PortSSH || !w.computers[r.Key.Remote.Addr()] {
		return false
	}
	r.Computer = w.Core.Number()
	r.Address = r.Key.Remote.Addr()
	w.saveComputer = true
	w.announce(closing{Number: r.Computer, Kind: "visit", At: r.First, Visit: r.Computer, Way: "ssh", Address: r.Address.String(), Computer: true})
	if r.First.Sub(w.Proved[r.Address]).Abs() > proofWindow {
		w.Waiting = append(w.Waiting, computer{r.Key, r.Computer, r.First})
	}
	return true
}

func (w *owner) mine(a netip.Addr, now time.Time) {
	if w.Proved == nil {
		w.Proved = make(map[netip.Addr]time.Time)
	}
	w.Proved[a] = now
	w.Waiting = slices.DeleteFunc(w.Waiting, func(p computer) bool {
		return p.Key.Remote.Addr() == a && now.Sub(p.At) <= lateProof
	})
}

func (w *owner) expire(now time.Time) {
	for a, t := range w.Proved {
		if now.Sub(t) > proofWindow {
			delete(w.Proved, a)
		}
	}
	w.Waiting = slices.DeleteFunc(w.Waiting, func(p computer) bool {
		if now.Before(p.At.Add(lateProof)) {
			return false
		}
		r := w.Core.recent[p.Key]
		if r == nil || r.Computer != p.Number {
			r = &connection{Key: p.Key, Computer: p.Number, Address: p.Key.Remote.Addr(), Seen: p.At}
		}
		r.Excluded = false
		v := w.Core.visit(r, p.At, false, p.Number)
		w.visit(*v, p.At)
		return true
	})
}
