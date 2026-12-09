package intakeagent

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultPiModel    = "zai/glm-5.3-flash"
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

// Discuss collects or clarifies scope. A Git snapshot is opened only when
// there is a concrete change to check or an explicit branch to verify.
func Discuss(ctx context.Context, agent Agent, request Request) (Result, error) {
	request.phase = phaseDiscussion
	request.explicitBranch = request.ExplicitBranch
	request.checkRepo = request.explicitBranch || hasConcreteChange(request.Turns)
	return agent.Intake(ctx, request)
}

// Summarize builds a draft against a snapshot using the authorization verified
// by the Daemon. The agent never grants authorization itself.
func Summarize(ctx context.Context, agent Agent, request Request, approvalMessageID, duplicateChoice string, duplicateNumber int) (Result, error) {
	request.phase = phaseSummary
	request.explicitBranch = request.ExplicitBranch
	request.checkRepo = true
	request.authority = summaryAuthority{messageID: approvalMessageID, choice: duplicateChoice, issueNumber: duplicateNumber}
	return agent.Intake(ctx, request)
}

// ParseTargetBranch recognizes the existing first-line target branch command.
// Only the authenticated requester may apply its result to a session.
func ParseTargetBranch(text string) (branch string, selected, malformed bool) {
	return parseTargetBranch(text)
}

// ExplicitCancellation recognizes the existing whole-reply cancel commands.
func ExplicitCancellation(text string) bool {
	return explicitCancellation(text)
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
