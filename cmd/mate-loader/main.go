// mate-loader is the loader's one binary: run (the oneshot), wake (the wake service),
// gate-exec (a slot's ExecStart), wdfeed (the watchdog feeder), watch, off and status.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/mate-loader/internal/gate"
	"github.com/zeropsio/mate-loader/internal/hqask"
	"github.com/zeropsio/mate-loader/internal/launchenv"
	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/run"
	"github.com/zeropsio/mate-loader/internal/server"
	"github.com/zeropsio/mate-loader/internal/systemd"
	"github.com/zeropsio/mate-loader/internal/units"
	"github.com/zeropsio/mate-loader/internal/watch"
)

// Version is set at build time.
var Version = "dev"

const (
	productionHQ = hqask.Production // the one literal (zcp internal/hq resolves the same way)
)

func dir() string    { return getenvOr("MATE_LOADER_DIR", "/var/lib/mate-loader") }
func runDir() string { return getenvOr("MATE_LOADER_RUN", "/run/mate-loader") }

func getenvOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("mate-loader: ")
	if len(os.Args) < 2 {
		usage()
	}
	a := os.Args[2:]
	var code int
	switch os.Args[1] {
	case "run":
		code = cmdRun()
	case "wake":
		code = cmdWake(!(len(a) > 0 && a[0] == "--no-wait")) // --wait is the default (kept for callers)
	case "gate-exec":
		if len(a) < 1 {
			usage()
		}
		code = gateExec(a[0], afterDashes(a[1:]))
	case "wdfeed":
		code = wdfeed()
	case "watch":
		if len(a) == 1 && a[0] == "--can" {
			return
		}
		if len(a) != 0 {
			usage()
		}
		code = cmdWatch()
	case "status":
		b, err := os.ReadFile(filepath.Join(dir(), "state.json"))
		if err != nil {
			log.Print(err)
			code = 1
		} else {
			os.Stdout.Write(b)
		}
	case "off":
		code = cmdOff()
	case "version":
		fmt.Println(Version)
	default:
		usage()
	}
	os.Exit(code)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: mate-loader run | wake [--no-wait] | gate-exec <slot> [-- args] | wdfeed | watch [--can] | status | off | version")
	os.Exit(2)
}

func afterDashes(a []string) []string {
	if len(a) > 0 && a[0] == "--" {
		return a[1:]
	}
	return a
}

// liveEnv reads the container's live env store (a flat string object); unreadable is an error.
func liveEnv() (map[string]string, error) {
	b, err := os.ReadFile(getenvOr("MATE_LOADER_ENV_STORE", launchenv.LiveEnvStore))
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("live env store: %w", err)
	}
	return m, nil
}

func cmdWatch() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cfg := watch.Config{
		Dir:        filepath.Join(dir(), "watch"),
		Folder:     filepath.Dir(launchenv.LiveEnvStore),
		Computers:  filepath.Join(getenvOr("HOME", "/home/zerops"), ".t3", "computer-addresses.json"),
		LoaderLink: units.LoaderLink, HQ: hqFacts,
	}
	if err := watch.Run(ctx, cfg); err != nil {
		log.Print("watch: ", err)
		return 1
	}
	return 0
}

func hqFacts(env map[string]string) (origin, key string) {
	origin = strings.TrimRight(strings.TrimSpace(env["T3CODE_ZEROPS_HQ_ORIGIN"]), "/")
	if origin == "" {
		origin = productionHQ
	}
	// the e2e's fake HQ: honoured only on a container whose HQ is not production
	if o := strings.TrimRight(os.Getenv("MATE_LOADER_HQ_ORIGIN"), "/"); o != "" && origin != productionHQ {
		origin = o
	}
	key = strings.TrimSpace(env["ZCP_API_KEY"])
	return origin, key
}

// config resolves where HQ is (section 4): the live env store's origin; absent means production;
// unreadable means ask nobody (a test HQ's key is never sent to production).
func config() run.Config {
	c := run.Config{Dir: dir(), RunDir: runDir(), ZcpLink: getenvOr("MATE_LOADER_ZCP_LINK", "/usr/local/bin/zcp"), UnitDir: "/etc/systemd/system", ShellEnv: "/etc/zsh/zshenv", OS: "linux", Arch: "amd64"}
	env, err := liveEnv()
	if err != nil {
		c.OriginErr = err
	} else {
		c.Origin, c.Key = hqFacts(env)
		c.Project = strings.TrimSpace(env["projectId"])
		c.Service = strings.TrimSpace(env["serviceId"])
		if c.Key != "" {
			s := sha256.Sum256([]byte(c.Origin + "\x00" + c.Key))
			c.KeyGen = hex.EncodeToString(s[:8])
		}
	}
	// an unreadable store may be production's: it is treated as production (review 12-13)
	c.Production = c.OriginErr != nil || c.Origin == productionHQ
	return c
}

