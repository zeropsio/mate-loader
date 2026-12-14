package record

import (
	"fmt"
	"testing"
	"time"
)

// TestNext_EveryPhaseEveryEvent walks the whole table: every pair not listed is refused.
func TestNext_EveryPhaseEveryEvent(t *testing.T) {
	phases := []Phase{Idle, Starting, Exiting, Go, Committing}
	events := []Event{EvStart, EvPrepared, EvOldGone, EvJudged, EvAcked, EvAbandon, EvCold}
	allowed := map[[2]string]Phase{
		{"idle", "start"}: Starting, {"idle", "cold"}: Go,
		{"starting", "prepared"}: Exiting, {"starting", "abandon"}: Idle,
		{"exiting", "old-gone"}: Go, {"exiting", "abandon"}: Idle,
		{"go", "judged"}: Committing, {"go", "abandon"}: Idle,
		{"committing", "acked"}: Idle,
	}
	for _, p := range phases {
		for _, e := range events {
			n, err := Next(p, e)
			want, ok := allowed[[2]string{string(p), string(e)}]
			if ok != (err == nil) || (ok && n != want) {
				t.Errorf("%s + %s = %s, %v; want %v %s", p, e, n, err, ok, want)
			}
		}
	}
}

func TestCommit_CommittingIsTheNewPair(t *testing.T) {
	r := New()
	r.Committed["mate"] = Version{"0.16.1", "a"}
	r.Attempt = &Attempt{Seq: 1, Pair: map[string]Version{"mate": {"0.16.2", "b"}, "zcp": {"9.1.0", "c"}}}
	r.Commit()
	if r.Committed["mate"].Version != "0.16.2" || r.Previous["mate"].Version != "0.16.1" || r.ZcpGen != 1 {
		t.Fatalf("commit: %+v", r)
	}
}

func TestMarkFailed_NeverTheCommittedAndBacksOff(t *testing.T) {
	r := New()
	r.Committed["mate"] = Version{"0.16.1", "a"}
	now := time.Unix(0, 0)
	if r.MarkFailed("mate", "0.16.1", "bad-artifact", "x", now) {
		t.Fatal("committed version marked")
	}
	r.MarkFailed("mate", "0.16.2", "transient", "net", now)
	if ok, _ := r.Eligible("mate", "0.16.2", now.Add(30*time.Second)); ok {
		t.Fatal("eligible inside backoff")
	}
	if ok, _ := r.Eligible("mate", "0.16.2", now.Add(61*time.Second)); !ok {
		t.Fatal("not eligible after backoff")
	}
	r.MarkFailed("mate", "0.16.3", "bad-artifact", "judge", now)
	if ok, _ := r.Eligible("mate", "0.16.3", now.Add(1000*time.Hour)); ok {
		t.Fatal("bad artifact eligible")
	}
}

func TestStore_RoundTripAndNewerSchema(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	r, err := s.Load()
	if err != nil || r.Phase != Idle {
		t.Fatalf("empty load: %v", err)
	}
	r.Committed["zcp"] = Version{"9.1.0", "x"}
	if err := s.EnsureReserve(); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
	r2, err := s.Load()
	if err != nil || r2.Committed["zcp"].Version != "9.1.0" {
		t.Fatalf("round trip: %v %+v", err, r2)
	}
	r2.Schema = Schema + 1
	_ = s.Save(r2)
	r3, err := s.Load()
	if err != ErrNewerSchema || r3.Committed["zcp"].Version != "9.1.0" {
		t.Fatalf("newer schema: %v", err)
	}
}

// a receipt listed once and then gone ends the press failed, so the cap drops finished
// receipts first and never an open one.
func TestReceiptCapKeepsOpen(t *testing.T) {
	r := &Record{}
	now := time.Now()
	r.Receipt("open", "update", now)
	for i := 0; i < 60; i++ {
		rc := r.Receipt(fmt.Sprintf("done-%d", i), "restart", now)
		rc.Done = true
	}
	if len(r.Receipts) != 50 {
		t.Fatalf("%d receipts, want 50", len(r.Receipts))
	}
	if r.Receipts[0].ID != "open" || r.Receipts[len(r.Receipts)-1].ID != "done-59" {
		t.Fatalf("first %s last %s", r.Receipts[0].ID, r.Receipts[len(r.Receipts)-1].ID)
	}
}

// Auditor 12-14 #2: a request recorded before decisions existed is decided, never a nil dereference.
func TestDecideWithoutADecision(t *testing.T) {
	q := Request{ID: "old", Kind: "update", Targets: map[string]string{"mate": ""}}
	q.Decide("mate", "1.1.0")
	if q.Target("mate") != "1.1.0" || q.Targets["mate"] != "1.1.0" {
		t.Fatalf("%+v", q)
	}
}
