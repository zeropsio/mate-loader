package watch

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"slices"
	"syscall"
	"time"
)

func WatchFolder(ctx context.Context, dir string, names []string, changed func()) {
	var delay time.Duration
	for ctx.Err() == nil {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
		file, err := openFolder(dir)
		if delay == 5*time.Second || (delay > 0 && err == nil) {
			changed()
		}
		delay = time.Second
		switch err {
		case nil:
			readFolder(ctx, file, names, changed)
		case syscall.ENOENT, syscall.ENOTDIR:
			continue
		default:
			delay = 5 * time.Second
		}
	}
}

func openFolder(dir string) (*os.File, error) {
	const mask = syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO | syscall.IN_DELETE |
		syscall.IN_MOVED_FROM | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	if _, err := syscall.InotifyAddWatch(fd, dir, mask); err != nil {
		syscall.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), dir), nil
}

func readFolder(ctx context.Context, file *os.File, names []string, changed func()) {
	defer file.Close()
	// Closing the nonblocking descriptor wakes an idle Read on cancellation.
	stop := context.AfterFunc(ctx, func() { file.Close() })
	defer stop()
	var buf [16384]byte
	for ctx.Err() == nil {
		n, err := file.Read(buf[:])
		if err != nil {
			return
		}
		for events := buf[:n]; len(events) > 0; {
			mask := binary.NativeEndian.Uint32(events[4:])
			size := syscall.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(events[12:]))
			if mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF|syscall.IN_IGNORED) != 0 {
				return
			}
			name := bytes.TrimRight(events[syscall.SizeofInotifyEvent:size], "\x00")
			if mask&syscall.IN_Q_OVERFLOW != 0 || slices.Contains(names, string(name)) {
				changed()
			}
			events = events[size:]
		}
	}
}
