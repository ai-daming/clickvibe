package team

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Only files deliberately put in the member's shared output directory leave
// the worktree. Keep immutable content with the Server's issue archive, so a
// log reference survives another turn overwriting an output or Team cleanup.
func (t *team) archiveOutputs(ctx context.Context, m *member) error {
	dir := t.job.ArtifactDir
	if dir == "" {
		return nil
	}
	src := filepath.Join(t.dir, "artifacts", m.id)
	if _, err := os.Lstat(src); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("expected regular output file: %s", entry.Name())
		}
		name, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		in, err := openArtifact(t.dir, m.id, name)
		if err != nil {
			return err
		}
		defer in.Close()
		digest, err := storeOutput(dir, in)
		if err != nil {
			return err
		}
		if m.archived[name] == digest {
			return nil
		}
		if err := t.logf(ctx, m.id, m.role, "artifact", digest, filepath.ToSlash(name)); err != nil {
			return err
		}
		if m.archived == nil {
			m.archived = make(map[string]string)
		}
		m.archived[name] = digest
		return nil
	})
}

func storeOutput(dir string, src io.Reader) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".artifact-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), src)
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))
	return digest, os.Rename(f.Name(), filepath.Join(dir, digest))
}
