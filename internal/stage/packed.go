package stage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/zeropsio/mate-loader/internal/release"
	"github.com/zeropsio/mate-loader/internal/run"
)

// maxWindow is the largest zstd window a packed asset may need (zstd --long=27); a frame asking for
// more is refused rather than allocated.
const maxWindow = 128 << 20

// fetch puts m's asset at dl, checked by size and sha256: from the host's own copy (Store.Host) when that is
// the release wanted; else from its packed form when the release lists one (a fifth of a zcp binary), decoded
// and checked against m; else, or when no carrier delivers the packed form right, the plain asset from urls.
func (s *Store) fetch(ctx context.Context, m release.Manifest, offer run.Offer, urls []string, dl string) error {
	if path := s.Host[m.Component]; path != "" {
		err := s.fromHost(ctx, m, path, dl)
		if err == nil {
			s.logf("%s %s: %s taken from the host's %s", m.Component, m.Version, m.Asset, path)
			return nil
		}
		var ce *run.ClassedError
		if errors.As(err, &ce) {
			if ce.Class == run.ClassNoSpace {
				return err
			}
			err = ce.Err // whatever the host holds is no verdict on the release: only the download gives a class
		}
		s.logf("%s %s: not the host's, a download instead: %v", m.Component, m.Version, err)
	}
	if p := m.Packed; p != nil && p.Encoding == release.EncodingZstd {
		purls := packedURLs(offer, m, urls)
		if len(purls) > 0 {
			err := s.unpack(ctx, m, purls, dl)
			if err == nil {
				s.logf("%s %s: %s staged from packed %s (%d bytes for %d)", m.Component, m.Version, m.Asset, p.Asset, p.Size, m.Size)
				return nil
			}
			var ce *run.ClassedError
			if errors.As(err, &ce) && ce.Class == run.ClassNoSpace {
				return err
			}
			s.logf("%s %s: packed %s not taken, the plain asset instead: %v", m.Component, m.Version, p.Asset, err)
		}
	}
	return s.download(ctx, m, urls, dl)
}

// packedURLs is where m's packed asset downloads from: HQ's URL for it, then each plain carrier URL
// with no query (GitHub's releases/download/v<version>/<asset>) naming the packed asset instead.
func packedURLs(offer run.Offer, m release.Manifest, urls []string) []string {
	var out []string
	if u := offer.AssetURLs[m.Packed.Asset]; u != "" {
		out = append(out, u)
	}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.RawQuery != "" || !strings.HasSuffix(u.Path, "/"+m.Asset) {
			continue
		}
		u.Path = strings.TrimSuffix(u.Path, m.Asset) + m.Packed.Asset
		u.RawPath = ""
		if s := u.String(); !contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// unpack downloads m's packed asset (checked by its own size and sha256), decodes it and keeps the
// result at dl only when it is m's size and sha256.
func (s *Store) unpack(ctx context.Context, m release.Manifest, urls []string, dl string) error {
	pm := m
	pm.Asset, pm.Size, pm.SHA256, pm.Packed = m.Packed.Asset, m.Packed.Size, m.Packed.SHA256, nil
	packed := filepath.Join(filepath.Dir(dl), m.Packed.SHA256)
	if !fileHas(packed, pm.Size, pm.SHA256) {
		if err := s.download(ctx, pm, urls, packed); err != nil {
			return err
		}
	}
	defer os.Remove(packed)
	in, err := os.Open(packed)
	if err != nil {
		return classed(classify(ctx, err), "%s %s: %w", m.Component, m.Version, err)
	}
	defer in.Close()
	dec, err := zstd.NewReader(in, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxWindow))
	if err != nil {
		return classed(run.ClassBad, "%s %s: %s: %w", m.Component, m.Version, pm.Asset, err)
	}
	defer dec.Close()
	f, err := os.CreateTemp(filepath.Dir(dl), ".unpack-*")
	if err != nil {
		return classed(classify(ctx, err), "%s %s: %w", m.Component, m.Version, err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(dec, m.Size+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) || errors.Is(err, os.ErrClosed) {
			return classed(classify(ctx, err), "%s %s: %w", m.Component, m.Version, err)
		}
		return classed(run.ClassBad, "%s %s: %s does not decode: %w", m.Component, m.Version, pm.Asset, err)
	}
	if n != m.Size {
		return classed(run.ClassBad, "%s %s: %s decodes to %d bytes, manifest %d", m.Component, m.Version, pm.Asset, n, m.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != m.SHA256 {
		return classed(run.ClassBad, "%s %s: %s decodes to sha256 %s, manifest %s", m.Component, m.Version, pm.Asset, got, m.SHA256)
	}
	if err := os.Rename(tmp, dl); err != nil {
		return classed(classify(ctx, err), "%s %s: %w", m.Component, m.Version, err)
	}
	return nil
}