func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func cmdRun() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cfg := config()
	store := record.Store{Dir: cfg.Dir}
	rec, _ := store.Load()
	if rec == nil {
		rec = record.New()
	}
	cfg.Repos = testRepos(cfg.Production)
	stager, asker, index := parts(cfg)
	r := &run.Runner{
		Cfg: cfg, Store: store, SD: systemd.Real{}, Server: server.Client{Base: "http://127.0.0.1:3773"},
		Stage: stager, HQ: asker, Index: index,
		BootID: bootID, PidAlive: pidAlive, Smoke: smokeZcp, Capabilities: zcpCapabilities,
		Log: func(f string, a ...any) { log.Printf(f, a...) },
	}
	if err := r.Run(ctx); err != nil {
		log.Printf("run: %v", err)
		if errors.Is(err, run.ErrEnv) {
			return 75 // the environment failed, not this loader: the bootstrap does not count it (F9)
		}
		return 1
	}
	return 0
}

// smokeZcp runs the staged zcp privately: zcp version and zcp selfcheck --mate, which checks only what
// zcp itself needs (revision 7 D10: the planner owns the pair, so no Mate version is handed over; --mate
// is the mode every zcp accepts, a bare selfcheck is usage, exit 2).
func smokeZcp(ctx context.Context, bin, _ string) error {
	for _, args := range [][]string{{"version"}, {"selfcheck", "--mate"}} {
		cmd := exec.CommandContext(ctx, bin, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			var ee *exec.ExitError
			if ctx.Err() != nil || errors.As(err, &ee) && ee.ExitCode() == 75 {
				err = fmt.Errorf("%w: %v", run.ErrEnv, err) // the environment, not the binary (EX_TEMPFAIL)
			}
			return fmt.Errorf("%s %s: %w: %s", filepath.Base(bin), strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// zcpCapabilities asks a zcp binary its capabilities; an error when it does not answer within 5 s or
// its answer is unreadable (an import is then repeated, a dev build fails its target).
func zcpCapabilities(bin string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "capabilities", "--json").Output()
	if err != nil {
		return nil, err
	}
	var a struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(out, &a); err != nil {
		return nil, err
	}
	return a.Capabilities, nil
}

// cmdWake bumps the counter; with --wait (the wake service) it starts the loader until a run has
// consumed this wake.
func cmdWake(wait bool) int {
	v, err := run.Wake(dir())
	if err != nil {
		log.Print(err)
		return 1
	}
	if !wait {
		return 0
	}
	// a wake is a run: the counter alone wakes nothing (only the inbox has a .path unit)
	for i := 0; i < 20; i++ {
		if out, err := exec.Command("systemctl", "start", "mate-loader.service").CombinedOutput(); err != nil {
			log.Printf("start mate-loader: %v %s", err, strings.TrimSpace(string(out)))
		}
		rec, err := (record.Store{Dir: dir()}).Load()
		if rec != nil && rec.WakeConsumed >= v {
			return 0
		}
		if errors.Is(err, record.ErrNewerSchema) {
			return 0 // F10: a newer loader's record is never written here; the blocking start was the run
		}
		if err != nil {
			log.Print(err)
		}
		time.Sleep(time.Second)
	}
	log.Printf("wake %d not consumed after 20 runs", v)
	return 1
}

func cmdOff() int {
	b, err := os.ReadFile(filepath.Join(dir(), "state.json"))
	m := map[string]any{"schema": 1}
	if err == nil {
		_ = json.Unmarshal(b, &m)
	}
	m["phase"] = "off"
	out, _ := json.MarshalIndent(m, "", " ")
	if err := record.WriteAtomic(filepath.Join(dir(), "state.json"), out, 0o644); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}

// gateExec is a slot's ExecStart (C3a): hello, the attempt, the package from the slot file, fds 3/4/5
// placed, exec. No run holds the gate, or this slot was not offered: exit 0, nothing starts.
func gateExec(slot string, args []string) int {
	conn, o, ok, err := gate.Dial(filepath.Join(runDir(), "gate.sock"), slot, os.Getpid())
	if err != nil {
		log.Printf("gate-exec %s: %v", slot, err)
		return 1
	}
	if !ok {
		log.Printf("gate-exec %s: no run offers this slot; nothing starts", slot)
		return 0
	}
	b, err := os.ReadFile(filepath.Join(runDir(), "slot-"+slot))
	f := strings.Fields(string(b))
	if err != nil || len(f) != 2 || f[0] != o.ID {
		log.Printf("gate-exec %s: the slot file does not name attempt %s", slot, o.ID)
		return 1
	}
	bin := mateBin(f[1])
	gf, err := conn.File()
	if err != nil {
		return 1
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return 1
	}
	self, _ := os.Executable()
	feeder := exec.Command(self, "wdfeed")
	feeder.Stdin = pr
	feeder.Stdout, feeder.Stderr = os.Stderr, os.Stderr
	if err := feeder.Start(); err != nil {
		log.Printf("wdfeed: %v", err)
	}
	pr.Close()
	// park above anything the runtime holds; the shell places 4 and 5 in the exec'd image (Dup2 onto
	// low fds inside a running Go process clobbered its epoll in the prototype)
	if err := dupTo(int(gf.Fd()), 100); err != nil {
		return 1
	}
	if err := dupTo(int(pw.Fd()), 101); err != nil {
		return 1
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/home/zerops"
	}
	env := launchenv.Build(os.Environ(), launchenv.Default(home), []string{"MATE_LOADER=1", "MATE_SLOT=" + slot, "MATE_LISTEN_FD=3",
		"MATE_HANDOVER_FD=4", "MATE_WATCHDOG_FD=5", "MATE_ATTEMPT=" + o.ID, "MATE_ATTEMPT_KIND=" + o.Kind,
		"MATE_LOADER_STATE=" + filepath.Join(dir(), "state.json")}, func(s string) { log.Printf("gate-exec %s: %s", slot, s) })
	sh := append([]string{"bash", "-c", "exec 4<&100 5>&101 100<&- 101>&-; exec \"$0\" \"$@\"", bin}, args...)
	log.Printf("gate-exec %s: attempt %s (%s), exec %s", slot, o.ID, o.Kind, bin)
	if err := syscall.Exec("/bin/bash", sh, env); err != nil {
		log.Printf("exec: %v", err)
		return 1
	}
	return 0
}

// mateBin is package/bin/mate (C11), else the package.json bin "mate" (a Mate installed by today's
// updater from npm, imported at the crossing).
func mateBin(dir string) string {
	bin := filepath.Join(dir, "package", "bin", "mate")
	if _, err := os.Stat(bin); err == nil {
		return bin
	}
	var p struct {
		Bin map[string]string `json:"bin"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "package", "package.json")); err == nil && json.Unmarshal(b, &p) == nil {
		if rel := p.Bin["mate"]; rel != "" && !strings.Contains(rel, "..") {
			return filepath.Join(dir, "package", filepath.Clean(rel))
		}
	}
	return bin
}

// wdfeed turns the server's beats on stdin into systemd watchdog notifications (C3d): '.' is
// WATCHDOG=1, 'E' also extends the start timeout by 120 s (a long migration), 'R' is READY=1.
func wdfeed() int {
	ns := os.Getenv("NOTIFY_SOCKET")
	var c *net.UnixConn
	if ns != "" {
		a := &net.UnixAddr{Name: ns, Net: "unixgram"}
		if strings.HasPrefix(ns, "@") {
			a.Name = "\x00" + ns[1:]
		}
		if conn, err := net.DialUnix("unixgram", nil, a); err == nil {
			c = conn
		}
	}
	return feed(os.Stdin, func(msg string) {
		if c != nil {
			_, _ = c.Write([]byte(msg))
		}
	})
}

func feed(in io.Reader, notify func(string)) int {
	buf := make([]byte, 64)
	for {
		n, err := in.Read(buf)
		for _, b := range buf[:n] {
			switch b {
			case 'R':
				notify("READY=1") // C3: go came and both migrations are done; the watchdog runs from here
			case 'E':
				notify("EXTEND_TIMEOUT_USEC=120000000\nWATCHDOG=1")
			case '.':
				notify("WATCHDOG=1")
			}
		}
		if err != nil {
			return 0 // the server ended; systemd judges the unit
		}
	}
}
