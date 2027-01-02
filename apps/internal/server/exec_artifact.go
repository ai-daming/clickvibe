package server

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/artifactstore"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

var errArtifactDigest = errors.New("artifact content does not match its digest")

func (s *Server) execArtifact(w http.ResponseWriter, r *http.Request, claim string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "artifact method not allowed", http.StatusMethodNotAllowed)
		return
	}
	j, err := s.current(claim, false)
	drain, stale := false, error(nil)
	if err != nil && r.Method == http.MethodPut && errors.Is(err, ErrStale) {
		// A stale claim's drain may still owe the issue bound delivery
		// evidence (#820): the Runner re-sends surviving spool entries
		// under the original claim key and event IDs. The origin record
		// survives lease revocation and re-resolves the issue; only the
		// evidence the persisted formal approval binds may pass.
		if pr, issue, derr := s.drainOrigin(claim); derr == nil {
			j, drain, stale, err = p.Job{Project: pr, Issue: p.Issue{ID: issue}}, true, err, nil
		}
	}
	if err != nil {
		execArtifactError(w, err)
		return
	}
	q := r.URL.Query()
	kind, digest, ref := q.Get("kind"), q.Get("digest"), q.Get("ref")
	// #1194: OriginalPrivateKind is the transport-only ingress of a private
	// streamed original. It maps onto the ordinary original staging with a
	// write-time admin visibility marker; GET keeps the ordinary kinds
	// only. A Server without this mapping validates kind strictly and
	// rejects the upload before any byte is staged.
	private := r.Method == http.MethodPut && kind == p.OriginalPrivateKind
	if private {
		kind = p.OriginalKind
	}
	byRef := r.Method == http.MethodGet && kind == "artifact" && p.ArtifactDigest(ref)
	if (!p.ArtifactDigest(digest) && !(byRef && digest == "")) ||
		(kind != "artifact" && kind != p.OriginalKind) || (ref != "" && !byRef) {
		http.Error(w, "invalid artifact kind, digest or reference", http.StatusBadRequest)
		return
	}
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(p.ArtifactTimeout)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	defer rc.SetReadDeadline(time.Time{})
	defer rc.SetWriteDeadline(time.Time{})
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	r = r.WithContext(ctx)
	adir := s.artifactDir(j.Project.Name, j.Issue.ID)
	if r.Method == http.MethodGet {
		if q.Get("project") != "" || q.Get("issue") != "" || q.Get("path") != "" {
			http.Error(w, "artifact downloads use the current claim and an exact reference or digest", http.StatusBadRequest)
			return
		}
		if kind == p.OriginalKind && !s.originalReadable(r.Context(), adir, digest) {
			// #1194: an admin-only streamed original is closed to an ordinary
			// claim read too — the exec GET shares the not-found answer, and
			// an unreadable manifest fails closed. A claim holder never
			// needs the bytes back: recovery replays the private upload
			// from its own spool.
			http.NotFound(w, r)
			return
		}
		if kind == "artifact" {
			e, err := s.findSharedArtifact(ctx, j, ref, digest)
			if err != nil {
				http.Error(w, "could not read issue artifact history", http.StatusInternalServerError)
				return
			}
			if e.ID == "" {
				if ref != "" {
					http.Error(w, "shared archive reference not found in this claim", http.StatusNotFound)
				} else {
					http.Error(w, "digest has no shared publication in this claim", http.StatusForbidden)
				}
				return
			}
			digest = e.To
		}
		s.downloadExecArtifact(w, r, claim, adir, kind, digest)
		return
	}
	rel, id := q.Get("path"), q.Get("event")
	if !fs.ValidPath(rel) || rel == "." || len(rel) > 1024 || strings.Contains(rel, "\\") ||
		strings.ContainsFunc(rel, unicode.IsControl) || id == "" || len(id) > 256 || strings.ContainsFunc(id, unicode.IsControl) ||
		(kind == p.OriginalKind && rel != p.OriginalRel(digest)) {
		http.Error(w, "invalid artifact event identity", http.StatusBadRequest)
		return
	}
	if r.ContentLength > p.MaxArtifactBytes {
		execArtifactError(w, &http.MaxBytesError{Limit: p.MaxArtifactBytes})
		return
	}
	body := http.MaxBytesReader(w, r.Body, p.MaxArtifactBytes)
	defer body.Close()
	if drain {
		if err := s.verifyDrainEvidence(ctx, j, claim, kind, digest, id); err != nil {
			// The claim itself stays stale: an expired one keeps the
			// tick-recovery header, and the upload is never accepted.
			execArtifactError(w, stale)
			return
		}
	}
	err = s.acceptExecArtifact(ctx, claim, adir, kind, digest, rel, id, body, drain, private)
	if err != nil {
		execArtifactError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func execArtifactError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, ErrStale):
		if errors.Is(err, errLeaseExpired) {
			w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		}
		http.Error(w, "execution claim is not active", http.StatusConflict)
	case errors.As(err, &tooLarge):
		http.Error(w, "artifact exceeds size limit", http.StatusRequestEntityTooLarge)
	case errors.Is(err, errArtifactDigest):
		http.Error(w, errArtifactDigest.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, syscall.EWOULDBLOCK):
		http.Error(w, "artifact archive busy", http.StatusServiceUnavailable)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		http.Error(w, "artifact transfer timed out", http.StatusRequestTimeout)
	default:
		// OS errors can contain paths and transport errors can quote inputs.
		http.Error(w, "artifact archive operation failed", http.StatusInternalServerError)
	}
}

