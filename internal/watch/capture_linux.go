package watch

import (
	"encoding/binary"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

type Capture struct {
	*os.File
	draining atomic.Bool
}

func (c *Capture) Drain() {
	c.draining.Store(true)
	c.SetReadDeadline(time.Now())
}

func OpenCapture() (*Capture, error) {
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := configureCapture(fd); err != nil {
		syscall.Close(fd)
		return nil, err
	}
	return &Capture{File: os.NewFile(uintptr(fd), "packets")}, nil
}

func configureCapture(fd int) error {
	if err := syscall.AttachLsf(fd, packetFilter[syscall.SockFilter]()); err != nil {
		return err
	}
	const packetIgnoreOutgoing = 23
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TIMESTAMPNS, 1); err != nil {
		return err
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_PACKET, packetIgnoreOutgoing, 1); err != nil {
		return err
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20); err != nil {
		return err
	}
	// Bind last so the queue never receives unfiltered packets.
	return syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: syscall.ETH_P_ALL << 8})
}

// KeptCapture takes ownership of fd on success.
func KeptCapture(fd int) (*Capture, error) {
	domain, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_DOMAIN)
	if err != nil {
		return nil, err
	}
	kind, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TYPE)
	if err != nil {
		return nil, err
	}
	if domain != syscall.AF_PACKET || kind != syscall.SOCK_DGRAM {
		return nil, syscall.EINVAL
	}
	syscall.CloseOnExec(fd)
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	if err := syscall.AttachLsf(fd, packetFilter[syscall.SockFilter]()); err != nil {
		return nil, err
	}
	return &Capture{File: os.NewFile(uintptr(fd), "packets")}, nil
}

func (c *Capture) Peek(deadline time.Time) (Packet, error) {
	if err := c.SetReadDeadline(deadline); err != nil {
		return Packet{}, err
	}
	// Interrupting a blocked read does not prove that the queue is empty.
	if c.draining.Load() {
		if err := c.SetReadDeadline(time.Time{}); err != nil {
			return Packet{}, err
		}
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return Packet{}, err
	}
	var buf [snapLength]byte
	var control [128]byte
	var n, m int
	var from syscall.Sockaddr
	var readErr error
	err = raw.Read(func(fd uintptr) bool {
		for {
			n, m, _, from, readErr = syscall.Recvmsg(int(fd), buf[:], control[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
			if !softError(readErr) {
				if readErr == syscall.EAGAIN && c.draining.Load() {
					readErr = io.EOF
				}
				return readErr != syscall.EAGAIN
			}
		}
	})
	if err != nil {
		return Packet{}, err
	}
	if readErr != nil {
		return Packet{}, readErr
	}
	link, ok := from.(*syscall.SockaddrLinklayer)
	if !ok {
		return Packet{}, syscall.EINVAL
	}
	return Packet{Bytes: buf[:n], At: packetTime(control[:m]), Loopback: link.Hatype == syscall.ARPHRD_LOOPBACK}, nil
}

func packetTime(control []byte) time.Time {
	msgs, _ := syscall.ParseSocketControlMessage(control)
	for _, msg := range msgs {
		if msg.Header.Level == syscall.SOL_SOCKET && msg.Header.Type == syscall.SCM_TIMESTAMPNS && len(msg.Data) >= 16 {
			sec := binary.NativeEndian.Uint64(msg.Data)
			ns := binary.NativeEndian.Uint64(msg.Data[8:])
			return time.Unix(int64(sec), int64(ns))
		}
	}
	return time.Now()
}

func softError(err error) bool {
	return err == syscall.EINTR || err == syscall.ENETDOWN || err == syscall.ENOBUFS || err == syscall.ENETRESET
}

func (c *Capture) Take() error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var readErr error
	err = raw.Control(func(fd uintptr) {
		for {
			_, _, readErr = syscall.Recvfrom(int(fd), nil, syscall.MSG_DONTWAIT)
			if !softError(readErr) {
				return
			}
		}
	})
	if err != nil {
		return err
	}
	return readErr
}

func (c *Capture) Drops() (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var stats struct{ Packets, Drops uint32 }
	size := uint32(unsafe.Sizeof(stats))
	var errno syscall.Errno
	err = raw.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.SOL_PACKET, syscall.PACKET_STATISTICS, uintptr(unsafe.Pointer(&stats)), uintptr(unsafe.Pointer(&size)), 0)
	})
	if err != nil {
		return 0, err
	}
	if errno != 0 {
		return 0, errno
	}
	return stats.Drops, nil
}

// A peek leaves the packet on the queue until the owner has saved it.
func (c *Capture) Empty() (bool, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return false, err
	}
	var readErr error
	err = raw.Control(func(fd uintptr) {
		for {
			_, _, readErr = syscall.Recvfrom(int(fd), nil, syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
			if !softError(readErr) {
				return
			}
		}
	})
	if err != nil {
		return false, err
	}
	if readErr == syscall.EAGAIN {
		return true, nil
	}
	return false, readErr
}
