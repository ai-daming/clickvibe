package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path/filepath"
	"time"
)

// ArtifactPendingName names one pending protection flag after everything
// that binds one actual publish: the content digest, the managed relative
// path, the publishing run's session marker and the pre-allocated artifact
// event ID. Upload and event acknowledgement derive the same name, so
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

// MaxArtifactBytes bounds both the raw upload and the verified download.
const MaxArtifactBytes = 256 << 20
const ArtifactTimeout = 60 * time.Second

// ArtifactPublisher durably enqueues the bytes together with the referencing
// event. It returns the digest; an unchanged known digest needs no event.
type ArtifactPublisher func(context.Context, Event, io.Reader, string) (string, error)

type ArtifactSink interface {
	ArchiveArtifact(context.Context, Event, io.Reader, string) (string, error)
	FetchArtifact(context.Context, string, string, io.Writer) error
}
