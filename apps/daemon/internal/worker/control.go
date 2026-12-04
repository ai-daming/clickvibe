// Package worker implements the daemon's private worker commands.
package worker

import (
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
)

type Request struct {
	Op        string   `json:"op"`
	WorkerID  string   `json:"worker_id,omitempty"`
	RequestID string   `json:"request_id,omitempty"`
	Label     string   `json:"label,omitempty"`
	Prompt    string   `json:"prompt,omitempty"`
	Files     []string `json:"files,omitempty"`
	Interrupt bool     `json:"interrupt,omitempty"`
	Tail      int      `json:"tail,omitempty"`
	Types     []string `json:"types,omitempty"`
	Raw       bool     `json:"raw,omitempty"`
	Offset    int64    `json:"offset,omitempty"`
}

type Response struct {
	Error     string                `json:"error,omitempty"`
	Retryable bool                  `json:"retryable,omitempty"`
	Results   []runner.WorkerStatus `json:"results,omitempty"`
	Logs      []string              `json:"logs,omitempty"`
	RawLog    string                `json:"raw_log,omitempty"`
	LogNotice string                `json:"log_notice,omitempty"`
}

var errUnauthorized = errors.New("unauthorized")
