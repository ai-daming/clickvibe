package team

import (
	"context"
	"errors"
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
	src := filepath.Join(t.dir, "artifacts", m.id)
	if _, err := os.Lstat(src); os.IsNotExist(err) {
		return nil
	}
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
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
		ev := t.memberEvent(m, protocol.Event{Kind: "artifact", Text: filepath.ToSlash(name)})
		digest, err := t.publishArtifact(ctx, ev, in, known)
		in.Close()
		if err != nil {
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
	if err != nil {
		return errors.New(protocol.ExecutionDiagnosticText(err.Error(), t.dir, t.job.Claim))
	}
	return nil
}

func (t *team) publishArtifact(ctx context.Context, ev protocol.Event, src io.Reader, known string) (string, error) {
	sink, ok := t.sink.(protocol.ArtifactSink)
	if !ok {
		return "", errors.New("execution artifact transport unavailable")
	}
	return sink.ArchiveArtifact(ctx, t.stampEvent(ev), src, known)
}
