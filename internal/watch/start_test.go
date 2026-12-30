package watch

import (
	"encoding/json"
	"regexp"
	"testing"
	"time"
)

func snapshot(t *testing.T, s State) []byte {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBegin(t *testing.T) {
	mark := visitStart
	now := mark.Add(time.Hour)
	future := now.Add(time.Minute)
	for _, tc := range []struct {
		name                                                string
		memory, socket, otherBoot, clean, listened, refused bool
		mark, from                                          time.Time
	}{
		{"planned restart after an hour", true, true, false, false, false, false, mark, time.Time{}},
		{"lost socket", true, false, false, false, false, false, mark, mark},
		{"memory from another boot", true, true, true, false, false, false, mark, mark},
		{"old memory without socket", true, false, true, false, false, false, mark, mark},
		{"clean stop", false, false, true, true, false, false, mark, time.Time{}},
		{"cannot clear clean", false, false, true, true, false, true, mark, mark},
		{"already listening", false, false, true, true, true, false, mark, mark},
		{"same boot", false, false, false, true, false, false, mark, mark},
		{"unclean stop", false, false, true, false, false, false, mark, mark},
		{"disk with socket", false, true, false, false, false, false, mark, mark},
		{"clock went back", false, false, false, false, false, false, future, now},
		{"clock went back without socket", true, false, false, false, false, false, future, now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := State{Container: "abcdefghijklmnopqrst", Boot: "current", Mark: tc.mark, Clean: tc.clean}
			if tc.otherBoot {
				old.Boot = "previous"
			}
			old.Core.Opened(visitPacket(), mark)
			old.Outbox.Variables(old.Core.Number(), mark)
			calls := 0
			f := Found{Boot: "current", Now: now, Socket: tc.socket, Listened: tc.listened, Status: Whole, TakeClean: func() bool { calls++; return !tc.refused }}
			if tc.memory {
				f.Memory = &old
			} else {
				f.Disk = old
			}
			s, gap, look := Begin(f)
			if gap.Unknown || (gap.From == nil) != tc.from.IsZero() || gap.From != nil && !gap.From.Equal(tc.from) {
				t.Errorf("missed %+v, want from %v", gap, tc.from)
			}
			wantCalls := 0
			if tc.clean && tc.otherBoot && !tc.listened {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Errorf("cleared clean %d times", calls)
			}
			if s.Clean || s.Boot != f.Boot || s.Container != old.Container || s.Outbox.Container != old.Container || !s.Mark.Equal(now) || look {
				t.Errorf("wrong state at start %+v", s)
			}
			n := int64(3)
			if !tc.memory || tc.otherBoot {
				n += 1000
				if len(s.Core.Visits) != 0 || len(s.Core.Ended) != 1 || !s.Core.Ended[0].Ended.Equal(mark) {
					t.Error("open visit did not end at last observation")
				}
			} else if len(s.Core.Visits) != 1 {
				t.Error("lost open visit")
			}
			items := s.Outbox.Items
			if len(items) != 2 || !items[0].Variables || items[1].Started == nil || items[1].Number != n || s.Core.Last != n || !items[1].Started.At.Equal(now) {
				t.Fatalf("expected pending item and start %d, got %v", n, items)
			}
			want, _ := json.Marshal(gap.From)
			if string(items[1].Started.MissedFrom) != string(want) {
				t.Error("wrong missedFrom")
			}
		})
	}
}

func TestBeginWithoutState(t *testing.T) {
	var previous string
	for name, status := range map[string]DiskStatus{"missing": None, "unreadable": Unreadable} {
		t.Run(name, func(t *testing.T) {
			s, gap, _ := Begin(Found{Status: status, Now: visitStart.Add(time.Minute), ContainerStart: visitStart})
			if !regexp.MustCompile("^[a-z0-9]{20}$").MatchString(s.Container) || s.Container == previous || s.Outbox.Container != s.Container {
				t.Error("expected a fresh container")
			}
			previous = s.Container
			if len(s.Outbox.Items) != 1 || s.Outbox.Items[0].Number != 1 || s.Outbox.Items[0].Started == nil {
				t.Fatal("missing first start")
			}
			from := s.Outbox.Items[0].Started.MissedFrom
			if status == None {
				if gap.Unknown || gap.From == nil || !gap.From.Equal(visitStart) || len(from) == 0 {
					t.Error("expected container start")
				}
			} else if !gap.Unknown || gap.From != nil || len(from) != 0 {
				t.Error("expected unknown start")
			}
		})
	}
}

func TestInterruptedReading(t *testing.T) {
	now := visitStart.Add(time.Minute)
	reading := now.Add(-time.Second)
	old := State{Boot: "same", Reading: &reading, LastReading: visitStart}
	s, gap, look := Begin(Found{Socket: true, Memory: &old, Boot: old.Boot, Now: now})
	if !look || gap != (Missed{}) || s.Reading != nil || len(s.Outbox.Items) != 2 {
		t.Fatal("interrupted reading needs a look and a separate interval")
	}
	var got *span
	for _, i := range s.Outbox.Items {
		if i.Unwatched != nil {
			got = i.Unwatched
		}
	}
	if got == nil || !got.From.Equal(visitStart) || !got.To.Equal(now) {
		t.Fatalf("interval %+v", got)
	}
}

func TestCleanOnlyOnce(t *testing.T) {
	var disk Disk
	path := t.TempDir() + "/state"
	old := State{Container: "abcdefghijklmnopqrst", Boot: "old", Clean: true, Mark: visitStart}
	if err := disk.Save(path, snapshot(t, old)); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		saved, status := disk.Load(path)
		f := Found{Boot: "new", Now: visitStart.Add(time.Minute), Disk: saved, Status: status, TakeClean: func() bool {
			saved.Clean = false
			return disk.Save(path, snapshot(t, saved)) == nil
		}}
		_, gap, _ := Begin(f)
		if gap.Unknown || attempt == 0 && gap.From != nil || attempt == 1 && (gap.From == nil || !gap.From.Equal(old.Mark)) {
			t.Errorf("attempt %d missed %+v", attempt, gap)
		}
	}
}
