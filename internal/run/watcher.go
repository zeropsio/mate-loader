package run

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/units"
)

const watchUnit = "mate-watch.service"
const watchText = `[Unit]
Description=Zerops Mate: who comes into this server
Before=zerops-zembed.service
StartLimitIntervalSec=0

[Service]
Type=notify
ExecCondition=` + units.LoaderLink + ` watch --can
ExecStart=` + units.LoaderLink + ` watch
User=` + units.DefaultUser + `
AmbientCapabilities=CAP_NET_RAW
CapabilityBoundingSet=CAP_NET_RAW
NoNewPrivileges=yes
FileDescriptorStoreMax=8
Restart=always
RestartSec=1
TimeoutStartSec=2
TimeoutStopSec=3
WatchdogSec=30
OOMScoreAdjust=-500

[Install]
WantedBy=multi-user.target
`

func currentLoader() bool {
	self, err := os.Stat("/proc/self/exe")
	if err != nil {
		return false
	}
	linked, err := os.Stat(units.LoaderLink)
	return err == nil && os.SameFile(self, linked)
}

func (r *Runner) ensureWatcher(ctx context.Context) {
	current := r.Cfg.CurrentLoader
	if current == nil {
		current = currentLoader
	}
	if r.Cfg.UnitDir == "" || !current() {
		return
	}
	if err := watchFolder(filepath.Join(r.Cfg.Dir, "watch")); err != nil {
		r.logf("watch folder: %v", err)
	}
	if err := r.watchService(ctx); err != nil {
		r.logf("%s: %v", watchUnit, err)
	}
}

func watchFolder(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if info.Mode() != os.ModeDir|0o700 {
		if err := os.Chmod(path, 0o700); err != nil {
			return err
		}
	}
	owner, err := user.Lookup(units.DefaultUser)
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(owner.Uid)
	if err != nil {
		return err
	}
	if int(info.Sys().(*syscall.Stat_t).Uid) != uid {
		return os.Chown(path, uid, -1)
	}
	return nil
}

func (r *Runner) watchService(ctx context.Context) error {
	path := filepath.Join(r.Cfg.UnitDir, watchUnit)
	data, err := os.ReadFile(path)
	changed := err != nil || string(data) != watchText
	if changed {
		if err := record.WriteAtomic(path, []byte(watchText), 0o644); err != nil {
			return err
		}
	}
	link := filepath.Join(r.Cfg.UnitDir, "multi-user.target.wants", watchUnit)
	const want = "../" + watchUnit
	target, _ := os.Readlink(link)
	linked := false
	if target != want {
		if err := symlink(want, link); err != nil {
			r.logf("enable %s: %v", watchUnit, err)
		} else {
			linked = true
		}
	}
	st, err := r.SD.State(ctx, watchUnit)
	if err != nil {
		return err
	}
	if changed || linked || st.Stale {
		if err := r.SD.Reload(ctx); err != nil {
			return err
		}
	}
	if st.Active != "active" {
		return r.SD.Start(ctx, watchUnit)
	}
	// A run can end after reload and before restart. systemctl reports whole seconds.
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if changed || st.Stale || !st.Since.IsZero() && info.ModTime().Unix() > st.Since.Unix() {
		return r.SD.Restart(ctx, watchUnit)
	}
	return nil
}
