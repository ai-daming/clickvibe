package intakeagent

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultCodexModel = "default"
	DefaultTimeout    = 20 * time.Minute
	RoleUser          = "user"
	RoleAssistant     = "assistant"
)

// IssueRef is a read-only deduplication candidate returned by GitHub.
type IssueRef struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	State  string `json:"state,omitempty"`
	Body   string `json:"body,omitempty"`
}

// Discuss starts one native Lead turn. The CLI can read files, request
// materials and search issues repeatedly in that turn.
func Discuss(ctx context.Context, agent Agent, request Request) (Result, error) {
	request.phase = phaseDiscussion
	request.explicitBranch = request.ExplicitBranch
	request.checkRepo = false
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return agent.Intake(ctx, request)
}

func unverifiedClarification(first Result, cause error) Result {
	note := "\n（仓库核对" + verificationOutcome(cause) + "，以上回答尚未经仓库核实。）"
	return Result{
		Reply: strings.TrimSpace(limitRunes(scopeProse(first.Reply), 3500-utf8.RuneCountInString(note)) + note),
	}
}

func limitRunes(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if limit < 1 {
		return ""
	}
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit-1]) + "…"
}

func verificationOutcome(cause error) string {
	switch {
	case errors.Is(cause, context.DeadlineExceeded) || (cause != nil && strings.HasPrefix(cause.Error(), "pi: timeout after ")):
		return "超时未完成"
	case Retryable(cause):
		return "因瞬时读取失败未完成"
	default:
		return "未完成"
	}
}

// ParseTargetBranch recognizes the existing first-line target branch command.
// Only the authenticated requester may apply its result to a session.
func ParseTargetBranch(text string) (branch string, selected, malformed bool) {
	return parseTargetBranch(text)
}

var (
	errTransientGit = errors.New("transient Git fetch failure")
	errPiRateLimit  = errors.New("Pi model provider rate limited (HTTP 429)")
	errPiConnection = errors.New("Pi model provider connection interrupted")
	piRateLimit     = regexp.MustCompile(`(?i)\b(?:HTTP|status(?: code)?)\s*[:=]?\s*429\b|\btoo many requests\b|\brate limit(?:ed| exceeded)\b`)
	piConnection    = regexp.MustCompile(`(?i)\b(?:UND_ERR_SOCKET|ECONNRESET|EAI_AGAIN)\b|\bsocket hang up\b`)
)

// piFailureCause recognizes bounded transport categories without exposing
// the underlying output, which may contain prompt or credential data.
func piFailureCause(stderr string) error {
	switch {
	case piRateLimit.MatchString(stderr):
		return errPiRateLimit
	case piConnection.MatchString(stderr):
		return errPiConnection
	default:
		return nil
	}
}

// Retryable reports only classified read failures. Authorization and the
// distributed write boundary are checked independently by Intake.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var serverFailure *codexProviderServerFailure
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errTransientGit) ||
		errors.Is(err, errPiRateLimit) || errors.Is(err, errPiConnection) ||
		errors.As(err, &serverFailure) || strings.HasPrefix(err.Error(), "pi: timeout after ")
}
