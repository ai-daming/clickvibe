package api

import (
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type taskActorsResponse struct {
	TaskID  string           `json:"task_id"`
	Actors  []actorResponse  `json:"actors"`
	Mailbox []mailboxMessage `json:"mailbox"`
}

type actorResponse struct {
	ID           string    `json:"id"`
	Role         string    `json:"role"`
	Label        string    `json:"label"`
	Backend      string    `json:"backend"`
	Model        string    `json:"model"`
	State        string    `json:"state"`
	WorktreePath string    `json:"worktree_path"`
	BaseSHA      string    `json:"base_sha"`
	TargetFiles  []string  `json:"target_files"`
	ChangedFiles []string  `json:"changed_files"`
	LastAction   string    `json:"last_action"`
	LastSummary  string    `json:"last_summary"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	ClosedAt     time.Time `json:"closed_at"`
}

type mailboxMessage struct {
	ID          int64     `json:"id"`
	TaskID      string    `json:"task_id"`
	ToActorID   string    `json:"to_actor_id"`
	FromActorID string    `json:"from_actor_id"`
	Kind        string    `json:"kind"`
	Interrupt   bool      `json:"interrupt"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	DeliveredAt time.Time `json:"delivered_at"`
}

func (s *server) handleTaskActors(w http.ResponseWriter, r *http.Request) {
	limit, err := taskMailboxLimit(r.URL.RawQuery)
	if err != nil {
		s.mapError(w, err)
		return
	}

	ctx := r.Context()
	taskID := r.PathValue("id")
	if _, err := s.store.Task(ctx, taskID); err != nil {
		s.mapError(w, err)
		return
	}
	actors, err := s.store.Actors(ctx, taskID)
	if err != nil {
		s.mapError(w, err)
		return
	}
	messages, err := s.store.ListActorMessages(ctx, taskID, limit)
	if err != nil {
		s.mapError(w, err)
		return
	}

	response := taskActorsResponse{
		TaskID: taskID, Actors: make([]actorResponse, 0, len(actors)),
		Mailbox: make([]mailboxMessage, 0, len(messages)),
	}
	for _, actor := range actors {
		response.Actors = append(response.Actors, newActorResponse(actor, s.opts.Token))
	}
	for _, message := range messages {
		response.Mailbox = append(response.Mailbox, mailboxMessage{
			ID: message.ID, TaskID: message.TaskID, ToActorID: message.ToActorID, FromActorID: message.FromActorID,
			Kind: message.Kind, Interrupt: message.Interrupt, Status: message.Status,
			CreatedAt: message.CreatedAt, DeliveredAt: message.DeliveredAt,
		})
	}
	writeJSON(w, http.StatusOK, response)
}

func taskMailboxLimit(rawQuery string) (int, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, ErrInvalid
	}
	values, present := query["mailbox_limit"]
	if !present {
		return 200, nil
	}
	if len(values) != 1 {
		return 0, ErrInvalid
	}
	limit, err := strconv.Atoi(values[0])
	if err != nil || limit < 1 || limit > 1000 {
		return 0, ErrInvalid
	}
	return limit, nil
}

const (
	displayCredentialKey = `(?:[a-z][a-z0-9]*[_-])*(?:api[_ -]?key|token|password|secret|secret[_ -]?access[_ -]?key)`
	// A backslash escapes the next character. Without a closing quote, redact
	// through the end of the field, including a possible trailing backslash.
	displayQuotedValue = `(?:"(?:\\[\s\S]|[^"\\])*(?:"|\\?\z)|'(?:\\[\s\S]|[^'\\])*(?:'|\\?\z))`
	displayCookieLine  = `[^\r\n]*`
	displayCookieFold  = `(?:\r\n|\r|\n)[ \t]+` + displayCookieLine
	// Set-Cookie can include flag attributes between name=value pairs.
	displayNextCookiePair = `;[ \t]*(?:[^;=\s]+[ \t]*;[ \t]*)*[^;=\s]+[ \t]*=`
)

