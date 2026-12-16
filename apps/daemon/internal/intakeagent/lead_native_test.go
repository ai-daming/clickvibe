package intakeagent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLeadNativeReadTools(t *testing.T) {
	req := Request{
		ConversationID:    "test",
		phase:             phaseDiscussion,
		Repo:              "owner/repo",
		BaseBranch:        "main",
		MaterialDirectory: []string{"m-1"},
		LoadMaterials: func(_ context.Context, ids []string) (string, error) {
			if len(ids) == 1 && ids[0] == "m-1" {
				return "selected-material", nil
			}
			return "", errors.New("unknown material")
		},
		LoadOpenIssues: func(context.Context) ([]IssueRef, error) {
			return []IssueRef{{Number: 9, Title: "Test-hit"}}, nil
		},
	}
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	ctx, _, cleanup, err := p.prepareLead(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareLead: %v", err)
	}
	defer cleanup()
	ctx, turn := withTools(ctx, intakeTools(req))

	var searchOut, materialsOut string
	for range 12 {
		if searchOut, err = executeTool(ctx, "search_issues", []byte(`{}`)); err != nil {
			t.Fatalf("search_issues: %v", err)
		}
		if materialsOut, err = executeTool(ctx, "read_materials", []byte(`{"material_ids":["m-1"]}`)); err != nil {
			t.Fatalf("read_materials: %v", err)
		}
	}
	if !strings.Contains(searchOut, "Test-hit") {
		t.Fatalf("search_issues missing title: %q", searchOut)
	}
	if !strings.Contains(materialsOut, "selected-material") {
		t.Fatalf("read_materials missing content: %q", materialsOut)
	}
	if got := turn.issueCandidates(); len(got) == 0 {
		t.Fatalf("expected issue candidates")
	}
	if calls, err := turn.result(); err != nil || len(calls) != 0 {
		t.Fatalf("expected zero decisions, calls=%v err=%v", calls, err)
	}

	// Unknown read must be rejected without recording a decision.
	unknownCtx, unknownTurn := withTools(ctx, intakeTools(req))
	if _, err := executeTool(unknownCtx, "read_materials", []byte(`{"material_ids":["m-unknown"]}`)); err == nil {
		t.Fatalf("expected unknown material error")
	}
	if _, err := executeTool(unknownCtx, "no_such_tool", []byte(`{}`)); err == nil {
		t.Fatalf("expected unknown tool error")
	}
	if calls, err := unknownTurn.result(); len(calls) != 0 {
		t.Fatalf("expected zero decisions after failed reads, calls=%v err=%v", calls, err)
	}

	// Context cancellation must surface as an error.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := executeTool(cancelCtx, "read_materials", []byte(`{"material_ids":["m-1"]}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}

	// Error causes must be redacted and single-line.
	secret := "sk-live-secret-4242"
	secretReq := req
	secretReq.ConversationID = "secret"
	secretReq.LoadOpenIssues = func(context.Context) ([]IssueRef, error) {
		return nil, errors.New("load issues failed\nAuthorization: Bearer " + secret)
	}
	secretReq.LoadMaterials = func(context.Context, []string) (string, error) {
		return "", errors.New("load materials failed token=" + secret)
	}
	secretCtx, _, secretCleanup, err := p.prepareLead(context.Background(), secretReq)
	if err != nil {
		t.Fatalf("prepareLead secret: %v", err)
	}
	defer secretCleanup()
	secretCtx, _ = withTools(secretCtx, intakeTools(secretReq))
	for _, call := range []struct {
		name string
		args string
	}{
		{"search_issues", `{}`},
		{"read_materials", `{"material_ids":["m-1"]}`},
	} {
		_, err := executeTool(secretCtx, call.name, []byte(call.args))
		if err == nil {
			t.Fatalf("%s: expected error", call.name)
		}
		msg := err.Error()
		if strings.Contains(msg, secret) || strings.Contains(msg, "Bearer ") {
			t.Fatalf("%s leaked secret: %q", call.name, msg)
		}
		if strings.Contains(msg, "\n") {
			t.Fatalf("%s error not single-line: %q", call.name, msg)
		}
	}
}

