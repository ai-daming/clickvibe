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
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"mvdan.cc/sh/v3/syntax"
)

type Entry struct {
	TS        time.Time `json:"ts"`
	Type      string    `json:"type"`
	Detail    any       `json:"detail,omitempty"`
	TokensIn  int       `json:"tokens_in,omitempty"`
	TokensOut int       `json:"tokens_out,omitempty"`
	Action    string    `json:"-"`
	// WorkDir carries the actor's real worktree root for the shared display
	// projection of proven actor-local absolute paths. It is context for the
	// public action only and is never serialized into the raw log.
	WorkDir string `json:"-"`
	// AnalysisSummary is explicitly public model commentary or a provider summary.
	AnalysisSummary string `json:"-"`
	// SourceSeq/SourceIndex carry the shim journal sequence of the frame that
	// produced the entry. A non-zero SourceSeq identifies a framed record
	// within this run or actor turn.
	SourceSeq   uint64 `json:"source_seq,omitempty"`
	SourceIndex uint32 `json:"source_index,omitempty"`
}

type Writer struct {
	Run          store.Run
	mu           sync.Mutex
	db           *store.Store
	file         *os.File
	closed       bool
	framed       map[frameIdentity]struct{}
	partialWrite error
	lastProgress time.Time
	// lastStreamProgress throttles high-frequency Codex stream deltas on
	// their own cadence, independent of semantic progress activity.
	lastStreamProgress time.Time
	// maxTokensIn/maxTokensOut cache the cumulative usage maxima; a delta
	// carrying increased usage is never suppressed.
	maxTokensIn, maxTokensOut int
}

type traceObserverKey struct{}

// TraceTiming reports the separately measured raw-file and SQLite progress
// write durations for a single traced entry. Durations are only measured
// when a trace observer is attached.
type TraceTiming struct {
	RawWrite               time.Duration
	ProgressWrite          time.Duration
	RawWriteAttempted      bool
	ProgressWriteAttempted bool
}

// WithTraceObserver attaches a timing observer to ctx. The observer is
// invoked exactly once per traced entry, after the writer's lock is
// released, with no additional side effects.
func WithTraceObserver(ctx context.Context, observe func(TraceTiming)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, traceObserverKey{}, observe)
}

func traceObserver(ctx context.Context) func(TraceTiming) {
	if observe, ok := ctx.Value(traceObserverKey{}).(func(TraceTiming)); ok {
		return observe
	}
	return nil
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
	if entry.SourceSeq != 0 {
		return w.trace(ctx, entry, func(action string, in, out int, payload any) error {
			return w.db.RecordRunProgressAt(ctx, w.Run, action, in, out, payload, entry.SourceSeq, entry.SourceIndex)
		}, nil)
	}
	return w.trace(ctx, entry, func(action string, in, out int, payload any) error {
		return w.db.RecordRunProgress(ctx, w.Run, action, in, out, payload)
	}, nil)
}

