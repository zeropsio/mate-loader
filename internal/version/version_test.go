package version

import "testing"

func TestCompare_Table(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.16.611", "0.16.611", 0},
		{"v9.426.0", "9.426.0", 0},
		{"0.16.612", "0.16.611", 1},
		{"0.16.9", "0.16.10", -1},
		{"0.16.612-dev.3", "0.16.612", -1},
		{"0.16.612", "0.16.612-dev.3", 1},
		{"0.16.612-dev.3", "0.16.612-dev.4", -1},
		{"1.0", "1.0.0", 0},
	}
	for _, c := range cases {
		got, err := Compare(c.a, c.b)
		if err != nil || got != c.want {
			t.Errorf("Compare(%q,%q) = %d, %v; want %d", c.a, c.b, got, err, c.want)
		}
	}
}

func TestParse_Garbage_Refused(t *testing.T) {
	for _, s := range []string{"", "x", "1..2", "01.2", "1.2.3.4.5", "-1"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) accepted", s)
		}
	}
}
