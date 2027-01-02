package server

// Defensive content classification backing the #1194 download gate
// (credential_selection.go keeps the summary-citation fast path). The
// summary scan classifies a digest only when the issue's journal
// summaries cite it — a bounded secondary read that can miss an
// orphan/in-flight original (archived before its citing summary), an
// aged-out or GC'd citation, an entry beyond the scan bound or inside an
// unparseable summary. This file is the authoritative backstop: before
// any non-admin download, the exact requested artifact itself is probed
// and a body that parses as a valid credential-selection record is
// denied. Because the check reads the artifact's own bytes through the
// same storage precedence the download uses, every byte representation —
// online file, streamed original, compressed copy — is covered, and no
// crash/retry/GC/read gap between the summary and the original store can
// convert a protected selection into an ordinary download. Ordinary
// artifacts pay one bounded read of their head, never a history scan.

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// selectionProbeLimit bounds the content probe. A producer-written
// credential-selection record is a small bounded JSON document
// (CredentialSelection.Validate bounds every field); a body larger than
// the probe bound cannot be one, so oversized ordinary artifacts keep
// their cheap download path.
const selectionProbeLimit = 1 << 20

// looksLikeCredentialSelection reports whether the body is a valid
// credential-selection record. Validation is the classification: anything
// the protocol itself would reject is not a selection record, and a body
// that passes validation IS one — its metadata is exactly what the gate
// must never serve to an ordinary caller.
func looksLikeCredentialSelection(body []byte) bool {
	var sel p.CredentialSelection
	if json.Unmarshal(body, &sel) != nil {
		return false
	}
	return sel.Validate() == nil
}

// probeSelectionReader reads at most one probe bound from r and classifies
// the bytes. A truncated read cannot complete a JSON document, so it can
// never misclassify a bounded selection record.
func probeSelectionReader(r io.Reader) bool {
	body, err := io.ReadAll(io.LimitReader(r, selectionProbeLimit))
	if err != nil && len(body) == 0 {
		return true
	}
	return looksLikeCredentialSelection(body)
}

// protectedSelectionContent reports whether the digest's own archived
// bytes are a credential-selection record, checked through the same
// storage precedence the download serves: online file, then streamed
// original, then compressed copy. An unreadable state answers
// conservatively (protected) — the download could not serve those bytes
// reliably anyway, and an unknown form is never talked past the gate. A
// missing or expired state answers false: the download answers 404/410
// and exposes no bytes to classify.
func (s *Server) protectedSelectionContent(ctx context.Context, project, issue, digest string) bool {
	adir := s.artifactDir(project, issue)
	if f, _, err := openRegularNoFollow(filepath.Join(adir, digest)); err == nil {
		defer f.Close()
		return probeSelectionReader(f)
	}
	if info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest)); err == nil && info.IsDir() {
		stream, err := s.OpenLogOriginal(ctx, p.LogOriginalRef{Project: project, Issue: issue, Digest: digest})
		if err != nil {
			return true
		}
		defer stream.Body.Close()
		return probeSelectionReader(stream.Body)
	}
	gzPath := filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)
	if info, err := os.Lstat(gzPath); err == nil && info.Mode().IsRegular() {
		f, err := os.Open(gzPath)
		if err != nil {
			return true
		}
		defer f.Close()
		zr, err := gzip.NewReader(f)
		if err != nil {
			return true
		}
		defer zr.Close()
		return probeSelectionReader(zr)
	}
	return false
}