func (w *Writer) trace(ctx context.Context, entry Entry, progress func(string, int, int, any) error, checkpoint func() error) error {
	entry = normalize(entry)
	// The observer defer is registered before the mutex is acquired so Go's
	// LIFO defer order releases the lock before invoking the observer.
	observe := traceObserver(ctx)
	var timing TraceTiming
	if observe != nil {
		defer func() { observe(timing) }()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("runlog: writer closed")
	}
	identity := frameIdentity{Seq: entry.SourceSeq, Index: entry.SourceIndex}
	_, recorded := w.framed[identity]
	if !recorded {
		timing.RawWriteAttempted = true
		var start time.Time
		if observe != nil {
			start = time.Now()
		}
		err := w.write(entry)
		if observe != nil {
			timing.RawWrite = time.Since(start)
		}
		if err != nil {
			return err
		}
		if identity.Seq != 0 {
			if w.framed == nil {
				w.framed = make(map[frameIdentity]struct{})
			}
			w.framed[identity] = struct{}{}
		}
	}
	// The file can be ahead of SQLite if the last owner stopped after
	// appending. Replay must still reach the store's own cursor.
	if ctx.Err() != nil {
		return nil
	}
	if checkpoint != nil {
		timing.ProgressWriteAttempted = true
		var start time.Time
		if observe != nil {
			start = time.Now()
		}
		err := checkpoint()
		if observe != nil {
			timing.ProgressWrite = time.Since(start)
		}
		return err
	}
	// Throttle new native deltas. Already logged frames can have a missing
	// SQLite checkpoint, so let the store decide whether to publish them.
	// Private checkpoints, usage growth over the cached cumulative maxima,
	// and semantic events are never suppressed. Codex stream deltas keep
	// their own cadence, so the first delta publishes even when it follows
	// normal semantic activity immediately.
	var last *time.Time
	if !recorded && entry.Type != "thinking" {
		switch entry.Action {
		case "message_update", "content_block_delta", "tool_execution_update", "item.updated":
			// Legacy actions keep the original interval-only check unchanged.
			if entry.TS.Sub(w.lastProgress) < 250*time.Millisecond {
				return nil
			}
			last = &w.lastProgress
		case "item/agentMessage/delta", "item/reasoning/summaryTextDelta",
			"item/commandExecution/outputDelta", "item/fileChange/outputDelta":
			// New Codex delta actions add the cached usage-increase bypass.
			if entry.TS.Sub(w.lastStreamProgress) < 250*time.Millisecond &&
				entry.TokensIn <= w.maxTokensIn && entry.TokensOut <= w.maxTokensOut {
				return nil
			}
			last = &w.lastStreamProgress
		}
	}
	// The event and stored last_action share the same sanitized action.
	action := publicAction(entry)
	timing.ProgressWriteAttempted = true
	var start time.Time
	if observe != nil {
		start = time.Now()
	}
	err := progress(action, entry.TokensIn, entry.TokensOut, progressPayload(w.Run, entry, action))
	if observe != nil {
		timing.ProgressWrite = time.Since(start)
	}
	if err != nil {
		return err
	}
	if entry.TokensIn > w.maxTokensIn {
		w.maxTokensIn = entry.TokensIn
	}
	if entry.TokensOut > w.maxTokensOut {
		w.maxTokensOut = entry.TokensOut
	}
	w.lastProgress = entry.TS
	if last == &w.lastStreamProgress {
		w.lastStreamProgress = entry.TS
	}
	return nil
}

func progressPayload(run store.Run, entry Entry, action string) map[string]any {
	payload := map[string]any{
		"run_id": run.ID, "task_id": run.TaskID, "parent_run_id": run.ParentRunID,
		"role": run.Role, "label": run.Label, "type": entry.Type, "action": action,
		"ts": entry.TS, "elapsed_ms": max(int64(0), entry.TS.Sub(run.StartedAt).Milliseconds()),
		"tokens_in": max(0, entry.TokensIn), "tokens_out": max(0, entry.TokensOut),
	}
	if entry.Type == "bash" && action == entry.Type {
		if kind := progressCommandKind(entry.Action); kind != "" {
			payload["command_kind"] = kind
		}
	}
	// Actor-backed runs (normal and resumed logging alike) enrich progress
	// with the actor identity and its turn attempt. Legacy runs keep the
	// bare payload: their attempt encodes review rounds, not actor turns.
	if run.ActorID != "" {
		payload["actor_id"] = run.ActorID
		payload["attempt"] = run.Attempt
	}
	if entry.Type == "thinking" {
		if summary := publicSummary(entry.AnalysisSummary); summary != "" {
			payload["analysis_summary"] = summary
		}
	}
	return payload
}

// MaxReplyRecapBytes bounds the full input before credential redaction.
const MaxReplyRecapBytes = 4096

// PublicReplyRecap validates the full input and renders the public text.
func PublicReplyRecap(message string) string {
	if len(message) > MaxReplyRecapBytes || !utf8.ValidString(message) {
		return ""
	}
	// Recheck after folding controls that can obscure a credential separator.
	return publicSummary(sanitizePublic(message))
}

func publicSummary(message string) string {
	runes := []rune(sanitizePublic(message))
	if len(runes) > 160 {
		runes = append(runes[:159], '…')
	}
	return string(runes)
}

