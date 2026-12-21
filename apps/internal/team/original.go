package team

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
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
	"github.com/klauspost/compress/zstd"
)

// originalSegmentSize is the trial segmentation target; the test suite
// shrinks it to exercise multi-segment originals without gigabytes.
var originalSegmentSize = int64(protocol.OriginalSegmentSize)

// storeOriginal streams one large original — unbounded, never buffered
// whole in memory — into the issue's artifact store under its digest, in
// fixed-size segments with a manifest. Each segment file holds its
// original bytes Zstandard level 3 compressed; the manifest records, per
// segment, the original byte range, the original and compressed byte
// counts and the SHA-256 over exactly those original bytes. The layout
// and the manifest live in the protocol package, so the Server's
// download reassembles the same bytes from the same description without
// any private convention. Legacy raw manifests (no compression field)
// stay readable.
//
// The publish follows the artifact contract: the staged tree is written
// inside a marked temp directory under the artifacts root (a sibling of
// the hash directory, never descended by the reclaimer) held by its
// flock until the rename commits; the pending flag is bound to this
// publish's identity — digest, relative path, session marker and the
// pre-allocated event ID — and only the Server's durable archive of
// exactly that event lifts it. A crash anywhere leaves either nothing, a
// reclaimable marked temp tree, or a fully published, flag-protected
// original the drain's pending event still references.
//
// Idempotence: a republished identical original (same digest already
// present) is skipped without a rewrite or a fresh flag — the event that
// covered it stands. An existing directory describing a different
// original under this digest is a conflict, never a replacement.
func storeOriginal(dir, session, evID string, src io.Reader) (protocol.OriginalManifest, error) {
	var manifest protocol.OriginalManifest
	// A linked artifacts root is outside the managed archive: refuse
	// before anything is created or staged behind the link.
	if info, lerr := os.Lstat(filepath.Dir(dir)); lerr == nil && !info.Mode().IsDir() {
		return manifest, errors.New("archive root is not a managed directory")
	} else if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		return manifest, lerr
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return manifest, err
	}
	if info, lerr := os.Lstat(dir); lerr != nil || !info.Mode().IsDir() {
		return manifest, errors.New("archive directory is not a managed directory")
	}
	lock, tmp, err := tw.Create(filepath.Dir(dir), tw.DirPrefix)
	if err != nil {
		return manifest, err
	}
	defer func() { tw.Note(tw.Finish(lock, tmp)) }()

	// One streaming pass: every byte lands in exactly one segment file
	// while the whole digest and the per-segment digests are computed.
	// Segments are raw original bytes, so each stored size is the
	// original size it covers and the ranges are directly checkable.
	whole := sha256.New()
	seg := sha256.New()
	var segF *os.File
	var zw *zstd.Encoder
	var w io.Writer
	manifest.Version = 1
	manifest.Compression = protocol.OriginalCompressionZstd
	var off, current int64
	endSegment := func() error {
		if segF == nil {
			return nil
		}
		if zw != nil {
			if err := zw.Close(); err != nil {
				return err
			}
			zw = nil
			w = nil
		}
		info, err := segF.Stat()
		if err != nil {
			return err
		}
		if err := segF.Sync(); err != nil {
			return err
		}
		if err := segF.Close(); err != nil {
			return err
		}
		manifest.Segments = append(manifest.Segments, protocol.OriginalSegment{
			Index: len(manifest.Segments), Offset: off - current, Size: current,
			Stored: info.Size(), Digest: hex.EncodeToString(seg.Sum(nil)),
		})
		segF = nil
		seg.Reset()
		current = 0
		return nil
	}
	startSegment := func() error {
		f, err := os.OpenFile(filepath.Join(tmp, protocol.OriginalSegmentFile(len(manifest.Segments))), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		z, err := zstd.NewWriter(f, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			f.Close()
			return err
		}
		segF, zw, w = f, z, z
		return nil
	}
	copyBuf := make([]byte, 1<<20)
	for {
		n, rerr := src.Read(copyBuf)
		if n > 0 {
			if segF == nil {
				if err := startSegment(); err != nil {
					return manifest, err
				}
			}
			written := 0
			for written < n {
				room := originalSegmentSize - current
				if room > int64(n-written) {
					room = int64(n - written)
				}
				if segF == nil {
					if err := startSegment(); err != nil {
						return manifest, err
					}
				}
				if _, werr := w.Write(copyBuf[written : written+int(room)]); werr != nil {
					return manifest, werr
				}
				whole.Write(copyBuf[written : written+int(room)])
				seg.Write(copyBuf[written : written+int(room)])
				written += int(room)
				off += room
				current += room
				if current >= originalSegmentSize {
					if err := endSegment(); err != nil {
						return manifest, err
					}
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return manifest, rerr
		}
	}
	if err := endSegment(); err != nil {
		return manifest, err
	}
	if manifest.Size == 0 && off == 0 {
		return manifest, errors.New("empty original")
	}
	manifest.Digest = hex.EncodeToString(whole.Sum(nil))
	manifest.Size = off

	// The manifest joins the staged tree; the rename publishes tree and
	// manifest atomically, so a reader never sees one without the other.
	mb, err := json.Marshal(manifest)
	if err != nil {
		return manifest, err
	}
	if err := os.WriteFile(filepath.Join(tmp, protocol.OriginalManifestName), mb, 0o600); err != nil {
		return manifest, err
	}

	rel := protocol.OriginalRel(manifest.Digest)
	target := filepath.Join(dir, protocol.OriginalsRoot, manifest.Digest)
	// The known-same skip, the pending flag and the rename are one held
	// critical section: acquired once, never nested, released before the
	// caller sends any network.
	reflock, err := os.OpenFile(filepath.Join(dir, ".reflock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return manifest, err
	}
	defer reflock.Close()
	if info, ierr := reflock.Stat(); ierr != nil || !info.Mode().IsRegular() {
		return manifest, errors.New("reflock is not a regular file")
	}
	if err := syscall.Flock(int(reflock.Fd()), syscall.LOCK_EX); err != nil {
		return manifest, err
	}
	if old, err := loadOriginalManifest(target); err == nil {
		if old.Digest == manifest.Digest && old.Size == manifest.Size {
			// Already published under this digest: no rewrite and no
			// fresh flag — the event that covered it stands.
			return old, nil
		}
		return manifest, fmt.Errorf("original directory conflict for %s", manifest.Digest)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return manifest, err
	}
	pdir := filepath.Join(dir, ".pending")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		return manifest, err
	}
	if info, lerr := os.Lstat(pdir); lerr != nil || !info.Mode().IsDir() {
		return manifest, errors.New("pending directory is not a managed directory")
	}
	if err := os.WriteFile(filepath.Join(pdir, protocol.ArtifactPendingName(manifest.Digest, rel, session, evID)), nil, 0o600); err != nil {
		return manifest, err
	}
	if err := os.MkdirAll(filepath.Join(dir, protocol.OriginalsRoot), 0o700); err != nil {
		return manifest, err
	}
	return manifest, os.Rename(tmp, target)
}

// loadOriginalManifest reads one published original's manifest. Only a
// valid manifest counts: a missing file is ErrNotExist, a truncated or
// foreign manifest is a distinct error.
func loadOriginalManifest(dir string) (protocol.OriginalManifest, error) {
	var m protocol.OriginalManifest
	b, err := os.ReadFile(filepath.Join(dir, protocol.OriginalManifestName))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("original manifest is corrupt: %w", err)
	}
	if err := m.Valid(); err != nil {
		return m, err
	}
	return m, nil
}
