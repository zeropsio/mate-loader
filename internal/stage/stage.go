// Package stage places verified artifacts in the loader's store:
// versions/<component>/<version>/ holding the payload, manifest.json (the release entry it was
// checked against), release.json and .verified. Bytes come from the host's own copy of the newest release
// (Store.Host), else from a URL list (HQ's bucket first, GitHub second); nothing is believed before its size
// and sha256 agree with the release's release.json.
//
// Classes (run.Class*): bytes no carrier delivers right are bad-artifact; a
// full disk is no-space; a deadline is timeout; anything else is transient. A verified download is
// kept under .dl/<sha256> until its extraction succeeds, so a retry after no-space reuses it.
package stage

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/mate-loader/internal/record"
	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

// Files inside a staged directory.
const (
	ManifestFile = "manifest.json" // the release resolved to this container's asset (plain JSON)
	ReleaseFile  = "release.json"  // the release's own metadata, as offered
	VerifiedFile = ".verified"
	ImportedFile = run.ImportedMark // C10: trusted because it already ran; written by the import, read by Has
)

// Store is the versions directory with its download client.
type Store struct {
	Dir  string       // /var/lib/mate-loader/versions
	HTTP *http.Client // nil: a client with redirects kept on https
	// Free reports free bytes on the store's filesystem; nil uses statfs. A stage needs room for
	// the download and its extraction (headroom below).
	Free func(dir string) (uint64, error)
	// AllowHTTP accepts http:// URLs (tests only; production carriers are https).
	AllowHTTP bool
	// Host is where Zerops keeps a component's newest release on every host, shown read-only in every container (zcp:
	// /opt/zerops/bin/zcp): its first carrier, checked as the others are. It is replaced under everyone within seconds
	// of a release, so its bytes are copied and nothing is ever run or linked from it.
	Host map[string]string
	// FetchFloor is the least time one carrier gets for one artifact (0: 2 min); the deadline grows
	// with the size at MinRate (audit F8: the run itself has no deadline).
	FetchFloor time.Duration
	// Log reports what a stage chose without failing (a packed download refused and the plain one taken).
	Log func(format string, a ...any)
	// Capabilities asks a zcp binary its own list (zcp capabilities --json). A dev zcp has no
	// release.json to name them, so StageLocal records the staged copy's answer in its manifest,
	// where a release's list stands (release.json, written by CI from the same command).
	Capabilities func(zcp string) ([]string, error)
}

func (s *Store) logf(f string, a ...any) {
	if s.Log != nil {
		s.Log(f, a...)
	}
}

// MinRate is the slowest transfer a carrier is allowed, in bytes per second.
const MinRate = 256 << 10

// fetchDeadline is how long one carrier may take for size bytes.
func (s *Store) fetchDeadline(size int64) time.Duration {
	floor := s.FetchFloor
	if floor <= 0 {
		floor = 2 * time.Minute
	}
	return floor + time.Duration(size/MinRate)*time.Second
}

var _ run.Stager = (*Store)(nil)

// Headroom is how many times an artifact's size a stage wants free before it starts (download
// plus an extracted tree that is typically 2-4x a tgz).
const Headroom = 5

func classed(class string, format string, a ...any) *run.ClassedError {
	return &run.ClassedError{Class: class, Err: fmt.Errorf(format, a...)}
}

// classify maps an I/O or network error onto a class.
func classify(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return run.ClassNoSpace
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() == context.DeadlineExceeded:
		return run.ClassTimeout
	}
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) && ne.Timeout() {
		return run.ClassTimeout
	}
	return run.ClassTransient
}

func (s *Store) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{CheckRedirect: s.checkRedirect}
}

func (s *Store) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" && !s.AllowHTTP {
		return fmt.Errorf("redirect to %s refused: not https", req.URL.Scheme)
	}
	return nil
}

// Dir is versions/<comp>/<version>.
func (s *Store) VersionDir(comp, version string) string {
	return filepath.Join(s.Dir, comp, version)
}

func validName(v string) bool {
	return v != "" && v != "." && v != ".." && !strings.ContainsAny(v, "/\\\x00") && !strings.HasPrefix(v, ".")
}

