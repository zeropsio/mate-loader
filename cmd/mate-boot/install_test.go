package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/mate-loader/internal/release"
)

type kit struct{ dir string }

func newKit(t *testing.T) *kit {
	goos, goarch = "linux", "amd64"
	return &kit{dir: t.TempDir()}
}

func shaOf(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// loader writes the recipe: mate-loader, mate-boot and the loader release's release.json.
func (k *kit) loader(t *testing.T, version, body string, mut func(*release.Release)) {
	boot := "#!/bin/sh\n# boot " + version + "\n"
	os.WriteFile(filepath.Join(k.dir, "mate-loader"), []byte(body), 0o755)
	os.WriteFile(filepath.Join(k.dir, "mate-boot"), []byte(boot), 0o755)
	r := release.Release{Schema: 1, Repository: "zeropsio/mate-loader", Component: "loader", Version: version, Channel: "stable",
		Assets: []release.Asset{
			{Name: "mate-loader-linux-amd64", OS: "linux", Arch: "amd64", Size: int64(len(body)), SHA256: shaOf([]byte(body))},
			{Name: "mate-boot-linux-amd64", OS: "linux", Arch: "amd64", Size: int64(len(boot)), SHA256: shaOf([]byte(boot))},
		}}
	if mut != nil {
		mut(&r)
	}
	raw, _ := json.Marshal(r)
	os.WriteFile(filepath.Join(k.dir, "release.json"), raw, 0o644)
}

func installEnv(t *testing.T) *env {
	e := newEnv(t)
	e.b.UnitsDir = t.TempDir()
	e.b.Link = filepath.Join(t.TempDir(), "lib", "mate-loader")
	e.b.BootBin = filepath.Join(t.TempDir(), "sbin", "mate-boot")
	return e
}

func TestInstallFromVerifiesAndInstalls(t *testing.T) {
	e, k := installEnv(t), newKit(t)
	k.loader(t, "1.0.0", "#!/bin/sh\nexit 0\n", nil)
	if err := e.b.Install(k.dir); err != nil {
		t.Fatal(err)
	}
	if sum(t, e.b.good()) != sum(t, filepath.Join(k.dir, "mate-loader")) || sum(t, e.b.BootBin) != sum(t, filepath.Join(k.dir, "mate-boot")) {
		t.Fatal("binaries not installed")
	}
	if l, _ := os.Readlink(e.b.Link); l != e.b.good() {
		t.Fatalf("link %q", l)
	}
	if st, _ := os.Stat(filepath.Join(e.b.Store, "inbox")); st.Mode().Perm()|st.Mode()&os.ModeSticky != 0o733|os.ModeSticky {
		t.Fatalf("inbox mode %v", st.Mode())
	}
	if !exists(filepath.Join(e.b.UnitsDir, "mate-server@.service")) {
		t.Fatal("units missing")
	}
	if exists(filepath.Join(e.b.Store, "root.json")) {
		t.Fatal("revision 6 writes no root.json")
	}
	got := strings.Join(e.calls, "|")
	want := "daemon-reload|enable mate-server.socket mate-loader.timer mate-loader-inbox.path mate-loader.service zcp-work.service|start mate-loader.timer mate-loader-inbox.path|start --no-block mate-loader-wake.service"
	if got != want {
		t.Fatalf("systemctl\n got %s\nwant %s", got, want)
	}
	if s := e.state(t); s.Good.Version != "1.0.0" || s.Good.SHA256 == "" {
		t.Fatalf("%+v", s)
	}
	// idempotent
	e.calls = nil
	if err := e.b.Install(k.dir); err != nil || len(e.calls) != 4 {
		t.Fatal(err, e.calls)
	}
}

func TestInstallRefuses(t *testing.T) {
	for name, prep := range map[string]func(k *kit, t *testing.T){
		"tampered loader": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", nil)
			os.WriteFile(filepath.Join(k.dir, "mate-loader"), []byte("#!/bin/sx\n"), 0o755) // same size, other bytes
		},
		"wrong size": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", func(r *release.Release) { r.Assets[0].Size++ })
		},
		"tampered boot": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", nil)
			os.WriteFile(filepath.Join(k.dir, "mate-boot"), []byte("evil"), 0o755)
		},
		"no boot asset": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", func(r *release.Release) { r.Assets = r.Assets[:1] })
		},
		"another component": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", func(r *release.Release) { r.Component = "zcp" })
		},
		"dev channel": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", func(r *release.Release) { r.Channel = "dev" })
		},
		"no release.json": func(k *kit, t *testing.T) {
			k.loader(t, "1.0.0", "#!/bin/sh\n", nil)
			os.Remove(filepath.Join(k.dir, "release.json"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, k := installEnv(t), newKit(t)
			prep(k, t)
			if err := e.b.Install(k.dir); err == nil {
				t.Fatal("installed")
			}
			if exists(e.b.good()) || exists(e.b.BootBin) || len(e.calls) != 0 {
				t.Fatal("something installed before verification")
			}
		})
	}
}

// A promoted loader survives a recipe that carries an older one.
func TestInstallNeverRegresses(t *testing.T) {
	e, k := installEnv(t), newKit(t)
	k.loader(t, "1.0.0", "#!/bin/sh\nexit 0\n", nil)
	if err := e.b.Install(k.dir); err != nil {
		t.Fatal(err)
	}
	script(t, e.b.good(), "promoted", 0, "")
	promoted := sum(t, e.b.good())
	if err := e.b.Install(k.dir); err != nil {
		t.Fatal(err)
	}
	if sum(t, e.b.good()) != promoted {
		t.Fatal("promoted loader replaced by the recipe's")
	}
}

// a failed seed of loader/good is an error, never a silent success that enables units
// around no loader.
func TestInstallSeedFailureIsAnError(t *testing.T) {
	e, k := installEnv(t), newKit(t)
	k.loader(t, "1.0.0", "#!/bin/sh\nexit 0\n", nil)
	os.MkdirAll(filepath.Join(e.b.good()+".new", "x"), 0o755)
	if err := e.b.Install(k.dir); err == nil {
		t.Fatalf("install succeeded without a loader (good exists %v)", exists(e.b.good()))
	}
	for _, c := range e.calls {
		if strings.HasPrefix(c, "enable") {
			t.Fatal("units enabled without a loader")
		}
	}
}
