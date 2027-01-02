package server

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// The write-time visibility boundary of streamed originals (#1194). The
// producer marks a credential-selection original from its known spool
// role — never from content — and the transport carries that marking as
// the private ingress kind an old Server rejects before writing. The
// receiver persists the marking inside the original manifest itself, so
// the permission fact is durable, atomic with the bytes, and every read
// surface answers from the same source instead of re-classifying.

// writeOriginalManifest (re)writes one original's manifest.json inside
// dir atomically: a temp file in the same directory, renamed over the
// old one. Used on the staged payload before it is installed (marker and
// bytes become visible together) and for same-digest marker upgrades.
func writeOriginalManifest(dir string, m p.OriginalManifest) error {
	return tempwrite.Save(filepath.Join(dir, p.OriginalManifestName), dir, 0600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(m)
	})
}

// persistOriginalVisibility upgrades an installed original's manifest to
// admin visibility without touching its bytes. The upgrade moves the
// manifest to version 2, the rollback boundary of the marker (#1194):
// an ordinary manifest stays at version 1, a private one is version 2,
// and the legacy reader's own mandatory version check fails closed on
// the private form. The caller holds the artifact reflock; the swap is a
// rename inside the original's directory.
func persistOriginalVisibility(adir, digest string, m p.OriginalManifest) error {
	m.Version = 2
	m.Visibility = p.OriginalVisibilityAdmin
	return writeOriginalManifest(filepath.Join(adir, p.OriginalsRoot, digest), m)
}

// originalAdminOnly reports whether a digest's streamed original is
// admin-only by its write-time manifest marker. A digest that is not an
// original directory is ordinary (the caller falls through to the other
// storage forms); an original whose manifest is missing or unreadable
// fails closed — its state cannot be proven ordinary, so its bytes are
// never served to an ordinary caller. The marker rides manifest version
// 2, so an ordinary original is a version-1 manifest and stays readable
// by every legacy reader.
// originalReadable is the one read-side boundary of a streamed original
// (#1194): every byte and detail surface — console download, exec claim
// GET, export bundle open, journal detail — answers through it, so no
// surface grows a second classification. A caller passes when it holds
// management authentication or the digest's manifest does not mark it
// admin-only; a missing or unreadable manifest fails closed.
func (s *Server) originalReadable(ctx context.Context, adir, digest string) bool {
	if _, admin := p.AdminUser(ctx); admin {
		return true
	}
	return !s.originalAdminOnly(adir, digest)
}

func (s *Server) originalAdminOnly(adir, digest string) bool {
	info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest))
	if err != nil || !info.IsDir() {
		return false
	}
	m, err := openOriginalManifest(adir, digest)
	if err != nil {
		return true
	}
	return m.Visibility == p.OriginalVisibilityAdmin
}
