package watch

import (
	"crypto/rand"
	"strings"
	"time"
)

type Found struct {
	Socket              bool
	Memory              *State
	Disk                State
	Status              DiskStatus
	Boot                string
	Now, ContainerStart time.Time
	Listened            bool
	TakeClean           func() bool
}

func Begin(f Found) (State, Missed, bool) {
	var s State
	var missed Missed
	if f.Memory != nil {
		s = *f.Memory
	} else if f.Status == Whole {
		s = f.Disk
	}
	continued := f.Memory != nil && s.Boot == f.Boot
	look := continued && f.Socket && s.Reading != nil
	switch {
	case f.Memory == nil && f.Status != Whole:
		s.Container = strings.ToLower(rand.Text()[:20])
		if f.Status == Unreadable {
			missed.Unknown = true
		} else {
			missed.From = &f.ContainerStart
		}
	case continued && f.Socket:
	default:
		if !continued {
			s.Core.AnotherStart()
			s.Core.Skip(1000)
		}
		clean := !f.Socket && s.Boot != f.Boot && s.Clean && !f.Listened && f.TakeClean != nil && f.TakeClean()
		if !clean {
			from := s.Mark
			if from.After(f.Now) {
				from = f.Now
			}
			missed.From = &from
		}
	}
	s.Outbox.Container = s.Container
	s.Outbox.Started(s.Core.Number(), f.Now, missed)
	if look {
		s.Outbox.Unwatched(s.Core.Number(), s.LastReading, f.Now, f.Now)
	}
	if !continued || !f.Socket || s.LastReading.IsZero() {
		s.LastReading = f.Now
	}
	s.Reading = nil
	s.Clean = false
	s.Mark = f.Now
	s.Boot = f.Boot
	return s, missed, look
}