func (s *Server) acceptExecArtifact(ctx context.Context, claim, adir, kind, digest, rel, id string, body io.Reader, drain, private bool) error {
	lock, tmp, err := tempwrite.Create(filepath.Dir(adir), tempwrite.DirPrefix)
	if errors.Is(err, fs.ErrNotExist) {
		if err = ensureManagedDirUnder(s.root, filepath.Dir(adir)); err != nil {
			return err
		}
		lock, tmp, err = tempwrite.Create(filepath.Dir(adir), tempwrite.DirPrefix)
	}
	if err != nil {
		return err
	}
	defer func() { tempwrite.Note(tempwrite.Finish(lock, tmp)) }()
	payload := filepath.Join(tmp, tempwrite.PayloadName)
	var size int64
	if kind == p.OriginalKind {
		if err := os.Mkdir(payload, 0700); err != nil {
			return err
		}
		m, err := artifactstore.StageOriginal(payload, body, p.OriginalSegmentSize)
		if err != nil {
			return err
		}
		if m.Digest != digest {
			return errArtifactDigest
		}
		if private {
			// #1194: the admin visibility marker is persisted into the staged
			// payload's manifest before the directory is renamed into place,
			// so marker and bytes become readable in one atomic step and no
			// public window exists. The producer asserts the visibility; the
			// receiver never inspects content to classify. The marker rides
			// manifest version 2, not a free-standing field: a Server that
			// predates the marker rejects the version it has always checked
			// and fails closed, so a rollback over this archive can never
			// silently serve the private bytes as an ordinary original.
			m.Version = 2
			m.Visibility = p.OriginalVisibilityAdmin
			if err := writeOriginalManifest(payload, m); err != nil {
				return err
			}
		}
		size = m.Size
	} else {
		size, err = stageExecBlob(payload, digest, body)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Serialize with retention and event acknowledgement. Never hold the
	// lease mutex while receiving bytes or compressing/verifying content.
	ref, err := acquireReflock(adir, true)
	if err != nil {
		return err
	}
	defer ref.Close()
	target := filepath.Join(adir, digest)
	var exists bool
	if kind == p.OriginalKind {
		if err := ensureManagedDirUnder(adir, filepath.Join(adir, p.OriginalsRoot)); err != nil {
			return err
		}
		target = filepath.Join(adir, rel)
		m, err := openOriginalManifest(adir, digest)
		switch {
		case err == nil && m.Size == size:
			exists = true
		case err == nil:
			return errArtifactDigest
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
	} else {
		exists, err = s.existingExecBlob(adir, digest, size)
		if err != nil {
			return err
		}
	}
	pdir := filepath.Join(adir, artifactPending)
	if err := ensureManagedDirUnder(adir, pdir); err != nil {
		return err
	}
	if !drain {
		// The final permission check and the disk commit serialize on the
		// claim writer so the commit can't race a revocation or delay
		// another claim's tick.
		unlockLease, lerr := s.lockLeaseWriteContext(ctx, claim)
		if lerr != nil {
			return lerr
		}
		defer unlockLease()
		if l, lok := s.leaseSnapshot(claim); !lok || l.Released {
			return ErrStale
		} else if !s.now().Before(l.Until) {
			return errLeaseExpired
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	flag := filepath.Join(pdir, pendingName(digest, rel, p.RunSession(claim), id))
	f, err := os.OpenFile(flag, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	created := err == nil
	if created {
		err = f.Close()
	} else if errors.Is(err, fs.ErrExist) {
		fi, statErr := os.Lstat(flag)
		if statErr == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
			err = nil
		}
	}
	if err == nil && !exists {
		err = os.Rename(payload, target)
	}
	if err == nil && private && exists && kind == p.OriginalKind {
		// #1194 replay: a private re-upload of an existing same-digest
		// original keeps the stored bytes and upgrades the on-disk manifest
		// marker if an earlier public upload left it ordinary. A manifest
		// that already carries the marker is left untouched. Same-digest
		// content conflicts keep the existing 422 verdict above.
		if m, merr := openOriginalManifest(adir, digest); merr == nil &&
			m.Visibility != p.OriginalVisibilityAdmin {
			err = persistOriginalVisibility(adir, digest, m)
		} else if merr != nil && !errors.Is(merr, fs.ErrNotExist) {
			err = merr
		}
	}
	if err != nil && created {
		_ = os.Remove(flag)
	}
	return err
}

func stageExecBlob(path, digest string, src io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if err == nil && fmt.Sprintf("%x", h.Sum(nil)) != digest {
		err = errArtifactDigest
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return n, err
}

func (s *Server) existingExecBlob(adir, digest string, size int64) (bool, error) {
	f, fi, err := openRegularNoFollow(filepath.Join(adir, digest))
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Lstat(filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		return true, verifyCompressedArtifact(adir, digest)
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if fi.Size() != size {
		return false, errArtifactDigest
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != digest {
		return false, errArtifactDigest
	}
	return true, nil
}

func (s *Server) downloadExecArtifact(w http.ResponseWriter, r *http.Request, claim, adir, kind, digest string) {
	if r.Header.Get("Range") != "" {
		http.Error(w, "partial artifact requests are unsupported", http.StatusBadRequest)
		return
	}
	if fi, err := os.Lstat(adir); err != nil || !fi.IsDir() {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			http.Error(w, "archived artifact file missing", http.StatusNotFound)
		case err == nil:
			http.Error(w, "artifact archive is corrupt", http.StatusUnprocessableEntity)
		default:
			execArtifactError(w, err)
		}
		return
	}
	var f *os.File
	var size int64
	var err error
	if kind == p.OriginalKind {
		if !managedSubdir(adir, p.OriginalsRoot) {
			http.NotFound(w, r)
			return
		}
		var m p.OriginalManifest
		m, err = openOriginalManifest(adir, digest)
		if err == nil {
			size = m.Size
			if size > p.MaxArtifactBytes {
				err = &http.MaxBytesError{Limit: p.MaxArtifactBytes}
			} else {
				f, err = s.verifyAndStageOriginal(adir, m)
				if f != nil {
					defer os.Remove(f.Name())
				}
			}
		}
	} else {
		var fi os.FileInfo
		f, fi, err = openRegularNoFollow(filepath.Join(adir, digest))
		if err == nil {
			size = fi.Size()
		} else if errors.Is(err, fs.ErrNotExist) && managedSubdir(adir, artifactArchive) {
			f, err = os.CreateTemp(filepath.Join(s.root, "tmp"), "exec-artifact-*")
			if err == nil {
				defer os.Remove(f.Name())
				dst := &boundedArtifactWriter{w: f, remaining: p.MaxArtifactBytes}
				err = decompressArtifact(adir, digest, dst)
				size = p.MaxArtifactBytes - dst.remaining
				if err == nil {
					_, err = f.Seek(0, io.SeekStart)
				}
			}
		}
	}
	if f != nil {
		defer f.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		switch status := artifactContentStatus(adir, digest); {
		case kind == "artifact" && status == "expired":
			http.Error(w, "archived artifact expired", http.StatusGone)
		case kind == "artifact" && status == "corrupt":
			http.Error(w, "artifact archive is corrupt", http.StatusUnprocessableEntity)
		default:
			http.Error(w, "archived artifact file missing", http.StatusNotFound)
		}
		return
	}
	if err != nil {
		var corrupt flate.CorruptInputError
		if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, io.EOF) || errors.As(err, &corrupt) ||
			(kind == "artifact" && artifactContentStatus(adir, digest) == "corrupt") {
			http.Error(w, "artifact archive is corrupt", http.StatusUnprocessableEntity)
			return
		}
		execArtifactError(w, err)
		return
	}
	if size > p.MaxArtifactBytes {
		execArtifactError(w, &http.MaxBytesError{Limit: p.MaxArtifactBytes})
		return
	}
	if kind == "artifact" {
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(f, size+1))
		if err != nil {
			execArtifactError(w, err)
			return
		}
		if n != size || fmt.Sprintf("%x", h.Sum(nil)) != digest {
			execArtifactError(w, errArtifactDigest)
			return
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			execArtifactError(w, err)
			return
		}
	}
	if _, err := s.current(claim, false); err != nil {
		execArtifactError(w, err)
		return
	}
	s.artifactHeaders(w)
	w.Header().Set(p.ArtifactDigestHeader, digest)
	w.Header().Set("Content-Length", fmt.Sprint(size))
	_, _ = io.CopyN(w, f, size)
}

type boundedArtifactWriter struct {
	w         io.Writer
	remaining int64
}

func (w *boundedArtifactWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > w.remaining {
		return 0, &http.MaxBytesError{Limit: p.MaxArtifactBytes}
	}
	n, err := w.w.Write(b)
	w.remaining -= int64(n)
	return n, err
}
