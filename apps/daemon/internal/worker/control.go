// Package worker implements the daemon's private worker commands.
package worker

import "errors"

// Result is the concise per-job contract returned by the manager for every
// model run. Failed jobs carry Status "failed" plus a Summary explaining why;
// the CLI deliberately surfaces them without a transport error so the Lead can
// inspect logs or resume the run.
type Result struct {
	RunID        int64    `json:"run_id"`
	SessionID    string   `json:"session_id"`
	Status       string   `json:"status"`
	ChangedFiles []string `json:"changed_files"`
	Summary      string   `json:"summary"`
	TokensIn     int      `json:"tokens_in"`
	TokensOut    int      `json:"tokens_out"`
	DurationMS   int64    `json:"duration_ms"`
	LogPath      string   `json:"log_path"`

	// RecentAction is an optional status-only hint describing the last
	// concrete step taken by the daemon for this run (e.g. "git commit",
	// "model retry 2/3"). Useful for wait/status polling.
	RecentAction string `json:"recent_action,omitempty"`
}

// Request is the single wire request submitted to the lease directory.
type Request struct {
	Op      string   `json:"op,omitempty"`
	Label   string   `json:"label,omitempty"`
	Prompt  string   `json:"prompt,omitempty"`
	Files   []string `json:"files,omitempty"`
	IDs     []int64  `json:"ids,omitempty"`
	Session string   `json:"session,omitempty"`
	Tail    int      `json:"tail,omitempty"`
	Types   []string `json:"types,omitempty"`
	Raw     bool     `json:"raw,omitempty"`
	Offset  int64    `json:"offset,omitempty"`
}

// Response is the single wire response published by the lease mailbox.
type Response struct {
	Error     string   `json:"error,omitempty"`
	Results   []Result `json:"results,omitempty"`
	Logs      []string `json:"logs,omitempty"`
	RawLog    string   `json:"raw_log,omitempty"`
	LogNotice string   `json:"log_notice,omitempty"`
}

var errUnauthorized = errors.New("unauthorized")
