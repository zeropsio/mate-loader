package watch

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

func Notify(state string)             { notify(state, nil) }
func NotifyStore(name string, fd int) { notify("FDSTORE=1\nFDNAME="+name, syscall.UnixRights(fd)) }

func notify(state string, rights []byte) {
	name := os.Getenv("NOTIFY_SOCKET")
	if name == "" {
		return
	}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer syscall.Close(fd)
	syscall.Sendmsg(fd, []byte(state), rights, &syscall.SockaddrUnix{Name: name}, 0)
}

func KeptFiles() map[string]int {
	pid := os.Getenv("LISTEN_PID")
	count, err := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	names := strings.Split(os.Getenv("LISTEN_FDNAMES"), ":")
	os.Unsetenv("LISTEN_PID")
	os.Unsetenv("LISTEN_FDS")
	os.Unsetenv("LISTEN_FDNAMES")
	kept := make(map[string]int)
	if pid != strconv.Itoa(os.Getpid()) || err != nil || count < 1 {
		return kept
	}
	for i := range count {
		fd := 3 + i
		if i >= len(names) || names[i] != "packets" && names[i] != "state" {
			syscall.Close(fd)
			continue
		}
		name := names[i]
		if old, ok := kept[name]; ok {
			syscall.Close(old)
		}
		syscall.CloseOnExec(fd)
		kept[name] = fd
	}
	return kept
}
