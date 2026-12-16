package intakeagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"strings"
)

// Spec status values. SpecSatisfied is only a suggestion backed by
// evidence: it never closes or executes anything on its own.
const (
	SpecReady     = "ready"
	SpecQuestion  = "question"
	SpecBlocked   = "blocked"
	SpecSatisfied = "satisfied"
)

// specSchemaVersion is bound by Go to every spec result, including blocked
// ones; the model never supplies it.
const specSchemaVersion = 1

// SpecRequest is one spec analysis input: the Issue snapshot as it stands
// (number, title, body, human comments), the confirmed decisions, the
// material index, the expected baseline and, for incremental re-analysis,
// the previous spec. Request carries the repo identity, the target branch
// and any message turns with attachments.
type SpecRequest struct {
	Request      Request
	IssueNumber  int
	IssueTitle   string
	IssueBody    string
	Comments     []string
	BaseSHA      string
	InputVersion string
	PreviousSpec string
	Decisions    []string
	Materials    []string
}

// SpecChangeProposal is a separately authorizable acceptance change: Before
// must be the unique verbatim segment of the current issue body and After
// its replacement. Proposing never rewrites the body and never implies
// authorization.
type SpecChangeProposal struct {
	Before string `json:"before"`
	After  string `json:"after"`
	Reason string `json:"reason"`
}

// SpecResult is the strictly typed outcome of one spec analysis. BaseSHA,
// InputVersion and IssueDigest are bound by Go from the values it resolved
// and hashed itself; they are not model fields.
type SpecResult struct {
	MaterialIDs    []string            `json:"material_ids,omitempty"`
	SchemaVersion  int                 `json:"schema_version"`
	Status         string              `json:"status"`
	Summary        string              `json:"summary"`
	Specification  string              `json:"specification,omitempty"`
	Question       string              `json:"question,omitempty"`
	BaseSHA        string              `json:"base_sha,omitempty"`
	InputVersion   string              `json:"input_version,omitempty"`
	IssueDigest    string              `json:"issue_digest,omitempty"`
	ChangeProposal *SpecChangeProposal `json:"change_proposal,omitempty"`
	Evidence       []PreflightEvidence `json:"evidence,omitempty"`
	Artifacts      []Artifact          `json:"artifacts,omitempty"`
}

// specModelResult 是设计工具内部状态，由程序从原生工具调用和可信输入组装，绝不解析自然语言回复。
type specModelResult struct {
	MaterialIDs    []string            `json:"material_ids,omitempty"`
	Status         string              `json:"status"`
	Summary        string              `json:"summary"`
	Specification  string              `json:"specification,omitempty"`
	Question       string              `json:"question,omitempty"`
	ChangeProposal *SpecChangeProposal `json:"change_proposal,omitempty"`
	Evidence       []PreflightEvidence `json:"evidence,omitempty"`
	Artifacts      []Artifact          `json:"artifacts,omitempty"`
}

func (p *PiAgent) gitOutput(ctx context.Context, ghConfigDir string, args ...string) (string, error) {
	gitCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	cmd := gitexec.Command(gitCtx, args...)
	cmd.Env = p.proxy.ApplyEnv(gitEnv(ghConfigDir))
	cmd.WaitDelay = piWaitDelay
	var stdout, stderr limitedBuffer
	stdout.limit = 4 << 10
	stderr.limit = 16 << 10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if gitCtx.Err() != nil {
			return "", gitCtx.Err()
		}
		return "", errors.New(gitCommandCause(stderr, err))
	}
	return stdout.String(), nil
}

func validFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// specDigestSchema is the fixed Go-owned shape hashed into the snapshot
// digest: only the issue identity and its three evidence groups, each a
// separate array so swapping sources always changes the hash. It carries
// no request, path or credential data.
type specDigestSchema struct {
	Repo        string   `json:"repo"`
	IssueNumber int      `json:"issue_number"`
	IssueTitle  string   `json:"issue_title"`
	IssueBody   string   `json:"issue_body"`
	Comments    []string `json:"comments,omitempty"`
	Decisions   []string `json:"decisions,omitempty"`
	Materials   []string `json:"materials,omitempty"`
}

