package watch

import (
	"encoding/binary"
	"net/netip"
)

const (
	PortSSH    = 22
	PortZerops = 65436
	PortCode   = 8081
)

type Key struct{ Remote, Local netip.AddrPort }

type SYN struct {
	Key
	Seq uint32
}

type Verdict uint8

const (
	Ignore Verdict = iota
	Opens
	Unclear
)

func Way(port uint16) string {
	switch port {
	case PortSSH:
		return "ssh"
	case PortZerops:
		return "zerops"
	case PortCode:
		return "code"
	}
	return ""
}

func ReadPacket(b []byte) (syn SYN, verdict Verdict) {
	if len(b) == 0 {
		return SYN{}, Unclear
	}
	var remote, local netip.Addr
	var first bool
	switch b[0] >> 4 {
	case 4:
		if len(b) < 20 {
			return SYN{}, Unclear
		}
		frag := binary.BigEndian.Uint16(b[6:])
		if b[9] != 6 || frag&0x1fff != 0 {
			return SYN{}, Ignore
		}
		first = frag&0x2000 != 0
		// Padding after a short fragment can look like TCP flags.
		if size := int(binary.BigEndian.Uint16(b[2:])); size != 0 {
			b = b[:min(len(b), size)]
		}
		n := int(b[0]&15) * 4
		if n < 20 || n > len(b) {
			return SYN{}, Unclear
		}
		remote = netip.AddrFrom4([4]byte(b[12:]))
		local = netip.AddrFrom4([4]byte(b[16:]))
		b = b[n:]
	case 6:
		if len(b) < 40 {
			return SYN{}, Unclear
		}
		remote = netip.AddrFrom16([16]byte(b[8:])).Unmap()
		local = netip.AddrFrom16([16]byte(b[24:])).Unmap()
		next := b[6]
		payload := int(binary.BigEndian.Uint16(b[4:]))
		b = b[40:]
		if payload != 0 {
			b = b[:min(len(b), payload)]
		}
		for count := 0; next != 6; count++ {
			var n int
			switch next {
			case 0, 43, 60, 135, 51, 44:
				if count == 16 || len(b) < 2 {
					return SYN{}, Unclear
				}
			default:
				return SYN{}, Ignore
			}
			switch next {
			case 44:
				if len(b) < 8 {
					return SYN{}, Unclear
				}
				frag := binary.BigEndian.Uint16(b[2:])
				if frag&0xfff8 != 0 {
					return SYN{}, Ignore
				}
				first = frag&1 != 0
				n = 8
			case 51:
				n = (int(b[1]) + 2) * 4
			default:
				n = (int(b[1]) + 1) * 8
			}
			if n > len(b) {
				return SYN{}, Unclear
			}
			next, b = b[0], b[n:]
		}
	default:
		return SYN{}, Ignore
	}
	if len(b) < 4 {
		return SYN{}, Unclear
	}
	port := binary.BigEndian.Uint16(b[2:])
	if Way(port) == "" {
		return SYN{}, Ignore
	}
	if len(b) < 14 {
		// A first fragment can end before the flags, so the watched port is enough.
		if !first {
			return SYN{}, Unclear
		}
	} else if b[13]&0x12 != 0x02 {
		return SYN{}, Ignore
	}
	syn.Remote = netip.AddrPortFrom(remote, binary.BigEndian.Uint16(b))
	syn.Local = netip.AddrPortFrom(local, port)
	if len(b) >= 8 {
		syn.Seq = binary.BigEndian.Uint32(b[4:])
	}
	return syn, Opens
}