// PromptHasPrefix recovers explicit recap eligibility on adoption from the
// daemon's saved turn prompt. A missing prompt only disables optional progress.
func (l *ActorLog) PromptHasPrefix(root, prefix string) bool {
	if l == nil {
		return false
	}
	file, err := openWithin(root, l.turn.PromptPath)
	if err != nil {
		return false
	}
	defer file.Close()
	data := make([]byte, len(prefix))
	_, err = io.ReadFull(file, data)
	return err == nil && string(data) == prefix
}

var (
	ErrReplyRecapClaim       = errors.New("reply recap publication failed: turn claim")
	ErrReplyRecapPersistence = errors.New("reply recap publication failed: progress persistence")
)

// RecordReplyRecap emits the existing public progress shape. The marker is
// kept with the private run logs and contains no recap data. Claim before
// publication so an uncertain local outcome cannot emit twice on adoption.
func (l *ActorLog) RecordReplyRecap(ctx context.Context, db *store.Store, summary string) error {
	if l == nil {
		return ErrReplyRecapClaim
	}
	first, err := l.claimReplyRecap()
	if err != nil {
		return ErrReplyRecapClaim
	}
	entry := normalize(Entry{Type: "thinking", Action: "reply_recap", AnalysisSummary: summary})
	action := publicAction(entry)
	if err := db.RecordReplyRecap(ctx, l.turn, action, progressPayload(l.writer.Run, entry, action), first); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return errors.New("reply recap is unavailable for this turn")
		}
		return ErrReplyRecapPersistence
	}
	return nil
}

const replyRecapMarkerSuffix = ".reply-recap"

func (l *ActorLog) claimReplyRecap() (bool, error) {
	marker, err := os.OpenFile(l.turn.LogPath+replyRecapMarkerSuffix, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := marker.Close(); err != nil {
		return false, err
	}
	dir, err := os.Open(filepath.Dir(l.turn.LogPath))
	if err != nil {
		return false, err
	}
	defer dir.Close()
	return true, dir.Sync()
}

// ReplyRecapClaimed recovers a publication attempt, including one whose
// SQLite transaction did not commit. An unreadable claim is also uncertain.
func (l *ActorLog) ReplyRecapClaimed() bool {
	_, err := os.Lstat(l.turn.LogPath + replyRecapMarkerSuffix)
	return !errors.Is(err, os.ErrNotExist)
}

// ClearReplyRecapMarker drops the empty claim after the turn is durably
// finished. A cleanup failure cannot affect the completed Lead verdict.
func (l *ActorLog) ClearReplyRecapMarker() {
	if l != nil {
		_ = os.Remove(l.turn.LogPath + replyRecapMarkerSuffix)
	}
}

func (w *Writer) Finish(ctx context.Context, updated store.Run) error {
	updated.ID, updated.TaskID = w.Run.ID, w.Run.TaskID
	logErr := w.finishLog(updated)
	if errors.Is(logErr, errClosed) {
		return logErr
	}
	return errors.Join(logErr, w.db.FinishRun(ctx, updated))
}

// Reopen reattaches to an already-started run: the same NDJSON file is
// reopened in append mode, no new run row or prompt file is created, and no
// complete record is removed. It fails closed unless the run exists in the
// store under the same task (indexed scope) and its recorded log path is the
// expected regular file at absRoot/issueLogDir(task)/rawLogName(run) — the
// same path Open computes. The file must be regular, and os.OpenRoot
// confines directory traversal to the log root.
func Reopen(ctx context.Context, db *store.Store, root string, run store.Run) (*Writer, error) {
	if root == "" || run.ID <= 0 || run.TaskID == "" {
		return nil, errors.New("runlog: reopen requires a run identity")
	}
	stored, err := db.Run(ctx, run.TaskID, run.ID)
	if err != nil {
		return nil, fmt.Errorf("runlog: reopen run %d: %w", run.ID, err)
	}
	if stored.Role != run.Role || stored.Status != run.Status {
		return nil, fmt.Errorf("runlog: run %d changed identity since reopen request", run.ID)
	}
	// Only an unfinished run may be reopened for appending.
	if stored.Status != "starting" && stored.Status != "running" {
		return nil, fmt.Errorf("runlog: run %d is already %s", run.ID, stored.Status)
	}
	task, err := db.Task(ctx, run.TaskID)
	if err != nil {
		return nil, fmt.Errorf("runlog: reopen run %d task: %w", run.ID, err)
	}
	dir, err := issueLogDir(task)
	if err != nil {
		return nil, fmt.Errorf("runlog: reopen run %d: %w", run.ID, err)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	rel := filepath.Join(dir, rawLogName(stored))
	expected := filepath.Join(absRoot, rel)
	if stored.LogPath == "" || filepath.Clean(stored.LogPath) != filepath.Clean(expected) {
		return nil, fmt.Errorf("runlog: run %d log path %q escapes the log root or was renamed", run.ID, stored.LogPath)
	}
	scope, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, err
	}
	defer scope.Close()
	file, framed, err := openRecoveredLog(ctx, scope, rel)
	if err != nil {
		return nil, err
	}
	return &Writer{db: db, Run: stored, file: file, framed: framed}, nil
}

// Close syncs and closes the log file without finishing the run in the
// store; a resumed owner keeps appending through Reopen.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errClosed
	}
	w.closed = true
	return errors.Join(w.file.Sync(), w.file.Close())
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
	if w.partialWrite != nil {
		return w.partialWrite
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	n, err := w.file.Write(data)
	if n != len(data) && err == nil {
		err = io.ErrShortWrite
	}
	if n > 0 && n < len(data) {
		// Stop appending until reopen can remove the incomplete suffix.
		w.partialWrite = err
	}
	return err
}

