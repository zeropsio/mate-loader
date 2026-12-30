package watch

import (
	"encoding/json"
	"net/netip"
	"testing"
	"time"
)

var visitStart = time.Unix(1000000, 0).UTC()

func visitPacket() SYN {
	return SYN{Key: Key{Remote: netip.MustParseAddrPort("192.0.2.1:5000"), Local: netip.MustParseAddrPort("192.0.2.2:22")}}
}

func restoreCore(t *testing.T, c *Core) {
	t.Helper()
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var restored Core
	if err = json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	*c = restored
}

func oneReport(t *testing.T, c *Core, at time.Time) Visit {
	t.Helper()
	got := c.Due(at)
	if len(got) != 1 {
		t.Fatalf("at %v got %d reports, want one", at, len(got))
	}
	return got[0]
}

func TestFirstVisit(t *testing.T) {
	var c Core
	s := visitPacket()
	v, fresh := c.Opened(s, visitStart)
	if !fresh || v.Number != 1 || v.Newest != 1 || v.Times != 1 || v.Way != "ssh" || v.Address != s.Remote.Addr() || !v.Began.Equal(visitStart) || !v.Seen.Equal(visitStart) {
		t.Fatalf("first visit %+v", v)
	}
	restoreCore(t, &c)
	if next, ok := c.Next(); !ok || next.After(visitStart) {
		t.Errorf("first deadline %v, %v", next, ok)
	}
	if got := oneReport(t, &c, visitStart); got.Number != 1 || got.Ended != nil || c.Number() != 2 {
		t.Fatalf("first report %+v", got)
	}
}

func TestServiceVisits(t *testing.T) {
	for _, mode := range []string{"running", "restored"} {
		t.Run(mode, func(t *testing.T) {
			var c Core
			s := visitPacket()
			four, six := s.Remote.Addr(), netip.MustParseAddr("2001:db8::1")
			c.Opened(s, visitStart)
			if v := oneReport(t, &c, visitStart); v.Number != 1 || v.Address != four {
				t.Fatalf("first visit %+v", v)
			}
			if mode == "restored" {
				restoreCore(t, &c)
			}
			c.Addresses = Addresses{four: six}
			last := visitStart.Add(time.Second)
			if v, fresh := c.Opened(s, last); fresh || v.Number != 1 || v.Address != four || len(c.Due(last)) != 0 {
				t.Fatalf("repeated packet %+v, fresh %v", v, fresh)
			}
			at := last.Add(time.Second)
			s.Seq++
			c.Opened(s, at)
			if v := oneReport(t, &c, at); v.Number != 2 || v.Address != six || v.Times != 1 {
				t.Fatalf("new IPv4 connection %+v", v)
			}
			s.Remote = netip.AddrPortFrom(six, s.Remote.Port())
			c.Opened(s, at)
			if v := oneReport(t, &c, at); v.Number != 2 || v.Address != six || v.Times != 2 {
				t.Fatalf("IPv6 connection %+v", v)
			}
			if v := oneReport(t, &c, last.Add(15*time.Minute)); v.Number != 1 || v.Ended == nil || !v.Ended.Equal(last) {
				t.Fatalf("ended visit %+v", v)
			}
		})
	}
}

func TestRepeatedPacketAndLook(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	c.Due(visitStart)
	restoreCore(t, &c)
	at := visitStart.Add(time.Second)
	v, fresh := c.Opened(s, at)
	if fresh || v.Times != 1 || !v.Seen.Equal(at) {
		t.Errorf("repeated packet %+v, fresh %v", v, fresh)
	}
	if got := c.Standing([]Key{s.Key}, at.Add(time.Second)); len(got) != 0 || !v.Seen.Equal(at.Add(time.Second)) || len(c.Due(at.Add(time.Second))) != 0 {
		t.Errorf("look counted again %+v", v)
	}
}

func TestFirstLookAndPacket(t *testing.T) {
	for _, delay := range []time.Duration{-time.Millisecond, 0, time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			var c Core
			s := visitPacket()
			got := c.Standing([]Key{s.Key}, visitStart)
			if len(got) != 1 || got[0].Times != 1 || oneReport(t, &c, visitStart).Number != 1 {
				t.Fatal("missing initial visit")
			}
			restoreCore(t, &c)
			v, fresh := c.Opened(s, visitStart.Add(delay))
			want := 1
			if delay > 0 {
				want++
			}
			if fresh != (delay > 0) || v.Times != want || v.Seen.Before(visitStart) || v.Began.After(v.Seen) {
				t.Errorf("packet %+v, fresh %v", v, fresh)
			}
			restoreCore(t, &c)
			if v, again := c.Opened(s, visitStart.Add(time.Second)); again || v.Times != want {
				t.Errorf("read twice %+v", v)
			}
			s.Seq++
			if v, newConn := c.Opened(s, visitStart); !newConn || v.Times != want+1 || !v.Seen.Equal(visitStart.Add(time.Second)) {
				t.Errorf("changed sequence %+v", v)
			}
		})
	}
}

