// Package release reads release.json (design C8, revision 6): the plain metadata each GitHub release
// carries beside its assets. Nothing is signed. HQ fetched the release from GitHub and serves it; a
// detached Mate reads it from GitHub over TLS. What the loader checks is integrity: every download's
// size and sha256 against what release.json states, and the release's own claims (component,
// repository, channel, platform).
package release

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Components are the payloads and the loader itself.
const (
	Mate   = "mate"
	Zcp    = "zcp"
	Loader = "loader"
)

// Components the loader installs.
var Components = []string{Mate, Zcp, Loader}

// BootAssetPrefix names the bootstrap's asset in the loader release; the loader never stages it.
const BootAssetPrefix = "mate-boot"

// Asset is one file of a release.
type Asset struct {
	Name   string `json:"name"`
	OS     string `json:"os,omitempty"`
	Arch   string `json:"arch,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Encoding and Of make a packed asset: Of's bytes compressed by Encoding (EncodingZstd), listed after
	// Of. A loader that knows the encoding downloads it in place of Of and checks what it decodes against
	// Of's size and sha256; one that does not (loaders before 1.4) never picks it, since its platform's
	// first match is Of.
	Encoding string `json:"encoding,omitempty"`
	Of       string `json:"of,omitempty"`
}

// EncodingZstd is a packed asset compressed by zstd (a window of at most 128 MiB, zstd --long=27).
const EncodingZstd = "zstd"

// Packed is the packed form of a manifest's asset the loader downloads instead of it.
type Packed struct {
	Asset    string `json:"asset"`
	Encoding string `json:"encoding"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

// Release is release.json.
type Release struct {
	Schema       int               `json:"schema"`
	Repository   string            `json:"repository"`
	Component    string            `json:"component"`
	Version      string            `json:"version"`
	Channel      string            `json:"channel"` // "stable" or "dev"
	Assets       []Asset           `json:"assets"`
	Floors       map[string]string `json:"floors,omitempty"`   // component -> lowest version it runs beside
	DBSchema     int               `json:"dbSchema,omitempty"` // the database schema it migrates to (mate only)
	Protocol     int               `json:"protocol,omitempty"` // the loader protocol this payload speaks
	Contract     int               `json:"contract,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
}

// Manifest is one release resolved to the asset this container installs.
type Manifest struct {
	Repository   string            `json:"repository"`
	Component    string            `json:"component"`
	Version      string            `json:"version"`
	Channel      string            `json:"channel"`
	OS           string            `json:"os,omitempty"`
	Arch         string            `json:"arch,omitempty"`
	Asset        string            `json:"asset"`
	Size         int64             `json:"size"`
	SHA256       string            `json:"sha256"`
	Floors       map[string]string `json:"floors,omitempty"`
	Protocol     int               `json:"protocol,omitempty"`
	Schema       int               `json:"schema,omitempty"`
	Contract     int               `json:"contract,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Packed       *Packed           `json:"packed,omitempty"` // the asset's zstd form, when the release lists one
}

// Expect is what the loader wants of a release.
type Expect struct {
	Component  string
	Repository string
	OS, Arch   string
	Asset      string // a named asset; empty: the component's asset for OS/Arch
	AllowDev   bool   // only under an active dev pin, never against production
}

// Parse reads release.json and checks its required fields. Unknown fields are ignored.
func Parse(raw []byte) (Release, error) {
	var r Release
	if len(raw) == 0 {
		return Release{}, errors.New("release.json: empty")
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Release{}, fmt.Errorf("release.json: %w", err)
	}
	if r.Repository == "" || r.Component == "" || r.Version == "" || r.Channel == "" || len(r.Assets) == 0 {
		return Release{}, errors.New("release.json: repository, component, version, channel or assets missing")
	}
	for _, a := range r.Assets {
		if err := CheckAsset(a); err != nil {
			return Release{}, fmt.Errorf("release.json %s %s: %w", r.Component, r.Version, err)
		}
		if (a.Encoding == "") != (a.Of == "") || (a.Of != "" && !slices.ContainsFunc(r.Assets, func(o Asset) bool { return o.Name == a.Of && o.Encoding == "" })) {
			return Release{}, fmt.Errorf("release.json %s %s: packed asset %s: encoding %q of %q", r.Component, r.Version, a.Name, a.Encoding, a.Of)
		}
	}
	return r, nil
}

// CheckAsset refuses an asset without a plain name, a size or a hex sha256.
func CheckAsset(a Asset) error {
	if a.Name == "" || strings.ContainsAny(a.Name, "/\\?#") || a.Name == "." || a.Name == ".." {
		return fmt.Errorf("asset name %q", a.Name)
	}
	if a.Size <= 0 || len(a.SHA256) != 64 {
		return fmt.Errorf("asset %s: size or sha256 missing", a.Name)
	}
	if _, err := hex.DecodeString(a.SHA256); err != nil {
		return fmt.Errorf("asset %s: sha256 not hex", a.Name)
	}
	return nil
}

// Check parses raw and resolves it for want.
func Check(raw []byte, want Expect) (Manifest, error) {
	r, err := Parse(raw)
	if err != nil {
		return Manifest{}, err
	}
	return r.For(want)
}

// For checks the release's claims against want and picks its asset.
func (r Release) For(want Expect) (Manifest, error) {
	if want.Component != "" && r.Component != want.Component {
		return Manifest{}, fmt.Errorf("release is for %q, not %q", r.Component, want.Component)
	}
	if want.Repository != "" && r.Repository != want.Repository {
		return Manifest{}, fmt.Errorf("%s %s: repository %q, want %q", r.Component, r.Version, r.Repository, want.Repository)
	}
	switch r.Channel {
	case "stable":
	case "dev":
		if !want.AllowDev {
			return Manifest{}, fmt.Errorf("%s %s: dev channel refused", r.Component, r.Version)
		}
	default:
		return Manifest{}, fmt.Errorf("%s %s: channel %q refused", r.Component, r.Version, r.Channel)
	}
	a, ok := r.pick(want)
	if !ok {
		return Manifest{}, fmt.Errorf("%s %s: no asset for %s/%s", r.Component, r.Version, want.OS, want.Arch)
	}
	m := Manifest{Repository: r.Repository, Component: r.Component, Version: r.Version, Channel: r.Channel,
		OS: a.OS, Arch: a.Arch, Asset: a.Name, Size: a.Size, SHA256: a.SHA256, Floors: r.Floors,
		Protocol: r.Protocol, Schema: r.DBSchema, Contract: r.Contract, Capabilities: r.Capabilities}
	for _, p := range r.Assets {
		if p.Of == a.Name && p.Encoding == EncodingZstd {
			m.Packed = &Packed{Asset: p.Name, Encoding: p.Encoding, Size: p.Size, SHA256: p.SHA256}
			break
		}
	}
	return m, nil
}

func (r Release) pick(want Expect) (Asset, bool) {
	var neutral Asset
	neutralOK := false
	for _, a := range r.Assets {
		if a.Encoding != "" {
			continue // a packed asset stands in for its Of, never for itself
		}
		if want.Asset != "" {
			if a.Name == want.Asset {
				return a, true
			}
			continue
		}
		if r.Component == Loader && strings.HasPrefix(a.Name, BootAssetPrefix) {
			continue
		}
		if want.OS != "" && a.OS != "" && (a.OS != want.OS || a.Arch != want.Arch) {
			continue
		}
		if want.OS != "" && a.OS == "" {
			if !neutralOK {
				neutral, neutralOK = a, true
			}
			continue // an asset naming no platform only when none names this one
		}
		return a, true
	}
	if neutralOK {
		return neutral, true
	}
	return Asset{}, false
}

// Encode writes release.json the way the release tool does (indented, trailing newline).
func Encode(r Release) ([]byte, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
