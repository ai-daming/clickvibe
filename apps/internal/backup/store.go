package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	objectsDir   = "objects"
	manifestsDir = "manifests"
	tempDir      = ".tmp"
	digestShardN = 2 // leading hex chars used as shard directory
)

// Store is a content-addressed object store under a destination root.
// Every stored object is named by the lowercase hex sha256 of its bytes;
// the digest is re-verified both after writing and when reusing an
// existing object, so a corrupted or truncated file from an interrupted
// earlier run is never silently trusted.
type Store struct {
	Root string
}

func objectPath(root, digest string) string {
	return filepath.Join(root, objectsDir, digest[:digestShardN], digest)
}

func validDigest(d string) bool {
	if len(d) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(d)
	return err == nil
}

// Put copies src into the store and returns its digest. If an object
// with the same digest already exists and verifies, it is reused and
// written=false. If an existing file under the digest path does not
// verify, it is replaced by a fresh verified copy — corruption is
// repaired from the still-present source, never ignored.
func (s Store) Put(src string) (digest string, written bool, err error) {
	h := sha256.New()
	f, err := os.Open(src)
	if err != nil {
		return "", false, err
	}
	size, err := io.Copy(h, f)
	if err != nil {
		f.Close()
		return "", false, err
	}
	if err := f.Close(); err != nil {
		return "", false, err
	}
	digest = hex.EncodeToString(h.Sum(nil))

	dst := objectPath(s.Root, digest)
	if info, err := os.Stat(dst); err == nil {
		if info.Mode().IsRegular() && info.Size() == size && verifyFile(dst, digest) == nil {
			return digest, false, nil
		}
		// Missing, wrong size or bad content: fall through and rewrite.
	} else if !os.IsNotExist(err) {
		return "", false, err
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", false, err
	}
	tmp, err := os.CreateTemp(filepath.Join(s.Root, tempDir), "obj-*")
	if err != nil {
		return "", false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	if err := copyVerified(tmp, src, digest, size); err != nil {
		tmp.Close()
		return "", false, err
	}
	if err := tmp.Chmod(0o444); err != nil {
		tmp.Close()
		return "", false, err
	}
	if err := tmp.Close(); err != nil {
		return "", false, err
	}
	// renameReplace keeps the swap atomic everywhere and, on Windows,
	// repairs over a corrupt read-only object without deleting it first.
	if err := renameReplace(tmpName, dst); err != nil {
		return "", false, err
	}
	return digest, true, nil
}

// copyVerified streams src into w and re-hashes what was written,
// failing if the bytes did not land intact (disk error, truncation).
func copyVerified(w *os.File, src, digest string, size int64) error {
	if _, err := w.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := w.Truncate(0); err != nil {
		return err
	}
	src2, err := os.Open(src)
	if err != nil {
		return err
	}
	defer src2.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), src2)
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("object write did not verify: %s wrote %d of %d bytes or digest mismatch", src, n, size)
	}
	return nil
}

// verifyFile reports nil only when the file at path exists, is regular
// and hashes to digest.
func verifyFile(path, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("digest mismatch at %s", path)
	}
	return nil
}

// Verify walks the whole store and returns the relative paths (from the
// destination root) of every object whose content does not match its
// digest. A non-empty result means the destination was damaged after
// backup; sources are unaffected and a rerun with intact sources repairs
// the affected objects.
func (s Store) Verify() ([]string, error) {
	base := filepath.Join(s.Root, objectsDir)
	var bad []string
	err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(s.Root, p)
		if err != nil {
			return err
		}
		digest := filepath.Base(rel)
		shard := filepath.Base(filepath.Dir(rel))
		if !validDigest(digest) || shard != digest[:digestShardN] {
			bad = append(bad, rel)
			return nil
		}
		if verifyFile(p, digest) != nil {
			bad = append(bad, rel)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return bad, nil
}
