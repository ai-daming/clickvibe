// Package worker implements the daemon's private worker commands.
package worker

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	replyRecapOp  = "reply-recap"
	recordOp      = "record"
	talkOp        = "talk"
	teamOp        = "team"
	historyOp     = "history"
	rosterOp      = "roster"
	resumeOp      = "resume-history"
	sessionsOp    = "session"
	profileOp     = "profile"
	nameOp        = "name"
	introOp       = "intro"
	recommendOp   = "recommend"
	artifactPutOp = "artifact-put"
	artifactGetOp = "artifact-get"
	artifactsOp   = "artifacts"
)

// workerBoundOp reports the commands a Worker may authenticate with its
// HMAC-bound identity. Every other command accepts only the Lead token.
func workerBoundOp(op string) bool {
	return op == recordOp || op == talkOp || op == teamOp || personalOp(op) || op == artifactPutOp
}

func personalOp(op string) bool {
	return op == historyOp || op == sessionsOp || op == nameOp || op == introOp
}

type Request struct {
	Filter     *store.WorkerFilter `json:"filter,omitempty"`
	TurnID     int64               `json:"turn_id,omitempty"`
	Op         string              `json:"op"`
	WorkerID   string              `json:"worker_id,omitempty"`
	Identity   string              `json:"identity,omitempty"`
	RequestID  string              `json:"request_id,omitempty"`
	Label      string              `json:"label,omitempty"`
	Prompt     string              `json:"prompt,omitempty"`
	Interrupt  bool                `json:"interrupt,omitempty"`
	Tail       int                 `json:"tail,omitempty"`
	Types      []string            `json:"types,omitempty"`
	Raw        bool                `json:"raw,omitempty"`
	Offset     int64               `json:"offset,omitempty"`
	Head       string              `json:"head,omitempty"`
	DeadlineMS int64               `json:"deadline_ms,omitempty"`
	// Path, Name, Ref and Length carry the bounded arguments of the
	// artifact commands. Only references and byte ranges cross the IPC;
	// content itself never does.
	Path   string `json:"path,omitempty"`
	Name   string `json:"name,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Length int64  `json:"length,omitempty"`
	// Verification carries the caller-supplied payload of one record
	// command; the daemon supplies every binding field itself.
	Verification *runner.WorkerVerification `json:"verification,omitempty"`
}

// UnmarshalJSON keeps compatibility for existing worker commands while CI
// diagnostics, reply recaps and record each accept only their own fields.
func (r *Request) UnmarshalJSON(data []byte) error {
	type wireRequest Request
	if err := json.Unmarshal(data, (*wireRequest)(r)); err != nil {
		return err
	}
	if r.Op == "spawn" {
		var spawn struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
			Identity  string `json:"identity"`
			Label     string `json:"label"`
			Prompt    string `json:"prompt"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&spawn); err != nil {
			return errors.New("invalid spawn request")
		}
		return nil
	}
	if r.Op == artifactPutOp {
		var put struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
			Path      string `json:"path"`
			Name      string `json:"name"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&put); err != nil {
			return errors.New("invalid artifact-put request")
		}
		return nil
	}
	if r.Op == artifactGetOp {
		var get struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
			Ref       string `json:"ref"`
			Offset    int64  `json:"offset"`
			Length    int64  `json:"length"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&get); err != nil {
			return errors.New("invalid artifact-get request")
		}
		return nil
	}
	if r.Op == artifactsOp {
		// The exact-run listing accepts only its own bounded fields; the
		// entry offset doubles as the page cursor.
		var list struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
			WorkerID  string `json:"worker_id"`
			TurnID    int64  `json:"turn_id"`
			Offset    int64  `json:"offset"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&list); err != nil {
			return errors.New("invalid artifacts request")
		}
		return nil
	}
	if r.Op == replyRecapOp || r.Op == "decide" {
		var recap struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
			TurnID    int64  `json:"turn_id"`
			Prompt    string `json:"prompt"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&recap); err != nil {
			return errors.New("invalid reply recap request")
		}
		return nil
	}
	if r.Op == recordOp {
		var record struct {
			Op           string                     `json:"op"`
			RequestID    string                     `json:"request_id"`
			Verification *runner.WorkerVerification `json:"verification"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&record); err != nil {
			return errors.New("invalid record request")
		}
		return nil
	}
	if r.Op == talkOp {
		var talk struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
			WorkerID  string `json:"worker_id"`
			Prompt    string `json:"prompt"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&talk); err != nil {
			return errors.New("invalid talk request")
		}
		return nil
	}
	if r.Op == teamOp {
		var team struct {
			Op        string `json:"op"`
			RequestID string `json:"request_id"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&team); err != nil {
			return errors.New("invalid team request")
		}
		return nil
	}
	if r.Op != ciDiagnoseOp {
		return nil
	}
	var ci struct {
		Op         string `json:"op"`
		RequestID  string `json:"request_id"`
		Head       string `json:"head"`
		DeadlineMS int64  `json:"deadline_ms"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&ci)
}

type ArtifactResult struct {
	Reference string `json:"reference"`
	Size      int64  `json:"size"`
}

type Response struct {
	Sessions       []store.WorkerSession    `json:"sessions,omitempty"`
	Profile        *store.WorkerProfile     `json:"profile,omitempty"`
	Assignments    []store.WorkerAssignment `json:"assignments,omitempty"`
	CIDiagnostics  string                   `json:"ci_diagnostics,omitempty"`
	VerificationID int64                    `json:"verification_id,omitempty"`
	Talk           *runner.TalkReceipt      `json:"talk,omitempty"`
	Team           *runner.TeamSnapshot     `json:"team,omitempty"`
	Error          string                   `json:"error,omitempty"`
	Retryable      bool                     `json:"retryable,omitempty"`
	Results        []runner.WorkerStatus    `json:"results,omitempty"`
	Logs           []string                 `json:"logs,omitempty"`
	RawLog         string                   `json:"raw_log,omitempty"`
	LogNotice      string                   `json:"log_notice,omitempty"`
	// Artifact reports one completed retention: the managed reference and
	// its recorded size. ArtifactData carries one bounded range read as
	// base64 so binary evidence stays transport-safe.
	Artifact     *ArtifactResult `json:"artifact,omitempty"`
	ArtifactData []byte          `json:"artifact_data,omitempty"`
}

var errUnauthorized = errors.New("unauthorized")
