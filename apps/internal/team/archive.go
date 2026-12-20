package team

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Only files deliberately put in the member's shared output directory leave
// the worktree. Keep immutable content with the Server's issue archive, so a
// log reference survives another turn overwriting an output or Team cleanup.
//
// It runs in the member's own goroutine while a Reviewer session may be
// resolving archived objects through the MCP endpoint on another one, so
// the m.archived map is read and written under t.mu — the same lock the
// read side holds. All IO stays outside the critical section.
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
		t.mu.Lock()
		archived := m.archived[name] == digest
		t.mu.Unlock()
		if archived {
			return nil
		}
		if err := t.logMemberEvent(ctx, m, protocol.Event{Kind: "artifact", To: digest, Text: filepath.ToSlash(name)}); err != nil {
			return err
		}
		t.mu.Lock()
		if m.archived == nil {
			m.archived = make(map[string]string)
		}
		m.archived[name] = digest
		t.mu.Unlock()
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
