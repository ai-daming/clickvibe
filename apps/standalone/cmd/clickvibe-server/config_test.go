package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/connector"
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

func TestIntakeTokenCannotReuseOtherCredentials(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	b, err := json.Marshal(config{DataDir: dir, Intake: connector.Endpoint{URL: "http://127.0.0.1:8788"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg, b, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_ADMIN_PASSWORD", "web-secret")
	t.Setenv("CV_SERVER_TOKEN", "runner-secret")
	for _, token := range []string{"web-secret", "runner-secret"} {
		t.Setenv("CV_INTAKE_TOKEN", token)
		if err := serve(cfg); err == nil || !strings.Contains(err.Error(), "separate CV_INTAKE_TOKEN") || strings.Contains(err.Error(), token) {
			t.Fatal(err)
		}
	}
}