// Has returns the staged artifact of comp@version when it is verified (or imported) on disk.
func (s *Store) Has(comp, version string) (run.Staged, bool) {
	if !validName(comp) || !validName(version) {
		return run.Staged{}, false
	}
	dir := s.VersionDir(comp, version)
	if b, err := os.ReadFile(filepath.Join(dir, ImportedFile)); err == nil {
		var mark run.ImportedMarkBody
		_ = json.Unmarshal(b, &mark)
		return run.Staged{Manifest: release.Manifest{Component: comp, Version: version, Capabilities: mark.Capabilities}, Dir: dir, Imported: true}, true
	}
	mark, err := os.ReadFile(filepath.Join(dir, VerifiedFile))
	if err != nil {
		return run.Staged{}, false
	}
	m, err := readManifest(dir)
	if err != nil || m.Component != comp || m.Version != version || strings.TrimSpace(string(mark)) != m.SHA256 {
		return run.Staged{}, false
	}
	return run.Staged{Manifest: m, Dir: dir}, true
}

// readManifest reads the manifest a verified directory carries (verified when it was staged).
func readManifest(dir string) (release.Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return release.Manifest{}, err
	}
	var e struct {
		Signed json.RawMessage `json:"signed"` // a directory staged before revision 6
	}
	if json.Unmarshal(b, &e) == nil && len(e.Signed) > 0 {
		b = e.Signed
	}
	var m release.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return release.Manifest{}, err
	}
	return m, nil
}

// Stage checks the offer's release.json, then fetches, checks size and sha256, extracts and places it.
func (s *Store) Stage(ctx context.Context, comp string, offer run.Offer, want release.Expect) (run.Staged, error) {
	if want.Component == "" {
		want.Component = comp
	}
	m, err := release.Check(offer.Release, want)
	if err != nil {
		return run.Staged{}, classed(run.ClassBad, "%w", err)
	}
	urls := offer.URLs
	if u := offer.AssetURLs[m.Asset]; u != "" && !slices.Contains(urls, u) {
		urls = append([]string{u}, urls...)
	}
	if !validName(m.Version) {
		return run.Staged{}, classed(run.ClassBad, "%s: version %q is not a directory name", comp, m.Version)
	}
	if st, ok := s.Has(comp, m.Version); ok {
		if st.Manifest.SHA256 == m.SHA256 || st.Manifest.SHA256 == "" {
			return st, nil
		}
		// One version has one sha256 forever: another one on disk is not ours to replace silently.
		return run.Staged{}, classed(run.ClassBad, "%s %s: staged sha256 %s, offered %s", comp, m.Version, st.Manifest.SHA256, m.SHA256)
	}
	if len(urls) == 0 {
		return run.Staged{}, classed(run.ClassTransient, "%s %s: no url to fetch from", comp, m.Version)
	}
	if err := os.MkdirAll(filepath.Join(s.Dir, ".dl"), 0o755); err != nil {
		return run.Staged{}, classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	dl := filepath.Join(s.Dir, ".dl", m.SHA256)
	if !fileHas(dl, m.Size, m.SHA256) {
		if err := s.checkSpace(m.Size); err != nil {
			return run.Staged{}, err
		}
		if err := s.fetch(ctx, m, offer, urls, dl); err != nil {
			return run.Staged{}, err
		}
	}
	dir, err := s.place(ctx, comp, m, offer.Release, dl)
	if err != nil {
		return run.Staged{}, err
	}
	_ = os.Remove(dl)
	return run.Staged{Manifest: m, Dir: dir}, nil
}

func (s *Store) checkSpace(size int64) error {
	free := s.Free
	if free == nil {
		free = statfsFree
	}
	n, err := free(s.Dir)
	if err != nil {
		return nil // unknown: try, and let ENOSPC speak
	}
	if need := uint64(size) * Headroom; n < need {
		return classed(run.ClassNoSpace, "%d bytes free, %d wanted", n, need)
	}
	return nil
}

func statfsFree(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// fileHas reports whether path holds exactly size bytes of sha.
func fileHas(path string, size int64, sha string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return err == nil && n == size && hex.EncodeToString(h.Sum(nil)) == sha
}

// download tries each URL in turn. All carriers delivering wrong bytes is bad-artifact; any
// carrier failing otherwise leaves the class of the last such failure (a retry may succeed).
func (s *Store) download(ctx context.Context, m release.Manifest, urls []string, dst string) error {
	var errs []string
	class := ""
	for _, u := range urls {
		err := s.fetchOne(ctx, m, u, dst)
		if err == nil {
			return nil
		}
		var ce *run.ClassedError
		c := run.ClassTransient
		if errors.As(err, &ce) {
			c = ce.Class
		}
		errs = append(errs, err.Error())
		if c == run.ClassNoSpace {
			return err // no other carrier helps a full disk
		}
		if c != run.ClassBad || class == "" {
			class = c // any carrier failing for another reason makes the whole a retry, not a verdict
		}
		if ctx.Err() != nil {
			class = classify(ctx, ctx.Err())
			break
		}
	}
	return &run.ClassedError{Class: class, Err: fmt.Errorf("%s %s: %s", m.Component, m.Version, strings.Join(errs, "; "))}
}

// redact drops a URL's query (a presigned URL's signature) from what is reported.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<url>"
	}
	u.RawQuery, u.User, u.Fragment = "", nil, ""
	return u.String()
}

