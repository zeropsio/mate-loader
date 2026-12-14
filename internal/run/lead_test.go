package run

import (
	"errors"
	"strings"
	"testing"
)

// Lead 12-14 #1: a held Mate with a pending request for its committed version refuses the newer
// offered version no request named.
func TestHeldMateRefusesAVersionNoRequestNamed(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	w.request("u1", "update", map[string]string{"mate": "1.0.0"}, nil)
	w.runOnce()
	if w.serving().version != "1.0.0" || !strings.Contains(w.rec().Waiting["mate"], "held") {
		t.Fatalf("serving %+v waiting %v\n%s", w.serving(), w.rec().Waiting, w.logText())
	}
}

// Lead 12-14 #1: a request admitted while the origin does not read admits nothing; GitHub's newest is
// not installed on a held Mate in its name.
func TestUndecidedRequestAdmitsNothing(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	w.request("u1", "update", map[string]string{"mate": "1.1.0"}, nil)
	w.runner = w.newRunner()
	w.runner.Cfg.Origin, w.runner.Cfg.OriginErr, w.runner.Cfg.Production = "", errors.New("store unreadable"), true
	w.runner.Index = &fakeIndex{w: w, offers: map[string]Offer{"mate": w.offer("mate", "1.2.0", nil)}}
	if err := w.runner.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w.serving().version != "1.0.0" {
		t.Fatalf("an undecided request installed %+v\n%s", w.serving(), w.logText())
	}
}

// Lead 12-14 #2: zcp commits, the Mate waits busy, then HQ withdraws that zcp: the committed target
// stays committed and the request ends committed once the Mate is.
func TestWithdrawalKeepsACommittedTarget(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.busy = true
	w.hqOffers("hold", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil), "zcp": w.offer("zcp", "9.1.0", nil)})
	w.runOnce()
	w.request("u1", "update", map[string]string{"mate": "", "zcp": ""}, nil)
	w.runOnce()
	if w.rec().Committed["zcp"].Version != "9.1.0" || w.serving().version != "1.0.0" {
		t.Fatalf("committed %v serving %+v\n%s", w.rec().Committed, w.serving(), w.logText())
	}
	w.busy = false
	w.hq.ans.Withdrawn = []string{"zcp@9.1.0"}
	w.runOnce()
	rc := receipt(w, "u1")
	if rc.Outcome["zcp"].State != "committed" || rc.Result != "committed" || w.serving().version != "1.1.0" {
		t.Fatalf("receipt %+v serving %+v\n%s", rc, w.serving(), w.logText())
	}
}

// Lead 12-14 #3: a restart that meets a busy Mate waits in state.json in the one busy shape, like a
// handover's, not only in its receipt.
func TestRestartBusyWaitsInState(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.hq.err = errors.New("down")
	w.busy = true
	w.request("r1", "restart", nil, nil)
	w.runOnce()
	if s := w.state(); s.Waiting["mate"] != BusyPrefix+"a turn is running" {
		t.Fatalf("waiting %v\n%s", s.Waiting, w.logText())
	}
}

// Lead 12-14 #3: a handover that meets a busy Mate waits in the same shape.
func TestHandoverBusyWaitsInTheOneShape(t *testing.T) {
	w := newWorld(t)
	w.installed("1.0.0", "9.0.0", true)
	w.busy = true
	w.hqOffers("auto", map[string]Offer{"mate": w.offer("mate", "1.1.0", nil)})
	w.runOnce()
	if s := w.state(); s.Waiting["mate"] != BusyPrefix+"a turn is running" {
		t.Fatalf("waiting %v", s.Waiting)
	}
}
