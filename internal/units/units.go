// Package units holds the fixed unit text mate-boot writes (design §3, C5, C10, C11). The server's
// environment that changes (the live env store, which carries secrets and is rewritten by the
// platform) is read when a slot starts, by the gate shim through internal/launchenv, never baked
// into a unit file.
package units

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/zeropsio/mate-loader/internal/record"
)

// Paths on the container.
const (
	StoreDir     = "/var/lib/mate-loader"
	LoaderLink   = "/usr/local/lib/mate-loader/mate-loader" // symlink mate-boot keeps to loader/good
	BootPath     = "/usr/local/sbin/mate-boot"
	ZcpWorkLink  = StoreDir + "/zcp-work" // C11
	InboxDir     = StoreDir + "/inbox"
	StateFile    = StoreDir + "/state.json"
	SystemdDir   = "/etc/systemd/system"
	ServeHost    = "127.0.0.1"
	ServePort    = 3773
	BasePath     = "/mate"
	WorkspaceDir = "/var/www"
	DefaultUser  = "zerops"
	DefaultHome  = "/home/zerops"
	DefaultPATH  = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// Unit names.
const (
	Socket     = "mate-server.socket"
	SocketHold = "mate-socket-hold.service"
	Slot       = "mate-server@.service"
	Loader     = "mate-loader.service"
	Wake       = "mate-loader-wake.service"
	Timer      = "mate-loader.timer"
	InboxPath  = "mate-loader-inbox.path"
	ZcpWork    = "zcp-work.service"
)

// Enabled are the units mate-boot enables (the slots are started only by the loader).
var Enabled = []string{Socket, Timer, InboxPath, Loader, ZcpWork}

// LaunchEnv is what differs between containers in the unit text: the user the server runs as and
// its home. Zero fields take the defaults (user zerops, /home/zerops).
type LaunchEnv struct {
	User string
	Home string
}

func (l LaunchEnv) norm() LaunchEnv {
	if l.User == "" {
		l.User = DefaultUser
	}
	if l.Home == "" {
		l.Home = DefaultHome
	}
	return l
}

// BaseDir is the server's data directory (today's --base-dir).
func (l LaunchEnv) BaseDir() string { return filepath.Join(l.norm().Home, ".t3") }

// ServeArgs is today's ServeArgv after the binary (zcp internal/mate ServeArgv): the slot unit
// carries it after "--" and the shim execs <package dir>/package/bin/mate with it (C11).
func (l LaunchEnv) ServeArgs() []string {
	return []string{"serve", "--mode", "web", "--host", ServeHost, "--port", strconv.Itoa(ServePort),
		"--base-dir", l.BaseDir(), "--no-browser", "--auto-bootstrap-project-from-cwd", WorkspaceDir}
}

// systemdQuote quotes one ExecStart argument when it needs it.
func systemdQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'\\$%;") {
		return s
	}
	r := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "$$", "%", "%%")
	return "\"" + r.Replace(s) + "\""
}

// Render returns every unit's fixed text by file name.
func Render(l LaunchEnv) map[string]string {
	l = l.norm()
	var exec []string
	for _, a := range l.ServeArgs() {
		exec = append(exec, systemdQuote(a))
	}
	envLines := func(kv ...string) string {
		var b strings.Builder
		for _, e := range kv {
			if e == "MATE_SLOT=%i" { // the one systemd specifier we mean
				b.WriteString("Environment=" + e + "\n")
				continue
			}
			b.WriteString("Environment=" + systemdQuote(e) + "\n")
		}
		return b.String()
	}
	head := "# Written by mate-boot (the release loader's bootstrap). Do not edit: it is rewritten when it differs.\n"
	return map[string]string{
		Socket: head + `[Unit]
Description=Mate server socket (held while no server runs)

[Socket]
ListenStream=` + ServeHost + ":" + strconv.Itoa(ServePort) + `
Service=` + SocketHold + `
NoDelay=true

[Install]
WantedBy=sockets.target
`,
		SocketHold: head + `[Unit]
Description=Holds mate-server.socket so a connection waits instead of starting anything

[Service]
Type=oneshot
ExecStart=/bin/true
RemainAfterExit=yes
`,
		Slot: head + `[Unit]
Description=Mate server, slot %i (started only by the loader, through the gate)
Requires=` + Socket + `
After=` + Socket + `
OnFailure=` + Wake + `

[Service]
Type=notify
TimeoutStartSec=20min
Sockets=` + Socket + `
ExecStart=` + LoaderLink + ` gate-exec %i -- ` + strings.Join(exec, " ") + `
User=` + l.User + `
WorkingDirectory=` + WorkspaceDir + `
` + envLines("HOME="+l.Home, "PATH="+DefaultPATH, "MATE_LOADER=1", "MATE_SLOT=%i", "MATE_LISTEN_FD=3", "MATE_HANDOVER_FD=4", "MATE_WATCHDOG_FD=5", "MATE_LOADER_STATE="+StateFile) + `Restart=no
WatchdogSec=60
NotifyAccess=all
TasksMax=1600
SyslogIdentifier=mate-server
KillMode=control-group
TimeoutStopSec=30
`,
		Loader: head + `[Unit]
Description=Mate loader run (through the bootstrap, then exits)
StartLimitIntervalSec=0

[Service]
Type=oneshot
ExecStart=` + BootPath + ` run
TimeoutStartSec=30min
Restart=on-failure
RestartSec=3
RestartSteps=6
RestartMaxDelaySec=10min

[Install]
WantedBy=multi-user.target
`,
		Wake: head + `[Unit]
Description=Mate loader wake (bumps the wake counter, runs the loader until a run began after it)
StartLimitIntervalSec=0

[Service]
Type=oneshot
ExecStart=` + BootPath + ` wake
TimeoutStartSec=40min
`,
		Timer: head + `[Unit]
Description=Mate loader floor: a run 10 to 20 minutes after the last one ended, whatever else happens

[Timer]
OnBootSec=10min
OnUnitInactiveSec=10min
RandomizedDelaySec=10min
Unit=` + Loader + `

[Install]
WantedBy=timers.target
`,
		InboxPath: head + `[Unit]
Description=Mate loader requests (C4)

[Path]
DirectoryNotEmpty=` + InboxDir + `
MakeDirectory=yes
DirectoryMode=1733
Unit=` + Wake + `

[Install]
WantedBy=paths.target
`,
		ZcpWork: head + `[Unit]
Description=zcp side work (held until the loader releases it)
Wants=network-online.target
After=network-online.target

[Service]
Type=notify
ExecStart=` + ZcpWorkLink + ` work
User=` + l.User + `
WorkingDirectory=` + WorkspaceDir + `
` + envLines("HOME="+l.Home, "PATH="+DefaultPATH) + `Restart=always
RestartSec=3
RestartPreventExitStatus=2

[Install]
WantedBy=multi-user.target
`,
	}
}

// Write puts every unit into dir when its text differs and returns the names it changed (the
// caller reloads systemd only then). It removes nothing.
func Write(dir string, l LaunchEnv) ([]string, error) {
	var changed []string
	units := Render(l)
	names := make([]string, 0, len(units))
	for n := range units {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := filepath.Join(dir, n)
		if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, []byte(units[n])) {
			continue
		}
		if err := record.WriteAtomic(p, []byte(units[n]), 0o644); err != nil {
			return changed, fmt.Errorf("unit %s: %w", n, err)
		}
		changed = append(changed, n)
	}
	return changed, nil
}
