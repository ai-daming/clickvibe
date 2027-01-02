package protocol

import (
	"path"
	"strings"
)

// MaxSnapshotBytes bounds both encoding on the Runner and reading on the Server.
const MaxSnapshotBytes = 64 << 10

// TeamSnapshot is the optional body of a lease tick. It describes one
// observation only. Lease identity and expiry come from the Server. The
// optional Session and Instance associate the observation with the run
// whose member models it reports; legacy snapshots omit both.
type TeamSnapshot struct {
	Session         string           `json:"session,omitempty"`
	Instance        string           `json:"instance,omitempty"`
	UsedSeconds     int              `json:"used_seconds"`
	LimitSeconds    int              `json:"limit_seconds"`
	Paused          bool             `json:"paused"`
	WatchdogSeconds int              `json:"watchdog_seconds"`
	RotateBytes     int              `json:"rotate_bytes"`
	Members         []MemberSnapshot `json:"members"`
}

type MemberSnapshot struct {
	ID string `json:"id"`
	// Identity is the member's frozen specialist definition ID — the only
	// public logical identity the Team can prove for this member instance
	// (the same ID the specialist section cites). A plain role member has
	// none: the member's own roster ID is a per-run label, never an
	// identity, and must not be read as one.
	Identity       string `json:"identity,omitempty"`
	Role           string `json:"role"`
	State          string `json:"state"`              // queued, running, idle, stopped
	Activity       string `json:"activity,omitempty"` // tool name or command summary, never arguments or output
	ElapsedSeconds int    `json:"elapsed_seconds"`
	IdleSeconds    int    `json:"idle_seconds"`
	ToolActive     bool   `json:"tool_active"` // the watchdog exempts an in-flight tool
	ContextBytes   int    `json:"context_bytes"`
	Rotations      int    `json:"rotations"`
	// Model and Provider are the current model observation for this
	// member when the Team can prove it; absent otherwise, never guessed or
	// carried over from an older report. Only a non-empty Model observed in
	// a live snapshot may be displayed as the current model.
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// CommandActivity keeps only a recognized executable and, where useful,
// a known subcommand. Even a short argument can be a secret or prompt.
// Do not parse or echo arbitrary shell code, paths, assignments or flags.
func CommandActivity(command string) string {
	line, _, _ := strings.Cut(command, "\n")
	fields := strings.Fields(Diagnostic(line[:min(len(line), 256)]))
	if len(fields) > 0 {
		name := path.Base(fields[0])
		if len(fields) > 1 {
			if label := SafeActivity(name + " " + fields[1]); label != "" {
				return label
			}
		}
		if label := SafeActivity(name); label != "" {
			return label
		}
	}
	return "command"
}

// SafeActivity is the common display vocabulary at both ends of the tick.
// An unrecognized label is omitted without rejecting the observation.
func SafeActivity(label string) string {
	switch label {
	case "cv_team", "cv_talk", "cv_inbox", "cv_board_read", "cv_board_post",
		"cv_assign", "cv_stop", "cv_wait", "cv_integrate", "cv_review", "cv_reset",
		"cv_withdraw_proposal", "cv_needs_input", "cv_comment", "cv_no_changes", "cv_done", "cv_approve", "cv_changes", "cv_exec",
		"command", "go", "go test", "go build", "go vet", "go run", "gofmt",
		"git", "git status", "git diff", "git log", "git show", "git commit",
		"npm", "npm test", "npm run", "pnpm", "pnpm test", "pnpm run", "node",
		"make", "cargo", "cargo test", "cargo build", "python", "python3", "pytest",
		"curl", "rg", "grep", "find", "ls", "cat", "sed", "sh", "bash":
		return label
	}
	return ""
}
