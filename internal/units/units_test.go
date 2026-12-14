package units

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func has(t *testing.T, unit, text string, lines ...string) {
	t.Helper()
	got := strings.Split(text, "\n")
	for _, l := range lines {
		if !slices.Contains(got, l) {
			t.Errorf("%s lacks %q", unit, l)
		}
	}
}

// §3's unit list, C5, C10, C11.
func TestRenderFixedText(t *testing.T) {
	u := Render(LaunchEnv{})
	if len(u) != 8 {
		t.Fatalf("%d units", len(u))
	}
	has(t, Socket, u[Socket], "ListenStream=127.0.0.1:3773", "Service=mate-socket-hold.service")
	has(t, SocketHold, u[SocketHold], "Type=oneshot", "ExecStart=/bin/true", "RemainAfterExit=yes")
	has(t, Slot, u[Slot],
		"Sockets=mate-server.socket", "Restart=no", "WatchdogSec=60", "NotifyAccess=all", "TasksMax=1600",
		"KillMode=control-group", "OnFailure=mate-loader-wake.service", "Type=notify", "TimeoutStartSec=20min", "NotifyAccess=all", "User=zerops",
		"WorkingDirectory=/var/www", "Environment=MATE_LOADER=1", "Environment=MATE_SLOT=%i",
		"ExecStart=/usr/local/lib/mate-loader/mate-loader gate-exec %i -- serve --mode web --host 127.0.0.1 --port 3773 --base-dir /home/zerops/.t3 --no-browser --auto-bootstrap-project-from-cwd /var/www")
	has(t, Loader, u[Loader], "Type=oneshot", "ExecStart=/usr/local/sbin/mate-boot run", "TimeoutStartSec=30min",
		"Restart=on-failure", "RestartSec=3", "RestartSteps=6", "RestartMaxDelaySec=10min")
	has(t, Wake, u[Wake], "Type=oneshot", "ExecStart=/usr/local/sbin/mate-boot wake")
	// five requests in a second hit the default start limit; the path unit then failed for good
	has(t, Wake, u[Wake], "StartLimitIntervalSec=0")
	has(t, Timer, u[Timer], "OnUnitInactiveSec=10min", "RandomizedDelaySec=10min", "Unit=mate-loader.service")
	has(t, InboxPath, u[InboxPath], "DirectoryNotEmpty=/var/lib/mate-loader/inbox", "Unit=mate-loader-wake.service")
	has(t, ZcpWork, u[ZcpWork], "Type=notify", "Restart=always", "ExecStart=/var/lib/mate-loader/zcp-work work")
	if strings.Contains(u[ZcpWork], "ZCP_WORK_HOLD") {
		t.Fatal("zcp-work still held (revision 7 D9)")
	}
	for n, text := range u {
		if strings.Contains(text, "VERSION") {
			t.Errorf("%s carries a version variable", n)
		}
	}
}

func TestRenderOtherHomeAndQuoting(t *testing.T) {
	u := Render(LaunchEnv{User: "me", Home: "/home/a b"})
	has(t, Slot, u[Slot], "User=me", "Environment=\"HOME=/home/a b\"")
	if !strings.Contains(u[Slot], "--base-dir \"/home/a b/.t3\"") {
		t.Fatal(u[Slot])
	}
}

// C3b, row A1: today's environment plus the loader's, the contract over the store, the loader's
// fixed variables over both; attempt and version variables never come from the store.
func TestWriteOnlyWhenDifferent(t *testing.T) {
	d := t.TempDir()
	ch, err := Write(d, LaunchEnv{})
	if err != nil || len(ch) != 8 {
		t.Fatal(ch, err)
	}
	if ch, _ := Write(d, LaunchEnv{}); len(ch) != 0 {
		t.Fatalf("rewrote unchanged units: %v", ch)
	}
	os.WriteFile(filepath.Join(d, Timer), []byte("edited"), 0o644)
	if ch, _ := Write(d, LaunchEnv{}); len(ch) != 1 || ch[0] != Timer {
		t.Fatalf("changed %v", ch)
	}
}
