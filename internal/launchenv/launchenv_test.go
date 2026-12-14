package launchenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func get(env []string, k string) (string, int) {
	v, n := "", 0
	for _, kv := range env {
		if key, val, _ := strings.Cut(kv, "="); key == k {
			v, n = val, n+1
		}
	}
	return v, n
}

// the slot server ran without the store, the identity file and the launch lines, so it had no
// project, no API key, no base path and wrote no link file
func TestBuildIsTodaysLaunchThenTheLoaders(t *testing.T) {
	d := t.TempDir()
	store := filepath.Join(d, "env.json")
	os.WriteFile(store, []byte(`{"PATH":"/store/bin:/usr/bin","ZCP_API_KEY":"k","ZEROPS_ProjectId":"p","MATE_SLOT":"x"}`), 0o644)
	ef := filepath.Join(d, "mate.env")
	os.WriteFile(ef, []byte("# comment\nT3CODE_ZEROPS_PROJECT_ID=p\nZCP_API_KEY=fromfile\n"), 0o644)
	var warns []string
	env := Build([]string{"HOME=/home/zerops", "PATH=/usr/bin", "MATE_ATTEMPT=old"}, Sources{Store: store, EnvFile: ef, Home: "/home/zerops"},
		[]string{"MATE_LOADER=1", "MATE_SLOT=a", "MATE_ATTEMPT=new"}, func(s string) { warns = append(warns, s) })
	for k, want := range map[string]string{"PATH": "/store/bin:/usr/bin", "ZCP_API_KEY": "fromfile", "ZEROPS_ProjectId": "p",
		"T3CODE_ZEROPS_PROJECT_ID": "p", "T3CODE_BASE_PATH": "/mate", "ZCP_MATE_STATE_FILE": "/home/zerops/.zcp/hq/state.json",
		"ZCP_STATUS_FILE": "/home/zerops/.zcp/state/mate-status.json", "ZCP_MATE_BOOT_FILE": "/home/zerops/.zcp/mate/boot.json",
		"MATE_SLOT": "a", "MATE_ATTEMPT": "new", "HOME": "/home/zerops"} {
		if v, n := get(env, k); v != want || n != 1 {
			t.Errorf("%s = %q (%d entries), want %q", k, v, n, want)
		}
	}
	if len(warns) != 0 {
		t.Fatalf("warns %v", warns)
	}
}

func TestBuildStartsWithoutSources(t *testing.T) {
	var warns []string
	env := Build([]string{"HOME=/h"}, Sources{Store: "/nonexistent/env.json", EnvFile: "/nonexistent/mate.env", Home: "/h"},
		[]string{"MATE_LOADER=1"}, func(s string) { warns = append(warns, s) })
	if len(warns) != 2 {
		t.Fatalf("warns %v", warns)
	}
	if v, _ := get(env, "T3CODE_BASE_PATH"); v != "/mate" {
		t.Fatalf("launch lines missing: %v", env)
	}
}

// audit E2: the filter the deleted units.ServerEnv had lives here: no source but the loader may claim
// an attempt, a version or socket activation (the server reports its package's own version).
func TestBuildDropsClaimsFromSources(t *testing.T) {
	d := t.TempDir()
	store := filepath.Join(d, "env.json")
	os.WriteFile(store, []byte(`{"MATE_VERSION":"9","T3CODE_VERSION":"9","LISTEN_FDS":"7","MATE_ATTEMPT_KIND":"x","KEEP":"1"}`), 0o644)
	env := Build([]string{"LISTEN_PID=1"}, Sources{Store: store, EnvFile: filepath.Join(d, "none"), Home: "/h"},
		[]string{"MATE_ATTEMPT=5"}, func(string) {})
	for _, k := range []string{"MATE_VERSION", "T3CODE_VERSION", "LISTEN_FDS", "LISTEN_PID", "MATE_ATTEMPT_KIND"} {
		if _, n := get(env, k); n != 0 {
			t.Errorf("%s passed through", k)
		}
	}
	if v, _ := get(env, "MATE_ATTEMPT"); v != "5" {
		t.Errorf("loader's MATE_ATTEMPT lost")
	}
	if v, _ := get(env, "KEEP"); v != "1" {
		t.Errorf("ordinary store key lost")
	}
}
