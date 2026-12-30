package watch

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func TestWay(t *testing.T) {
	for port, want := range map[uint16]string{22: "ssh", 65436: "zerops", 80: ""} {
		if got := Way(port); got != want {
			t.Errorf("port %d gave %q, want %q", port, got, want)
		}
	}
}

func tcpHeader(port uint16, flags byte) []byte {
	b := make([]byte, 20)
	binary.BigEndian.PutUint16(b, 50000)
	binary.BigEndian.PutUint16(b[2:], port)
	binary.BigEndian.PutUint32(b[4:], 0x12345678)
	b[12], b[13] = 0x50, flags
	return b
}

func packet4(words byte, frag uint16, proto byte, body []byte) []byte {
	b := make([]byte, 4*int(words))
	b[0], b[9] = 0x40|words, proto
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)+len(body)))
	binary.BigEndian.PutUint16(b[6:], frag)
	copy(b[12:], []byte{192, 0, 2, 1, 192, 0, 2, 2})
	return append(b, body...)
}

func packet6(body []byte, headers ...byte) []byte {
	next := byte(6)
	for i := len(headers) - 1; i >= 0; i-- {
		h := make([]byte, 16)
		h[0], h[1] = next, 1
		switch headers[i] {
		case 44:
			h = h[:8]
			h[1] = 0
		case 51:
			h[1] = 2
		}
		body = append(h, body...)
		next = headers[i]
	}
	b := make([]byte, 40)
	b[0], b[6] = 0x60, next
	binary.BigEndian.PutUint16(b[4:], uint16(len(body)))
	copy(b[8:], netip.MustParseAddr("2001:db8::1").AsSlice())
	copy(b[24:], netip.MustParseAddr("2001:db8::2").AsSlice())
	return append(b, body...)
}

func TestReadPacket(t *testing.T) {
	ssh := tcpHeader(22, 2)
	zerops := tcpHeader(65436, 2)
	v4 := SYN{Key{netip.MustParseAddrPort("192.0.2.1:50000"), netip.MustParseAddrPort("192.0.2.2:22")}, 0x12345678}
	v6 := SYN{Key{netip.MustParseAddrPort("[2001:db8::1]:50000"), netip.MustParseAddrPort("[2001:db8::2]:65436")}, 0x12345678}
	mapped := packet6(ssh)
	copy(mapped[8:], netip.MustParseAddr("::ffff:192.0.2.1").AsSlice())
	copy(mapped[24:], netip.MustParseAddr("::ffff:192.0.2.2").AsSlice())
	first := packet6(zerops[:8], 44)
	first[43] = 1
	later := packet6(zerops, 44)
	later[43] = 8
	bad := packet4(5, 0, 6, ssh)
	bad[0] = 0x44
	for _, tc := range []struct {
		name string
		b    []byte
		want Verdict
		syn  SYN
	}{
		{"SYN", packet4(5, 0, 6, ssh), Opens, v4},
		{"options", packet4(7, 0, 6, ssh), Opens, v4},
		{"fast open", packet4(5, 0, 6, append(ssh, 1, 2, 3)), Opens, v4},
		{"zerops", packet4(5, 0, 6, zerops), Opens, SYN{Key{v4.Remote, netip.MustParseAddrPort("192.0.2.2:65436")}, v4.Seq}},
		{"SYN ACK", packet4(5, 0, 6, tcpHeader(22, 18)), Ignore, SYN{}},
		{"ACK", packet4(5, 0, 6, tcpHeader(22, 16)), Ignore, SYN{}},
		{"FIN", packet4(5, 0, 6, tcpHeader(22, 1)), Ignore, SYN{}},
		{"other port", packet4(5, 0, 6, tcpHeader(80, 2)), Ignore, SYN{}},
		{"UDP", packet4(5, 0, 17, ssh), Ignore, SYN{}},
		{"ICMP", packet4(5, 0, 1, ssh), Ignore, SYN{}},
		{"bad length", bad, Unclear, SYN{}},
		{"cut ports", packet4(5, 0, 6, ssh[:3]), Unclear, SYN{}},
		{"cut flags", packet4(5, 0, 6, ssh)[:30], Unclear, SYN{}},
		{"first fragment", packet4(5, 0x2000, 6, ssh[:8]), Opens, v4},
		{"padded first fragment", append(packet4(5, 0x2000, 6, ssh[:8]), make([]byte, 18)...), Opens, v4},
		{"ports only", packet4(5, 0x2000, 6, ssh[:8])[:24], Opens, SYN{Key: v4.Key}},
		{"fragment ACK", packet4(5, 0x2000, 6, tcpHeader(22, 16)), Ignore, SYN{}},
		{"later fragment", packet4(5, 1, 6, ssh), Ignore, SYN{}},
		{"plain IPv6", packet6(zerops), Opens, v6},
		{"mapped", mapped, Opens, v4},
		{"hop", packet6(zerops, 0), Opens, v6},
		{"routing", packet6(zerops, 43), Opens, v6},
		{"destination", packet6(zerops, 60), Opens, v6},
		{"authentication", packet6(zerops, 51), Opens, v6},
		{"mobility", packet6(zerops, 135), Opens, v6},
		{"chain", packet6(zerops, 0, 60), Opens, v6},
		{"fragment", packet6(zerops, 44), Opens, v6},
		{"first IPv6 fragment", first, Opens, v6},
		{"later IPv6 fragment", later, Ignore, SYN{}},
		{"cut chain", packet6(zerops, 0, 60)[:57], Unclear, SYN{}},
		{"short payload", append(packet6(zerops[:2]), zerops[2:]...), Unclear, SYN{}},
		{"limit", packet6(zerops, make([]byte, 16)...), Opens, v6},
		{"too long", packet6(zerops, make([]byte, 17)...), Unclear, SYN{}},
		{"other IPv6 port", packet6(tcpHeader(80, 2), 60), Ignore, SYN{}},
		{"ICMPv6", packet6(zerops, 58), Ignore, SYN{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, v := ReadPacket(tc.b)
			if v != tc.want || (v == Opens && got != tc.syn) {
				t.Fatalf("got %v %v, want %v %v", v, got, tc.want, tc.syn)
			}
		})
	}
}

func FuzzReadPacket(f *testing.F) {
	f.Add([]byte{})
	f.Add(packet4(6, 0, 6, tcpHeader(22, 2)))
	f.Add(packet6(tcpHeader(65436, 2), 0, 44, 51))
	f.Fuzz(func(t *testing.T, b []byte) { ReadPacket(b) })
}
