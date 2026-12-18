package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestSourceUnknownFieldRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(path, []byte(`{"intake":{"sources":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := serve(path); err == nil || !strings.Contains(err.Error(), `unknown field "sources"`) {
		t.Fatalf("want unknown field error for intake.sources, got %v", err)
	}
}

func TestNoAccidentalPushToOtherProject(t *testing.T) {
	t.Setenv("GH_HOST", "")
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if err := exec.Command("git", append([]string{"-C", dir}, args...)...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	git("remote", "add", "origin", "git@github.com:my/thing.git")
	pr := p.Project{Kind: "github", Repo: "My/Thing", Path: dir, Base: "main"}
	validate := func() error { return validateProject(context.Background(), pr) }
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	git("remote", "set-url", "--push", "origin", "https://github.com/My/Thing.git")
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	git("remote", "set-url", "--add", "--push", "origin", "https://user:private@example.org/My/Thing.git")
	if err := validate(); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
	}
	pr.Kind = "local"
	if err := validate(); err != nil {
		t.Fatal(err)
	}
	pr.Base = "HEAD:refs/heads/other"
	if err := validate(); err == nil {
		t.Fatal("bad ref accepted")
	}
}
