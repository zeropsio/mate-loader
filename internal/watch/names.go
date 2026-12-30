package watch

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var errEnv = errors.New("expected one JSON object of strings")

type envString string

// The default decoder accepts null for a string.
func (v *envString) UnmarshalJSON(b []byte) error {
	if b[0] != '"' {
		return errEnv
	}
	return json.Unmarshal(b, (*string)(v))
}

func ReadEnv(b []byte) (map[string]string, error) {
	var fields map[string]envString
	if !utf8.Valid(b) || json.Unmarshal(b, &fields) != nil || fields == nil {
		return nil, errEnv
	}
	env := make(map[string]string, len(fields))
	for k, v := range fields {
		env[k] = string(v)
	}
	return env, nil
}

type Names struct {
	Ready bool
	Salt  []byte
	Own   map[string][]byte
	Other []string
	Rand  io.Reader `json:"-"`
}

func Services(env map[string]string) []string {
	var services []string
	for key, value := range env {
		if name, ok := strings.CutSuffix(key, "_hostname"); ok && name != "" && name == value {
			services = append(services, name)
		}
	}
	slices.Sort(services)
	return services
}

func (n *Names) Compare(env map[string]string) bool {
	if !n.Ready {
		source := n.Rand
		if source == nil {
			source = rand.Reader
		}
		n.Salt = make([]byte, 32)
		if _, err := io.ReadFull(source, n.Salt); err != nil {
			panic("cannot generate variable salt")
		}
	}
	known := make(map[string]bool)
	for _, name := range append(Services(env), n.Other...) {
		known[name] = false
	}
	service := func(key string) string {
		for {
			i := strings.LastIndexByte(key, '_')
			if i < 0 {
				return ""
			}
			key = key[:i]
			if _, ok := known[key]; ok {
				return key
			}
		}
	}
	own := make(map[string][]byte)
	changed := false
	mac := hmac.New(sha256.New, n.Salt)
	for key, value := range env {
		if name := service(key); name != "" {
			known[name] = true
			continue
		}
		mac.Reset()
		mac.Write([]byte(key + "\x00" + value))
		own[key] = mac.Sum(nil)[:16:16]
		if !hmac.Equal(own[key], n.Own[key]) {
			changed = true
		}
	}
	for key := range n.Own {
		if _, ok := own[key]; !ok && service(key) == "" {
			changed = true
		}
	}
	// Keep a missing marker while its variables remain in the file.
	n.Other = nil
	for name, present := range known {
		if present {
			n.Other = append(n.Other, name)
		}
	}
	slices.Sort(n.Other)
	n.Own = own
	first := !n.Ready
	n.Ready = true
	return !first && changed
}

type Addresses map[netip.Addr]netip.Addr

func Pair(perService [][]netip.Addr) Addresses {
	pairs := make(Addresses)
	for _, addrs := range perService {
		var four, six []netip.Addr
		for _, addr := range addrs {
			addr = addr.Unmap()
			if addr.Is4() {
				four = append(four, addr)
			} else if addr.Is6() {
				six = append(six, addr)
			}
		}
		if len(four) == 1 && len(six) == 1 {
			pairs[four[0]] = six[0]
			continue
		}
		for _, v6 := range six {
			groups := strings.Split(v6.WithZone("").StringExpanded(), ":")[4:]
			for i, g := range groups {
				groups[i] = strings.TrimLeft(g[:3], "0") + g[3:]
			}
			v4, err := netip.ParseAddr(strings.Join(groups, "."))
			if err == nil && slices.Contains(four, v4) {
				pairs[v4] = v6
			}
		}
	}
	return pairs
}

func (a Addresses) Told(addr netip.Addr) netip.Addr {
	if v6, ok := a[addr]; ok {
		return v6
	}
	return addr
}

type Settling struct {
	retry, limit, end time.Time
	reported, pending bool
}

func (s *Settling) Unreadable(at time.Time) bool {
	if s.limit.IsZero() {
		s.limit = at.Add(100 * time.Millisecond)
	}
	if at.Before(s.limit) {
		s.retry = at.Add(20 * time.Millisecond)
		if s.retry.After(s.limit) {
			s.retry = s.limit
		}
		return false
	}
	s.retry = at.Add(time.Second)
	if s.reported {
		return false
	}
	s.reported = true
	return s.change(at)
}

func (s *Settling) Readable(changed bool, at time.Time) bool {
	s.retry, s.limit, s.reported = time.Time{}, time.Time{}, false
	return changed && s.change(at)
}

func (s *Settling) change(at time.Time) bool {
	if at.Before(s.end) {
		s.pending = true
		return false
	}
	s.pending = false
	s.end = at.Add(time.Second)
	return true
}

func (s *Settling) Next() (time.Time, bool) {
	if s.pending && (s.retry.IsZero() || s.end.Before(s.retry)) {
		return s.end, true
	}
	return s.retry, !s.retry.IsZero()
}

func (s *Settling) Retry(at time.Time) bool { return !s.retry.IsZero() && !at.Before(s.retry) }

func (s *Settling) Due(at time.Time) bool {
	return s.pending && !at.Before(s.end) && s.change(at)
}
