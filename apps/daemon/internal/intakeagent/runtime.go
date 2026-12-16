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

// Discuss collects or clarifies scope. The first round never opens a Git
// snapshot; when the model asks for a read via Result.Investigate, a second
// read-only round runs against a snapshot. The second round is the only repo
// read: a failure there, or another investigate request, degrades to the
// first round's plain answer with a static sanitized note; caller
// cancellation propagates unchanged.
func Discuss(ctx context.Context, agent Agent, request Request) (Result, error) {
	request.phase = phaseDiscussion
	request.explicitBranch = request.ExplicitBranch
	request.checkRepo = false
	result, err := agent.Intake(ctx, request)
	if err == nil && result.SearchIssues {
		if request.LoadOpenIssues == nil {
			return Result{}, errors.New("issue search unavailable")
		}
		issues, lookupErr := request.LoadOpenIssues(ctx)
		if lookupErr != nil {
			return Result{}, lookupErr
		}
		request.LoadOpenIssues = nil
		request.issueCandidates = append([]IssueRef{}, issues...)
		result, err = agent.Intake(ctx, request)
	}
	if err != nil || !result.Investigate {
		return result, err
	}
	clarified := result
	request.LoadOpenIssues = nil
	request.checkRepo = true
	result, err = agent.Intake(ctx, request)
	if err == nil && !result.Investigate && usableDiscussion(result) {
		return result, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Result{}, ctxErr
	}
	return unverifiedClarification(clarified, err), nil
}

func unverifiedClarification(first Result, cause error) Result {
	note := "\n（仓库核对" + verificationOutcome(cause) + "，以上回答尚未经仓库核实。）"
	return Result{
		Reply: strings.TrimSpace(limitRunes(scopeProse(first.Reply), 3500-utf8.RuneCountInString(note)) + note),
	}
}

func usableDiscussion(res Result) bool {
	return res.Action != "" || strings.TrimSpace(res.Reply) != "" || res.ScopeRestatement != "" ||
		res.ScopeUnchanged || len(res.PreflightEvidence) > 0 || res.DecisionMessageID != "" ||
		len(res.MaterialIDs) > 0 || len(res.Artifacts) > 0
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