func TestVisitIdentity(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	s.Local = netip.MustParseAddrPort("192.0.2.3:22")
	v, fresh := c.Opened(s, visitStart)
	if !fresh || v.Number != 1 || v.Times != 2 {
		t.Errorf("second local address %+v", v)
	}
	s.Local = netip.MustParseAddrPort("192.0.2.3:65436")
	if v, _ := c.Opened(s, visitStart); v.Number != 3 || v.Way != "zerops" {
		t.Errorf("second way %+v", v)
	}
	s.Remote = netip.MustParseAddrPort("[2001:db8::1]:5000")
	if v, _ := c.Opened(s, visitStart); v.Number != 4 || v.Address != s.Remote.Addr() || len(c.Due(visitStart)) != 3 {
		t.Errorf("second address %+v", v)
	}
}

func TestVisitBurst(t *testing.T) {
	var c Core
	s := visitPacket()
	for i := range 7 {
		s.Remote = netip.AddrPortFrom(s.Remote.Addr(), uint16(5000+i))
		at := visitStart.Add(time.Duration(i) * 20 * time.Millisecond)
		c.Opened(s, at)
		restoreCore(t, &c)
		if i < 5 {
			v := oneReport(t, &c, at)
			if v.Number != 1 || v.Newest != int64(i+1) || v.Times != i+1 {
				t.Errorf("connection %d got %+v", i+1, v)
			}
		} else if len(c.Due(at)) != 0 {
			t.Errorf("reported connection %d too early", i+1)
		}
	}
	at := visitStart.Add(time.Second)
	if next, ok := c.Next(); !ok || !next.Equal(at) {
		t.Errorf("next %v, %v", next, ok)
	}
	if v := oneReport(t, &c, at); v.Times != 7 || v.Newest != 7 {
		t.Errorf("batch %+v", v)
	}
	at = at.Add(10 * time.Second)
	for i := range 6 {
		s.Seq++
		c.Opened(s, at)
		if n := len(c.Due(at)); (n == 1) != (i < 5) {
			t.Fatalf("after refill, connection %d got %d reports", i+1, n)
		}
	}
}

func TestStandingHour(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	c.Due(visitStart)
	for i := 1; i <= 120; i++ {
		at := visitStart.Add(time.Duration(i) * 30 * time.Second)
		c.Standing([]Key{s.Key}, at)
		if i == 29 {
			restoreCore(t, &c)
		}
		if i%30 != 0 {
			if len(c.Due(at)) != 0 {
				t.Fatalf("early report at look %d", i)
			}
		} else if v := oneReport(t, &c, at); v.Ended != nil || v.Times != 1 || !v.Seen.Equal(at) {
			t.Fatalf("standing %+v", v)
		}
	}
}

func TestVisitEnd(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	c.Due(visitStart)
	at := visitStart.Add(15*time.Minute - time.Second)
	c.Standing(nil, at)
	if len(c.Due(at)) != 0 {
		t.Fatal("ended early")
	}
	s.Seq++
	if v, _ := c.Opened(s, at); v.Number != 1 || v.Times != 2 {
		t.Errorf("before end %+v", v)
	}
	c.Due(at)
	restoreCore(t, &c)
	end := at.Add(15 * time.Minute)
	if next, ok := c.Next(); !ok || !next.Equal(end) {
		t.Errorf("end deadline %v, %v", next, ok)
	}
	if v := oneReport(t, &c, end); v.Ended == nil || !v.Ended.Equal(at) {
		t.Errorf("end %+v", v)
	}
	if _, ok := c.Next(); ok || len(c.Due(end)) != 0 {
		t.Error("ended visit remains")
	}
	if v, _ := c.Opened(s, end); v.Number != 3 || v.Times != 1 {
		t.Errorf("after end %+v", v)
	}
}

func TestOneStillStanding(t *testing.T) {
	var c Core
	a := visitPacket().Key
	b := a
	b.Remote = netip.MustParseAddrPort("192.0.2.1:5001")
	c.Standing([]Key{a, b}, visitStart)
	c.Due(visitStart)
	at := visitStart.Add(15 * time.Minute)
	c.Standing([]Key{b}, at)
	if v := oneReport(t, &c, at); v.Ended != nil || v.Times != 2 || !v.Seen.Equal(at) {
		t.Fatalf("one remaining %+v", v)
	}
}

func TestTriesForAnHour(t *testing.T) {
	var c Core
	s := visitPacket()
	var at time.Time
	reports := 0
	for i := range 72000 {
		at = visitStart.Add(time.Duration(i) * 50 * time.Millisecond)
		s.Seq++
		v, fresh := c.Opened(s, at)
		if !fresh || v.Number != 1 || v.Times != i+1 {
			t.Fatalf("try %d got %+v", i, v)
		}
		reports += len(c.Due(at))
	}
	if reports != 5+3599 {
		t.Errorf("got %d reports", reports)
	}
	if v := oneReport(t, &c, at.Add(15*time.Minute)); v.Times != 72000 || v.Ended == nil || !v.Ended.Equal(at) {
		t.Fatalf("last report %+v", v)
	}
}

