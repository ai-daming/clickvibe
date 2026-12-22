// Package backup implements independent incremental backup, status and
// offline restore of a ClickVibe Server installation. It reads only the
// operator-provided server configuration and the quiesced data directory
// and project repositories it names; it never talks to a running Server
// and never writes inside the sources it reads.
//
// A destination is a directory containing a content-addressed object
// store (objects/<xx>/<sha256>) and point-in-time manifests
// (manifests/manifest-<UTC>-<id>.json). Each manifest covers the full
// source state: the Server data directory (minus rebuildable indexes),
// every configured project repository file-level including .git so local
// refs/clickvibe/* ride along, and the configuration bytes. Objects are
// deduplicated across manifests, so only new or changed content costs
// new bytes after the first run. Transfer is resumable: an object is
// copied to a temporary file, digest-verified, then atomically renamed;
// an interrupted run leaves the sources untouched and a rerun reuses the
// already-verified objects.
package backup

import (
	"errors"
	"fmt"
)

// ErrNotQuiescent is returned when the Server data directory still shows
// an active execution lease. Backup is an offline operation: the
// operator stops the Server first, and the tool refuses to guess.
var ErrNotQuiescent = errors.New("backup source is not quiescent: active leases present; stop clickvibe-server first (or pass AllowActive on an explicitly accepted risk)")

// ErrOverlap is returned when a restore target would overwrite the live
// sources the manifest was taken from. Restore is always isolated.
var ErrOverlap = errors.New("restore target overlaps the recorded source paths")

// ErrIncompleteSnapshot is returned when a backup run cannot cover the
// full source state — for example after tiering released local segment
// copies and neither the shared catalog nor any fallback destination can
// still serve verified bytes for them. The run refuses to write a
// manifest, so the previous snapshot remains the last successful one.
var ErrIncompleteSnapshot = errors.New("refusing to publish an incomplete snapshot")

// Entry is one file in a manifest. Path is slash-separated and relative
// to the restore root; the leading segment selects the destination:
// data/…, project/<name>/… or config/server.json.
type Entry struct {
	Path   string `json:"path"`
	Digest string `json:"digest"` // lowercase hex sha256
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
}

// ProjectSource names one repository recorded in the manifest.
type ProjectSource struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Source records where a manifest was taken from, so a restore can prove
// isolation against the live installation.
type Source struct {
	DataDir  string          `json:"data_dir"`
	Projects []ProjectSource `json:"projects"`
}

// Stats summarises one backup run. CatalogFiles/CatalogBytes count the
// released local segments covered from verified catalog copies instead
// of re-read source files; DroppedFiles counts parent-covered files the
// source has legitimately retired (archive compaction, artifact
// lifecycle, ephemeral state); NewObjects/NewBytes only count bytes
// actually written to the destination in this run.
type Stats struct {
	Files        int   `json:"files"`
	Bytes        int64 `json:"bytes"`
	NewObjects   int   `json:"new_objects"`
	NewBytes     int64 `json:"new_bytes"`
	CatalogFiles int   `json:"catalog_files,omitempty"`
	CatalogBytes int64 `json:"catalog_bytes,omitempty"`
	DroppedFiles int   `json:"dropped_files,omitempty"`
}

// Manifest is a complete point-in-time snapshot. Parent chains a manifest
// to the previously successful one so lineage is inspectable even though
// every manifest is independently restorable.
type Manifest struct {
	Version int     `json:"version"`
	ID      string  `json:"id"`
	Created string  `json:"created"` // RFC3339, UTC
	Parent  string  `json:"parent,omitempty"`
	Source  Source  `json:"source"`
	Stats   Stats   `json:"stats"`
	Entries []Entry `json:"entries"`
}

func (m *Manifest) entryByPath() map[string]Entry {
	out := make(map[string]Entry, len(m.Entries))
	for _, e := range m.Entries {
		out[e.Path] = e
	}
	return out
}

// ProjectRoot returns the restore-root-relative prefix for a project.
func projectPrefix(name string) string { return "project/" + name + "/" }

func quiescentErr(dataDir string, files []string) error {
	return fmt.Errorf("%w (%s: %s)", ErrNotQuiescent, dataDir+"/leases", joinBounded(files))
}

func joinBounded(files []string) string {
	const max = 3
	out := ""
	for i, f := range files {
		if i == max {
			out += fmt.Sprintf(" …(%d more)", len(files)-max)
			break
		}
		if i > 0 {
			out += ", "
		}
		out += f
	}
	return out
}
