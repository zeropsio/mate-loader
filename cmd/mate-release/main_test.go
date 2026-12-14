package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/zeropsio/mate-loader/internal/release"
)

func writeAsset(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseJSONLoaderRelease(t *testing.T) {
	d := t.TempDir()
	writeAsset(t, d, "mate-loader-linux-amd64", "loader")
	writeAsset(t, d, "mate-boot-linux-amd64", "boot")
	var out bytes.Buffer
	err := run([]string{"release-json", "--dir", d, "--repository", "zeropsio/mate-loader", "--component", "loader",
		"--version", "1.2.3", "--asset", "mate-loader-linux-amd64", "--asset", "mate-boot-linux-amd64", "--protocol", "1"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	r, err := release.Parse(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Assets) != 2 || r.Assets[0].OS != "linux" || r.Assets[0].Arch != "amd64" || r.Assets[0].Size != 6 {
		t.Fatalf("assets %+v", r.Assets)
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		m, err := r.For(release.Expect{Component: release.Loader, OS: "linux", Arch: "amd64"})
		if err != nil || m.Asset != "mate-loader-linux-amd64" {
			t.Fatalf("For: %+v %v", m, err)
		}
	}
	if _, err := release.Check(out.Bytes(), release.Expect{Component: release.Loader, Repository: "zeropsio/mate-loader", OS: "linux", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
}

// A <name>.zst asset becomes <name>'s packed form, listed after the plain assets whatever the flag
// order (a loader before 1.4 takes its platform's first match); one that decodes to other bytes is refused.
func TestReleaseJSONPackedAsset(t *testing.T) {
	d := t.TempDir()
	bin := strings.Repeat("zcp binary ", 1000)
	writeAsset(t, d, "zcp-linux-amd64", bin)
	enc, _ := zstd.NewWriter(nil)
	writeAsset(t, d, "zcp-linux-amd64.zst", string(enc.EncodeAll([]byte(bin), nil)))
	writeAsset(t, d, "other.zst", string(enc.EncodeAll([]byte("x"), nil)))
	var out bytes.Buffer
	args := []string{"release-json", "--dir", d, "--repository", "zeropsio/zcp", "--component", "zcp", "--version", "9.6.0",
		"--asset", "zcp-linux-amd64.zst", "--asset", "zcp-linux-amd64", "--asset", "other.zst@linux/arm64"}
	if err := run(args, &out); err != nil {
		t.Fatal(err)
	}
	r, err := release.Parse(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Assets) != 3 || r.Assets[0].Name != "zcp-linux-amd64" || r.Assets[1].Name != "other.zst" || r.Assets[1].Encoding != "" {
		t.Fatalf("plain first: %+v", r.Assets)
	}
	p := r.Assets[2]
	if p.Encoding != release.EncodingZstd || p.Of != "zcp-linux-amd64" || p.OS != "linux" || p.Arch != "amd64" || p.Size >= int64(len(bin)) {
		t.Fatalf("packed %+v", p)
	}
	writeAsset(t, d, "zcp-linux-amd64.zst", string(enc.EncodeAll([]byte("not the binary"), nil)))
	if err := run(args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "decodes to") {
		t.Fatalf("a wrong packed asset: %v", err)
	}
}

func TestReleaseJSONExplicitPlatformAndFloors(t *testing.T) {
	d := t.TempDir()
	writeAsset(t, d, "mate.tgz", "x")
	var out bytes.Buffer
	if err := run([]string{"release-json", "--dir", d, "--repository", "zeropsio/mate", "--component", "mate", "--version", "0.16.701",
		"--asset", "mate.tgz@linux/amd64", "--floor", "zcp=9.427.0", "--schema", "42", "--capability", "b", "--capability", "a"}, &out); err != nil {
		t.Fatal(err)
	}
	r, _ := release.Parse(out.Bytes())
	if r.Assets[0].OS != "linux" || r.Floors["zcp"] != "9.427.0" || r.DBSchema != 42 || strings.Join(r.Capabilities, ",") != "a,b" {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(out.String(), "repair") || strings.Contains(out.String(), "signature") {
		t.Fatal("release.json carries no repair flag and no signature")
	}
}

func TestReleaseJSONRefusals(t *testing.T) {
	d := t.TempDir()
	writeAsset(t, d, "a-linux-amd64", "x")
	writeAsset(t, d, "empty", "")
	base := []string{"release-json", "--dir", d, "--repository", "zeropsio/mate", "--component", "mate", "--version", "1.0.0"}
	for name, extra := range map[string][]string{
		"no asset":      {},
		"missing file":  {"--asset", "nope"},
		"empty file":    {"--asset", "empty"},
		"path in name":  {"--asset", "../a-linux-amd64"},
		"twice":         {"--asset", "a-linux-amd64", "--asset", "a-linux-amd64"},
		"bad channel":   {"--asset", "a-linux-amd64", "--channel", "beta"},
		"bad version":   {"--asset", "a-linux-amd64", "--version", "x"},
		"bad floor":     {"--asset", "a-linux-amd64", "--floor", "zcp"},
		"bad repo":      {"--asset", "a-linux-amd64", "--repository", "mate"},
		"bad component": {"--asset", "a-linux-amd64", "--component", "web"},
		"bad platform":  {"--asset", "a-linux-amd64@linux"},
	} {
		if err := run(append(append([]string{}, base...), extra...), &bytes.Buffer{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := run([]string{"sign-manifest"}, &bytes.Buffer{}); err == nil {
		t.Error("sign-manifest still accepted")
	}
}

func TestReleaseJSONZcpPlatforms(t *testing.T) {
	d := t.TempDir()
	names := []string{"zcp-linux-amd64", "zcp-darwin-amd64", "zcp-darwin-arm64", "zcp-win-x64.exe"}
	args := []string{"release-json", "--dir", d, "--repository", "zeropsio/zcp", "--component", "zcp", "--version", "9.5.0", "--floor", "mate=0.16.0"}
	for _, n := range names {
		writeAsset(t, d, n, n)
		args = append(args, "--asset", n)
	}
	var out bytes.Buffer
	if err := run(args, &out); err != nil {
		t.Fatal(err)
	}
	r, _ := release.Parse(out.Bytes())
	if r.Assets[3].OS != "windows" || r.Assets[3].Arch != "amd64" || r.Assets[2].Arch != "arm64" {
		t.Fatalf("%+v", r.Assets)
	}
}
