// Package launchenv builds a slot server's process environment (design C3b): everything
// `zcp service start mate` gives today, then the loader's own variables. Today's order is kept: the
// unit's environment, the container's live env store over it, zcp init's identity file over that,
// then the launch lines (public prefix and the files the server reports in). The store and the file
// are read at every start, so a service env change reaches the next start.
package launchenv

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// LiveEnvStore is the platform's live service environment (zcp internal/mate LiveEnvStorePath).
const LiveEnvStore = "/etc/zerops-zembed/env.json"

// Sources names where the environment comes from; tests point them at temp files.
type Sources struct {
	Store   string // the live env store, a flat JSON object of strings
	EnvFile string // <home>/.zcp/mate.env, KEY=VALUE lines zcp init writes
	Home    string
}

// Default is the container's sources for home.
func Default(home string) Sources {
	return Sources{Store: LiveEnvStore, EnvFile: filepath.Join(home, ".zcp", "mate.env"), Home: home}
}

// Launch is what today's launch adds (zcp internal/mate LaunchEnvLines).
func Launch(home string) []string {
	return []string{
		"T3CODE_BASE_PATH=/mate",
		"ZCP_MATE_BOOT_FILE=" + filepath.Join(home, ".zcp", "mate", "boot.json"),
		"ZCP_STATUS_FILE=" + filepath.Join(home, ".zcp", "state", "mate-status.json"),
		"ZCP_MATE_STATE_FILE=" + filepath.Join(home, ".zcp", "hq", "state.json"),
	}
}

// Build merges base (the unit's environment), the store, the env file, the launch lines and last the
// loader's own variables; one entry per key, the later source winning. A missing or unreadable store
// or file is reported through warn and the server starts anyway, as today.
func Build(base []string, s Sources, loader []string, warn func(string)) []string {
	m := map[string]string{}
	order := []string{}
	set := func(kv string) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return
		}
		if _, seen := m[k]; !seen {
			order = append(order, k)
		}
		m[k] = v
	}
	claim := func(kv string) bool { // only the loader names an attempt, a version or activation
		k, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(k, "MATE_ATTEMPT") || k == "MATE_VERSION" || k == "T3CODE_VERSION" || strings.HasPrefix(k, "LISTEN_")
	}
	for _, kv := range base {
		if !claim(kv) {
			set(kv)
		}
	}
	store, err := readStore(s.Store)
	if err != nil {
		warn(fmt.Sprintf("live env store %s: %v (starting without it)", s.Store, err))
	}
	for _, kv := range store {
		if !claim(kv) {
			set(kv)
		}
	}
	file, err := readEnvFile(s.EnvFile)
	if err != nil {
		warn(fmt.Sprintf("%v (starting without the Zerops identity; zcp init writes it)", err))
	}
	for _, kv := range file {
		if !claim(kv) {
			set(kv)
		}
	}
	for _, kv := range Launch(s.Home) {
		set(kv)
	}
	for _, kv := range loader {
		set(kv)
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+m[k])
	}
	return out
}

func readStore(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		var v string
		if json.Unmarshal(raw[k], &v) != nil {
			return nil, fmt.Errorf("value for %q is not a string", k)
		}
		out = append(out, k+"="+v)
	}
	return out, nil
}

func readEnvFile(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		out = append(out, line)
	}
	return out, sc.Err()
}
