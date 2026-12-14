// Package plan orders a switch of the Mate and zcp so that every pair the container passes
// through, the recovery pair included, meets both signed floors (section 6 of the design).
package plan

import (
	"fmt"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/version"
)

// Step switches its components under one closed admission.
type Step struct {
	Components []string
}

// Plan is the steps in order; empty when nothing is due.
type Plan struct {
	Steps []Step
	Why   string // the order chosen, or why no path exists
}

// Input is what the planner reads; manifests carry the floors.
type Input struct {
	Committed map[string]release.Manifest // mate, zcp (absent at birth)
	Wanted    map[string]release.Manifest // the candidates, already verified and eligible
	// RunningZcp are zcp versions still running in agent processes (old MCP servers): a Mate step
	// whose zcp floor is above one of them waits until they are gone.
	RunningZcp []string
}

// meets reports whether the pair meets both floors.
func meets(m, z release.Manifest) (bool, string) {
	if ok, err := version.AtLeast(z.Version, m.Floors["zcp"]); err != nil || !ok {
		return false, fmt.Sprintf("mate %s needs zcp >= %s, pair has %s", m.Version, m.Floors["zcp"], z.Version)
	}
	if ok, err := version.AtLeast(m.Version, z.Floors["mate"]); err != nil || !ok {
		return false, fmt.Sprintf("zcp %s needs mate >= %s, pair has %s", z.Version, z.Floors["mate"], m.Version)
	}
	return true, ""
}

// ErrNoPath is a release fault: no order keeps every pair valid.
type ErrNoPath struct{ Why string }

func (e ErrNoPath) Error() string { return "no valid path: " + e.Why }

// Make returns the plan, or ErrNoPath, or a wait reason in Plan.Why with no steps.
func Make(in Input) (Plan, error) {
	nm, hasM := in.Wanted["mate"]
	nz, hasZ := in.Wanted["zcp"]
	cm, haveM := in.Committed["mate"]
	cz, haveZ := in.Committed["zcp"]
	switch {
	case !hasM && !hasZ:
		return Plan{Why: "nothing due"}, nil
	case !haveM || !haveZ:
		// birth or a half-empty store: the new pair goes in together; it must meet itself
		m, z := nm, nz
		if !hasM {
			m = cm
		}
		if !hasZ {
			z = cz
		}
		if m.Version == "" || z.Version == "" {
			return Plan{}, ErrNoPath{"birth needs both a Mate and a zcp"}
		}
		if ok, why := meets(m, z); !ok {
			return Plan{}, ErrNoPath{why}
		}
		var comps []string
		if hasZ {
			comps = append(comps, "zcp")
		}
		if hasM {
			comps = append(comps, "mate")
		}
		return Plan{Steps: []Step{{comps}}, Why: "birth pair"}, nil
	case hasZ && !hasM:
		if ok, why := meets(cm, nz); !ok {
			return Plan{}, ErrNoPath{why}
		}
		return Plan{Steps: []Step{{[]string{"zcp"}}}, Why: "zcp alone"}, nil
	case hasM && !hasZ:
		if ok, why := meets(nm, cz); !ok {
			return Plan{}, ErrNoPath{why}
		}
		if w := waitRunning(nm, in.RunningZcp); w != "" {
			return Plan{Why: w}, nil
		}
		return Plan{Steps: []Step{{[]string{"mate"}}}, Why: "mate alone"}, nil
	}
	final, whyFinal := meets(nm, nz)
	if !final {
		return Plan{}, ErrNoPath{whyFinal}
	}
	if ok, _ := meets(cm, nz); ok {
		// zcp first: recovery pair after a failed Mate step is (new zcp, committed mate), valid
		return Plan{Steps: []Step{{[]string{"zcp"}}, {[]string{"mate"}}}, Why: "zcp first"}, nil
	}
	if ok, _ := meets(nm, cz); ok {
		if w := waitRunning(nm, in.RunningZcp); w != "" {
			return Plan{Why: w}, nil
		}
		return Plan{Steps: []Step{{[]string{"mate"}}, {[]string{"zcp"}}}, Why: "mate first"}, nil
	}
	return Plan{Steps: []Step{{[]string{"mate", "zcp"}}}, Why: "together: neither order keeps a valid pair"}, nil
}

func waitRunning(m release.Manifest, running []string) string {
	for _, v := range running {
		if ok, err := version.AtLeast(v, m.Floors["zcp"]); err != nil || !ok {
			return fmt.Sprintf("waiting: an agent still runs zcp %s below mate %s's floor %s", v, m.Version, m.Floors["zcp"])
		}
	}
	return ""
}

// CheckReleasePairs is CI's refusal (section 6): from each of the last stable pairs to the new pair
// a path must exist.
func CheckReleasePairs(from []map[string]release.Manifest, to map[string]release.Manifest) error {
	for _, c := range from {
		want := map[string]release.Manifest{}
		for k, v := range to {
			if c[k].Version != v.Version {
				want[k] = v
			}
		}
		if _, err := Make(Input{Committed: c, Wanted: want}); err != nil {
			return fmt.Errorf("from mate %s zcp %s: %w", c["mate"].Version, c["zcp"].Version, err)
		}
	}
	return nil
}
