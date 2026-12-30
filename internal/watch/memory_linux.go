package watch

import (
	"os"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"
)

const memoryName = "watch-state"

func NewMemory() (*FileMemory, error) {
	var create uintptr
	switch runtime.GOARCH {
	case "amd64":
		create = 319
	case "arm64":
		create = 279
	default:
		return nil, syscall.ENOSYS
	}
	const closeOnExec = 1
	name := []byte(memoryName + "\x00")
	fd, _, errno := syscall.Syscall(create, uintptr(unsafe.Pointer(&name[0])), closeOnExec, 0)
	if errno != 0 {
		return nil, errno
	}
	return &FileMemory{File: os.NewFile(fd, memoryName)}, nil
}

// OpenMemory takes ownership of fd on success.
func OpenMemory(fd int) (*FileMemory, error) {
	target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return nil, err
	}
	if target != "/memfd:"+memoryName+" (deleted)" {
		return nil, syscall.EINVAL
	}
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFL, 0)
	if errno != 0 {
		return nil, errno
	}
	if flags&(syscall.O_ACCMODE|syscall.O_APPEND) != syscall.O_RDWR {
		return nil, syscall.EINVAL
	}
	syscall.CloseOnExec(fd)
	return &FileMemory{File: os.NewFile(uintptr(fd), memoryName)}, nil
}
