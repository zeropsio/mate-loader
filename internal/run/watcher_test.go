package run

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/mate-loader/internal/systemd"
	"github.com/zeropsio/mate-loader/internal/units"
)

func TestWatcher(t *testing.T) {
	const (
		reload  = "daemon-reload"
		start   = "start mate-watch.service"
		restart = "restart mate-watch.service"
	)
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"first run", []string{reload, start}},
		{"second run", nil},
		{"cut before reload", []string{reload, restart}},
		{"cut after reload", []string{restart}},
		{"missing link", []string{reload}},
		{"wrong link", []string{reload}},
		{"blocked link", []string{reload, start}},
		{"changed text", []string{reload, restart}},
		{"masked", []string{reload, start}},
		{"removed", []string{reload, start}},
		{"inactive", []string{start}},
		{"trial", nil},
		{"no unit directory", nil},
		{"unwritable folder", []string{reload, start}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd := &systemd.Fake{}
			r := Runner{SD: sd, Cfg: Config{
				Dir: t.TempDir(), UnitDir: t.TempDir(),
				CurrentLoader: func() bool { return tc.name != "trial" },
			}}
			unit := filepath.Join(r.Cfg.UnitDir, watchUnit)
			link := filepath.Join(r.Cfg.UnitDir, "multi-user.target.wants", watchUnit)
			folder := filepath.Join(r.Cfg.Dir, "watch")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "trial", "first run":
			case "no unit directory":
				r.Cfg.UnitDir = ""
			case "blocked link":
				must(os.WriteFile(filepath.Dir(link), nil, 0o600))
			case "unwritable folder":
				must(os.WriteFile(folder, nil, 0o600))
			default:
				r.ensureWatcher(t.Context())
				sd.Calls = nil
				switch tc.name {
				case "cut before reload", "cut after reload":
					sd.SetState(watchUnit, systemd.State{Active: "active", Stale: tc.name == "cut before reload", Since: time.Unix(1, 0)})
				case "missing link", "wrong link":
					must(os.Remove(link))
					if tc.name == "wrong link" {
						must(os.Symlink("../other.service", link))
					}
				case "changed text":
					must(os.WriteFile(unit, []byte("[Service]\n"), 0o644))
				case "inactive", "masked", "removed":
					sd.SetState(watchUnit, systemd.State{Active: "inactive"})
					if tc.name != "inactive" {
						must(os.Remove(unit))
					}
					if tc.name == "masked" {
						must(os.Symlink(os.DevNull, unit))
					}
				}
			}
			r.ensureWatcher(t.Context())
			if got := sd.Called(); !slices.Equal(got, tc.want) {
				t.Errorf("calls %v, want %v", got, tc.want)
			}
			if tc.name == "trial" || tc.name == "no unit directory" {
				for _, path := range []string{unit, link, folder} {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Errorf("expected %s to be absent, got %v", path, err)
					}
				}
				return
			}
			data, err := os.ReadFile(unit)
			must(err)
			if string(data) != watchText {
				t.Error("wrong unit text")
			}
			if tc.name != "blocked link" {
				target, err := os.Readlink(link)
				must(err)
				if target != "../mate-watch.service" {
					t.Error(target)
				}
			}
			if tc.name != "unwritable folder" {
				info, err := os.Stat(folder)
				must(err)
				if !info.IsDir() || info.Mode().Perm() != 0o700 {
					t.Error(info.Mode())
				}
			}
		})
	}
}

func TestWatcherText(t *testing.T) {
	lines := strings.Split(watchText, "\n")
	for _, line := range []string{
		"Before=zerops-zembed.service", "TimeoutStartSec=2", "User=" + units.DefaultUser,
		"ExecCondition=" + units.LoaderLink + " watch --can",
		"ExecStart=" + units.LoaderLink + " watch",
	} {
		if !slices.Contains(lines, line) {
			t.Errorf("missing %s", line)
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "StateDirectory=") || strings.Contains(line, "zerops-zembed.service") && line != "Before=zerops-zembed.service" {
			t.Errorf("unexpected %s", line)
		}
	}
}
