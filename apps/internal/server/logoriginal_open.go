package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// removeOnClose removes a staged temporary file when the export bundle
// closes its verified original stream.
type removeOnClose struct {
	*os.File
	name string
}

func (r *removeOnClose) Close() error {
	err := r.File.Close()
	if rm := os.Remove(r.name); err == nil && rm != nil && !os.IsNotExist(rm) {
		err = rm
	}
	return err
}

// OpenLogOriginal stages the exact verified bytes of one published
// artifact or streamed original for an export bundle. It uses the same
// managed paths and digest checks as the download route and fails before
// the caller writes any response bytes when the content is missing,
// expired or corrupt.
func (s *Server) OpenLogOriginal(ctx context.Context, ref p.LogOriginalRef) (p.LogOriginalStream, error) {
	if err := ctx.Err(); err != nil {
		return p.LogOriginalStream{}, err
	}
	if ref.Project == "" || ref.Issue == "" {
		return p.LogOriginalStream{}, errors.New("读取原件需要 project 与 issue 范围")
	}
	if _, ok := s.projects[ref.Project]; !ok {
		return p.LogOriginalStream{}, fmt.Errorf("%w: original not found", os.ErrNotExist)
	}
	digest := ref.Digest
	if digest == "" && ref.ID != "" {
		loc, err := s.LocateLogOriginal(ctx, ref)
		if err != nil {
			return p.LogOriginalStream{}, err
		}
		if isPublishedKind(loc.Event.Kind) && artifactDigest(loc.Event.To) {
			digest = loc.Event.To
			ref.Kind, ref.Path = loc.Event.Kind, loc.Event.Text
		} else {
			// A plain event original: return its authoritative body bytes.
			body := []byte(loc.Event.Text)
			ref.Digest = ""
			return p.LogOriginalStream{Ref: ref, Size: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body))}, nil
		}
	}
	if digest == "" || !artifactDigest(digest) {
		return p.LogOriginalStream{}, errors.New("digest 需要小写 64 位十六进制")
	}
	ref.Digest = digest
	adir := s.artifactDir(ref.Project, ref.Issue)
	// #1194: the same read boundary the download answers through. A
	// caller that cannot read the original's bytes gets the not-found
	// error its callers already map, with the private denial marked so a
	// bundle can omit the entry instead of failing whole; an unreadable
	// manifest fails closed.
	if !s.originalReadable(ctx, adir, digest) {
		return p.LogOriginalStream{}, fmt.Errorf("%w: %w: original not found", os.ErrNotExist, p.ErrOriginalPrivate)
	}
	// 1) Streamed original with manifest/segments.
	if info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest)); err == nil {
		if !info.IsDir() {
			return p.LogOriginalStream{}, fmt.Errorf("%w: original path is not a managed directory", os.ErrNotExist)
		}
		m, err := openOriginalManifest(adir, digest)
		if err != nil {
			return p.LogOriginalStream{}, err
		}
		tmp, err := s.verifyAndStageOriginal(adir, m)
		if err != nil {
			return p.LogOriginalStream{}, err
		}
		name := tmp.Name()
		return p.LogOriginalStream{Ref: ref, Size: m.Size, Body: &removeOnClose{File: tmp, name: name}}, nil
	} else if err != nil && !os.IsNotExist(err) {
		return p.LogOriginalStream{}, err
	}
	// 2) Single-file artifact, online or compressed.
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "logexport-*")
	if err != nil {
		return p.LogOriginalStream{}, err
	}
	name := tmp.Name()
	cleanup := func() {
		tmp.Close()
		_ = os.Remove(name)
	}
	if f, _, err := openRegularNoFollow(filepath.Join(adir, digest)); err == nil {
		h := sha256.New()
		_, cpErr := io.Copy(io.MultiWriter(tmp, h), f)
		f.Close()
		if cpErr != nil {
			cleanup()
			return p.LogOriginalStream{}, cpErr
		}
		if hex.EncodeToString(h.Sum(nil)) != digest {
			cleanup()
			return p.LogOriginalStream{}, errors.New("artifact content does not match its digest")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// Try the verified compressed artifact.
		gzPath := filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)
		if info, gerr := os.Lstat(gzPath); gerr == nil && info.Mode().IsRegular() && managedSubdir(adir, artifactArchive) {
			if err := decompressArtifact(adir, digest, tmp); err != nil {
				cleanup()
				return p.LogOriginalStream{}, err
			}
		} else if gerr != nil && !os.IsNotExist(gerr) {
			cleanup()
			return p.LogOriginalStream{}, gerr
		} else if _, ok, terr := artifactExpiredTombstone(adir, digest); terr != nil {
			cleanup()
			return p.LogOriginalStream{}, terr
		} else if ok {
			cleanup()
			return p.LogOriginalStream{}, fmt.Errorf("%w: artifact expired", os.ErrNotExist)
		} else {
			cleanup()
			return p.LogOriginalStream{}, fmt.Errorf("%w: original not found", os.ErrNotExist)
		}
	} else {
		cleanup()
		return p.LogOriginalStream{}, err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return p.LogOriginalStream{}, err
	}
	info, err := tmp.Stat()
	if err != nil {
		cleanup()
		return p.LogOriginalStream{}, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return p.LogOriginalStream{}, err
	}
	return p.LogOriginalStream{Ref: ref, Size: info.Size(), Body: &removeOnClose{File: tmp, name: name}}, nil
}
