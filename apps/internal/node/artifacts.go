package node

// Local Team artifact confirmation (#640). A dead claim's `<claim>/artifacts`
// tree can hold outputs created before the Team's archiveOutputs pass ran —
// those are the only copy of that evidence. The Team records its issue's
// shared artifact directory once in the claim (a single path fact, not a
// publish manifest); the sweep confirms every local regular file against
// that existing persistent store — same content digest readable online or
// in the Server's verified compressed archive, with no pending flag for the
// digest — before including the workspace in reclamation. Anything missing,
// pending-protected, corrupt or unverifiable keeps the whole claim and is
// shown in the preview with a fixed reason and no eligibility time.

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	// claimArtifactDirFile records the absolute shared issue artifact
	// directory for this claim. It is one path fact, removed with the
	// claim and never read from outside the managed claim directory.
	claimArtifactDirFile = "artifact_dir"
	// artifactDirReadLimit bounds the path fact read.
	artifactDirReadLimit = 4096
)

const (
	claimReasonArtifactsUnconfirmed = "local artifact copies are not confirmed archived"
	claimReasonArtifactsCorrupt     = "local artifact archived copy is corrupt"
)

type artifactCopyStatus int

const (
	artifactCopyNone artifactCopyStatus = iota
	artifactCopyConfirmed
	artifactCopyUnconfirmed
	artifactCopyCorrupt
)

// recordClaimArtifactDir stores the shared issue artifact directory in the
// claim before the Team can create local outputs. An empty path records
// nothing.
func recordClaimArtifactDir(dir, artifactDir string) error {
	if artifactDir == "" {
		return nil
	}
	if !filepath.IsAbs(artifactDir) {
		return errors.New("artifact directory is not absolute")
	}
	value := filepath.Clean(artifactDir)
	return tempwrite.Save(filepath.Join(dir, claimArtifactDirFile), dir, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, value)
		return err
	})
}

// readClaimArtifactDir reads the recorded path only when it is a bounded
// regular file of this user; anything else is an unverifiable record.
func readClaimArtifactDir(dir string) (string, bool, error) {
	path := filepath.Join(dir, claimArtifactDirFile)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	if !fi.Mode().IsRegular() || !owned(fi) || !tempwrite.SameUser(fi) || fi.Size() > artifactDirReadLimit {
		return "", true, errors.New("artifact directory record is not a managed regular file")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", true, err
	}
	defer f.Close()
	cur, err := f.Stat()
	if err != nil || !cur.Mode().IsRegular() || !os.SameFile(fi, cur) {
		return "", true, errors.New("artifact directory record changed")
	}
	raw, err := io.ReadAll(io.LimitReader(f, artifactDirReadLimit+1))
	if err != nil || len(raw) > artifactDirReadLimit {
		return "", true, errors.New("artifact directory record unreadable")
	}
	value := strings.TrimSpace(string(raw))
	if value == "" || !filepath.IsAbs(value) || strings.IndexByte(value, 0) >= 0 {
		return "", true, errors.New("artifact directory record is not an absolute path")
	}
	return filepath.Clean(value), true, nil
}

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
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// sharedDigestMatches checks one shared persistent copy by streaming its
// content and comparing the digest. Online files and the Server's gzip
// archive copies are both accepted; a symlink or special file is corrupt,
// never followed.
func sharedDigestMatches(path, digest string, compressed bool) (bool, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, true, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false, true, errors.New("archived copy is not a regular file")
	}
	h := sha256.New()
	if compressed {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return false, true, err
		}
		if _, err := io.Copy(h, zr); err != nil {
			zr.Close()
			return false, true, err
		}
		if err := zr.Close(); err != nil {
			return false, true, err
		}
	} else if _, err := io.Copy(h, f); err != nil {
		return false, true, err
	}
	return hex.EncodeToString(h.Sum(nil)) == digest, true, nil
}

