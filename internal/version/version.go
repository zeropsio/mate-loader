// Package version compares release versions: dotted numbers with an optional pre-release suffix
// ("0.16.611", "v9.426.0", "0.16.612-dev.3"). A pre-release sorts before its release.
package version

import (
	"fmt"
	"strconv"
	"strings"
)

// V is a parsed version. The zero V is invalid.
type V struct {
	nums []int
	pre  string
	raw  string
}

// Parse reads s; a leading "v" is dropped. Up to four numeric parts.
func Parse(s string) (V, error) {
	raw := s
	s = strings.TrimPrefix(s, "v")
	core, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) == 0 || len(parts) > 4 || core == "" {
		return V{}, fmt.Errorf("version %q: want dotted numbers", raw)
	}
	v := V{pre: pre, raw: strings.TrimPrefix(raw, "v")}
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || (len(p) > 1 && p[0] == '0') {
			return V{}, fmt.Errorf("version %q: part %q is not a number", raw, p)
		}
		v.nums = append(v.nums, n)
	}
	return v, nil
}

// String is the version without a leading "v".
func (v V) String() string { return v.raw }

// Pre reports whether v carries a pre-release suffix (a dev build).
func (v V) Pre() bool { return v.pre != "" }

// Cmp is -1, 0 or 1.
func (v V) Cmp(o V) int {
	for i := 0; i < len(v.nums) || i < len(o.nums); i++ {
		var a, b int
		if i < len(v.nums) {
			a = v.nums[i]
		}
		if i < len(o.nums) {
			b = o.nums[i]
		}
		if a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.pre == o.pre:
		return 0
	case v.pre == "":
		return 1
	case o.pre == "":
		return -1
	case v.pre < o.pre:
		return -1
	default:
		return 1
	}
}

// Compare parses both; an unparsable side is an error, never "equal".
func Compare(a, b string) (int, error) {
	va, err := Parse(a)
	if err != nil {
		return 0, err
	}
	vb, err := Parse(b)
	if err != nil {
		return 0, err
	}
	return va.Cmp(vb), nil
}

// AtLeast reports whether v >= floor; an empty floor is met by any version.
func AtLeast(v, floor string) (bool, error) {
	if floor == "" {
		return true, nil
	}
	c, err := Compare(v, floor)
	return c >= 0, err
}
