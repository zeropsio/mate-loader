package systemd

import (
	"context"
	"testing"
)

func TestParseShow(t *testing.T) {
	s := ParseShow("ActiveState=active\nMainPID=1234\nNRestarts=7\nActiveEnterTimestamp=@1797914608\n")
	if s.Active != "active" || s.MainPID != 1234 || s.Restarts != 7 || s.Since.Unix() != 1797914608 {
		t.Fatalf("%+v", s)
	}
	if s.Waiting || s.Stale {
		t.Fatalf("%+v", s)
	}
	s = ParseShow("ActiveState=activating\nMainPID=0\nNRestarts=0\nActiveEnterTimestamp=\nSubState=auto-restart\nNeedDaemonReload=yes\nRestartSteps=6\nOOMPolicy=stop\n")
	if !s.Since.IsZero() || !s.Waiting || !s.Stale || s.Steps != 6 || s.OOMPolicy != "stop" {
		t.Fatalf("%+v", s)
	}
}

func TestFake(t *testing.T) {
	f := &Fake{}
	ctx := context.Background()
	f.Start(ctx, "mate-server@a")
	if s, _ := f.State(ctx, "mate-server@a"); s.Active != "active" {
		t.Fatal(s)
	}
	f.Stop(ctx, "mate-server@a")
	if s, _ := f.State(ctx, "mate-server@a"); s.Active != "inactive" {
		t.Fatal(s)
	}
	if c := f.Called(); len(c) != 2 || c[0] != "start mate-server@a" {
		t.Fatal(c)
	}
}
