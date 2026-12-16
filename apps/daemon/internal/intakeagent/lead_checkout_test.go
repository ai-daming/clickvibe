package intakeagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLeadCheckoutCache(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeCommit := func(content, msg string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "README.md")
		git("commit", "-m", msg)
	}
	git("init", "-b", "main")
	if err := os.Symlink("/etc/hosts", filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "big.dat"), make([]byte, (10<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "escape", "big.dat")
	writeCommit("hello\n", "lead-history-example")

	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	p.githubRepo = func(string) string { return repo }
	req := Request{ConversationID: "abc", Repo: "a/b", BaseBranch: "main", phase: phaseDiscussion, explicitBranch: true}
	prepare := func() (context.Context, string, func()) {
		t.Helper()
		ctx, snap, cleanup, err := p.prepareLead(t.Context(), req)
		if err != nil {
			t.Fatalf("prepareLead: %v", err)
		}
		ctx, _ = withTools(ctx, intakeTools(req))
		return ctx, snap, cleanup
	}

	ctx, snap, cleanup := prepare()
	if _, err := os.ReadFile(filepath.Join(snap, "README.md")); err == nil {
		t.Fatal("previous turn README readable after prepare")
	}
	out, err := executeTool(ctx, "inspect_repo", []byte("{}"))
	if err != nil {
		t.Fatalf("inspect_repo: %v", err)
	}
	if !strings.Contains(string(out), "lead-history-example") {
		t.Fatalf("inspect_repo output missing commit summary: %s", out)
	}
	for _, name := range []string{"README.md", "escape", ".git", "big.dat"} {
		_, err := os.Stat(filepath.Join(snap, name))
		wantExists := name == "README.md"
		if wantExists != (err == nil) {
			t.Fatalf("stat %s in checkout: %v", name, err)
		}
	}
	index, err := os.Stat(filepath.Join(filepath.Dir(snap), "index"))
	if err != nil || !index.Mode().IsRegular() {
		t.Fatalf("index is not a regular file: %v %v", index, err)
	}
	first, err := os.Stat(filepath.Join(snap, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	cleanup()

	ctx, snap, cleanup = prepare()
	if _, err := executeTool(ctx, "inspect_repo", []byte("{}")); err != nil {
		t.Fatalf("inspect_repo: %v", err)
	}
	again, err := os.Stat(filepath.Join(snap, "README.md"))
	if err != nil {
		t.Fatalf("stat cached README: %v", err)
	}
	if !os.SameFile(first, again) {
		t.Fatal("same SHA did not reuse cached checkout")
	}
	cleanup()

	writeCommit("updated\n", "lead-history-updated")
	ctx, snap, cleanup = prepare()
	if _, err := os.Stat(filepath.Join(snap, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("README.md visible before refreshing baseline: %v", err)
	}
	defer cleanup()
	if _, err := executeTool(ctx, "inspect_repo", []byte("{}")); err != nil {
		t.Fatalf("inspect_repo: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(snap, "README.md")); err != nil || string(data) != "updated\n" {
		t.Fatalf("checkout not updated to new commit: %q %v", data, err)
	}
}
