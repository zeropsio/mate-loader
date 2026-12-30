package watch

import (
	"encoding/binary"
	"testing"
)

func runFilter(t *testing.T, proto uint32, b []byte) uint32 {
	t.Helper()
	var a, x uint32
	program := packetFilter[instruction]()
	for pc := 0; pc < len(program); pc++ {
		i := program[pc]
		k := i.K
		var yes bool
		switch i.Code {
		case 0x20:
			if k != 0xfffff000 {
				t.Fatalf("unknown metadata %#x", k)
			}
			a = proto
		case 0x80:
			a = uint32(len(b))
		case 0x01:
			x = k
		case 0xb1:
			x = uint32(b[k]&15) * 4
		case 0x87:
			a = x
		case 0x1c:
			a -= x
		case 0x54:
			a &= k
		case 0x28, 0x48, 0x30, 0x50:
			if i.Code&0xe0 == 0x40 {
				k += x
			}
			if k >= uint32(len(b)) {
				return 0
			}
			a = uint32(b[k])
			if i.Code&0x18 == 8 {
				if k+1 >= uint32(len(b)) {
					return 0
				}
				a = uint32(binary.BigEndian.Uint16(b[k:]))
			}
		case 0x15:
			yes = a == k
		case 0x35:
			yes = a >= k
		case 0x3d:
			yes = a >= x
		case 0x45:
			yes = a&k != 0
		case 0x06:
			return k
		default:
			t.Fatalf("unknown instruction %#x", i.Code)
		}
		if yes {
			pc += int(i.Jt)
		} else {
			pc += int(i.Jf)
		}
	}
	t.Fatal("no return")
	return 0
}

func TestPacketFilter(t *testing.T) {
	check := func(b []byte, extra bool) {
		t.Helper()
		proto := uint32(0x800)
		if b[0]>>4 == 6 {
			proto = 0x86dd
		}
		_, v := ReadPacket(b)
		want := uint32(0)
		if v != Ignore || extra {
			want = 512
		}
		if got := runFilter(t, proto, b); got != want {
			t.Errorf("%x verdict %d returned %d, want %d", b, v, got, want)
		}
	}
	for _, port := range []uint16{22, 65436, 80} {
		for flags := 0; flags <= 255; flags++ {
			h := tcpHeader(port, byte(flags))
			check(packet4(7, 0x4000, 6, h), false)
			check(packet6(h), false)
		}
	}
	h := tcpHeader(22, 2)
	check(packet4(5, 0, 6, append(h, 1, 2, 3)), false)
	check(packet4(5, 0x2000, 6, h[:8])[:24], true)
	mapped := packet6(h)
	for _, offset := range []int{8, 24} {
		clear(mapped[offset : offset+16])
		copy(mapped[offset+10:], []byte{255, 255, 192, 0, 2, 1})
	}
	check(mapped, false)
	first := packet6(h[:8], 44)
	first[43] = 1
	check(first, true)
	later := packet6(h, 44)
	later[43] = 8
	check(later, true)
	check(packet6(tcpHeader(80, 2), 60), true)
	check(packet6(h, 0, 60), true)
	check(packet6(h, make([]byte, 16)...), true)
	bad := packet4(5, 0, 6, h)
	bad[0] = 0x44
	check(bad, false)
	for _, proto := range []byte{1, 17} {
		check(packet4(5, 0, proto, h), false)
	}
	for _, proto := range []byte{17, 58, 0, 43, 44, 51, 60, 135, 59} {
		check(packet6(h, proto), proto != 17 && proto != 58)
	}
	check(packet6(h, 0, 60)[:57], true)
	check(packet6(h, make([]byte, 17)...), true)
	check(packet4(5, 1, 6, h), true)
	check(packet4(5, 0x2000, 6, tcpHeader(22, 16)), true)
	check(append(packet4(5, 0x2000, 6, h[:8]), make([]byte, 18)...), true)
	for _, b := range [][]byte{packet4(5, 0, 6, h), packet4(7, 0, 6, h), packet6(h)} {
		for n := 1; n <= len(b); n++ {
			check(b[:n], false)
		}
	}
	for _, n := range []int{2, 8} {
		check(append(packet6(h[:n]), make([]byte, 20)...), false)
		check(append(packet4(5, 0, 6, h[:n]), make([]byte, 20)...), false)
	}
	if runFilter(t, 0x806, h) != 0 {
		t.Error("accepted ARP")
	}
}

func TestUnwatchedPort(t *testing.T) {
	const port = 8081
	if way := Way(port); way != "" {
		t.Errorf("port %d gave way %q", port, way)
	}
	h := tcpHeader(port, 2)
	for proto, b := range map[uint32][]byte{0x800: packet4(5, 0, 6, h), 0x86dd: packet6(h)} {
		if got := runFilter(t, proto, b); got != 0 {
			t.Errorf("filter returned %d for protocol %#x", got, proto)
		}
		if _, v := ReadPacket(b); v != Ignore {
			t.Errorf("packet verdict %d for protocol %#x", v, proto)
		}
	}
}
