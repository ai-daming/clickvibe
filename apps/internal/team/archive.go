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
	"syscall"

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
		t.mu.Lock()
		known := m.archived[name]
		t.mu.Unlock()
		// The publish's identity is allocated before any IO: the pending
		// flag the store sets and the artifact event it will log carry the
		// same pre-allocated ID, so the Server can only lift the flag with
		// the durable archive of exactly this publish.
		evID := t.newEventID()
		digest, err := storeOutput(dir, name, in, known, t.session, evID)
		in.Close()
		if err != nil {
			return err
		}
		t.mu.Lock()
		archived := m.archived[name] == digest
		t.mu.Unlock()
		// The same path republished with the same digest needs no second
		// log — storeOutput published no fresh pending flag for it either.
		if archived {
			return nil
		}
		if err := t.logMemberEvent(ctx, m, protocol.Event{Kind: "artifact", ID: evID, To: digest, Text: filepath.ToSlash(name)}); err != nil {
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
// computing the digest while copying, and an atomic rename by digest.
// The whole tail of the publish — the known-same skip, the pending flag
// bound to this publish's identity (digest, path, session marker and the
// pre-allocated event ID) and the rename — holds the directory's shared
// reflock once, without nesting, so the Server's reference re-check never
// sees a half-protected rename; the flag's protection is handed to the
// Server, which lifts it only once it durably archives the artifact event
// that names exactly this digest, path, session and event ID. A crash
// between rename and log leaves a marked, reclaimable temp directory;
// nothing is ever buffered whole in memory.
func storeOutput(dir, rel string, src io.Reader, known, session, evID string) (digest string, err error) {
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
	// The known-same skip, the pending flag and the rename are one held
	// critical section: acquired once, never nested, released before the
	// caller sends any network.
	// The lock file itself is never followed through a link: a planted
	// symlink or FIFO refuses the publish instead of being taken over.
	reflock, err := os.OpenFile(filepath.Join(dir, ".reflock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return "", err
	}
	defer reflock.Close()
	if info, ierr := reflock.Stat(); ierr != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("reflock is not a regular file")
	}
	if err := syscall.Flock(int(reflock.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	if digest == known {
		// Already published and logged under this path: no rewrite and no
		// fresh flag — the event that covered it stands.
		return digest, nil
	}
	// The pending flag is set and the payload renamed under the same held
	// reflock; the flag's protection is independent of who wrote it and
	// bound to this publish's identity. The pending directory is verified
	// as a real directory — never created or written behind a link.
	pdir := filepath.Join(dir, ".pending")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		return "", err
	}
	if info, lerr := os.Lstat(pdir); lerr != nil || !info.Mode().IsDir() {
		return "", fmt.Errorf("pending directory is not a managed directory")
	}
	if err := os.WriteFile(filepath.Join(pdir, protocol.ArtifactPendingName(digest, rel, session, evID)), nil, 0o600); err != nil {
		return "", err
	}
	return digest, os.Rename(payloadPath, filepath.Join(dir, digest))
}
