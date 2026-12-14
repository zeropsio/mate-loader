package run

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
)

// ImportedMark is the file an imported version directory carries instead of a manifest (C10): it
// already ran, so it is trusted as is and never re-fetched. The stage's Has reads the same name.
const ImportedMark = ".imported"

// ImportedMarkBody is an imported zcp's mark when its binary named capabilities (review 12-13: an
// imported zcp advertised none); an older mark is a bare line and names none.
type ImportedMarkBody struct {
	From         string   `json:"from"`
	Capabilities []string `json:"capabilities"`
}

// ImportFile is what zcp cross-loader leaves for the first run (C10).
type ImportFile struct {
	Schema    int                        `json:"schema"`
	From      string                     `json:"from"`
	Committed map[string]ImportedVersion `json:"committed"`
	Failed    []struct {
		Component string    `json:"component"`
		Version   string    `json:"version"`
		Class     string    `json:"class"`
		Why       string    `json:"why"`
		At        looseTime `json:"at"`
	} `json:"failed"`
	Pin      json.RawMessage   `json:"pin"`
	Requests []json.RawMessage `json:"requests"`
	Policy   *struct {
		State    string `json:"state"`
		Revision int64  `json:"revision"`
	} `json:"policy"`
}

// ImportedVersion names one running artifact of today's updater.
type ImportedVersion struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Path    string `json:"path"`
}

// fold takes import.json into the record: files copied first, the record saved, the file removed
// last, so a crash at any point folds again to the same result. What the record already holds wins.
func (r *Runner) fold() (incomplete bool) {
	path := filepath.Join(r.Cfg.Dir, "import.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		// a crossing's import that does not read now is not absent: nothing is born or discovered over it
		r.logf("import: %v; read again by the next run", err)
		return true
	}
	var in ImportFile
	err = json.Unmarshal(b, &in)
	if err == nil && in.Schema != 1 {
		err = fmt.Errorf("schema %d", in.Schema)
	}
	if err != nil {
		r.logf("import: %v; kept for a newer loader", err)
		return false
	}
	for _, comp := range []string{"mate", "zcp"} {
		iv, ok := in.Committed[comp]
		if !ok || iv.Version == "" || !safeName(iv.Version) {
			continue
		}
		if _, have := r.rec.Committed[comp]; have {
			continue
		}
		if err := r.importFiles(comp, iv); err != nil {
			r.logf("import %s %s: %v", comp, iv.Version, err)
			incomplete = true
			continue
		}
		r.rec.Committed[comp] = record.Version{Version: iv.Version, SHA256: iv.SHA256}
	}
	for _, f := range in.Failed {
		key := f.Component + "@" + f.Version
		if _, have := r.rec.Failed[key]; !have && f.Component != "" && f.Version != "" {
			class := f.Class
			if class == "" {
				class = ClassBad
			}
			at := time.Time(f.At)
			if at.IsZero() {
				at = r.now() // undated mark: dated by the fold
			}
			r.rec.Failed[key] = record.Mark{Class: class, Why: f.Why, At: at, Tries: 1}
		}
	}
	var pin *record.Pin
	if len(in.Pin) > 0 && json.Unmarshal(in.Pin, &pin) != nil {
		r.logf("import: pin unreadable, dropped")
		pin = nil
	}
	if pin != nil && r.rec.Pin == nil && pin.Until.After(r.now()) {
		p := *pin
		if max := r.now().Add(7 * 24 * time.Hour); p.Until.After(max) {
			p.Until = max
		}
		r.rec.Pin = &p
	}
	if in.Policy != nil && r.rec.Policy.State == "" && (in.Policy.State == "hold" || in.Policy.State == "auto") {
		r.rec.Policy = record.Policy{State: in.Policy.State, Revision: in.Policy.Revision, Origin: r.Cfg.Origin,
			Project: r.Cfg.Project, KeyGen: r.Cfg.KeyGen, BoundAt: r.now()}
		r.rec.Claimed = true
	}
	if in.From == "zcp-updater" {
		// a Mate crossed from today's updater belongs to an organisation: held until HQ first answers
		// its policy, never automatic on GitHub's newest (review 12-13)
		r.rec.Claimed = true
	}
	inbox := filepath.Join(r.Cfg.Dir, "inbox")
	for i, q := range in.Requests {
		_ = os.MkdirAll(inbox, 0o755)
		if err := record.WriteAtomic(filepath.Join(inbox, fmt.Sprintf("imported-%d.json", i)), q, 0o644); err != nil {
			// kept: import.json stays until every request is in the inbox (an id seen twice is taken once)
			r.logf("import request: %v", err)
			incomplete = true
		}
	}
	if err := r.Store.Save(r.rec); err != nil {
		r.logf("import: %v", err)
		return true
	}
	if incomplete {
		// kept: the crossing retires today's updater only once import.json is consumed (review 12-13)
		r.logf("import: a copy failed; import.json kept for the next run")
		return true
	}
	if err := os.Remove(path); err != nil {
		r.logf("import: %v", err)
	}
	r.logf("import from %s: committed %v", in.From, r.rec.Committed)
	return false
}

