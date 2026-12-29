package bootstrap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// joinRequest builds an AuthRequest whose Context.Root contains the given
// runner.json, exercising the real configuration file join mode consumes.
func joinRequest(t *testing.T, runnerJSON string) AuthRequest {
	t.Helper()
	root := t.TempDir()
	if runnerJSON != "" {
		if err := os.WriteFile(filepath.Join(root, "runner.json"), []byte(runnerJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return AuthRequest{Context: NewContext(root, Choices{Mode: ModeJoin})}
}

func joinRunnerJSON(serverURL string) string {
	runtime := filepath.Join(os.TempDir(), "clickvibe-init-access-runtime")
	return `{"server": "` + serverURL + `", "runtime": "` + runtime + `", "capacity": 1, "poll_seconds": 5,
		"models": {"lead": ["l"], "worker": ["w"], "reviewer": ["r"]}}`
}

// The join path verifies the existing Server through the read-only endpoint
// with the environment's shared token and nothing else.
func TestVerifyInitAccessJoinReady(t *testing.T) {
	seenAuth, seenClaim := "", ""
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/verify", func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenClaim = r.Header.Get("X-ClickVibe-Claim")
		w.Write([]byte(`{"projects":2,"issues":3}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	res := verifyInitAccess(context.Background(), joinRequest(t, joinRunnerJSON(srv.URL)))
	if res.Status != AuthReady {
		t.Fatalf("want ready, got %+v", res)
	}
	if !strings.Contains(res.Detail, "2 project(s)") || !strings.Contains(res.Detail, "3 issue(s)") {
		t.Fatalf("detail must state the verified scope: %s", res.Detail)
	}
	if seenAuth != "Bearer shared-token" {
		t.Fatalf("token must travel as the single Bearer header, got %q", seenAuth)
	}
	if seenClaim != "" {
		t.Fatal("join verification must never send a claim key")
	}
	if strings.Contains(res.Detail, "shared-token") {
		t.Fatal("detail must never contain the token")
	}
}

func TestVerifyInitAccessJoinMissingConfig(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	res := verifyInitAccess(context.Background(), joinRequest(t, ""))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "runner.json") {
		t.Fatalf("want needs-action naming runner.json, got %+v", res)
	}
	if !strings.Contains(strings.ToLower(res.RecoveryHint), "config") {
		t.Fatalf("hint must point at the configuration step, got %q", res.RecoveryHint)
	}
}

func TestVerifyInitAccessJoinInvalidConfig(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	res := verifyInitAccess(context.Background(), joinRequest(t, `{"server": "not a url", "runtime": "/tmp/x", "models": {}}`))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "runner.json is not valid") {
		t.Fatalf("want needs-action for invalid runner.json, got %+v", res)
	}
}

func TestVerifyInitAccessJoinMissingToken(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "")
	srv := httptest.NewServer(http.NewServeMux())
	defer srv.Close()
	res := verifyInitAccess(context.Background(), joinRequest(t, joinRunnerJSON(srv.URL)))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "CV_SERVER_TOKEN is not set") {
		t.Fatalf("want needs-action for the missing token, got %+v", res)
	}
}

func TestVerifyInitAccessJoinUnreachable(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	srv := httptest.NewServer(http.NewServeMux())
	url := srv.URL
	srv.Close()
	res := verifyInitAccess(context.Background(), joinRequest(t, joinRunnerJSON(url)))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "not reachable") {
		t.Fatalf("want needs-action for unreachable Server, got %+v", res)
	}
}

// An older Server without the read-only endpoint is reachable but its
// identity and authorization stay unknown; that distinction must be honest.
func TestVerifyInitAccessJoinLegacyServer(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Write([]byte("ok\n"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	res := verifyInitAccess(context.Background(), joinRequest(t, joinRunnerJSON(srv.URL)))
	if res.Status != AuthNeedsAction {
		t.Fatalf("a legacy Server must never read as ready, got %+v", res)
	}
	if !strings.Contains(res.Detail, "identity and authorization stay unknown") {
		t.Fatalf("detail must keep identity and authorization unknown: %s", res.Detail)
	}
}

// gitResults fakes the component phase's verified Git with the real git on
// PATH, so the access proof runs the same binary class production uses.
func gitResults(t *testing.T) []CheckResult {
	t.Helper()
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH in this environment")
	}
	return []CheckResult{{Component: CompGit, Status: StatusReady, Resolved: filepath.Dir(exe)}}
}

func newRequest(t *testing.T, hosting Hosting, results []CheckResult) AuthRequest {
	t.Helper()
	return AuthRequest{
		Context: NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: hosting}),
		Results: results,
	}
}

func TestVerifyInitAccessNewLocalReadyWriteStaysUnknown(t *testing.T) {
	res := verifyInitAccess(context.Background(), newRequest(t, HostingLocal, gitResults(t)))
	if res.Status != AuthReady {
		t.Fatalf("want ready, got %+v", res)
	}
	if !strings.Contains(res.Detail, "upload-pack") || !strings.Contains(res.Detail, "ls-remote") {
		t.Fatalf("detail must carry the real Git read proof: %s", res.Detail)
	}
	if !strings.Contains(res.Detail, "write permission is intentionally not probed and stays unknown") {
		t.Fatalf("write permission must stay unknown: %s", res.Detail)
	}
	if strings.Contains(res.Detail, "hosted read permission verified") {
		t.Fatalf("local hosting must not claim a hosted read: %s", res.Detail)
	}
}

func TestVerifyInitAccessNewWithoutVerifiedGit(t *testing.T) {
	res := verifyInitAccess(context.Background(), newRequest(t, HostingLocal, nil))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "no verified Git tool") {
		t.Fatalf("want needs-action without verified Git, got %+v", res)
	}
}

func TestVerifyInitAccessNewGitHubNeedsHostingClient(t *testing.T) {
	res := verifyInitAccess(context.Background(), newRequest(t, HostingGitHub, gitResults(t)))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "hosted read permission unverified") {
		t.Fatalf("want needs-action without a verified hosting client, got %+v", res)
	}
	if strings.Contains(res.Detail, "hosted read permission verified") {
		t.Fatalf("unverified hosted read must not be marked usable: %s", res.Detail)
	}
}

// A verified hosting client that answers a real authenticated read proves
// the hosted read permission; the stub is a script exactly like the
// component phase's own launcher stubs.
func TestVerifyInitAccessNewGitHubHostedReadVerified(t *testing.T) {
	bin := t.TempDir()
	script, name := "#!/bin/sh\necho stub-account\n", "gh"
	if runtime.GOOS == "windows" {
		script, name = "#!/bin/sh\necho stub-account\r\n", "gh.cmd"
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	results := append(gitResults(t), CheckResult{Component: CompHostingTool, Status: StatusReady, Resolved: bin})
	res := verifyInitAccess(context.Background(), newRequest(t, HostingGitHub, results))
	if res.Status != AuthReady || !strings.Contains(res.Detail, "hosted account stub-account") {
		t.Fatalf("want ready with hosted account, got %+v", res)
	}
}

func TestVerifyInitAccessNewCancelledContextKeepsNeedsAction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := verifyInitAccess(ctx, newRequest(t, HostingLocal, gitResults(t)))
	if res.Status != AuthNeedsAction {
		t.Fatalf("a cancelled run must stay needs-action, got %+v", res)
	}
}
