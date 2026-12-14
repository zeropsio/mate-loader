package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMateBin(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "package", "dist"), 0o755)
	os.WriteFile(filepath.Join(d, "package", "package.json"), []byte(`{"bin":{"mate":"./dist/bin.mjs"}}`), 0o644)
	if got := mateBin(d); got != filepath.Join(d, "package", "dist", "bin.mjs") {
		t.Fatal(got)
	}
	os.MkdirAll(filepath.Join(d, "package", "bin"), 0o755)
	os.WriteFile(filepath.Join(d, "package", "bin", "mate"), nil, 0o755)
	if got := mateBin(d); got != filepath.Join(d, "package", "bin", "mate") {
		t.Fatal(got)
	}
}

func TestFeed(t *testing.T) {
	var got []string
	feed(strings.NewReader("..E.R"), func(m string) { got = append(got, m) })
	if len(got) != 5 || got[4] != "READY=1" || !strings.HasPrefix(got[2], "EXTEND_TIMEOUT_USEC=120000000") || got[3] != "WATCHDOG=1" {
		t.Fatal(got)
	}
}

// TestSmokeZcpSelfcheckMate: the staged zcp is asked "zcp selfcheck --mate", the form every zcp accepts
// (found in testing: the bare "zcp selfcheck" got usage, exit 2, and marked a good zcp 9.904.2 bad-artifact).
func TestSmokeZcpSelfcheckMate(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "zcp")
	script := "#!/bin/sh\ncase \"$*\" in version|\"selfcheck --mate\") exit 0;; esac\necho usage: zcp selfcheck --mate; exit 2\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := smokeZcp(context.Background(), bin, "0.99.16"); err != nil {
		t.Fatal(err)
	}
}

// an unreadable environment store may be production's, so the loader treats it as
// production (dev refused, production repositories).
func TestConfigUnreadableStoreIsProduction(t *testing.T) {
	t.Setenv("MATE_LOADER_ENV_STORE", filepath.Join(t.TempDir(), "missing.json"))
	if c := config(); c.OriginErr == nil || !c.Production {
		t.Fatalf("%+v", c)
	}
}
