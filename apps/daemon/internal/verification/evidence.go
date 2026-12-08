// Package verification models verification evidence and evaluates it against a
// frozen candidate using local Git objects.
package verification

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Source string

const (
	SourceCI       Source = "ci"
	SourceWorker   Source = "worker"
	SourceReviewer Source = "reviewer"
	SourceHuman    Source = "human"
)

type Result string

const (
	ResultPass Result = "pass"
	ResultFail Result = "fail"
)

// ScopeObject identifies the committed contents and Git mode of one scope.
// Mode matters even when a file's contents are unchanged.
type ScopeObject struct {
	Path string
	OID  string
	Mode string
}

// Binding is supplied by the daemon. Local callers populate it via Capture.
type Binding struct {
	ObservedCommit string
	IssueDigest    string
	Dirty          bool
	Objects        []ScopeObject
}

type Evidence struct {
	Source        Source
	Identifier    string
	Command       string
	Scopes        []string
	Result        Result
	ArtifactIndex string
	Binding       Binding
}

// Candidate identifies the frozen commit and Issue contract snapshot.
type Candidate struct {
	Commit      string
	IssueDigest string
}

type Status string

const (
	ValidCI    Status = "VALID_CI"
	ValidLocal Status = "VALID_LOCAL"
	Stale      Status = "STALE"
	Missing    Status = "MISSING"
)

type Evaluation struct {
	Status Status
	Cause  string
}

// Validate checks the shape of evidence. Callers must authenticate the source
// and supply the binding separately from the submitter's payload.
func (e Evidence) Validate() error {
	switch e.Source {
	case SourceCI, SourceWorker, SourceReviewer, SourceHuman:
	default:
		return errors.New("verification evidence: invalid source")
	}
	if err := e.validateFields(); err != nil {
		return err
	}
	binding := e.Binding
	if !validOID(binding.ObservedCommit) || !validHex(binding.IssueDigest, 64) {
		return errors.New("verification evidence: invalid commit or Issue digest")
	}
	if e.Source == SourceCI {
		if binding.Dirty || len(e.Scopes) != 0 || len(binding.Objects) != 0 {
			return errors.New("verification evidence: CI binding contains local scope metadata")
		}
		return nil
	}
	scopes, err := normalizeScopes(e.Scopes)
	if err != nil {
		return err
	}
	if len(scopes) != len(binding.Objects) {
		return errors.New("verification evidence: missing scope objects")
	}
	objects := make(map[string]ScopeObject, len(binding.Objects))
	for _, object := range binding.Objects {
		objects[object.Path] = object
	}
	for _, scope := range scopes {
		object := objects[scope]
		if !validHex(object.OID, len(binding.ObservedCommit)) || !supportedMode(object.Mode) ||
			(scope == "." && object.Mode != "040000") {
			return errors.New("verification evidence: invalid scope object")
		}
	}
	return nil
}

// ValidateSubmission checks caller fields before reading Git or the ledger.
func ValidateSubmission(e Evidence, expectedHead string) error {
	if err := e.validateFields(); err != nil {
		return err
	}
	if !validOID(expectedHead) {
		return errors.New("verification evidence: expected tested HEAD must be a full commit ID")
	}
	_, err := normalizeScopes(e.Scopes)
	return err
}

func (e Evidence) validateFields() error {
	if !validText(e.Identifier, 256) || strings.TrimSpace(e.Identifier) == "" ||
		!validText(e.Command, 2048) || !validText(e.ArtifactIndex, 2048) ||
		(e.Source != SourceCI && strings.TrimSpace(e.Command) == "") {
		return errors.New("verification evidence: invalid identifier, command or artifact index")
	}
	if e.Result != ResultPass && e.Result != ResultFail {
		return errors.New("verification evidence: invalid result")
	}
	return nil
}

func supportedMode(mode string) bool {
	return mode == "040000" || mode == "100644" || mode == "100755"
}

func validText(value string, limit int) bool {
	return len(value) <= limit && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) == -1
}

func validOID(value string) bool {
	return validHex(value, 40) || validHex(value, 64)
}

func validHex(value string, size int) bool {
	if len(value) != size || strings.ToLower(value) != value || strings.Trim(value, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// normalizeScopes accepts one canonical slash-separated spelling per path.
// "." denotes the entire committed root and may be combined with smaller scopes.
func normalizeScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 || len(scopes) > 64 {
		return nil, errors.New("verification scope: expected 1 to 64 paths")
	}
	sorted := slices.Clone(scopes)
	slices.Sort(sorted)
	for i, scope := range sorted {
		if i != 0 && scope == sorted[i-1] {
			return nil, errors.New("verification scope: duplicate path")
		}
		if !validScopePath(scope) {
			return nil, errors.New("verification scope: invalid repository-relative path")
		}
	}
	return sorted, nil
}

func validScopePath(scope string) bool {
	if scope == "." {
		return true
	}
	if !validText(scope, 4096) || strings.ContainsAny(scope, "\\:") {
		return false
	}
	for part := range strings.SplitSeq(scope, "/") {
		if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") ||
			strings.EqualFold(part, ".git") || strings.EqualFold(part, "git~1") {
			return false
		}
	}
	return true
}

// EvaluateCI evaluates a trusted CI record for this exact candidate. Feed it
// only evidence derived from the daemon's authenticated CI observation.
func EvaluateCI(candidate Candidate, evidence *Evidence) Evaluation {
	if evidence == nil || evidence.Source != SourceCI {
		return Evaluation{Missing, "verification CI: no CI evidence"}
	}
	if evidence.Validate() != nil || evidence.Binding.ObservedCommit != candidate.Commit ||
		evidence.Binding.IssueDigest != candidate.IssueDigest {
		return Evaluation{Stale, "verification CI: candidate or Issue binding differs or is invalid"}
	}
	if evidence.Result != ResultPass {
		return Evaluation{Stale, "verification CI: recorded check failed"}
	}
	return Evaluation{Status: ValidCI}
}

// EvaluateLocal evaluates a local record for this candidate. The repository
// must be daemon-owned and contain the frozen candidate's objects. Callers
// select the evidence for the desired identifier and command before evaluation.
func EvaluateLocal(ctx context.Context, repository string, candidate Candidate, evidence *Evidence) Evaluation {
	if evidence == nil || evidence.Source == SourceCI {
		return Evaluation{Missing, "verification local: no local evidence"}
	}
	if err := evidence.Validate(); err != nil {
		return Evaluation{Stale, err.Error()}
	}
	if evidence.Result != ResultPass {
		return Evaluation{Stale, "verification local: recorded execution failed"}
	}
	if evidence.Binding.Dirty {
		return Evaluation{Stale, "verification local: recorded worktree was dirty"}
	}
	if candidate.IssueDigest != evidence.Binding.IssueDigest {
		return Evaluation{Stale, "verification local: Issue digest changed"}
	}
	if !validOID(candidate.Commit) || len(candidate.Commit) != len(evidence.Binding.ObservedCommit) {
		return Evaluation{Stale, "verification local: invalid candidate commit"}
	}
	objects, err := candidateObjects(ctx, repository, candidate.Commit, evidence.Scopes)
	if err != nil {
		return Evaluation{Stale, err.Error()}
	}
	observed := slices.Clone(evidence.Binding.Objects)
	slices.SortFunc(observed, func(a, b ScopeObject) int { return strings.Compare(a.Path, b.Path) })
	if !slices.Equal(observed, objects) {
		return Evaluation{Stale, "verification local: covered content or mode changed"}
	}
	return Evaluation{Status: ValidLocal}
}
