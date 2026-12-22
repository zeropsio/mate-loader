package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeropsio/mate-loader/internal/ghlatest"
	"github.com/zeropsio/mate-loader/internal/hqask"
	"github.com/zeropsio/mate-loader/internal/run"
	"github.com/zeropsio/mate-loader/internal/stage"
)

// hostZcp is the newest zcp release, which Zerops keeps on every host (stage.Store.Host).
const hostZcp = "/opt/zerops/bin/zcp"

// parts wires part B: the stage under versions/, HQ's C6 client, GitHub's latest releases.
// MATE_LOADER_GITHUB_BASE (MATE_LOADER_ASSET_BASE, its older name), MATE_LOADER_GITHUB_REPOS
// ("mate=owner/repo,zcp=…,loader=…": a test channel) and MATE_LOADER_ALLOW_HTTP point a test container
// at a test release carrier; all are ignored against production HQ.
func parts(cfg run.Config) (run.Stager, run.Asker, run.IndexReader) {
	test := !cfg.Production
	allowHTTP := test && os.Getenv("MATE_LOADER_ALLOW_HTTP") == "1"
	st := &stage.Store{Dir: filepath.Join(cfg.Dir, "versions"), AllowHTTP: allowHTTP, Log: func(f string, a ...any) { log.Printf(f, a...) },
		Capabilities: zcpCapabilities, Host: map[string]string{"zcp": hostZcp}}
	hq := &hqask.Client{AllowHTTP: allowHTTP}
	ix := &ghlatest.Reader{Repos: cfg.Repos}
	if test {
		for _, k := range []string{"MATE_LOADER_GITHUB_BASE", "MATE_LOADER_ASSET_BASE"} {
			if b := os.Getenv(k); b != "" {
				ix.Base = b
				break
			}
		}
	}
	return st, hq, ix
}

// testRepos reads MATE_LOADER_GITHUB_REPOS off production.
func testRepos(production bool) map[string]string {
	v := os.Getenv("MATE_LOADER_GITHUB_REPOS")
	if production || v == "" {
		return nil
	}
	out := map[string]string{}
	for _, kv := range strings.Split(v, ",") {
		if k, r, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k != "" && strings.Count(r, "/") == 1 {
			out[k] = r
		}
	}
	return out
}
