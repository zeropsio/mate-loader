package plan

import (
	"errors"
	"reflect"
	"testing"

	"github.com/zeropsio/mate-loader/internal/release"
)

func m(v, zcpFloor string) release.Manifest {
	return release.Manifest{Component: "mate", Version: v, Floors: map[string]string{"zcp": zcpFloor}}
}
func z(v, mateFloor string) release.Manifest {
	return release.Manifest{Component: "zcp", Version: v, Floors: map[string]string{"mate": mateFloor}}
}

func TestMake_Orders(t *testing.T) {
	committed := map[string]release.Manifest{"mate": m("1.0", ""), "zcp": z("9.0", "")}
	cases := []struct {
		name    string
		wanted  map[string]release.Manifest
		running []string
		steps   [][]string
		noPath  bool
		wait    bool
	}{
		{"nothing", nil, nil, nil, false, false},
		{"zcp alone", map[string]release.Manifest{"zcp": z("9.1", "1.0")}, nil, [][]string{{"zcp"}}, false, false},
		{"zcp alone needs newer mate", map[string]release.Manifest{"zcp": z("9.1", "1.1")}, nil, nil, true, false},
		{"mate alone", map[string]release.Manifest{"mate": m("1.1", "9.0")}, nil, [][]string{{"mate"}}, false, false},
		{"zcp first", map[string]release.Manifest{"mate": m("1.1", "9.1"), "zcp": z("9.1", "1.0")}, nil, [][]string{{"zcp"}, {"mate"}}, false, false},
		{"mate first", map[string]release.Manifest{"mate": m("1.1", "9.0"), "zcp": z("9.1", "1.1")}, nil, [][]string{{"mate"}, {"zcp"}}, false, false},
		{"together", map[string]release.Manifest{"mate": m("1.1", "9.1"), "zcp": z("9.1", "1.1")}, nil, [][]string{{"mate", "zcp"}}, false, false},
		{"none", map[string]release.Manifest{"mate": m("1.1", "9.2"), "zcp": z("9.1", "1.1")}, nil, nil, true, false},
		{"old agent zcp waits", map[string]release.Manifest{"mate": m("1.1", "9.0")}, []string{"8.9"}, nil, false, true},
	}
	for _, c := range cases {
		p, err := Make(Input{Committed: committed, Wanted: c.wanted, RunningZcp: c.running})
		var np ErrNoPath
		if c.noPath != errors.As(err, &np) {
			t.Errorf("%s: err %v", c.name, err)
			continue
		}
		var got [][]string
		for _, s := range p.Steps {
			got = append(got, s.Components)
		}
		if !reflect.DeepEqual(got, c.steps) {
			t.Errorf("%s: steps %v, want %v (%s)", c.name, got, c.steps, p.Why)
		}
		if c.wait && (len(p.Steps) != 0 || p.Why == "") {
			t.Errorf("%s: want a wait, got %+v", c.name, p)
		}
	}
}

func TestMake_Birth(t *testing.T) {
	p, err := Make(Input{Committed: map[string]release.Manifest{}, Wanted: map[string]release.Manifest{"mate": m("1.1", "9.0"), "zcp": z("9.1", "1.0")}})
	if err != nil || len(p.Steps) != 1 || len(p.Steps[0].Components) != 2 {
		t.Fatalf("birth: %+v %v", p, err)
	}
	if _, err := Make(Input{Committed: map[string]release.Manifest{}, Wanted: map[string]release.Manifest{"mate": m("1.1", "9.0")}}); err == nil {
		t.Fatal("birth without zcp planned")
	}
}

func TestCheckReleasePairs_RefusesStrandingRelease(t *testing.T) {
	last := []map[string]release.Manifest{{"mate": m("1.0", ""), "zcp": z("9.0", "")}, {"mate": m("1.1", "9.0"), "zcp": z("9.0", "")}}
	if err := CheckReleasePairs(last, map[string]release.Manifest{"mate": m("1.2", "9.2"), "zcp": z("9.1", "1.1")}); err == nil {
		t.Fatal("stranding release passed")
	}
	if err := CheckReleasePairs(last, map[string]release.Manifest{"mate": m("1.2", "9.1"), "zcp": z("9.1", "1.0")}); err != nil {
		t.Fatalf("good release refused: %v", err)
	}
}