func TestAnotherStart(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	c.Due(visitStart)
	c.AnotherStart()
	c.Skip(1000)
	restoreCore(t, &c)
	if v, fresh := c.Opened(s, visitStart); !fresh || v.Number != 1002 {
		t.Errorf("new start %+v", v)
	}
	got := c.Due(visitStart)
	if len(got) != 2 || got[0].Ended == nil || !got[0].Ended.Equal(visitStart) || got[1].Ended != nil {
		t.Fatalf("reports %+v", got)
	}
}

func TestKnownAndForgotten(t *testing.T) {
	var c Core
	k := visitPacket().Key
	c.Known(k)
	restoreCore(t, &c)
	if len(c.Standing([]Key{k}, visitStart)) != 0 || len(c.Due(visitStart)) != 0 {
		t.Error("counted an excluded connection")
	}
	c.Standing(nil, visitStart.Add(time.Minute))
	if len(c.Standing([]Key{k}, visitStart.Add(2*time.Minute))) != 1 {
		t.Error("absent connection still remembered")
	}
}

func TestRememberPacketForTwoMinutes(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	if _, fresh := c.Opened(s, visitStart.Add(119*time.Second)); fresh {
		t.Error("forgot early")
	}
	restoreCore(t, &c)
	if v, fresh := c.Opened(s, visitStart.Add(239*time.Second)); !fresh || v.Times != 2 {
		t.Errorf("after expiry %+v", v)
	}
}

func BenchmarkVisitSources(b *testing.B) {
	for b.Loop() {
		var c Core
		s := visitPacket()
		for i := range 5000 {
			s.Remote = netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, byte(i >> 8), byte(i)}), 5000)
			at := visitStart.Add(time.Duration(i) * 12 * time.Millisecond)
			c.Opened(s, at)
			if len(c.Due(at)) != 1 {
				b.Fatal("missing report")
			}
		}
	}
}

func TestOverdueEndBeforeNextPacket(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	c.Due(visitStart)
	at := visitStart.Add(16 * time.Minute)
	v, fresh := c.Opened(s, at)
	if !fresh || v.Number != 2 || v.Times != 1 || len(c.Due(at)) != 2 {
		t.Fatalf("after idle interval %+v", v)
	}
}

func TestMappedEndpoints(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Opened(s, visitStart)
	k := Key{Remote: netip.MustParseAddrPort("[::ffff:192.0.2.1]:5000"), Local: netip.MustParseAddrPort("[::ffff:192.0.2.2]:22")}
	if len(c.Standing([]Key{k}, visitStart)) != 0 {
		t.Fatal("counted mapped endpoints twice")
	}
}

func TestLastLookAtSameTimeWins(t *testing.T) {
	var c Core
	s := visitPacket()
	c.Standing([]Key{s.Key}, visitStart)
	c.Standing(nil, visitStart)
	restoreCore(t, &c)
	if len(c.Standing([]Key{s.Key}, visitStart.Add(2*time.Minute))) != 1 {
		t.Fatal("missing new connection")
	}
	c.Standing(nil, visitStart.Add(3*time.Minute))
	c.Due(visitStart.Add(4 * time.Minute))
	if len(c.recent) != 0 {
		t.Fatal("kept an absent connection")
	}
}

func TestStandingOrder(t *testing.T) {
	var c Core
	a := visitPacket().Key
	b := a
	b.Remote = netip.MustParseAddrPort("192.0.2.1:5001")
	c.Standing([]Key{a}, visitStart)
	c.Due(visitStart)
	at := visitStart.Add(15 * time.Minute)
	c.Standing([]Key{b, a}, at)
	if v := oneReport(t, &c, at); v.Number != 1 || v.Times != 2 {
		t.Fatalf("standing visit %+v", v)
	}
}

func TestKnownAfterCleanup(t *testing.T) {
	var c Core
	k := visitPacket().Key
	c.Due(visitStart)
	c.Known(k)
	at := visitStart.Add(time.Second)
	c.Due(at)
	restoreCore(t, &c)
	if len(c.Standing([]Key{k}, at.Add(2*time.Minute))) != 1 {
		t.Fatal("kept excluded connection beyond two minutes")
	}
}

func TestPacketStreamForgetsIdleKeys(t *testing.T) {
	var c Core
	s := visitPacket()
	for i := range 10 {
		s.Remote = netip.AddrPortFrom(s.Remote.Addr(), uint16(5000+i))
		c.Opened(s, visitStart.Add(time.Duration(i)*time.Minute))
	}
	if len(c.recent) != 2 {
		t.Fatalf("remembered %d connections, want two", len(c.recent))
	}
}

func TestUnwatchedStanding(t *testing.T) {
	var c Core
	k := visitPacket().Key
	k.Local = netip.MustParseAddrPort("192.0.2.2:80")
	if len(c.Standing([]Key{k}, visitStart)) != 0 || len(c.Due(visitStart)) != 0 {
		t.Error("counted a connection to an unwatched port")
	}
}
