package run

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// LoaderContract is the first Mate contract that runs under the loader: it speaks the gate (C3a) and
// protocol 3 (C3c). A package.json without "mate":{"contract":N} is a Mate from before the loader.
const LoaderContract = 1

// mateContract reads package/package.json's mate.contract in a staged or imported version directory;
// 0 when absent or unreadable.
func mateContract(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "package", "package.json"))
	if err != nil {
		return 0
	}
	var p struct {
		Mate struct {
			Contract int `json:"contract"`
		} `json:"mate"`
	}
	if json.Unmarshal(b, &p) != nil {
		return 0
	}
	return p.Mate.Contract
}

// capable says the Mate version can start in a slot.
func (r *Runner) capable(v string) bool {
	dir, ok := r.mateDir(v)
	return ok && mateContract(dir) >= LoaderContract
}