func TestLeadNativeWorkspace(t *testing.T) {
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	req := Request{
		ConversationID: "conv-a",
		phase:          phaseDiscussion,
		Repo:           "owner/repo",
		BaseBranch:     "main",
	}
	ctxA, snapA, cleanupA, err := p.prepareLead(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareLead A: %v", err)
	}

	if repo, sha := leadRepository(ctxA); repo != "" || sha != "" {
		t.Fatalf("expected empty repository before checkout, got repo=%q sha=%q", repo, sha)
	}
	cleanupA()

	ctxA2, snapA2, cleanupA2, err := p.prepareLead(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareLead A second: %v", err)
	}
	defer cleanupA2()
	if snapA != snapA2 {
		t.Fatalf("same conversation workspace not stable: %q vs %q", snapA, snapA2)
	}
	if repo, sha := leadRepository(ctxA2); repo != "" || sha != "" {
		t.Fatalf("expected empty repository on repeat, got repo=%q sha=%q", repo, sha)
	}

	reqB := req
	reqB.ConversationID = "conv-b"
	ctxB, snapB, cleanupB, err := p.prepareLead(context.Background(), reqB)
	if err != nil {
		t.Fatalf("prepareLead B: %v", err)
	}
	defer cleanupB()
	if snapA == snapB {
		t.Fatalf("different conversation shared workspace: %q", snapA)
	}
	if repo, sha := leadRepository(ctxB); repo != "" || sha != "" {
		t.Fatalf("expected empty repository for new conversation, got repo=%q sha=%q", repo, sha)
	}
}

func TestLeadNativeRepo(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Lead Test")
	runGit("config", "user.email", "lead@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Native Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	sha := runGit("rev-parse", "HEAD")

	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	p.githubRepo = func(string) string { return repo }
	req := Request{
		ConversationID: "repo",
		phase:          phaseDiscussion,
		Repo:           "owner/repo",
		BaseBranch:     "main",
		LoadOpenIssues: func(context.Context) ([]IssueRef, error) {
			return []IssueRef{{Number: 7, Title: "Repo hit"}}, nil
		},
	}
	ctx, _, cleanup, err := p.prepareLead(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareLead: %v", err)
	}
	defer cleanup()
	ctx, _ = withTools(ctx, intakeTools(req))

	inspect := func() {
		t.Helper()
		out, err := executeTool(ctx, "inspect_repo", []byte(`{}`))
		if err != nil {
			t.Fatalf("inspect_repo: %v", err)
		}
		root, commit := leadRepository(ctx)
		if commit != sha {
			t.Fatalf("leadRepository commit = %q, want %q", commit, sha)
		}
		if !strings.Contains(out, sha) {
			t.Fatalf("inspect_repo missing SHA: %q", out)
		}
		if strings.Contains(out, ".git") {
			t.Fatalf("inspect_repo exposed .git: %q", out)
		}
		readme, err := os.ReadFile(filepath.Join(root, "README.md"))
		if err != nil {
			t.Fatalf("read README.md: %v", err)
		}
		if string(readme) != "# Native Repo\n" {
			t.Fatalf("README.md = %q", readme)
		}
		if _, err := os.Lstat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
			t.Fatalf("Lstat(.git) = %v, want not exist", err)
		}
	}
	inspect()
	searchOut, err := executeTool(ctx, "search_issues", []byte(`{}`))
	if err != nil {
		t.Fatalf("search_issues: %v", err)
	}
	if !strings.Contains(searchOut, "Repo hit") {
		t.Fatalf("search_issues missing title: %q", searchOut)
	}
	inspect()
}
