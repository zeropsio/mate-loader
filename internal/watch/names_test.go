package watch

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestReadEnv(t *testing.T) {
	for _, input := range []string{"null", `{"field":"unfinished`, `{"field":12345}`, `{"field":null}`, `{"field":null,"field":"ok"}`, `{} {}`, `[]`} {
		t.Run(input, func(t *testing.T) {
			_, err := ReadEnv([]byte(input))
			if err == nil || err.Error() != "expected one JSON object of strings" {
				t.Errorf("unexpected error %v", err)
			}
		})
	}
}

func TestNames(t *testing.T) {
	const service = `{"app_hostname":"app","app_db_hostname":"app_db","app_db_port":"1"}`
	for _, tc := range []struct {
		name, before, after string
		want                bool
	}{
		{"service value", service, `{"app_hostname":"app","app_db_hostname":"app_db","app_db_port":"2"}`, false},
		{"new service", "{}", service, false},
		{"deleted service", service, "{}", false},
		{"new own", service, `{"app_hostname":"app","app_db_hostname":"app_db","app_db_port":"1","apple":""}`, true},
		{"gone own", `{"a":"1","b":"2"}`, `{"b":"2"}`, true},
		{"changed own", `{"a":"1"}`, `{"a":"2"}`, true},
		{"another order", `{"a":"1","b":"2"}`, `{"b":"2","a":"1"}`, false},
		{"empty baseline", "{}", `{"a":""}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n Names
			for i, input := range []string{tc.before, tc.after, tc.after} {
				env, err := ReadEnv([]byte(input))
				if err != nil {
					t.Fatal(err)
				}
				if got := n.Compare(env); got != (i == 1 && tc.want) {
					t.Errorf("read %d changed = %v", i, got)
				}
			}
		})
	}
}

func TestServiceWrites(t *testing.T) {
	var n Names
	marker := map[string]string{"app_db_hostname": "app_db"}
	values := map[string]string{"app_db_port": "1"}
	both := map[string]string{"app_db_hostname": "app_db", "app_db_port": "1"}
	// Before the marker arrives the name counts as own. The marker must not report it again.
	for i, env := range []map[string]string{{}, values, both, values, values, {}, marker, both, marker, {}, values} {
		if got := n.Compare(env); got != (i == 1 || i == 10) {
			t.Errorf("read %d changed = %v", i, got)
		}
	}
}

func TestNamesJSON(t *testing.T) {
	salt := bytes.Repeat([]byte{7}, 32)
	n := Names{Rand: bytes.NewReader(salt)}
	env := map[string]string{"key": "sample value", "app_hostname": "app", "app_db_hostname": "app_db", "app_db_port": "1", "other_hostname": "different"}
	n.Compare(env)
	if !slices.Equal(Services(env), []string{"app", "app_db"}) {
		t.Error("wrong services")
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte("key\x00sample value"))
	if len(n.Own) != 2 || !bytes.Equal(n.Own["key"], mac.Sum(nil)[:16]) {
		t.Error("wrong fingerprints")
	}
	b, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("sample value")) {
		t.Error("kept a value")
	}
	var restored Names
	if err := json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Compare(env) {
		t.Error("changed on restore")
	}
	env["key"] = "another value"
	if !restored.Compare(env) {
		t.Error("missed change after restore")
	}
}

func TestPair(t *testing.T) {
	ip := netip.MustParseAddr
	a, b := ip("10.27.20.4"), ip("10.27.20.5")
	x, y := ip("fda0:1:2:3:10:27:20:4"), ip("fda0:1:2:3:10:27:20:5")
	c, z := ip("192.0.2.3"), ip("2001:db8::abcd")
	visitor := ip("10.27.20.6")
	pairs := Pair([][]netip.Addr{{a, y, b, x}, {z, c}, {ip("fda0:1:2:3:10:27:20:6")}})
	for from, want := range map[netip.Addr]netip.Addr{a: x, b: y, c: z, visitor: visitor, x: x} {
		if got := pairs.Told(from); got != want {
			t.Errorf("%v told as %v, want %v", from, got, want)
		}
	}
}

func TestSettling(t *testing.T) {
	var s Settling
	at := func(ms int) time.Time { return time.UnixMilli(int64(ms)) }
	for _, ms := range []int{0, 20, 40, 60, 80, 100, 1100} {
		if s.Unreadable(at(ms)) != (ms == 100) {
			t.Errorf("wrong report at %d", ms)
		}
		wait := 20
		if ms >= 100 {
			wait = 1000
		}
		if next, ok := s.Next(); !ok || !next.Equal(at(ms+wait)) || s.Retry(at(ms+wait-1)) || !s.Retry(at(ms+wait)) {
			t.Errorf("wrong retry at %d", ms)
		}
	}
	if s.Readable(false, at(1200)) {
		t.Error("reported recovery")
	}
	if _, ok := s.Next(); ok {
		t.Error("still retrying")
	}
	if !s.Readable(true, at(1300)) || s.Readable(true, at(1400)) || s.Readable(true, at(2200)) {
		t.Error("wrong immediate report")
	}
	if next, ok := s.Next(); !ok || !next.Equal(at(2300)) || s.Due(at(2299)) || !s.Due(at(2300)) || s.Due(at(2300)) {
		t.Error("wrong trailing report")
	}
}

func TestServiceWithLongerNameRemains(t *testing.T) {
	var n Names
	n.Compare(map[string]string{"app_hostname": "app", "app_db_hostname": "app_db"})
	env := map[string]string{"app_db_hostname": "app_db"}
	if n.Compare(env) {
		t.Fatal("reported deleted service")
	}
	env["app_port"] = "1"
	if !n.Compare(env) {
		t.Error("kept the shorter name after its last variable disappeared")
	}
}
