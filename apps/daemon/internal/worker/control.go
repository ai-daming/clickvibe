// Package worker implements the daemon's private worker commands.
package worker

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
)

const (
	replyRecapOp = "reply-recap"
	recordOp     = "record"
	talkOp       = "talk"
	teamOp       = "team"
)

// workerBoundOp reports the commands a Worker may authenticate with its
// HMAC-bound identity. Every other command accepts only the Lead token.
func workerBoundOp(op string) bool {
	return op == recordOp || op == talkOp || op == teamOp
}

type Request struct {
	TurnID     int64    `json:"turn_id,omitempty"`
	Op         string   `json:"op"`
	WorkerID   string   `json:"worker_id,omitempty"`
	RequestID  string   `json:"request_id,omitempty"`
	Label      string   `json:"label,omitempty"`
	Prompt     string   `json:"prompt,omitempty"`
	Files      []string `json:"files,omitempty"`
	Interrupt  bool     `json:"interrupt,omitempty"`
	Tail       int      `json:"tail,omitempty"`
	Types      []string `json:"types,omitempty"`
	Raw        bool     `json:"raw,omitempty"`
	Offset     int64    `json:"offset,omitempty"`
	Head       string   `json:"head,omitempty"`
	DeadlineMS int64    `json:"deadline_ms,omitempty"`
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
	if r.Op == replyRecapOp {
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

type Response struct {
	CIDiagnostics  string                `json:"ci_diagnostics,omitempty"`
	VerificationID int64                 `json:"verification_id,omitempty"`
	Talk           *runner.TalkReceipt   `json:"talk,omitempty"`
	Team           *runner.TeamSnapshot  `json:"team,omitempty"`
	Error          string                `json:"error,omitempty"`
	Retryable      bool                  `json:"retryable,omitempty"`
	Results        []runner.WorkerStatus `json:"results,omitempty"`
	Logs           []string              `json:"logs,omitempty"`
	RawLog         string                `json:"raw_log,omitempty"`
	LogNotice      string                `json:"log_notice,omitempty"`
}

var errUnauthorized = errors.New("unauthorized")
