package team

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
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

// storeOutput streams one output into the issue's archive under its 64-hex
// digest name. The stream goes through the shared tempwrite mechanism: a
// private marked temp directory under the artifacts root — a sibling of the
// hash directory, so the Server's reclaimer never has to descend into
// archives — held by its flock until the write ends, one streaming pass
// computing the digest while copying, and an atomic rename by digest. A
// crash leaves a marked, reclaimable directory; nothing is ever buffered
// whole in memory.
func storeOutput(dir string, src io.Reader) (digest string, err error) {
	// A linked artifacts root is outside the managed archive: refuse
	// before anything is created or staged behind the link.
	if info, lerr := os.Lstat(filepath.Dir(dir)); lerr == nil && !info.Mode().IsDir() {
		return "", fmt.Errorf("archive root is not a managed directory")
	} else if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		return "", lerr
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// A linked hash directory or a hash directory under a linked
	// artifacts root is outside the managed archive: refuse before
	// anything is staged or renamed behind the link.
	if info, lerr := os.Lstat(dir); lerr != nil || !info.Mode().IsDir() {
		return "", fmt.Errorf("archive directory is not a managed directory")
	}
	lock, tmp, err := tw.Create(filepath.Dir(dir), tw.DirPrefix)
	if err != nil {
		return "", err
	}
	defer func() { tw.Note(tw.Finish(lock, tmp)) }()
	payloadPath := filepath.Join(tmp, tw.PayloadName)
	payload, err := os.OpenFile(payloadPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(payload, h), src)
	if err == nil {
		err = payload.Sync()
	}
	if closeErr := payload.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	// The mode given to OpenFile passes through the umask; the chmod pins
	// the archive permissions exactly.
	if err := os.Chmod(payloadPath, 0o600); err != nil {
		return "", err
	}
	digest = fmt.Sprintf("%x", h.Sum(nil))
	return digest, os.Rename(payloadPath, filepath.Join(dir, digest))
}
