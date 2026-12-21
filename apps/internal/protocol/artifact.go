package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
)

// ArtifactPendingName names one pending protection flag after everything
// that binds one actual publish: the content digest, the managed relative
// path, the publishing run's session marker and the pre-allocated artifact
// event ID. The Server and the Team writer both derive the same name, so
// the flag can only be cleared by the durable archive of exactly the event
// that publish produced — a same digest and path republished by another
// round, another claim or another team never shares, replays or clears a
// protection it does not own.
func ArtifactPendingName(digest, rel, session, eventID string) string {
	h := sha256.New()
	h.Write([]byte(filepath.ToSlash(rel)))
	h.Write([]byte{0})
	h.Write([]byte(session))
	h.Write([]byte{0})
	h.Write([]byte(eventID))
	return digest + "-" + hex.EncodeToString(h.Sum(nil))
}
