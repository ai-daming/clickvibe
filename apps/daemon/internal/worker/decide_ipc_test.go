package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type decideControl struct {
	workerControl
	reports chan Request
}

func (c decideControl) SubmitLeadDecision(_ context.Context, turnID int64, text string) error {
	c.reports <- Request{TurnID: turnID, Prompt: text}
	return nil
}

func TestDecideAuthenticatedCLI(t *testing.T) {
	ctx := t.Context()
	// taskEnvironment requires a canonical worker root; macOS t.TempDir
	// paths live behind the /var -> /private/var symlink, so resolve it.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager, err := Listen(ctx, Options{Store: db, LogRoot: root, StateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	reports := make(chan Request, 2)
	env, cleanup, err := manager.taskEnvironment(ctx, store.Task{ID: "t-decide"},
		runner.Workspace{Dir: filepath.Join(root, "issue-1")}, decideControl{reports: reports})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	for _, key := range []string{envEndpoint, envSocket, envToken} {
		t.Setenv(key, env[key])
	}
	file := filepath.Join(root, "message.txt")
	const message = "可以按这个方案继续，无需额外确认。"
	if err := os.WriteFile(file, []byte(message), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"decide", "answer", "--turn", "42", "--message-file", file, "--continue-work"}
	var stdout strings.Builder
	if err := CLI(ctx, args, &stdout); err != nil {
		t.Fatal(err)
	}
	select {
	case report := <-reports:
		var result struct {
			Status   string
			Summary  string
			Continue bool `json:"continue_work"`
		}
		if err := json.Unmarshal([]byte(report.Prompt), &result); err != nil {
			t.Fatal(err)
		}
		if report.TurnID != 42 {
			t.Fatalf("turn ID = %d, want 42", report.TurnID)
		}
		if result.Status != "answer" {
			t.Fatalf("status = %q, want answer", result.Status)
		}
		if result.Summary != message {
			t.Fatalf("summary = %q, want %q", result.Summary, message)
		}
		if !result.Continue {
			t.Fatal("continue_work = false, want true")
		}
	default:
		t.Fatal("authenticated decision not delivered")
	}

	t.Setenv(envToken, "wrong-credential")
	if err := CLI(ctx, args, &stdout); err == nil {
		t.Fatal("CLI with wrong credential succeeded")
	}
	select {
	case report := <-reports:
		t.Fatalf("unauthenticated decision delivered: %+v", report)
	default:
	}
}
