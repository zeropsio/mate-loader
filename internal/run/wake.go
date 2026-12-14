package run

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// The wake counter (C5): any waker increments it under flock; a run stores what it read at its start
// as wakeConsumed; the wake service starts the loader again until wakeConsumed reaches its value. A
// wake that arrives during a run is never merged away (rev 4's lost wake, section 7).

func wakePath(dir string) string { return filepath.Join(dir, "wake") }

// ReadWake reads the counter (0 when absent or short).
func ReadWake(dir string) uint64 {
	b, err := os.ReadFile(wakePath(dir))
	if err != nil || len(b) < 8 {
		return 0
	}
	return binary.LittleEndian.Uint64(b[:8])
}

// Wake increments the counter and returns the new value.
func Wake(dir string) (uint64, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(wakePath(dir), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return 0, fmt.Errorf("wake: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return 0, fmt.Errorf("wake: %w", err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	b := make([]byte, 8)
	n, _ := f.ReadAt(b, 0)
	var v uint64
	if n == 8 {
		v = binary.LittleEndian.Uint64(b)
	}
	v++
	binary.LittleEndian.PutUint64(b, v)
	if _, err := f.WriteAt(b, 0); err != nil {
		return 0, fmt.Errorf("wake: %w", err)
	}
	return v, f.Sync()
}
