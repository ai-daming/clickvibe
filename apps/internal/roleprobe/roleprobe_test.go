package roleprobe

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeRequiresSuccessfulStructuredToolCall(t *testing.T) {
	dir := t.TempDir()
	path, err := Prepare(filepath.Join(dir, "work"))
	if err != nil {
		t.Fatal(err)
	}
	p := New(path)

	// No call at all: model text cannot authorize success.
	if res := p.Outcome(); res.OK || res.ToolCalled || res.Failure != FailureTool {
		t.Fatalf("uncalled outcome = %+v, want tool failure", res)
	}

	// Unknown tool is refused.
	if res := p.Call("1", "cv_exec", json.RawMessage(`{}`)); !res.IsError {
		t.Fatalf("unknown tool was accepted: %+v", res)
	}
	if res := p.Outcome(); res.OK || res.ToolCalled || res.Failure != FailureTool {
		t.Fatalf("unknown-tool outcome = %+v, want tool failure", res)
	}

	// Wrong arguments are refused; only the fixed name is accepted.
	if res := p.Call("2", ToolName, json.RawMessage(`{"name":"../secret"}`)); !res.IsError {
		t.Fatalf("traversal argument was accepted: %+v", res)
	}
	if res := p.Call("3", ToolName, json.RawMessage(`{"name":"probe.txt","extra":1}`)); !res.IsError {
		t.Fatalf("unknown field was accepted: %+v", res)
	}

	// The exact structured call succeeds.
	res := p.Call("4", ToolName, json.RawMessage(`{"name":"probe.txt"}`))
	if res.IsError {
		t.Fatalf("valid probe call failed: %+v", res)
	}
	out := p.Outcome()
	if !out.OK || !out.ToolCalled || !out.ToolSucceeded || out.Failure != "" {
		t.Fatalf("outcome = %+v, want ok", out)
	}
}

func TestPrepareRefusesExistingFile(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	if _, err := Prepare(work); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(work); err == nil {
		t.Fatal("a pre-existing probe file was accepted")
	}
}

func TestClassifyErrorStagesAndRedaction(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "roleprobe-secret-sentinel")
	cases := []struct {
		name string
		argv []string
		err  error
		want FailureKind
	}{
		{"login", []string{"codex", "exec"}, errors.New("HTTP 401 Unauthorized: invalid api key CV_SERVER_TOKEN=roleprobe-secret-sentinel"), FailureLogin},
		{"not logged in", []string{"claude", "-p"}, errors.New("not logged in; please run login"), FailureLogin},
		{"quota billing", []string{"codex", "exec"}, errors.New("ERROR: billing_hard_limit_reached"), FailureQuota},
		{"quota window", []string{"codex", "exec"}, errors.New("usage limit reached. Please try again in 1h 20m."), FailureQuota},
		{"connection", []string{"claude", "-p"}, errors.New("dial tcp 127.0.0.1:443: connect: connection refused"), FailureConnection},
		{"timeout", []string{"claude", "-p"}, errors.New("model: 执行超时（1m0s）"), FailureConnection},
		{"isolation", []string{"codex", "exec"}, errors.New("filesystem isolation: sandbox unavailable: missing bwrap"), FailureCLI},
		{"cli", []string{"codex", "exec"}, errors.New("exec: \"codex\": executable file not found"), FailureCLI},
		{"unknown", []string{"codex", "exec"}, errors.New("unexpected startup failure"), FailureCLI},
		{"tool endpoint", []string{"codex", "exec"}, errors.New("model tools: cannot open endpoint"), FailureTool},
		{"cancelled", []string{"codex", "exec"}, context.Canceled, FailureCancelled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, cause := ClassifyError(tc.argv, tc.err)
			if kind != tc.want {
				t.Fatalf("kind = %q, want %q (cause %q)", kind, tc.want, cause)
			}
			if strings.Contains(cause, "roleprobe-secret-sentinel") {
				t.Fatalf("credential leaked: %q", cause)
			}
		})
	}
}

func TestResultFromRunUsesReceiptNotText(t *testing.T) {
	path, err := Prepare(filepath.Join(t.TempDir(), "work"))
	if err != nil {
		t.Fatal(err)
	}
	p := New(path)
	if res := p.ResultFromRun([]string{"codex", "exec"}, nil); res.OK || res.Failure != FailureTool {
		t.Fatalf("text-only run = %+v, want tool failure", res)
	}
	p.Call("1", ToolName, json.RawMessage(`{"name":"probe.txt"}`))
	if res := p.ResultFromRun([]string{"codex", "exec"}, nil); !res.OK {
		t.Fatalf("receipt run = %+v, want ok", res)
	}
	if res := p.ResultFromRun([]string{"codex", "exec"}, errors.New("HTTP 401 unauthorized")); res.Failure != FailureLogin {
		t.Fatalf("failed run = %+v, want login failure", res)
	}
}
