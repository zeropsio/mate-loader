package release

import (
	"strings"
	"testing"
)

const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func rel() Release {
	return Release{Schema: 1, Repository: "zeropsio/mate-loader", Component: Loader, Version: "1.2.0", Channel: "stable",
		Assets: []Asset{{Name: "mate-boot-linux-amd64", OS: "linux", Arch: "amd64", Size: 3, SHA256: sha},
			{Name: "mate-loader-linux-amd64", OS: "linux", Arch: "amd64", Size: 4, SHA256: sha}}}
}

func TestForPicksTheLoaderNotTheBootstrap(t *testing.T) {
	b, _ := Encode(rel())
	m, err := Check(b, Expect{Component: Loader, Repository: "zeropsio/mate-loader", OS: "linux", Arch: "amd64"})
	if err != nil || m.Asset != "mate-loader-linux-amd64" || m.Size != 4 {
		t.Fatalf("%+v %v", m, err)
	}
	m, err = Check(b, Expect{Component: Loader, Asset: "mate-boot-linux-amd64"})
	if err != nil || m.Size != 3 {
		t.Fatalf("named asset: %+v %v", m, err)
	}
}

func TestRefusals(t *testing.T) {
	cases := map[string]func(*Release){
		"dev channel":      func(r *Release) { r.Channel = "dev" },
		"other component":  func(r *Release) { r.Component = Zcp },
		"other repository": func(r *Release) { r.Repository = "someone/else" },
		"no sha":           func(r *Release) { r.Assets[1].SHA256 = "" },
		"bad name":         func(r *Release) { r.Assets[1].Name = "../x" },
		"other platform":   func(r *Release) { r.Assets[1].Arch = "arm64" },
		"no assets":        func(r *Release) { r.Assets = nil },
	}
	for name, mut := range cases {
		r := rel()
		mut(&r)
		b, _ := Encode(r)
		if _, err := Check(b, Expect{Component: Loader, Repository: "zeropsio/mate-loader", OS: "linux", Arch: "amd64"}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	r := rel()
	r.Channel = "dev"
	b, _ := Encode(r)
	if _, err := Check(b, Expect{Component: Loader, AllowDev: true}); err != nil {
		t.Errorf("dev under a pin: %v", err)
	}
}

func TestUnknownFieldsIgnored(t *testing.T) {
	b, _ := Encode(rel())
	b = []byte(strings.Replace(string(b), "{", "{\"future\":1,", 1))
	if _, err := Parse(b); err != nil {
		t.Fatal(err)
	}
}

// A platform-neutral asset listed first does not shadow this platform's own asset.
func TestPickPrefersPlatformAsset(t *testing.T) {
	r := Release{Schema: 1, Repository: "zeropsio/zcp", Component: Zcp, Version: "9.1.0", Channel: "stable", Assets: []Asset{
		{Name: "zcp-notes.txt", Size: 1, SHA256: strings.Repeat("aa", 32)},
		{Name: "zcp-win-x64.exe", OS: "windows", Arch: "amd64", Size: 1, SHA256: strings.Repeat("bb", 32)},
		{Name: "zcp-linux-amd64", OS: "linux", Arch: "amd64", Size: 1, SHA256: strings.Repeat("cc", 32)},
	}}
	m, err := r.For(Expect{Component: Zcp, OS: "linux", Arch: "amd64"})
	if err != nil || m.Asset != "zcp-linux-amd64" {
		t.Fatalf("%+v %v", m, err)
	}
}
