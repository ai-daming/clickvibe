package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/klauspost/compress/zstd"
)

// isPublishedKind reports whether an event kind names a durable content
// publish whose payload lives in the issue's artifact store: the classic
// single-file artifact and the streamed segmented original. Both carry a
// lowercase 64-hex digest in To and a managed relative path in Text, and
// both are protected by a pending flag until exactly their event is
// durably archived.
func isPublishedKind(kind string) bool {
	return kind == "artifact" || kind == p.OriginalKind
}

// publishedRel is the managed relative path an artifact or original
// event carries: a bounded, slash-normalized path whose categories drive
// retention and whose shape can never reach a metadata path unsanitized.
func publishedRel(text string) bool {
	return text != "" && !filepath.IsAbs(text) && filepath.ToSlash(text) == text
}

// openOriginalManifest reads and validates one published original's
// manifest. A missing original is ErrNotExist; anything else — a
// directory behind a link, a truncated or misdescribed manifest — is a
// distinct corrupt failure, never a partial read.
func openOriginalManifest(adir, digest string) (p.OriginalManifest, error) {
	var m p.OriginalManifest
	dir := filepath.Join(adir, p.OriginalsRoot, digest)
	info, err := os.Lstat(dir)
	if err != nil {
		return m, err
	}
	if !info.IsDir() {
		return m, errors.New("original directory is not a managed directory")
	}
	b, err := os.ReadFile(filepath.Join(dir, p.OriginalManifestName))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("original manifest is corrupt: %s", Safe(err))
	}
	if err := m.Valid(); err != nil {
		return m, err
	}
	if m.Digest != digest {
		return m, errors.New("original manifest does not name this digest")
	}
	return m, nil
}

// verifyAndStageOriginal streams one original's segments in order into a
// fresh temp file, verifying every segment's digest and the whole
// original's digest while copying. Nothing is buffered whole in memory
// and nothing is served before the full verification passed: a corrupt
// or damaged original answers a distinct failure, never a partial
// substitution. The caller owns and removes the temp file.
func (s *Server) verifyAndStageOriginal(adir string, m p.OriginalManifest) (*os.File, error) {
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "original-*")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	whole := sha256.New()
	var covered int64
	for _, seg := range m.Segments {
		f, _, err := openRegularNoFollow(filepath.Join(adir, p.OriginalsRoot, m.Digest, p.OriginalSegmentFile(seg.Index)))
		if err != nil {
			tmp.Close()
			return nil, err
		}
		h := sha256.New()
		var n int64
		if m.Compression == p.OriginalCompressionZstd {
			info, ierr := f.Stat()
			if ierr != nil || info.Size() != seg.Stored {
				f.Close()
				tmp.Close()
				if ierr == nil {
					ierr = fmt.Errorf("original segment %d holds %d stored bytes, manifest says %d", seg.Index, info.Size(), seg.Stored)
				}
				return nil, ierr
			}
			z, zerr := zstd.NewReader(f)
			if zerr != nil {
				f.Close()
				tmp.Close()
				return nil, fmt.Errorf("original segment %d does not decompress: %v", seg.Index, zerr)
			}
			n, err = io.Copy(io.MultiWriter(tmp, whole, h), io.LimitReader(z, seg.Size+1))
			z.Close()
		} else {
			n, err = io.Copy(io.MultiWriter(tmp, whole, h), io.LimitReader(f, seg.Size+1))
		}
		f.Close()
		if err != nil {
			tmp.Close()
			return nil, err
		}
		if n != seg.Size {
			tmp.Close()
			return nil, fmt.Errorf("original segment %d holds %d bytes, manifest says %d", seg.Index, n, seg.Size)
		}
		if hex.EncodeToString(h.Sum(nil)) != seg.Digest {
			tmp.Close()
			return nil, fmt.Errorf("original segment %d fails its digest", seg.Index)
		}
		covered += n
	}
	if covered != m.Size {
		tmp.Close()
		return nil, fmt.Errorf("original covers %d bytes, manifest says %d", covered, m.Size)
	}
	if hex.EncodeToString(whole.Sum(nil)) != m.Digest {
		tmp.Close()
		return nil, errors.New("original fails its whole digest")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		return nil, err
	}
	keep = true
	return tmp, nil
}

// verifyScopeOriginal re-verifies, end to end, the streamed original an
// in-scope log resend is about to confirm: the manifest, every segment's
// digest and the whole content's digest, streamed — before the event is
// archived or any pending flag lifted. A bad or missing original fails
// the resend recoverably: the event is not archived and the pending
// protection stays for the retry. Conflict verdicts run before this
// gate, so an ID conflict keeps its priority over a content fault.
func (s *Server) verifyScopeOriginal(adir string, event p.Event) error {
	if event.Kind != p.OriginalKind || !artifactDigest(event.To) {
		return nil
	}
	m, err := openOriginalManifest(adir, event.To)
	if err != nil {
		return fmt.Errorf("original manifest: %s", Safe(err))
	}
	tmp, err := s.verifyAndStageOriginal(adir, m)
	if err != nil {
		return fmt.Errorf("original verify: %s", Safe(err))
	}
	tmp.Close()
	return os.Remove(tmp.Name())
}

// serveOriginal answers a download for a streamed original: the verified
// reassembly of its segments, with the artifact response headers intact.
func (s *Server) serveOriginal(w http.ResponseWriter, r *http.Request, adir, digest string) {
	m, err := openOriginalManifest(adir, digest)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		artifactServeNote(w, "original manifest", err)
		return
	}
	// #1194: defense in depth on the original serve path itself — the
	// write-time admin marker denies an ordinary caller before any byte
	// is reassembled, with the missing-artifact answer.
	if _, admin := p.AdminUser(r.Context()); !admin && m.Visibility == p.OriginalVisibilityAdmin {
		http.NotFound(w, r)
		return
	}
	tmp, err := s.verifyAndStageOriginal(adir, m)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			artifactServeNote(w, "original open", err)
			return
		}
		artifactServeNote(w, "original verify", err)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	info, err := tmp.Stat()
	if err != nil {
		artifactServeNote(w, "original stat", err)
		return
	}
	s.artifactHeaders(w)
	http.ServeContent(w, r, digest, info.ModTime(), tmp)
}

// originalStatus is the per-original content state the console shows for
// original events: online when the manifest and every segment are at
// least present and regular, missing otherwise. It never reads or hashes
// content — that is the download's verification — but it never invents a
// live state either.
func originalStatus(adir, digest string) string {
	m, err := openOriginalManifest(adir, digest)
	if err != nil {
		return "missing"
	}
	for _, seg := range m.Segments {
		info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest, p.OriginalSegmentFile(seg.Index)))
		if err != nil || !info.Mode().IsRegular() {
			return "missing"
		}
	}
	return "online"
}