func (s *Store) fetchOne(ctx context.Context, m release.Manifest, raw, dst string) error {
	where := redact(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && !(s.AllowHTTP && u.Scheme == "http")) {
		return classed(run.ClassTransient, "%s: not an https url", where)
	}
	ctx, cancel := context.WithTimeout(ctx, s.fetchDeadline(m.Size))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return classed(run.ClassTransient, "%s: %w", where, err)
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return classed(classify(ctx, err), "%s: %w", where, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return classed(run.ClassTransient, "%s: http %d", where, resp.StatusCode)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != m.Size {
		return classed(run.ClassBad, "%s: size %d, manifest %d", where, resp.ContentLength, m.Size)
	}
	return s.keep(ctx, m, where, resp.Body, dst)
}

// fromHost takes m's asset from the host's own copy of the newest release (Store.Host): size and
// sha256 tell the release wanted from an older and a newer one, and for those or no file the download follows.
func (s *Store) fromHost(ctx context.Context, m release.Manifest, path, dst string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() != m.Size {
		return fmt.Errorf("%s: %d bytes, manifest %d", path, fi.Size(), m.Size)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return s.keep(ctx, m, path, f, dst)
}

// keep writes body to dst when it is m's asset by size and sha256.
func (s *Store) keep(ctx context.Context, m release.Manifest, where string, body io.Reader, dst string) error {
	f, err := os.CreateTemp(filepath.Dir(dst), ".part-*")
	if err != nil {
		return classed(classify(ctx, err), "%s: %w", where, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, m.Size+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return classed(classify(ctx, err), "%s: %w", where, err)
	}
	if n != m.Size {
		return classed(run.ClassBad, "%s: size %d, manifest %d", where, n, m.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != m.SHA256 {
		return classed(run.ClassBad, "%s: sha256 %s, manifest %s", where, got, m.SHA256)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return classed(classify(ctx, err), "%s: %w", where, err)
	}
	return nil
}

// BinaryName is the file a single-binary component is placed as (C1: versions/zcp/<v>/zcp).
func BinaryName(comp string) string {
	if comp == release.Loader {
		return "mate-loader"
	}
	return comp
}

func isTarball(asset string) bool {
	return strings.HasSuffix(asset, ".tgz") || strings.HasSuffix(asset, ".tar.gz")
}

// place extracts or copies dl into a temp directory, writes the manifest and .verified, and renames
// it to versions/<comp>/<version>.
func (s *Store) place(ctx context.Context, comp string, m release.Manifest, rel []byte, dl string) (string, error) {
	compDir := filepath.Join(s.Dir, comp)
	if err := os.MkdirAll(compDir, 0o755); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	tmp, err := os.MkdirTemp(compDir, ".stage-"+m.Version+"-")
	if err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	if isTarball(m.Asset) {
		if err := extract(ctx, dl, tmp); err != nil {
			return "", err
		}
	} else if err := copyFile(dl, filepath.Join(tmp, BinaryName(comp)), 0o755); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	eb, err := json.Marshal(m)
	if err != nil {
		return "", classed(run.ClassBad, "%s %s: %w", comp, m.Version, err)
	}
	if err := record.WriteAtomic(filepath.Join(tmp, ManifestFile), eb, 0o644); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	if err := record.WriteAtomic(filepath.Join(tmp, ReleaseFile), rel, 0o644); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	if err := record.WriteAtomic(filepath.Join(tmp, VerifiedFile), []byte(m.SHA256+"\n"), 0o644); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	final := s.VersionDir(comp, m.Version)
	// An unverified leftover (a crash between rename and mark cannot happen, but a hand copy can).
	if _, err := os.Lstat(final); err == nil {
		if err := os.RemoveAll(final); err != nil {
			return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		return "", classed(classify(ctx, err), "%s %s: %w", comp, m.Version, err)
	}
	syncDir(compDir)
	ok = true
	return final, nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// within reports whether rel, joined to base, stays inside base.
func within(base, rel string) bool {
	if filepath.IsAbs(rel) {
		return false
	}
	p := filepath.Clean(filepath.Join(base, rel))
	return p == base || strings.HasPrefix(p, base+string(filepath.Separator))
}

// extract unpacks a signed tgz into dir. Entries leaving dir (paths, symlinks, hard links) are
// refused as bad-artifact even though the bytes are signed: the release build would be at fault.
func extract(ctx context.Context, tgz, dir string) error {
	f, err := os.Open(tgz)
	if err != nil {
		return classed(classify(ctx, err), "extract: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return classed(run.ClassBad, "extract: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		if ctx.Err() != nil {
			return classed(classify(ctx, ctx.Err()), "extract: %w", ctx.Err())
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return classed(run.ClassBad, "extract: %w", err)
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if name == "." {
			continue
		}
		if !within(dir, name) {
			return classed(run.ClassBad, "extract: entry %q leaves the directory", h.Name)
		}
		target := filepath.Join(dir, name)
		mode := os.FileMode(h.Mode).Perm() &^ 0o022
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return classed(classify(ctx, err), "extract: %w", err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return classed(classify(ctx, err), "extract: %w", err)
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode|0o400)
			if err != nil {
				return classed(classify(ctx, err), "extract: %w", err)
			}
			_, err = io.Copy(out, tr)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return classed(classify(ctx, err), "extract %s: %w", h.Name, err)
			}
		case tar.TypeSymlink:
			if !within(dir, filepath.Join(filepath.Dir(name), h.Linkname)) || filepath.IsAbs(h.Linkname) {
				return classed(run.ClassBad, "extract: symlink %q -> %q leaves the directory", h.Name, h.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return classed(classify(ctx, err), "extract: %w", err)
			}
			if err := os.Symlink(h.Linkname, target); err != nil {
				return classed(classify(ctx, err), "extract: %w", err)
			}
		case tar.TypeLink:
			ln := filepath.Clean(filepath.FromSlash(h.Linkname))
			if !within(dir, ln) {
				return classed(run.ClassBad, "extract: link %q -> %q leaves the directory", h.Name, h.Linkname)
			}
			if err := os.Link(filepath.Join(dir, ln), target); err != nil {
				return classed(classify(ctx, err), "extract: %w", err)
			}
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
		default:
			return classed(run.ClassBad, "extract: entry %q of type %c refused", h.Name, h.Typeflag)
		}
	}
}

// StageLocal places a dev artifact from a local path: a binary file (zcp, loader) or a directory
// or tgz (mate). The version is the one the request names; without one, the file name after "<comp>-"
// and before a release asset's "-linux-<arch>" (zcp-9.427.0-dev.3 -> 9.427.0-dev.3).
// The caller allows it only under an active pin against a non-production origin (row B4).
func (s *Store) StageLocal(ctx context.Context, comp, path, named string) (run.Staged, error) {
	base := filepath.Base(path)
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".tgz"), ".tar.gz")
	base = strings.TrimSuffix(strings.TrimSuffix(base, "-linux-amd64"), "-linux-arm64")
	version := run.DevName(comp, path, named)
	if named != "" {
		base = comp + "-" + named
	}
	if !validName(version) || version == base && !strings.Contains(version, "dev") {
		return run.Staged{}, classed(run.ClassBad, "dev artifact %q: name it %s-<version>", path, comp)
	}
	st, err := os.Stat(path)
	if err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	compDir := filepath.Join(s.Dir, comp)
	if err := os.MkdirAll(compDir, 0o755); err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	tmp, err := os.MkdirTemp(compDir, ".stage-"+version+"-")
	if err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(tmp)
		}
	}()
	_ = os.Chmod(tmp, 0o755)
	m := release.Manifest{Component: comp, Version: version, Channel: "dev", Asset: filepath.Base(path)}
	switch {
	case st.IsDir():
		if err := copyTree(path, tmp); err != nil {
			return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
		}
	default:
		size, sum, err := hashFile(path)
		if err != nil {
			return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
		}
		m.Size, m.SHA256 = size, sum
		if isTarball(path) {
			if err := extract(ctx, path, tmp); err != nil {
				return run.Staged{}, err
			}
		} else if err := copyFile(path, filepath.Join(tmp, BinaryName(comp)), 0o755); err != nil {
			return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
		}
	}
	if comp == "zcp" && s.Capabilities != nil {
		// the staged copy answers, the one whose sha256 the manifest names
		caps, err := s.Capabilities(filepath.Join(tmp, BinaryName(comp)))
		if err != nil {
			return run.Staged{}, classed(run.ClassBad, "dev zcp: capabilities: %v", err)
		}
		m.Capabilities = caps
	}
	eb, err := json.Marshal(m)
	if err != nil {
		return run.Staged{}, classed(run.ClassBad, "dev artifact: %w", err)
	}
	if err := record.WriteAtomic(filepath.Join(tmp, ManifestFile), eb, 0o644); err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	if err := record.WriteAtomic(filepath.Join(tmp, VerifiedFile), []byte(m.SHA256+"\n"), 0o644); err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	final := s.VersionDir(comp, version)
	if err := os.RemoveAll(final); err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return run.Staged{}, classed(classify(ctx, err), "dev artifact: %w", err)
	}
	syncDir(compDir)
	ok = true
	return run.Staged{Manifest: m, Dir: final}, nil
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		switch {
		case info.IsDir():
			return os.MkdirAll(t, info.Mode().Perm()|0o700)
		case info.Mode()&os.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(l, t)
		case info.Mode().IsRegular():
			return copyFile(p, t, info.Mode().Perm())
		}
		return nil
	})
}

// Prune removes, per component named in keep, every version not listed. A component absent from
// keep is left whole (an empty list is a deliberate "keep none"). Leftover temp directories and
// downloads older than a day go too. What versions/<comp>/current-style links point at is never
// removed (the caller's keep should already hold it).
func (s *Store) Prune(keep map[string][]string) error {
	var errs []error
	for comp, versions := range keep {
		if !validName(comp) {
			continue
		}
		want := map[string]bool{}
		for _, v := range versions {
			want[v] = true
		}
		entries, err := os.ReadDir(filepath.Join(s.Dir, comp))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".stage-") {
				if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
					errs = append(errs, os.RemoveAll(filepath.Join(s.Dir, comp, name)))
				}
				continue
			}
			if want[name] || strings.HasPrefix(name, ".") {
				continue
			}
			errs = append(errs, os.RemoveAll(filepath.Join(s.Dir, comp, name)))
		}
	}
	if entries, err := os.ReadDir(filepath.Join(s.Dir, ".dl")); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				errs = append(errs, os.Remove(filepath.Join(s.Dir, ".dl", e.Name())))
			}
		}
	}
	return errors.Join(errs...)
}