var (
	// Display text can include tool errors or user-provided labels.
	displayURL = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	// A plain cookie header extends through the line and any folded lines. A
	// leading quote can enclose the whole value or be followed by more pairs.
	displayCookieHeaderOrQuotedCredential = regexp.MustCompile(`(?i)\b(?:set-)?cookie[ \t]*:[ \t]*(?:` +
		`[^ \t\r\n"']` + displayCookieLine + `|` +
		displayQuotedValue + `[ \t]*(?:=|` + displayNextCookiePair + `)` + displayCookieLine + `|` +
		`(?:` + displayQuotedValue + `[ \t]*)?` + displayCookieFold +
		`)(?:` + displayCookieFold + `)*|(?:` +
		`["']?\b(?:authorization|cookie)["']?\s*[:=]\s*(?:(?:bearer|basic)\s+)?|` +
		`\bbearer\s+|` +
		`(?:--|["']?\b)` + displayCredentialKey + `["']?\s*[:=]\s*|` +
		`--` + displayCredentialKey + `\s+` +
		`)` + displayQuotedValue)
	displayCredential   = regexp.MustCompile(`(?i)\b(?:(?:authorization|cookie)["']?\s*[:=]\s*["']?(?:bearer\s+|basic\s+)?|bearer\s+|` + displayCredentialKey + `["']?\s*[:=]\s*["']?)[^\s,"';]+|\b(?:sk-|gh[pousr]_|github_pat_)[A-Za-z0-9_-]+`)
	displayAbsolutePath = regexp.MustCompile(`(^|[\s"'=<(:,\x60])(?:[A-Za-z]:[/\\]|/|\\\\)[^\s"'<>\x60]+`)
	windowsVolume       = regexp.MustCompile(`^[A-Za-z]:`)
)

func newActorResponse(actor store.Actor, token string) actorResponse {
	// These values may also be echoed in labels or summaries.
	var replacements []string
	for _, private := range []string{actor.SessionDir, actor.SessionID, token} {
		if private != "" {
			replacements = append(replacements, private, "[REDACTED]")
		}
	}
	redact := strings.NewReplacer(replacements...)
	display := func(value string) string {
		// URL redaction can remove backslashes that determine quote boundaries.
		value = displayCookieHeaderOrQuotedCredential.ReplaceAllString(value, "[REDACTED]")
		value = displayURL.ReplaceAllString(value, "[URL]")
		value = displayCredential.ReplaceAllString(value, "[REDACTED]")
		value = displayAbsolutePath.ReplaceAllString(value, "${1}[PATH]")
		return redact.Replace(value)
	}

	worktree := strings.ReplaceAll(actor.WorktreePath, "\\", "/")
	if !repositoryPath(worktree) {
		worktree = path.Base(worktree)
	}
	if !repositoryPath(worktree) {
		worktree = ""
	}
	return actorResponse{
		ID: actor.ID, Role: actor.Role, Label: display(actor.Label), Backend: display(actor.Backend),
		Model: display(actor.Model), State: actor.State, WorktreePath: display(worktree), BaseSHA: actor.BaseSHA,
		TargetFiles: repositoryFiles(actor.TargetFiles), ChangedFiles: repositoryFiles(actor.ChangedFiles),
		LastAction: display(actor.LastAction), LastSummary: display(actor.LastSummary),
		CreatedAt: actor.CreatedAt, UpdatedAt: actor.UpdatedAt, ClosedAt: actor.ClosedAt,
	}
}

// Keep repository paths in their original form after checking that they are
// relative and contain no traversal segments.
func repositoryFiles(files []string) []string {
	result := make([]string, 0, len(files))
	for _, file := range files {
		if repositoryPath(strings.ReplaceAll(file, "\\", "/")) {
			result = append(result, file)
		}
	}
	return result
}

func repositoryPath(value string) bool {
	return value != "." && fs.ValidPath(value) && !windowsVolume.MatchString(value)
}