func sanitizePublic(text string) string {
	fields := strings.FieldsFunc(github.RedactDiagnostic(text), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
	return strings.Join(fields, " ")
}

func publicAction(entry Entry) string {
	if entry.Type == "bash" {
		const limit = 1024
		// Bridge interprets shell syntax in this action. Folding a line break
		// or clipping a suffix can turn a script into a different command.
		if utf8.RuneCountInString(entry.Action) >= limit || strings.ContainsFunc(entry.Action, func(r rune) bool {
			return r != ' ' && r != '\t' && (unicode.IsSpace(r) || unicode.IsControl(r))
		}) {
			return entry.Type
		}
		action := github.RedactDiagnostic(entry.Action)
		// Project proven actor-local worktree paths only after credential
		// redaction, so no rewrite can hide a value from the redaction pass.
		// The raw action stays in the NDJSON detail; only the display changes.
		if entry.WorkDir != "" {
			action = ProjectWorktreePaths(action, entry.WorkDir)
		}
		if strings.TrimSpace(action) == "" || utf8.RuneCountInString(action) >= limit {
			return entry.Type
		}
		return action
	}
	action := sanitizePublic(entry.Action)
	if action == "" {
		return entry.Type
	}
	// A folded file target must remain a local workspace-relative path.
	if class, target, ok := strings.Cut(action, " "); ok && (class == "file_read" || class == "file_edit") && !filepath.IsLocal(target) {
		return class
	}
	if runes := []rune(action); len(runes) > 256 {
		return string(runes[:256])
	}
	return action
}

const maxCommandKindScriptBytes = 64 << 10

var commandWorkspaceValue = regexp.MustCompile(`^[A-Za-z0-9@/._+~-]+$`)

func progressCommandKind(action string) string {
	script, ok := strings.CutPrefix(action, "bash ")
	if !ok || len(script) > maxCommandKindScriptBytes {
		return ""
	}
	return scriptCommandKind(script, true)
}

// Parse the bounded script for shell token boundaries, then classify only its
// leading call. Only an explicit shell -c operand can be parsed as a script.
func scriptCommandKind(script string, unwrap bool) string {
	script = strings.TrimLeft(script, " \t")
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil || len(file.Stmts) == 0 || file.Stmts[0].Pos().Offset() != 0 {
		return ""
	}
	first := file.Stmts[0]
	head := first
	for {
		if len(head.Redirs) != 0 || head.Negated || head.Background {
			return ""
		}
		binary, ok := head.Cmd.(*syntax.BinaryCmd)
		if !ok {
			break
		}
		head = binary.X
	}
	call, ok := head.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || len(call.Assigns) != 0 {
		return ""
	}
	args := call.Args[1:]
	switch call.Args[0].Lit() {
	case "bash", "sh", "zsh", "/bin/bash", "/bin/sh", "/bin/zsh", "/usr/bin/bash", "/usr/bin/sh", "/usr/bin/zsh":
		// mvdan treats CR as whitespace and discards NUL. Avoid unwrapping
		// when the AST may have lost bytes from the command or its operand.
		if unwrap && head == first && len(file.Stmts) == 1 && !strings.ContainsAny(script, "\r\x00") {
			if operand := literalShellOperand(args); operand != "" {
				return scriptCommandKind(operand, false)
			}
		}
	case "go":
		if len(args) != 0 {
			switch command := args[0].Lit(); command {
			case "test", "build", "install":
				return command
			}
		}
	case "npm", "pnpm", "yarn", "bun":
		return packageCommandKind(args)
	case "git":
		if len(args) > 0 && args[0].Lit() == "--no-pager" {
			args = args[1:]
		}
		if len(args) != 0 {
			switch args[0].Lit() {
			case "status", "diff", "log", "show":
				return "git"
			}
		}
	case "pytest", "vitest":
		return "test"
	}
	return ""
}

func literalShellOperand(args []*syntax.Word) string {
	if len(args) == 3 && (args[0].Lit() == "-l" || args[0].Lit() == "--login") && args[1].Lit() == "-c" {
		args = args[1:]
	}
	if len(args) != 2 {
		return ""
	}
	switch args[0].Lit() {
	case "-c", "-lc", "-cl":
	default:
		return ""
	}
	// Concatenate only parts that can be decoded by quote removal alone.
	var operand strings.Builder
	for _, part := range args[1].Parts {
		switch part := part.(type) {
		case *syntax.SglQuoted:
			if part.Dollar {
				return ""
			}
			operand.WriteString(part.Value)
		case *syntax.DblQuoted:
			if part.Dollar {
				return ""
			}
			for _, child := range part.Parts {
				literal, ok := child.(*syntax.Lit)
				if !ok || !appendShellLiteral(&operand, literal.Value, true) {
					return ""
				}
			}
		case *syntax.Lit:
			if !appendShellLiteral(&operand, part.Value, false) {
				return ""
			}
		default:
			return ""
		}
	}
	return operand.String()
}

// mvdan retains escapes in Lit values. Reject unescaped expansion syntax
// that can also appear in a Lit, including a dollar before a continuation
// that Bash can join with the following parameter name.
func appendShellLiteral(operand *strings.Builder, value string, doubleQuoted bool) bool {
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '\\' {
			i++
			if i == len(value) {
				return false
			}
			b = value[i]
			if b == '\n' {
				continue
			}
			if doubleQuoted && !strings.ContainsRune("\\$`\"", rune(b)) {
				operand.WriteByte('\\')
			}
		} else if b == '$' || (!doubleQuoted && strings.ContainsRune("*?[]{}~", rune(b))) {
			return false
		}
		operand.WriteByte(b)
	}
	return true
}

func packageCommandKind(args []*syntax.Word) string {
	for len(args) > 0 {
		flag, value, inline := strings.Cut(args[0].Lit(), "=")
		if flag != "--dir" && flag != "--prefix" {
			break
		}
		args = args[1:]
		if !inline && len(args) > 0 {
			value, args = args[0].Lit(), args[1:]
		}
		if strings.HasPrefix(value, "-") || !commandWorkspaceValue.MatchString(value) {
			return ""
		}
	}
	if len(args) > 0 && args[0].Lit() == "run" {
		args = args[1:]
	}
	if len(args) == 0 {
		return ""
	}
	switch command := args[0].Lit(); command {
	case "ci":
		return "install"
	case "test", "build", "install":
		return command
	}
	return ""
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
