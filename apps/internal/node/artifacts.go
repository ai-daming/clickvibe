package node

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	claimReasonArtifactsUnconfirmed = "local artifact copies are not confirmed archived"
	claimReasonArtifactsCorrupt     = "local artifact archived copy is corrupt"
	artifactReceipts                = "artifact-receipts"
)

type artifactCopyStatus int

const (
	artifactCopyNone artifactCopyStatus = iota
	artifactCopyConfirmed
	artifactCopyUnconfirmed
	artifactCopyCorrupt
)

// localArtifactFiles lists every regular file under dir/artifacts. Any
// non-directory, non-regular entry (a symlink, FIFO, socket, device) or a
// read failure makes the tree unverifiable.
func localArtifactFiles(dir string) (files []string, has bool, unverifiable bool) {
	root := filepath.Join(dir, "artifacts")
	fi, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, false
	}
	if err != nil || !fi.IsDir() || !tempwrite.SameUser(fi) {
		return nil, true, true
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		if !info.Mode().IsRegular() || !owned(info) || !tempwrite.SameUser(info) {
			return errors.New("unverifiable local artifact entry")
		}
		files = append(files, path)
		has = true
		return nil
	})
	if err != nil {
		return nil, true, true
	}
	if !has {
		return nil, false, false
	}
	return files, true, false
}

// fileDigest streams one regular file without following a link and returns
// its lowercase SHA-256 digest.
func fileDigest(path string) (string, error) {
	f, _, err := openLocalArtifact(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openLocalArtifact(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, errors.New("artifact is not a regular file")
	}
	return f, fi, nil
}

// A receipt is written only after the Server accepts both the verified
// content and its durable event. Sweep can use it after the lease ended.
func confirmArtifactUpload(dir, digest string) error {
	if !p.ArtifactDigest(digest) {
		return errors.New("invalid artifact receipt digest")
	}
	root := filepath.Join(dir, artifactReceipts)
	if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	return tempwrite.Save(filepath.Join(root, digest), root, 0600, func(io.Writer) error { return nil })
}

func confirmClaimArtifacts(dir string) (artifactCopyStatus, error) {
	files, has, invalid := localArtifactFiles(dir)
	if invalid {
		return artifactCopyUnconfirmed, nil
	}
	if !has {
		return artifactCopyNone, nil
	}
	root := filepath.Join(dir, artifactReceipts)
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return artifactCopyUnconfirmed, err
	}
	for _, path := range files {
		digest, err := fileDigest(path)
		if err != nil {
			return artifactCopyUnconfirmed, err
		}
		fi, err := os.Lstat(filepath.Join(root, digest))
		if errors.Is(err, os.ErrNotExist) {
			return artifactCopyUnconfirmed, nil
		}
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 || !owned(fi) || !tempwrite.SameUser(fi) {
			return artifactCopyCorrupt, err
		}
	}
	return artifactCopyConfirmed, nil
}
