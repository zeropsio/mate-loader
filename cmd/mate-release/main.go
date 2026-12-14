// Command mate-release writes a release's release.json (design C8, revision 6): the plain metadata a
// GitHub release carries beside its assets. Nothing is signed; HQ fetches the release from GitHub and
// a detached Mate reads it from GitHub over TLS. Each asset's size and sha256 are computed from the
// file, which is the integrity every Mate checks.
//
//	mate-release release-json --repository zeropsio/mate --component mate --version 0.16.701 \
//	    --asset mate-0.16.701-linux-amd64.tgz [--asset name@os/arch ...] [--dir .] \
//	    [--floor zcp=9.427.0] [--schema 42] [--protocol 1] [--contract 3] [--capability c] \
//	    [--channel stable] > release.json
//
// An asset's os and arch come from "@os/arch" or else from a "-<os>-<arch>" in its name. An asset
// named <other asset>.zst is that asset compressed by zstd: listed after every plain asset with
// encoding "zstd", of <other asset> and its platform, and refused unless it decodes to that asset's bytes.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/version"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mate-release:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "release-json" {
		return errors.New("usage: mate-release release-json --repository o/r --component c --version v --asset name...")
	}
	return releaseJSON(args[1:], out)
}

var platforms = []struct{ tag, os, arch string }{
	{"-linux-amd64", "linux", "amd64"}, {"-linux-arm64", "linux", "arm64"}, {"-darwin-amd64", "darwin", "amd64"},
	{"-darwin-arm64", "darwin", "arm64"}, {"-windows-amd64", "windows", "amd64"}, {"-win-x64", "windows", "amd64"},
}

func releaseJSON(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("release-json", flag.ContinueOnError)
	var assets, floors, caps multi
	r := release.Release{Schema: 1}
	fs.StringVar(&r.Repository, "repository", "", "owner/repo of the release")
	fs.StringVar(&r.Component, "component", "", "mate, zcp or loader")
	fs.StringVar(&r.Version, "version", "", "version")
	fs.StringVar(&r.Channel, "channel", "stable", "stable or dev")
	fs.IntVar(&r.DBSchema, "schema", 0, "database schema generation it migrates to")
	fs.IntVar(&r.Protocol, "protocol", 0, "loader protocol the payload speaks")
	fs.IntVar(&r.Contract, "contract", 0, "contract generation")
	dir := fs.String("dir", ".", "directory holding the asset files")
	fs.Var(&assets, "asset", "asset file name, optionally name@os/arch (repeatable)")
	fs.Var(&floors, "floor", "component=version it runs beside at least (repeatable)")
	fs.Var(&caps, "capability", "capability the payload offers (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if strings.Count(r.Repository, "/") != 1 || strings.HasPrefix(r.Repository, "/") || strings.HasSuffix(r.Repository, "/") {
		return errors.New("--repository owner/repo is required")
	}
	if !slices.Contains(release.Components, r.Component) {
		return fmt.Errorf("--component %q is not one of %v", r.Component, release.Components)
	}
	if r.Channel != "stable" && r.Channel != "dev" {
		return errors.New("--channel is stable or dev")
	}
	if _, err := version.Parse(r.Version); err != nil || strings.ContainsAny(r.Version, "/?#") {
		return fmt.Errorf("--version %q: not a version", r.Version)
	}
	if len(assets) == 0 {
		return errors.New("at least one --asset is required")
	}
	seen := map[string]bool{}
	for _, spec := range assets {
		name, plat, _ := strings.Cut(spec, "@")
		if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, "/?#") {
			return fmt.Errorf("--asset %q: a bare file name", spec)
		}
		if seen[name] {
			return fmt.Errorf("--asset %q given twice", name)
		}
		seen[name] = true
		a := release.Asset{Name: name}
		if plat != "" {
			o, ar, ok := strings.Cut(plat, "/")
			if !ok || o == "" || ar == "" {
				return fmt.Errorf("--asset %q: want name@os/arch", spec)
			}
			a.OS, a.Arch = o, ar
		} else {
			for _, p := range platforms {
				if strings.Contains(name, p.tag) {
					a.OS, a.Arch = p.os, p.arch
					break
				}
			}
		}
		n, sum, err := hashFile(filepath.Join(*dir, name))
		if err != nil {
			return err
		}
		a.Size, a.SHA256 = n, sum
		r.Assets = append(r.Assets, a)
	}
	if err := markPacked(&r, *dir); err != nil {
		return err
	}
	for _, f := range floors {
		k, v, ok := strings.Cut(f, "=")
		if !ok || k == "" {
			return fmt.Errorf("--floor %q: want component=version", f)
		}
		if _, err := version.Parse(v); err != nil {
			return fmt.Errorf("--floor %q: %v", f, err)
		}
		if r.Floors == nil {
			r.Floors = map[string]string{}
		}
		r.Floors[k] = v
	}
	r.Capabilities = append(r.Capabilities, caps...)
	sort.Strings(r.Capabilities)
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if _, err := release.Parse(b); err != nil { // what the loader will read
		return err
	}
	_, err = out.Write(append(b, '\n'))
	return err
}

// markPacked makes each <name>.zst of another listed asset that asset's packed form, after the plain ones.
func markPacked(r *release.Release, dir string) error {
	var plain, packed []release.Asset
	for _, a := range r.Assets {
		of, ok := strings.CutSuffix(a.Name, ".zst")
		i := slices.IndexFunc(r.Assets, func(o release.Asset) bool { return o.Name == of })
		if !ok || i < 0 {
			plain = append(plain, a)
			continue
		}
		o := r.Assets[i]
		n, sum, err := zstdHash(filepath.Join(dir, a.Name))
		if err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
		if n != o.Size || sum != o.SHA256 {
			return fmt.Errorf("%s decodes to %d bytes sha256 %s, not %s", a.Name, n, sum, of)
		}
		a.Encoding, a.Of, a.OS, a.Arch = release.EncodingZstd, of, o.OS, o.Arch
		packed = append(packed, a)
	}
	r.Assets = append(plain, packed...)
	return nil
}

func zstdHash(p string) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(128<<20))
	if err != nil {
		return 0, "", err
	}
	defer dec.Close()
	h := sha256.New()
	n, err := io.Copy(h, dec)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func hashFile(p string) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	if n == 0 {
		return 0, "", fmt.Errorf("%s is empty", p)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}
