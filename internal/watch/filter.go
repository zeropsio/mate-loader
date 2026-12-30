package watch

// The interpreter uses the same layout as Linux's syscall.SockFilter.
type instruction = struct {
	Code   uint16
	Jt, Jf uint8
	K      uint32
}

const snapLength = 512

// Pass opening SYNs to watched ports, IPv4 TCP fragments and IPv6 next
// headers other than TCP, UDP and ICMPv6. Leave short headers to ReadPacket.
func packetFilter[T ~instruction]() []T {
	const (
		protocol = 0xfffff000 // SKF_AD_PROTOCOL supplies the missing link header field.
		byteAt   = 0x30
		halfAt   = 0x28
		length   = 0x80
		equal    = 0x15
		atLeast  = 0x35
		atLeastX = 0x3d
		minusX   = 0x1c
		ret      = 0x06
		ipv4     = 13
		size     = 27
		drop     = 38
		pass     = 39
	)
	return []T{
		{0x20, 0, 0, protocol},
		{equal, ipv4 - 2, 0, 0x0800},
		{equal, 0, drop - 3, 0x86dd},

		{length, 0, 0, 0},
		{atLeast, 0, pass - 5, 40},
		{byteAt, 0, 0, 6},
		{equal, drop - 7, 0, 17},
		{equal, drop - 8, 0, 58},
		{equal, 0, pass - 9, 6},
		{0x01, 0, 0, 40}, // X holds the TCP offset.
		{halfAt, 0, 0, 4},
		{equal, size - 12, 0, 0},
		{atLeast, size - 13, pass - 13, 14},

		{length, 0, 0, 0},
		{atLeast, 0, pass - 15, 20},
		{byteAt, 0, 0, 9},
		{equal, 0, drop - 17, 6},
		{halfAt, 0, 0, 6},
		{0x45, pass - 19, 0, 0x3fff},
		{0xb1, 0, 0, 0}, // X = 4 * IHL.
		{0x87, 0, 0, 0},
		{atLeast, 0, pass - 22, 20},
		{halfAt, 0, 0, 2},
		{equal, size - 24, 0, 0},
		{atLeastX, 0, pass - 25, 0},

		{minusX, 0, 0, 0},
		{atLeast, 0, pass - 27, 14},
		{length, 0, 0, 0},
		{atLeastX, 0, pass - 29, 0},
		{minusX, 0, 0, 0},
		{atLeast, 0, pass - 31, 14},

		{0x48, 0, 0, 2}, // Destination port at X + 2.
		{equal, 2, 0, PortSSH},
		{equal, 1, 0, PortZerops},
		{equal, 0, drop - 35, PortCode},
		{0x50, 0, 0, 13},
		{0x54, 0, 0, 0x12},
		{equal, 1, 0, 2},
		{ret, 0, 0, 0},
		{ret, 0, 0, snapLength},
	}
}
