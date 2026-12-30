package watch

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestNotify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n")
	for _, name := range []string{path, "@watch-" + strconv.Itoa(os.Getpid())} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			t.Setenv("NOTIFY_SOCKET", name)
			c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: name, Net: "unixgram"})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			Notify("READY=1")
			NotifyStore("state", int(w.Fd()))
			c.SetReadDeadline(time.Now().Add(time.Second))
			for _, want := range []string{"READY=1", "FDSTORE=1\nFDNAME=state"} {
				var b, oob [128]byte
				n, m, _, _, err := c.ReadMsgUnix(b[:], oob[:])
				if err != nil || string(b[:n]) != want {
					t.Fatalf("got %q, want %q (%v)", b[:n], want, err)
				}
				if want == "READY=1" {
					if m != 0 {
						t.Fatal("unexpected descriptor")
					}
					continue
				}
				msgs, err := syscall.ParseSocketControlMessage(oob[:m])
				if err != nil || len(msgs) != 1 {
					t.Fatalf("control messages %v, %v", msgs, err)
				}
				fds, err := syscall.ParseUnixRights(&msgs[0])
				if err != nil || len(fds) != 1 {
					t.Fatalf("descriptors %v, %v", fds, err)
				}
				defer syscall.Close(fds[0])
				if _, err := syscall.Write(fds[0], []byte("x")); err != nil {
					t.Fatal(err)
				}
				var got [1]byte
				r.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := r.Read(got[:]); err != nil || got[0] != 'x' {
					t.Fatalf("pipe read %q, %v", got, err)
				}
			}
		})
	}
}

func TestKept(t *testing.T) {
	if os.Getenv("WATCH_TEST_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestKept$")
		cmd.Env = append(os.Environ(), "WATCH_TEST_CHILD=1")
		cmd.ExtraFiles = []*os.File{os.Stderr, os.Stderr, os.Stderr, os.Stderr}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return
	}
	for _, pid := range []string{"0", strconv.Itoa(os.Getpid())} {
		os.Setenv("LISTEN_PID", pid)
		os.Setenv("LISTEN_FDS", "4")
		os.Setenv("LISTEN_FDNAMES", "state:other:packets:state")
		got := KeptFiles()
		for _, key := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
			if _, ok := os.LookupEnv(key); ok {
				t.Errorf("%s remains", key)
			}
		}
		if pid == "0" {
			if len(got) != 0 {
				t.Fatal(got)
			}
			continue
		}
		if len(got) != 2 || got["state"] != 6 || got["packets"] != 5 {
			t.Fatal(got)
		}
		for fd := uintptr(3); fd <= 6; fd++ {
			flags, _, err := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFD, 0)
			if fd < 5 && err != syscall.EBADF || fd >= 5 && (err != 0 || flags&syscall.FD_CLOEXEC == 0) {
				t.Errorf("fd %d flags %d error %v", fd, flags, err)
			}
		}
	}
}