// specIssueDigest hashes the Issue input snapshot with encoding/json over
// the fixed schema. It is Go-computed; the model never supplies it.
func specIssueDigest(req SpecRequest) string {
	payload, err := json.Marshal(specDigestSchema{
		Repo:        canonicalRepo(req.Request.Repo),
		IssueNumber: req.IssueNumber,
		IssueTitle:  req.IssueTitle,
		IssueBody:   req.IssueBody,
		Comments:    req.Comments,
		Decisions:   req.Decisions,
		Materials:   req.Materials,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// specResult enforces the structural contract: only the four legal
// statuses, no contradictory field combinations, evidence with meaningful
// repo-relative paths, and a change proposal whose Before is the unique
// verbatim segment of the current issue body.
func (m specModelResult) specResult(req SpecRequest) (SpecResult, error) {
	switch m.Status {
	case SpecReady, SpecQuestion, SpecBlocked, SpecSatisfied:
	default:
		return SpecResult{}, errors.New("invalid spec status")
	}
	if strings.TrimSpace(m.Summary) == "" {
		return SpecResult{}, errors.New("spec summary is blank")
	}
	if m.ChangeProposal != nil && m.Status != SpecQuestion {
		return SpecResult{}, errors.New("change proposal is only allowed with status question")
	}
	switch m.Status {
	case SpecReady:
		if strings.TrimSpace(m.Specification) == "" {
			return SpecResult{}, errors.New("ready requires a specification")
		}
		if m.Question != "" {
			return SpecResult{}, errors.New("ready must not carry a question")
		}
		if len(m.Evidence) == 0 {
			return SpecResult{}, errors.New("ready requires evidence")
		}
	case SpecSatisfied:
		if m.Specification != "" {
			return SpecResult{}, errors.New("satisfied must not carry a specification")
		}
		if m.Question != "" {
			return SpecResult{}, errors.New("satisfied must not carry a question")
		}
		if len(m.Evidence) == 0 {
			return SpecResult{}, errors.New("satisfied requires evidence")
		}
	case SpecQuestion:
		if strings.TrimSpace(m.Question) == "" {
			return SpecResult{}, errors.New("question requires a question")
		}
		if m.Specification != "" {
			return SpecResult{}, errors.New("question must not carry a specification")
		}
	case SpecBlocked:
		if m.Specification != "" {
			return SpecResult{}, errors.New("blocked must not carry a specification")
		}
		if m.Question != "" {
			return SpecResult{}, errors.New("blocked must not carry a question")
		}
		if len(m.Evidence) > 0 {
			return SpecResult{}, errors.New("blocked must not carry evidence")
		}
	}
	for _, ev := range m.Evidence {
		if !validPreflightPath(ev.Path) {
			return SpecResult{}, errors.New("spec evidence path is not a meaningful repo-relative path")
		}
		if strings.TrimSpace(ev.Fact) == "" {
			return SpecResult{}, errors.New("spec evidence fact is blank")
		}
	}
	res := SpecResult{Status: m.Status, Summary: m.Summary, Specification: m.Specification, Question: m.Question, Evidence: m.Evidence, Artifacts: m.Artifacts}
	if m.ChangeProposal != nil {
		proposal := *m.ChangeProposal
		if strings.TrimSpace(proposal.Before) == "" || strings.TrimSpace(proposal.After) == "" || strings.TrimSpace(proposal.Reason) == "" {
			return SpecResult{}, errors.New("change proposal fields are blank")
		}
		if proposal.Before == proposal.After {
			return SpecResult{}, errors.New("change proposal must replace its before segment")
		}
		if first := strings.Index(req.IssueBody, proposal.Before); first < 0 || first != strings.LastIndex(req.IssueBody, proposal.Before) {
			return SpecResult{}, errors.New("change proposal before must be a unique verbatim segment of the issue body")
		}
		res.ChangeProposal = &proposal
	}
	return res, nil
}