// looseTime reads an RFC 3339 time and takes an empty or unreadable one as unknown (zero): one bad date
// in import.json must not keep the whole fold back forever.
type looseTime time.Time

func (t *looseTime) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) != nil {
		*t = looseTime{}
		return nil
	}
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		v = time.Time{}
	}
	*t = looseTime(v)
	return nil
}

func safeName(v string) bool {
	return v != "" && v != "." && v != ".." && filepath.Base(v) == v && v[0] != '.'
}

// importFiles copies today's artifact into versions/<c>/<v>/ with the imported mark: the Mate's npm
// prefix becomes package/ (its node_modules/zerops-mate, the package as packed, with the dependencies
// npm hoisted beside it under package/node_modules), zcp's binary is
// checked against its sha256.
func (r *Runner) importFiles(comp string, iv ImportedVersion) error {
	dst := filepath.Join(r.Cfg.Dir, "versions", comp, iv.Version)
	if _, err := os.Stat(filepath.Join(dst, ImportedMark)); err == nil {
		return nil
	}
	if _, ok := r.Stage.Has(comp, iv.Version); ok {
		return nil
	}
	tmp := dst + ".import"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	switch comp {
	case "mate":
		src := iv.Path
		for _, cand := range []string{filepath.Join(iv.Path, "node_modules", "zerops-mate"), filepath.Join(iv.Path, "package")} {
			if st, err := os.Stat(filepath.Join(cand, "package.json")); err == nil && !st.IsDir() {
				src = cand
				break
			}
		}
		if _, err := os.Stat(filepath.Join(src, "package.json")); err != nil {
			return fmt.Errorf("no package at %s", iv.Path)
		}
		if err := copyTree(src, filepath.Join(tmp, "package")); err != nil {
			return err
		}
		// F13: npm hoists the package's dependencies beside it in <prefix>/node_modules; they go to
		// package/node_modules, the first place Node resolves from the package
		if nm := filepath.Dir(src); filepath.Base(nm) == "node_modules" {
			entries, err := os.ReadDir(nm)
			if err != nil {
				return err
			}
			for _, e := range entries {
				name := e.Name()
				if name == filepath.Base(src) || name == ".bin" || strings.HasPrefix(name, ".package-lock") {
					continue
				}
				to := filepath.Join(tmp, "package", "node_modules", name)
				if _, err := os.Lstat(to); err == nil {
					continue // the package's own nested copy wins
				}
				if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
					return err
				}
				if err := copyTree(filepath.Join(nm, name), to); err != nil {
					return err
				}
			}
		}
	case "zcp":
		sum, err := copyFile(iv.Path, filepath.Join(tmp, "zcp"), 0o755)
		if err != nil {
			return err
		}
		if iv.SHA256 != "" && sum != iv.SHA256 {
			return fmt.Errorf("sha256 %s, import names %s", sum, iv.SHA256)
		}
	}
	mark := []byte("zcp-updater\n")
	if comp == "zcp" && r.Capabilities != nil {
		// a zcp that does not answer leaves the import repeatable: a plain mark would name no capability
		// for good (review 12-13)
		caps, err := r.Capabilities(filepath.Join(tmp, "zcp"))
		if err != nil {
			return fmt.Errorf("capabilities: %w", err)
		}
		if len(caps) > 0 {
			mark, _ = json.Marshal(ImportedMarkBody{From: "zcp-updater", Capabilities: caps})
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, ImportedMark), mark, 0o644); err != nil {
		return err
	}
	_ = os.RemoveAll(dst)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func copyFile(src, dst string, mode os.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyTree copies a directory keeping modes and symlinks.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			t, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(t, to)
		case info.IsDir():
			return os.MkdirAll(to, info.Mode().Perm()|0o700)
		default:
			_, err := copyFile(p, to, info.Mode().Perm())
			return err
		}
	})
}
