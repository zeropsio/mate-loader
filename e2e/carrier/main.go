// Command carrier is the end-to-end test's release carrier: release.json per release, the assets
// laid out as GitHub serves them (releases/download/v<v>/<asset> and releases/latest/download/
// release.json), and a fake HQ answering C6 from a mode file that a test rewrites between runs.
// Nothing is signed (revision 6). Never used against production (the loader honours its test hooks
// only off production HQ).
//
//	carrier kit --out DIR --mate f.tgz=0.99.0 --zcp f=9.0.0 --loader f=1.0.0 --boot f [--channel dev] [--schema N]
//	carrier serve --dir DIR --addr 127.0.0.1:8099
//
// DIR/hq.json is the fake HQ's mode: {"mode":"ok|down|500|401|slow","policy":{"state":"auto",...},
// "offer":{"mate":"0.99.1"},"latest":{"mate":"0.99.1"},"catalogGen":1,"spreadSec":60,
// "assetBase":"http://127.0.0.1:8099/files"}; each request reads it again and is logged to DIR/hq.log.
// "latest" picks what GitHub's releases/latest serves per component (default: the highest stable).
// DIR/files.block holds a path fragment answered 503 (a blocked GitHub).
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/version"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: carrier kit|serve ...")
	}
	switch os.Args[1] {
	case "kit":
		kit(os.Args[2:])
	case "serve":
		serve(os.Args[2:])
	default:
		log.Fatal("usage: carrier kit|serve")
	}
}

func repoOf(comp string) string {
	switch comp {
	case release.Mate:
		return "zeropsio/mate"
	case release.Zcp:
		return "zeropsio/zcp"
	}
	return "zeropsio/mate-loader"
}

