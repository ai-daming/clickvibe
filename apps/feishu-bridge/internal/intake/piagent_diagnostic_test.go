package intake

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntakePiFailureKeepsStderrPrivate(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakepi")
	script := "#!/bin/sh\nprintf 'provider stderr contains a private value' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{})
	p.bin = bin
	_, err := p.runPi(t.Context(), t.TempDir(), piDedupeArgs(p.model), "p", nil, nil, nil)
	if err == nil || !strings.HasSuffix(err.Error(), "(exit 1)") || strings.Contains(err.Error(), "provider stderr") {
		t.Fatalf("intake/dedupe must keep the generic stderr-free reason, got %v", err)
	}
}

func TestPiArchiveFailureRetainsBoundedRedactedCause(t *testing.T) {
	bare := initOrigin(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "git")
	script := `#!/bin/sh
if [ "$3" = archive ]; then
	printf '%s\n' 'cannot archive these objects' 'Authorization: Bearer secret-fixture' >&2
	printf '%20000s' z >&2
	exit 17
fi
	exec "${0%/*}/real-git" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(dir, "real-git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(dir, "cache")})
	p.githubRepo = func(string) string { return bare }
	_, _, err = p.prepare(t.Context(), "acme/app", "v2", "")
	if err == nil || !strings.Contains(err.Error(), "git archive failed: cannot archive these objects") ||
		len(err.Error()) > 1024 || strings.Contains(err.Error(), "secret-fixture") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("unsafe or missing archive cause: %v", err)
	}
}

func TestPiGitReadFailureRetainsBoundedRedactedCause(t *testing.T) {
	dir := t.TempDir()
	git := filepath.Join(dir, "git")
	if err := os.WriteFile(git, []byte("#!/bin/sh\nprintf '%s\\n' 'HTTP 503 git transport unavailable' 'Authorization: Bearer secret-fixture' >&2\nexit 17\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	p := NewPiAgent(PiOptions{})
	err := p.git(t.Context(), "", "fetch")
	if err == nil || !strings.Contains(err.Error(), "HTTP 503 git transport unavailable") ||
		strings.Contains(err.Error(), "secret-fixture") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("git read failure cause = %v", err)
	}
}

func TestPiSummaryRejectsMalformedAndIncompleteResults(t *testing.T) {
	for _, tc := range []struct{ name, output, cause string }{
		{"malformed", `{"intent":"private-model-value",BROKEN}`, "output is not valid JSON"},
		{"incomplete", `{"intent":"complete","decision_message_id":"confirm","decision_sender_open_id":"owner"}`, "minimum business draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fakePi(t, dir, tc.output)
			p := NewPiAgent(PiOptions{})
			p.bin = filepath.Join(dir, "fakepi")
			_, err := p.Intake(t.Context(), Request{
				phase: phaseSummary, authority: summaryAuthority{messageID: "confirm"}, RequesterOpenID: "owner",
			})
			if err == nil || !strings.HasPrefix(err.Error(), "pi intake: ") || !strings.Contains(err.Error(), tc.cause) ||
				strings.Contains(err.Error(), "private-model-value") || strings.ContainsAny(err.Error(), "\r\n") {
				t.Fatalf("unexpected production Pi summary error: %v", err)
			}
		})
	}
}

func TestPiGitDiagnosticCapture(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, want string
	}{
		{"empty", "", "exit 17"},
		{"whitespace", " \n\t", "exit 17"},
		{"truncated_without_safe_line", strings.Repeat("x", 20<<10), "exit 17"},
		{"truncated_with_safe_lines", "git transport failed\nAuthorization: Basic Zml4dHVyZTpwYXNz\nproxy https://proxy-fixture:fake-pass@localhost:8080\n" + strings.Repeat("x", 20<<10), "git transport failed"},
		{"long_multiline", "git transport failed\n\r\tsecond line\n" + strings.Repeat("x", 4096), "second line"},
		{"schemeless_proxy", "proxy failed: proxy-fixture:fake-pass@localhost:8080", "proxy failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\ncat \"${0%/*}/stderr\" >&2\nexit 17\n"
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "stderr"), []byte(tc.stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := NewPiAgent(PiOptions{}).git(t.Context(), "", "fetch")
			if err == nil {
				t.Fatal("expected git failure")
			}
			cause := err.Error()
			if !strings.Contains(cause, tc.want) || len(cause) > 243 || strings.ContainsAny(cause, "\r\n\t") ||
				strings.Contains(cause, "Zml4dHVyZTpwYXNz") || strings.Contains(cause, "proxy-fixture") || strings.Contains(cause, "fake-pass") {
				t.Fatalf("unexpected diagnostic: %q", cause)
			}
		})
	}
}

func TestPiGitEnvProxyIsolation(t *testing.T) {
	want := map[string]string{
		"HTTP_PROXY": "http://proxy-fixture:fake-pass@localhost:8080", "http_proxy": "",
		"HTTPS_PROXY": "http://localhost:8443", "https_proxy": "http://localhost:8444",
		"ALL_PROXY": "socks5://localhost:1080", "all_proxy": "socks5h://localhost:1081",
		"NO_PROXY": "localhost", "no_proxy": "127.0.0.1",
	}
	for key, value := range want {
		t.Setenv(key, value)
	}
	for _, key := range []string{"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_TERMINAL_PROMPT", "GH_CONFIG_DIR", "GIT_CONFIG_COUNT", "GH_TOKEN", "UNRELATED_FIXTURE"} {
		t.Setenv(key, "ambient-fixture")
	}
	want["GIT_CONFIG_NOSYSTEM"] = "1"
	want["GIT_CONFIG_GLOBAL"] = os.DevNull
	want["GIT_TERMINAL_PROMPT"] = "0"
	for _, route := range []string{"", "/synthetic/route/gh"} {
		env := make(map[string]string)
		for _, entry := range gitEnv(route) {
			key, value, _ := strings.Cut(entry, "=")
			env[key] = value
		}
		for key, value := range want {
			if got, ok := env[key]; !ok || got != value {
				t.Errorf("route %q key %s = %q, present %v", route, key, got, ok)
			}
		}
		if got, ok := env["GH_CONFIG_DIR"]; got != route || ok != (route != "") {
			t.Errorf("route %q got GH_CONFIG_DIR %q, present %v", route, got, ok)
		}
		for _, key := range []string{"GIT_CONFIG_COUNT", "GH_TOKEN", "UNRELATED_FIXTURE"} {
			if _, ok := env[key]; ok {
				t.Errorf("unexpected key %s", key)
			}
		}
	}
}
