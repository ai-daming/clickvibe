package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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

// TestProjectGuardrailsValidatedAtLoad: per-project hard-stop thresholds
// with negative values reject the whole configuration at server start;
// unset or positive values load.
func TestProjectGuardrailsValidatedAtLoad(t *testing.T) {
	bad := p.Project{Name: "demo", Kind: "local", Path: "/x", Base: "main", Guardrails: &p.Guardrails{MaxRunSeconds: -5}}
	if err := bad.Guardrails.Validate(); err == nil || !strings.Contains(err.Error(), "max_run_seconds") {
		t.Fatalf("negative project guardrail must be rejected: %v", err)
	}
	ok := p.Project{Name: "demo", Kind: "local", Path: "/x", Base: "main", Guardrails: &p.Guardrails{MaxRunSeconds: 7200, MaxConsecReviews: 5, MaxConsecResets: 3}}
	if err := ok.Guardrails.Validate(); err != nil {
		t.Fatalf("positive project guardrails must load: %v", err)
	}
	if data, err := json.Marshal(p.Project{Name: "demo"}); err != nil || strings.Contains(string(data), "guardrails") {
		t.Fatalf("unset guardrails must stay out of the projection (policy stability): %s %v", data, err)
	}
}

// #995: the Web Console login switch is deliberately default-off, and
// enabling it requires both admin credentials explicitly. The console
// password is only demanded when the console login (or another configured
// consumer) needs it, and it must never reuse the Runner token.
func TestConsoleLoginConfig(t *testing.T) {
	write := func(body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "server.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tokenFile := filepath.Join(t.TempDir(), "not-a-dir")

	t.Setenv("CV_SERVER_TOKEN", "tok")
	t.Setenv("CV_ADMIN_PASSWORD", "pw")

	// Enabled without an explicit admin username: refused.
	err := serve(write(`{"listen":"127.0.0.1:0","console_login":true,"data_dir":"` + tokenFile + `"}`))
	if err == nil || !strings.Contains(err.Error(), "console_login requires an explicit admin username") {
		t.Fatalf("console_login without admin: %v", err)
	}

	// Enabled without the console password: refused.
	t.Setenv("CV_ADMIN_PASSWORD", "")
	err = serve(write(`{"listen":"127.0.0.1:0","console_login":true,"admin":"ops","data_dir":"` + tokenFile + `"}`))
	if err == nil || !strings.Contains(err.Error(), "console_login requires an explicit admin username") {
		t.Fatalf("console_login without password: %v", err)
	}
	t.Setenv("CV_ADMIN_PASSWORD", "pw")

	// The console password never reuses the Runner token.
	t.Setenv("CV_ADMIN_PASSWORD", "tok")
	for _, login := range []string{"", `"console_login":true,"admin":"ops",`} {
		err = serve(write(`{"listen":"127.0.0.1:0",` + login + `"data_dir":"` + tokenFile + `"}`))
		if err == nil || !strings.Contains(err.Error(), "separate CV_ADMIN_PASSWORD") {
			t.Fatalf("CV_ADMIN_PASSWORD equal to CV_SERVER_TOKEN (login %q): %v", login, err)
		}
	}
	t.Setenv("CV_ADMIN_PASSWORD", "pw")

	// Enabled with both credentials explicit: passes credential validation;
	// serve proceeds until the unusable data directory stops it.
	err = serve(write(`{"listen":"127.0.0.1:0","console_login":true,"admin":"ops","data_dir":"` + tokenFile + `"}`))
	if err == nil || strings.Contains(err.Error(), "console_login") {
		t.Fatalf("console_login with credentials: %v", err)
	}

	// Unset switch: no console credential requirement at all — the server
	// boots without CV_ADMIN_PASSWORD when nothing consumes it.
	t.Setenv("CV_ADMIN_PASSWORD", "")
	err = serve(write(`{"listen":"127.0.0.1:0","data_dir":"` + tokenFile + `"}`))
	if err == nil || strings.Contains(err.Error(), "console_login") || strings.Contains(err.Error(), "CV_ADMIN_PASSWORD") {
		t.Fatalf("default-off console_login must boot without console credentials: %v", err)
	}

	// Explicitly off behaves like unset.
	err = serve(write(`{"listen":"127.0.0.1:0","console_login":false,"data_dir":"` + tokenFile + `"}`))
	if err == nil || strings.Contains(err.Error(), "console_login") {
		t.Fatalf("explicit-off console_login must not demand an admin: %v", err)
	}
}

// 旧 server.json 中残留的 web_discussion / feishu_discussion 只被忽略并告
// 警，不阻断启动；持续讨论自 #999 起是所有渠道的唯一路由。
func TestLegacyDiscussionFieldsIgnoredWithWarning(t *testing.T) {
	for name, body := range map[string]string{
		"true":                       `{"web_discussion":true,"feishu_discussion":true}`,
		"false":                      `{"web_discussion":false,"feishu_discussion":false}`,
		"explicit_false_then_absent": `{"web_discussion":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "server.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(prev)
			// 配置解析必须成功：启动继续走到凭据检查（测试环境未设置令牌）。
			err := serve(path)
			if err == nil || !strings.Contains(err.Error(), "CV_SERVER_TOKEN") {
				t.Fatalf("legacy config must parse and proceed to credential check, got %v", err)
			}
			if !strings.Contains(buf.String(), "已废弃") {
				t.Fatalf("missing deprecation warning, log: %s", buf.String())
			}
		})
	}
}

// 缺省（字段未出现）时不告警：新配置零噪音。
func TestAbsentLegacyDiscussionFieldsStaySilent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	err := serve(path)
	if err == nil || !strings.Contains(err.Error(), "CV_SERVER_TOKEN") {
		t.Fatalf("config must parse and proceed to credential check, got %v", err)
	}
	if strings.Contains(buf.String(), "已废弃") {
		t.Fatalf("absent legacy fields must not warn, log: %s", buf.String())
	}
}
