package runlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type Entry struct {
	TS        time.Time `json:"ts"`
	Type      string    `json:"type"`
	Detail    any       `json:"detail,omitempty"`
	TokensIn  int       `json:"tokens_in,omitempty"`
	TokensOut int       `json:"tokens_out,omitempty"`
	Action    string    `json:"-"`
	// AnalysisSummary is explicitly public model commentary or a provider summary.
	AnalysisSummary string `json:"-"`
}

type Writer struct {
	Run          store.Run
	mu           sync.Mutex
	db           *store.Store
	file         *os.File
	closed       bool
	lastProgress time.Time
}

func Open(ctx context.Context, db *store.Store, root string, task store.Task, run store.Run, prompt string) (*Writer, error) {
	scope, localRoot, dir, err := openRunDir(root, task, run)
	if err != nil {
		return nil, err
	}
	defer scope.Close()
	var file *os.File
	created, err := db.StartLoggedRun(ctx, run, func(r *store.Run) error {
		var err error
		file, err = openRunFiles(scope, localRoot, dir, r, prompt)
		return err
	})
	if err != nil {
		// Do not remove locators on transaction failure: a later rolled-back
		// allocation may already have reused the same ID. Reopen overwrites it.
		if file != nil {
			_ = file.Close()
		}
		return nil, err
	}
	return &Writer{db: db, Run: created, file: file}, nil
}

func openRunDir(root string, task store.Task, run store.Run) (*os.Root, string, string, error) {
	if root == "" || task.ID == "" || run.TaskID != task.ID || task.IssueNumber <= 0 {
		return nil, "", "", errors.New("runlog: missing run, log directory, or task identity")
	}
	switch run.Role {
	case "lead", "worker", "reviewer", "merge":
	default:
		return nil, "", "", fmt.Errorf("runlog: invalid role %q", run.Role)
	}
	dir, err := issueLogDir(task)
	if err != nil {
		return nil, "", "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, "", "", err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, "", "", err
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		return nil, "", "", err
	}
	if err := scope.MkdirAll(dir, 0700); err != nil {
		_ = scope.Close()
		return nil, "", "", err
	}
	return scope, root, dir, nil
}

func openRunFiles(scope *os.Root, root, dir string, run *store.Run, prompt string) (*os.File, error) {
	logName := filepath.Join(dir, rawLogName(*run))
	// A matching file may remain from an earlier transaction that allocated
	// this ID and rolled back before completing file preparation.
	file, err := scope.OpenFile(logName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	run.LogPath = filepath.Join(root, logName)
	if prompt != "" {
		promptName := filepath.Join(dir, fmt.Sprintf("run-%d-prompt.md", run.ID))
		if err := scope.WriteFile(promptName, []byte(prompt), 0600); err != nil {
			_ = file.Close()
			return nil, err
		}
		run.PromptPath = filepath.Join(root, promptName)
	}
	return file, nil
}

var repoToken = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func issueLogDir(task store.Task) (string, error) {
	owner, name, ok := strings.Cut(task.Repo, "/")
	if !ok || !repoToken.MatchString(owner) || !repoToken.MatchString(name) || task.IssueNumber <= 0 {
		return "", errors.New("runlog: invalid repository or issue")
	}
	return filepath.Join(strings.ToLower(owner+"__"+name), fmt.Sprintf("issue-%d", task.IssueNumber)), nil
}

func rawLogName(run store.Run) string {
	return fmt.Sprintf("run-%d-%s.ndjson", run.ID, run.Role)
}

func (w *Writer) Trace(ctx context.Context, entry Entry) error {
	return w.trace(ctx, entry, func(action string, in, out int, payload any) error {
		return w.db.RecordRunProgress(ctx, w.Run, action, in, out, payload)
	})
}

func (w *Writer) trace(ctx context.Context, entry Entry, progress func(string, int, int, any) error) error {
	entry = normalize(entry)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("runlog: writer closed")
	}
	if err := w.write(entry); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	// Preserve every native delta on disk without flooding the replay window
	// with token and command output chunks from parallel agents.
	if entry.Type != "thinking" {
		switch entry.Action {
		case "message_update", "content_block_delta", "tool_execution_update", "item.updated":
			if entry.TS.Sub(w.lastProgress) < 250*time.Millisecond {
				return nil
			}
		}
	}
	action := entry.Action
	if action == "" {
		action = entry.Type
	}
	actionLimit := 256
	if entry.Type == "bash" {
		actionLimit = 1024
	}
	if runes := []rune(action); len(runes) > actionLimit {
		action = string(runes[:actionLimit])
	}
	payload := map[string]any{
		"run_id": w.Run.ID, "task_id": w.Run.TaskID, "parent_run_id": w.Run.ParentRunID,
		"role": w.Run.Role, "label": w.Run.Label, "type": entry.Type, "action": action,
		"ts": entry.TS, "elapsed_ms": max(int64(0), entry.TS.Sub(w.Run.StartedAt).Milliseconds()),
		"tokens_in": max(0, entry.TokensIn), "tokens_out": max(0, entry.TokensOut),
	}
	if entry.Type == "thinking" {
		summary := []rune(strings.Join(strings.Fields(entry.AnalysisSummary), " "))
		if len(summary) > 160 {
			summary = append(summary[:159], '…')
		}
		if len(summary) != 0 {
			payload["analysis_summary"] = string(summary)
		}
	}
	if err := progress(action, entry.TokensIn, entry.TokensOut, payload); err != nil {
		return err
	}
	w.lastProgress = entry.TS
	return nil
}

func (w *Writer) Finish(ctx context.Context, updated store.Run) error {
	updated.ID, updated.TaskID = w.Run.ID, w.Run.TaskID
	logErr := w.finishLog(updated)
	if errors.Is(logErr, errClosed) {
		return logErr
	}
	return errors.Join(logErr, w.db.FinishRun(ctx, updated))
}

var errClosed = errors.New("runlog: writer closed")

func (w *Writer) finishLog(updated store.Run) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errClosed
	}
	w.closed = true
	detail := map[string]any{
		"status": updated.Status, "summary": updated.Summary,
		"changed_files": updated.ChangedFiles, "session_id": updated.SessionID,
	}
	resultErr := w.write(normalize(Entry{Type: "result", Detail: detail, TokensIn: updated.TokensIn, TokensOut: updated.TokensOut}))
	fileErr := errors.Join(w.file.Sync(), w.file.Close())
	return errors.Join(resultErr, fileErr)
}

func (w *Writer) write(entry Entry) error {
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	n, err := w.file.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

func normalize(entry Entry) Entry {
	if entry.TS.IsZero() {
		entry.TS = time.Now()
	}
	entry.TS = entry.TS.UTC()
	entry.Type = strings.TrimSpace(entry.Type)
	if entry.Type == "" {
		entry.Type = "message"
	}
	return entry
}
