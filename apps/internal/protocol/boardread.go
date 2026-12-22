package protocol

import (
	"context"
	"errors"
)

// BoardRead is the archived fact of one agent board read. The Server
// fills it from the current claim and project configuration — never
// from what the model or the request body self-reports — at the moment
// the read returns. PostIDs lists, in return order, the post IDs the
// read actually served; an empty read is still a fact and keeps the
// empty list. Post IDs that have since become invisible (for example a
// hosted project was removed) stay in the record as written, because
// the record is what happened; the query capability filters them.
type BoardRead struct {
	ID      string       `json:"id"` // server-assigned archive entry ID, ordered like other archive records
	Time    string       `json:"time"`
	Project string       `json:"project"`
	Issue   string       `json:"issue"`
	Role    string       `json:"role"`
	Agent   string       `json:"agent"`
	Profile *Profile     `json:"profile,omitempty"`
	Query   string       `json:"query,omitempty"`
	Filter  *BoardFilter `json:"filter,omitempty"`
	PostIDs []string     `json:"post_ids"`
}

// BoardReadFilter narrows the archived read facts. Every field is
// optional; empty selects all records still exposed. Post selects the
// reads that served a given post. Project and Issue scope the reader's
// claim; Role and Agent narrow the reader. Before is an opaque cursor —
// a BoardRead.ID from a previous page — that excludes itself. The
// Server applies hosted-project visibility to both the records and
// their PostIDs, so removed projects never leak through a query.
type BoardReadFilter struct {
	Post    string `json:"post,omitempty"`
	Project string `json:"project,omitempty"`
	Issue   string `json:"issue,omitempty"`
	Role    string `json:"role,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Before  string `json:"before,omitempty"`
}

// BoardReadReader is the optional read capability that exposes archived
// board reads to admin-facing views. Like AuditRecorder, it is
// additive: a Desk that does not implement it simply offers no read
// query, and nothing in the execution path depends on it. Reads return
// newest first; Limit mirrors the board's default-and-max clamping and
// zero selects the default page. An empty or missing archive is an
// empty result, not an error. The query and its NDJSON export are
// read-only observation: they never record a read themselves.
type BoardReadReader interface {
	BoardReads(ctx context.Context, f BoardReadFilter) ([]BoardRead, error)
}

// ErrBoardReadFilter marks a rejected BoardReadFilter: a negative limit or
// an unknown Before cursor. It is additive so the HTTP layer can map it to
// a 400 without coupling to any server type; every other read failure
// stays a desk/archive error.
var ErrBoardReadFilter = errors.New("invalid board read filter")
