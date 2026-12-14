package systemd

import (
	"context"
	"testing"
)

func TestParseShow(t *testing.T) {
	s := ParseShow("ActiveState=active\nMainPID=1234\n")
	if s.Active != "active" || s.MainPID != 1234 {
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
