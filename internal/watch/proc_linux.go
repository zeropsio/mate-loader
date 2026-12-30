package watch

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func Look() ([]Conn, error) { return look("/proc/net") }

func look(dir string) ([]Conn, error) {
	tcp, err := os.ReadFile(dir + "/tcp")
	if err != nil {
		return nil, err
	}
	tcp6, err := os.ReadFile(dir + "/tcp6")
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return append(ReadConns(tcp), ReadConns(tcp6)...), nil
}

func NginxOwns(inode uint64) (owned, known bool) { return nginxOwns("/proc", inode) }

func nginxOwns(root string, inode uint64) (owned, known bool) {
	processes, err := os.ReadDir(root)
	if err != nil {
		return false, false
	}
	target := "socket:[" + strconv.FormatUint(inode, 10) + "]"
	known = true
	for _, p := range processes {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		dir := root + "/" + p.Name()
		comm, err := os.ReadFile(dir + "/comm")
		if err != nil {
			if !os.IsNotExist(err) {
				known = false
			}
			continue
		}
		if string(comm) != "nginx\n" {
			continue
		}
		fds, err := os.ReadDir(dir + "/fd")
		if err != nil {
			known = false
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(dir + "/fd/" + fd.Name())
			if err != nil {
				known = false
				continue
			}
			if link == target {
				return true, true
			}
		}
	}
	return false, known
}

func Boot() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func ContainerStart() time.Time {
	pid, err := os.ReadFile("/proc/1/stat")
	if err != nil {
		return time.Now()
	}
	stat, err := os.ReadFile("/proc/stat")
	if t, ok := startTime(string(pid), string(stat)); err == nil && ok {
		return t
	}
	return time.Now()
}

func startTime(pid, stat string) (time.Time, bool) {
	// The process name can itself contain spaces and closing parentheses.
	end := strings.LastIndexByte(pid, ')')
	fields := strings.Fields(pid[end+1:])
	if end < 0 || len(fields) < 20 {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	for line := range strings.Lines(stat) {
		if s, ok := strings.CutPrefix(line, "btime "); ok {
			boot, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			// Linux reports process start in hundredths of a second on both architectures.
			return time.Unix(boot, int64(ticks)*int64(10*time.Millisecond)), err == nil
		}
	}
	return time.Time{}, false
}

func SystemStopping(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "is-system-running")
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out)) == "stopping"
}
