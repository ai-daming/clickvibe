package runlog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type ActorLog struct {
	writer Writer
	turn   store.ActorTurn
}

// PrepareActorLog is called once StartActorTurn assigns its public run ID.
// The caller closes the returned log if the transaction rolls back.
func PrepareActorLog(root string, task store.Task, actor store.Actor, turn *store.ActorTurn, prompt string) (*ActorLog, error) {
	if root == "" {
		return nil, nil
	}
	run := store.Run{
		ID: turn.ID, TaskID: turn.TaskID, ActorID: actor.ID, Role: actor.Role, Label: actor.Label,
		Attempt: turn.TurnIndex, ParentRunID: turn.ParentRunID, StartedAt: turn.StartedAt,
	}
	scope, root, dir, err := openRunDir(root, task, run)
	if err != nil {
		return nil, err
	}
	defer scope.Close()
	file, err := openRunFiles(scope, root, dir, &run, prompt)
	if err != nil {
		return nil, err
	}
	turn.LogPath, turn.PromptPath = run.LogPath, run.PromptPath
	return &ActorLog{writer: Writer{Run: run, file: file}, turn: *turn}, nil
}

// ResumeActorLog reopens the raw log of an active persisted turn append-only
// after a daemon restart adopts a still-running actor. The persisted
// turn.LogPath must exactly match the path derived from the task directory
// scope, and the existing file is never truncated. The caller closes the
// returned log.
func ResumeActorLog(root string, task store.Task, actor store.Actor, turn *store.ActorTurn) (*ActorLog, error) {
	if root == "" || turn == nil || turn.Status != store.TurnRunning || turn.LogPath == "" {
		return nil, errors.New("runlog: resume requires an active turn with a log path")
	}
	run := store.Run{
		ID: turn.ID, TaskID: turn.TaskID, ActorID: actor.ID, Role: actor.Role, Label: actor.Label,
		Attempt: turn.TurnIndex, ParentRunID: turn.ParentRunID, StartedAt: turn.StartedAt,
	}
	scope, root, dir, err := openRunDir(root, task, run)
	if err != nil {
		return nil, err
	}
	defer scope.Close()
	logName := filepath.Join(dir, rawLogName(run))
	if turn.LogPath != filepath.Join(root, logName) {
		return nil, fmt.Errorf("runlog: persisted log path %q does not match expected %q", turn.LogPath, filepath.Join(root, logName))
	}
	file, err := scope.OpenFile(logName, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	return &ActorLog{writer: Writer{Run: run, file: file}, turn: *turn}, nil
}

func (l *ActorLog) Trace(ctx context.Context, db *store.Store, entry Entry) error {
	if l == nil {
		return nil
	}
	return l.writer.trace(ctx, entry, func(action string, in, out int, payload any) error {
		return db.RecordActorProgressAt(ctx, l.turn, action, in, out, payload, entry.SourceSeq, entry.SourceIndex)
	}, nil)
}

// TracePrivate keeps the raw trace and advances the shim progress cursor so
// reattach cannot publish the same frame after the recap gate opens.
func (l *ActorLog) TracePrivate(ctx context.Context, db *store.Store, entry Entry) error {
	if l == nil {
		return nil
	}
	return l.writer.trace(ctx, entry, nil, func() error {
		return db.CheckpointActorTrace(ctx, l.turn, entry.TokensIn, entry.TokensOut, entry.SourceSeq, entry.SourceIndex)
	})
}

func (l *ActorLog) Finish(turn store.ActorTurn, sessionID string, changedFiles []string) error {
	if l == nil {
		return nil
	}
	return l.writer.finishLog(store.Run{
		Status: turn.Status, Summary: turn.Summary, SessionID: sessionID, ChangedFiles: changedFiles,
		TokensIn: turn.TokensIn, TokensOut: turn.TokensOut,
	})
}

func (l *ActorLog) Close() error {
	if l == nil {
		return nil
	}
	l.writer.mu.Lock()
	defer l.writer.mu.Unlock()
	if l.writer.closed {
		return nil
	}
	l.writer.closed = true
	return l.writer.file.Close()
}