func assetName(comp, version string) string {
	switch comp {
	case release.Mate:
		return "zerops-mate-" + version + "-linux-amd64.tgz"
	case release.Zcp:
		return "zcp-linux-amd64"
	}
	return "mate-loader-linux-amd64"
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func writeJSON(p string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	must(err)
	must(os.MkdirAll(filepath.Dir(p), 0o755))
	must(os.WriteFile(p, b, 0o644))
}

func copyFile(src, dst string, mode os.FileMode) (int64, string) {
	in, err := os.Open(src)
	must(err)
	defer in.Close()
	must(os.MkdirAll(filepath.Dir(dst), 0o755))
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	must(err)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	must(err)
	must(out.Close())
	return n, hex.EncodeToString(h.Sum(nil))
}

// entry is one release: where it lies under files/ and its release.json.
type entry struct {
	Comp    string          `json:"comp"`
	Version string          `json:"version"`
	Channel string          `json:"channel"`
	Dir     string          `json:"dir"` // <repo>/releases/download/v<v>
	Release json.RawMessage `json:"release"`
}

func kit(args []string) {
	fs := flag.NewFlagSet("kit", flag.ExitOnError)
	out := fs.String("out", "", "kit directory")
	var mates, zcps, loaders multi
	fs.Var(&mates, "mate", "tgz=version (repeat)")
	fs.Var(&zcps, "zcp", "binary=version (repeat)")
	fs.Var(&loaders, "loader", "binary=version (repeat)")
	boot := fs.String("boot", "", "the mate-boot binary, an asset of each loader release")
	channel := fs.String("channel", "stable", "channel of every release of this call")
	schema := fs.Int("schema", 0, "mate releases' dbSchema")
	must(fs.Parse(args))
	if *out == "" {
		log.Fatal("--out")
	}
	var entries []entry
	if b, err := os.ReadFile(filepath.Join(*out, "entries.json")); err == nil {
		must(json.Unmarshal(b, &entries))
	}
	add := func(comp string, list multi) {
		for _, s := range list {
			src, v, ok := strings.Cut(s, "=")
			if !ok {
				log.Fatalf("%s: want file=version", s)
			}
			dir := filepath.Join(repoOf(comp), "releases", "download", "v"+v)
			r := release.Release{Schema: 1, Repository: repoOf(comp), Component: comp, Version: v, Channel: *channel, Protocol: 1}
			asset := assetName(comp, v)
			n, sum := copyFile(src, filepath.Join(*out, "files", dir, asset), 0o644)
			r.Assets = append(r.Assets, release.Asset{Name: asset, OS: "linux", Arch: "amd64", Size: n, SHA256: sum})
			if comp == release.Mate {
				r.DBSchema = *schema
			}
			if comp == release.Loader && *boot != "" {
				bn, bsum := copyFile(*boot, filepath.Join(*out, "files", dir, "mate-boot-linux-amd64"), 0o644)
				r.Assets = append(r.Assets, release.Asset{Name: "mate-boot-linux-amd64", OS: "linux", Arch: "amd64", Size: bn, SHA256: bsum})
			}
			raw, err := json.Marshal(r)
			must(err)
			_, err = release.Parse(raw)
			must(err)
			writeJSON(filepath.Join(*out, "files", dir, "release.json"), r)
			kept := entries[:0]
			for _, e := range entries {
				if e.Comp != comp || e.Version != v {
					kept = append(kept, e)
				}
			}
			entries = append(kept, entry{Comp: comp, Version: v, Channel: *channel, Dir: filepath.ToSlash(dir), Release: raw})
			if comp == release.Loader {
				idir := filepath.Join(*out, "install-"+v)
				copyFile(src, filepath.Join(idir, "mate-loader"), 0o755)
				writeJSON(filepath.Join(idir, "release.json"), r)
				if *boot != "" {
					copyFile(*boot, filepath.Join(idir, "mate-boot"), 0o755)
				}
			}
		}
	}
	add(release.Mate, mates)
	add(release.Zcp, zcps)
	add(release.Loader, loaders)
	writeJSON(filepath.Join(*out, "entries.json"), entries)
	fmt.Println("kit", *out, len(entries), "entries")
}

type mode struct {
	Mode          string            `json:"mode"`
	Policy        map[string]any    `json:"policy"`
	Offer         map[string]string `json:"offer"`
	Latest        map[string]string `json:"latest"`
	CatalogGen    int64             `json:"catalogGen"`
	SpreadSec     int64             `json:"spreadSec"`
	AskAgainAfter int64             `json:"askAgainAfter"`
	AssetBase     string            `json:"assetBase"` // http://127.0.0.1:8099/files
}

func readMode(dir string) (m mode) {
	if b, err := os.ReadFile(filepath.Join(dir, "hq.json")); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func readEntries(dir string) (entries []entry) {
	if b, err := os.ReadFile(filepath.Join(dir, "entries.json")); err == nil {
		_ = json.Unmarshal(b, &entries)
	}
	return entries
}

// latest is the entry GitHub's releases/latest serves for comp: hq.json's pick, else the highest stable.
func latest(entries []entry, m mode, comp string) *entry {
	var best *entry
	for i, e := range entries {
		if e.Comp != comp {
			continue
		}
		if want := m.Latest[comp]; want != "" {
			if e.Version == want {
				return &entries[i]
			}
			continue
		}
		if e.Channel != "stable" {
			continue
		}
		if best == nil {
			best = &entries[i]
		} else if c, err := version.Compare(e.Version, best.Version); err == nil && c > 0 {
			best = &entries[i]
		}
	}
	return best
}

func serve(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "", "kit directory")
	addr := fs.String("addr", "127.0.0.1:8099", "listen")
	must(fs.Parse(args))
	var mu sync.Mutex
	logf := func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		lf, err := os.OpenFile(filepath.Join(*dir, "hq.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(lf, time.Now().UTC().Format(time.RFC3339)+" "+f+"\n", a...)
			lf.Close()
		}
	}
	files := http.FileServer(http.Dir(filepath.Join(*dir, "files")))
	http.Handle("/files/", http.StripPrefix("/files", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, err := os.ReadFile(filepath.Join(*dir, "files.block")); err == nil && len(strings.TrimSpace(string(b))) > 0 && strings.Contains(r.URL.Path, strings.TrimSpace(string(b))) {
			logf("files %s blocked", r.URL.Path)
			http.Error(w, "blocked", 503)
			return
		}
		// GitHub's /<owner>/<repo>/releases/latest/download/<name> redirects to the latest release's asset.
		if parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/"); len(parts) == 6 && parts[2] == "releases" && parts[3] == "latest" && parts[4] == "download" {
			repo := parts[0] + "/" + parts[1]
			for _, comp := range release.Components {
				if repoOf(comp) != repo {
					continue
				}
				if e := latest(readEntries(*dir), readMode(*dir), comp); e != nil {
					to := "/files/" + e.Dir + "/" + parts[5]
					logf("files %s -> %s", r.URL.Path, to)
					http.Redirect(w, r, to, http.StatusFound)
					return
				}
			}
			logf("files %s no release", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		logf("files %s", r.URL.Path)
		files.ServeHTTP(w, r)
	})))
	http.HandleFunc("/api/mate/crossing", func(w http.ResponseWriter, r *http.Request) {
		cross := false
		if b, err := os.ReadFile(filepath.Join(*dir, "crossing.json")); err == nil {
			var c struct{ Cross bool }
			_ = json.Unmarshal(b, &c)
			cross = c.Cross
		}
		logf("crossing %t", cross)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"cross": cross})
	})
	http.HandleFunc("/api/mate/versions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		m := readMode(*dir)
		_ = os.WriteFile(filepath.Join(*dir, "hq.last-body.json"), body, 0o644)
		logf("ask mode=%s auth=%t body=%s", m.Mode, strings.HasPrefix(r.Header.Get("Authorization"), "Project "), strings.TrimSpace(string(body)))
		switch m.Mode {
		case "down":
			if hj, ok := w.(http.Hijacker); ok {
				c, _, _ := hj.Hijack()
				c.Close()
			}
			return
		case "500":
			http.Error(w, "boom", 500)
			return
		case "401":
			http.Error(w, "token_required", 401)
			return
		case "slow":
			time.Sleep(60 * time.Second)
		}
		base := strings.TrimRight(m.AssetBase, "/")
		comps := map[string]any{}
		for c, v := range m.Offer {
			for _, e := range readEntries(*dir) {
				if e.Comp != c || e.Version != v {
					continue
				}
				r, err := release.Parse(e.Release)
				if err != nil {
					continue
				}
				assets := map[string]string{}
				for _, a := range r.Assets {
					assets[a.Name] = base + "/" + e.Dir + "/" + a.Name
				}
				comps[c] = map[string]any{"release": e.Release, "url": base + "/" + e.Dir + "/" + r.Assets[0].Name, "assets": assets}
			}
		}
		pol := m.Policy
		if pol == nil {
			pol = map[string]any{"state": "auto"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"protocol": 1, "policy": pol, "catalogGen": m.CatalogGen, "components": comps,
			"askAgainAfter": m.AskAgainAfter, "spreadSec": m.SpreadSec})
	})
	log.Printf("carrier on %s from %s", *addr, *dir)
	must(http.ListenAndServe(*addr, nil))
}