// sharedArtifactPending reports whether the shared artifact directory
// still carries a pending-protection flag for this digest. A damaged or
// unreadable pending directory conservatively counts as pending.
func sharedArtifactPending(sharedDir, digest string) bool {
	pdir := filepath.Join(sharedDir, ".pending")
	fi, err := os.Lstat(pdir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || !fi.IsDir() {
		return true
	}
	entries, err := os.ReadDir(pdir)
	if err != nil {
		return true
	}
	prefix := digest + "-"
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			return true
		}
	}
	return false
}

// holdSharedArtifactReflock takes the same exclusive reflock the Server's
// artifact GC/compression and the Team's publish hold in the issue's shared
// artifact directory. Holding it across verification and local-copy
// retirement closes the race where GC could move or expire the shared copy
// between the Runner's confirmation and deleting its local copy.
func holdSharedArtifactReflock(sharedDir string) (*os.File, error) {
	info, err := os.Lstat(sharedDir)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("shared artifact directory is not a directory")
		}
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(sharedDir, ".reflock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("reflock is not a regular file")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// confirmClaimArtifacts proves every local artifact file has the same
// content readable from the issue's existing persistent artifact store.
// The persistent store is the shared ArtifactDir recorded in the claim; a
// confirmed online digest file or compressed archive copy with no pending
// flag for that digest is required per file. Any gap keeps the workspace.
func confirmClaimArtifacts(dir string) (status artifactCopyStatus, err error) {
	status, _, err = confirmArtifacts(dir, false, false)
	return status, err
}

// retireClaimArtifacts is the execution-side form used by the sweep: it
// verifies under the shared directory's reflock and then removes the proven
// redundant local artifact files while still holding that lock, so the
// Server GC/compression can never invalidate the decision in between.
func retireClaimArtifacts(dir string) (status artifactCopyStatus, released int64, err error) {
	return confirmArtifacts(dir, true, true)
}

func confirmArtifacts(dir string, lockShared, removeLocal bool) (status artifactCopyStatus, released int64, err error) {
	files, has, unverifiable := localArtifactFiles(dir)
	if !has {
		return artifactCopyNone, 0, nil
	}
	if unverifiable {
		return artifactCopyUnconfirmed, 0, nil
	}
	sharedDir, recorded, rerr := readClaimArtifactDir(dir)
	if rerr != nil || !recorded {
		return artifactCopyUnconfirmed, 0, nil
	}
	if lockShared {
		lock, lerr := holdSharedArtifactReflock(sharedDir)
		if lerr != nil {
			return artifactCopyCorrupt, 0, lerr
		}
		defer lock.Close()
	}
	info, serr := os.Stat(sharedDir)
	if serr != nil || !info.IsDir() {
		return artifactCopyUnconfirmed, 0, nil
	}
	for _, path := range files {
		digest, derr := fileDigest(path)
		if derr != nil {
			return artifactCopyUnconfirmed, 0, derr
		}
		if sharedArtifactPending(sharedDir, digest) {
			return artifactCopyUnconfirmed, 0, nil
		}
		matched, present, merr := sharedDigestMatches(filepath.Join(sharedDir, digest), digest, false)
		if merr != nil {
			return artifactCopyCorrupt, 0, merr
		}
		if !present || !matched {
			if present && !matched {
				return artifactCopyCorrupt, 0, nil
			}
			// The online original may already have been compressed by the
			// Server under the same digest; verify that archive end to end.
			matched, present, merr = sharedDigestMatches(filepath.Join(sharedDir, "archive", digest+".gz"), digest, true)
			if merr != nil || (present && !matched) {
				return artifactCopyCorrupt, 0, merr
			}
			if !present {
				return artifactCopyUnconfirmed, 0, nil
			}
		}
	}
	if removeLocal {
		for _, path := range files {
			fi, serr := os.Lstat(path)
			if serr == nil && fi.Mode().IsRegular() {
				released += fi.Size()
			}
			if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return artifactCopyConfirmed, released, rerr
			}
		}
	}
	return artifactCopyConfirmed, released, nil
}
