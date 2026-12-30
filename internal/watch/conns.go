package watch

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"strconv"
)

const (
	Established = 1
	Listen      = 10
)

type Conn struct {
	Local, Remote netip.AddrPort
	State         uint8
	UID           uint32
	Inode         uint64
}

func ReadConns(b []byte) []Conn {
	var conns []Conn
	for line := range bytes.Lines(b) {
		var fields [10][]byte
		n := 0
		for field := range bytes.FieldsSeq(line) {
			fields[n] = field
			n++
			if n == len(fields) {
				break
			}
		}
		if n < len(fields) {
			continue
		}
		local, localOK := procEndpoint(fields[1])
		remote, remoteOK := procEndpoint(fields[2])
		if !localOK || !remoteOK {
			continue
		}
		state, stateErr := strconv.ParseUint(string(fields[3]), 16, 8)
		uid, uidErr := strconv.ParseUint(string(fields[7]), 10, 32)
		inode, inodeErr := strconv.ParseUint(string(fields[9]), 10, 64)
		if stateErr != nil || uidErr != nil || inodeErr != nil {
			continue
		}
		conns = append(conns, Conn{Local: local, Remote: remote, State: uint8(state), UID: uint32(uid), Inode: inode})
	}
	return conns
}

func procEndpoint(field []byte) (netip.AddrPort, bool) {
	host, portText, _ := bytes.Cut(field, []byte(":"))
	if (len(host) != 8 && len(host) != 32) || len(portText) != 4 {
		return netip.AddrPort{}, false
	}
	port, err := strconv.ParseUint(string(portText), 16, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	var raw [16]byte
	// The table prints each 32-bit address word in little-endian order.
	for i := 0; i < len(host); i += 8 {
		word, err := strconv.ParseUint(string(host[i:i+8]), 16, 32)
		if err != nil {
			return netip.AddrPort{}, false
		}
		binary.LittleEndian.PutUint32(raw[i/2:], uint32(word))
	}
	addr, _ := netip.AddrFromSlice(raw[:len(host)/2])
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)), true
}

func (c Conn) Own() bool { return c.Remote.Addr().IsLoopback() || c.Remote.Addr() == c.Local.Addr() }
func (c Conn) Key() Key  { return Key{Remote: c.Remote, Local: c.Local} }

func Client(conns []Conn, c Conn) (Conn, bool) {
	for _, row := range conns {
		if row.Local == c.Remote && row.Remote == c.Local {
			return row, true
		}
	}
	return Conn{}, false
}
