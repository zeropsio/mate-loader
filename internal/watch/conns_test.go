package watch

import (
	"net/netip"
	"slices"
	"testing"
)

func TestReadConns(t *testing.T) {
	v4 := Conn{netip.MustParseAddrPort("192.0.2.2:22"), netip.MustParseAddrPort("192.0.2.1:50000"), Established, 1000, 5000000000}
	for _, tc := range []struct {
		name, table string
		want        []Conn
	}{
		{"tcp", `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
  0: 00000000:FF9C 00000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 124 1
  1: 020200C0:0016 010200C0:C350 01 00000000:00000000 02:00000001 00000000 1000 0 5000000000 2
  2: 0100007F:1F91 0100007F:C3`, []Conn{
			{netip.MustParseAddrPort("0.0.0.0:65436"), netip.MustParseAddrPort("0.0.0.0:0"), Listen, 0, 124}, v4}},
		{"tcp6", `  0: 0000000000000000FFFF0000020200C0:0016 0000000000000000FFFF0000010200C0:C350 01 00000000:00000000 02:00000001 00000000 1000 0 5000000000
 1: 0100A0FD030002000000000004000000:1F91 00000000000000000000000001000000:C350 01 00000000:00000000 00:00000000 00000000 123 0 456
 2: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 987`, []Conn{
			v4, {netip.MustParseAddrPort("[fda0:1:2:3::4]:8081"), netip.MustParseAddrPort("[::1]:50000"), Established, 123, 456},
			{netip.MustParseAddrPort("[::]:22"), netip.MustParseAddrPort("[::]:0"), Listen, 0, 987}}},
		{"skip unreadable", `  0: Z20200C0:0016 010200C0:C350 01 0:0 00:0 0 1000 0 42
 1: 020200C0:0016 010200C0:C350 01 0:0 00:0 0 4294967296 0 42
 2: 020200C0:0016 010200C0:C350 01 0:0 00:0 0 1000 0 5000000000`, []Conn{v4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReadConns([]byte(tc.table)); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestConn(t *testing.T) {
	local := netip.MustParseAddrPort("192.0.2.2:8081")
	for _, tc := range []struct {
		remote string
		own    bool
	}{
		{"127.0.0.2:50000", true}, {"[::1]:50000", true}, {"192.0.2.2:50000", true}, {"192.0.2.1:50000", false},
	} {
		remote := netip.MustParseAddrPort(tc.remote)
		c := Conn{Local: local, Remote: remote}
		if c.Own() != tc.own {
			t.Errorf("Own for %v, want %t", c, tc.own)
		}
		if c.Key() != (Key{Remote: remote, Local: local}) {
			t.Errorf("wrong key for %v", c)
		}
	}
}

func TestClient(t *testing.T) {
	c := Conn{Local: netip.MustParseAddrPort("127.0.0.1:8081"), Remote: netip.MustParseAddrPort("127.0.0.1:50000")}
	client := Conn{Local: c.Remote, Remote: c.Local, Inode: 123}
	rows := []Conn{c, {Local: c.Remote, Remote: c.Remote}, {Local: c.Local, Remote: c.Local}}
	if _, ok := Client(rows, c); ok {
		t.Error("matched only one end")
	}
	if got, ok := Client(append(rows, client), c); !ok || got != client {
		t.Errorf("got %v %t, want %v", got, ok, client)
	}
}
