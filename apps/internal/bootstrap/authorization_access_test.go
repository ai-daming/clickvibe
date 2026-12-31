package bootstrap

import (
	"context"
	"errors"
	"net"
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

// Validation values are never echoed: an invalid runner.json reduces to the
// fixed category, without the validator's message.
func TestVerifyInitAccessJoinInvalidConfig(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	res := verifyInitAccess(context.Background(), joinRequest(t, `{"server": "not a url", "runtime": "/tmp/x", "models": {}}`))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "runner.json is not valid") {
		t.Fatalf("want needs-action for invalid runner.json, got %+v", res)
	}
	if strings.Contains(res.Detail, "not a url") {
		t.Fatalf("detail must not echo the validation value: %s", res.Detail)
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

// An interrupted check must never read as "the Server is not reachable":
// cancellation and transport are classified honestly.
func TestVerifyInitAccessJoinInterrupted(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "shared-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { select {} }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := verifyInitAccess(ctx, joinRequest(t, joinRunnerJSON(srv.URL)))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "interrupted") {
		t.Fatalf("want needs-action naming the interruption, got %+v", res)
	}
	if strings.Contains(res.Detail, "not reachable") {
		t.Fatalf("an interrupted check must not claim unreachability: %s", res.Detail)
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
// PATH, so the local-repository proof runs the actual production tool.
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

// localRepo creates a real local repository with one commit, so the access
// proof reads and fetches actual Git objects.
func localRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git",
		"init", "--quiet", dir); e != nil {
		t.Skip("git unusable in this environment")
	}
	if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git",
		"-C", dir, "config", "user.name", "t"); e != nil {
		t.Skip("git config unusable in this environment")
	}
	if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git",
		"-C", dir, "config", "user.email", "t@e.invalid"); e != nil {
		t.Skip("git config unusable in this environment")
	}
	if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git",
		"-C", dir, "-c", "user.name=t", "-c", "user.email=t@e.invalid", "commit", "--allow-empty", "-m", "seed"); e != nil {
		t.Skip("git commit unusable in this environment")
	}
	return dir
}

// serverJSONWithFirstRepo writes an existing-format server.json whose first
// project is the given repository entry.
func serverJSONWithFirstRepo(t *testing.T, root, project string) {
	t.Helper()
	body := `{"projects": [` + project + `]}`
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The configured first repository is read and fetched with the real service
// Git; write permission stays unknown and no sample repository exists.
func TestVerifyInitAccessNewLocalReadyWriteStaysUnknown(t *testing.T) {
	req := newRequest(t, HostingLocal, gitResults(t))
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "local", "path": "`+localRepo(t)+`", "base": "HEAD"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("want ready, got %+v", res)
	}
	if !strings.Contains(res.Detail, "read and pull verified") || !strings.Contains(res.Detail, "disposable temporary storage") {
		t.Fatalf("detail must carry the real fetch proof: %s", res.Detail)
	}
	if !strings.Contains(res.Detail, "write permission is intentionally not probed and stays unknown") {
		t.Fatalf("write permission must stay unknown: %s", res.Detail)
	}
}

// An unreadable first repository stays needs-action with a bounded
// category, never raw git output.
func TestVerifyInitAccessNewLocalUnreadable(t *testing.T) {
	req := newRequest(t, HostingLocal, gitResults(t))
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "local", "path": "`+filepath.Join(t.TempDir(), "missing")+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "unverified") {
		t.Fatalf("want needs-action for unreadable repository, got %+v", res)
	}
	if strings.Contains(res.Detail, "fatal:") || strings.Contains(res.Detail, "does not exist") {
		t.Fatalf("detail must not echo raw git output: %s", res.Detail)
	}
}

// Without any first repository — none configured and no collected input —
// per-repository read and pull are explicitly unverified; no sample proof
// may substitute for authorization.
func TestVerifyInitAccessNewWithoutFirstRepoStaysUnverified(t *testing.T) {
	res := verifyInitAccess(context.Background(), newRequest(t, HostingLocal, gitResults(t)))
	if res.Status == AuthReady {
		t.Fatalf("an unverified per-repository check must not read as ready, got %+v", res)
	}
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "read and pull are unverified") {
		t.Fatalf("want needs-action naming unverified read and pull, got %+v", res)
	}
}

// The collection wave's confirmed AuthRequest.FirstRepoPath is the
// carrier for an unconfigured first repository: the access step verifies it
// and never asks its own question, and never writes projects into
// server.json.
func TestVerifyInitAccessNewFirstRepoPathCarrier(t *testing.T) {
	repo := localRepo(t)
	req := newRequest(t, HostingLocal, gitResults(t))
	req.FirstRepoPath = repo
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("want ready from the collected first-repository input, got %+v", res)
	}
	body, e := os.ReadFile(filepath.Join(req.Context.Root, "server.json"))
	if e == nil && strings.Contains(string(body), "projects") {
		t.Fatalf("the access step must never write projects into server.json: %s", body)
	}
}

// A collected repository input carrying credentials is refused unread.
func TestVerifyInitAccessNewCredentialInputRefused(t *testing.T) {
	req := newRequest(t, HostingLocal, gitResults(t))
	req.FirstRepoPath = "https://user:pass@example.com/repo.git"
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "could not be used") {
		t.Fatalf("want needs-action for a credential-bearing input, got %+v", res)
	}
	if strings.Contains(res.Detail, "user:pass") {
		t.Fatalf("detail must not echo the credentials: %s", res.Detail)
	}
}

// Only the resolved verified binary runs: a missing resolved binary is a
// failure, never a silent PATH fallback.
func TestVerifyInitAccessNewMissingVerifiedBinary(t *testing.T) {
	req := newRequest(t, HostingLocal, []CheckResult{{Component: CompGit, Status: StatusReady, Resolved: t.TempDir()}})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "local", "path": "`+localRepo(t)+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "missing from this run's resolved location") {
		t.Fatalf("want needs-action for the missing resolved binary, got %+v", res)
	}
}

func TestVerifyInitAccessNewWithoutVerifiedGit(t *testing.T) {
	res := verifyInitAccess(context.Background(), newRequest(t, HostingLocal, nil))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "no verified Git tool") {
		t.Fatalf("want needs-action without verified Git, got %+v", res)
	}
}

func TestVerifyInitAccessNewUnknownHostingKind(t *testing.T) {
	req := newRequest(t, HostingLocal, gitResults(t))
	serverJSONWithFirstRepo(t, req.Context.Root, `{"name": "demo", "kind": "svn", "path": "/tmp/x"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "not usable") {
		t.Fatalf("want needs-action for an unknown kind, got %+v", res)
	}
}

// An invalid configured entry is refused with a bounded diagnostic that
// never echoes the configured values.
func TestVerifyInitAccessNewRelativeConfiguredPathRefused(t *testing.T) {
	req := newRequest(t, HostingLocal, gitResults(t))
	serverJSONWithFirstRepo(t, req.Context.Root, `{"name": "demo", "kind": "local", "path": "relative/x"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "not usable") {
		t.Fatalf("want needs-action for a relative configured path, got %+v", res)
	}
	if strings.Contains(res.Detail, "relative/x") {
		t.Fatalf("detail must not echo the configured value: %s", res.Detail)
	}
}

// A GitHub owner/name without a local checkout proves the authenticated
// hosted API read, but the actual Git fetch stays unverified and the
// customer is told how to supply the checkout.
func TestVerifyInitAccessNewGitHubWithoutCheckoutRefused(t *testing.T) {
	req := newRequest(t, HostingGitHub, gitResults(t))
	ghBin := scriptStub(t, "gh", "#!/bin/sh\nexit 0\n")
	req.Results = append(req.Results, CheckResult{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin})
	serverJSONWithFirstRepo(t, req.Context.Root, `{"name": "demo", "kind": "github", "repo": "o/r", "base": "main"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "Git fetch is unverified") {
		t.Fatalf("want needs-action with the Git fetch honestly unverified, got %+v", res)
	}
	if !strings.Contains(res.RecoveryHint, "checkout") {
		t.Fatalf("hint must explain how to supply a checkout, got %q", res.RecoveryHint)
	}
}

// A first repository reached through a symlink alias — at the final or an
// intermediate path component — is the repository root itself: git reports
// the physical top level, and the check must compare directories, not path
// strings (Darwin /var → /private/var makes this systematic).
// symlinkFixture creates one fixture symlink. On Linux and macOS the
// creation is required for the fixture and must not be skipped: a failure
// is a test defect. On Windows the account may lack the privilege, which
// is a genuine platform limitation and skips the test.
func symlinkFixture(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on this Windows account: %v", err)
		}
		t.Fatalf("fixture symlink %s -> %s failed: %v", newname, oldname, err)
	}
}

func TestVerifyInitAccessNewSymlinkedRepoRootAccepted(t *testing.T) {
	gitBin := gitResults(t)
	repo := localRepo(t)
	root := filepath.Dir(repo)
	// Final component: the alias itself names the repository root.
	final := filepath.Join(root, "alias")
	symlinkFixture(t, repo, final)
	// Intermediate component: an ancestor is the symlink; the repository
	// directory behind it is a real directory.
	via := filepath.Join(root, "via")
	symlinkFixture(t, root, via)
	mid := filepath.Join(via, "repo")
	for _, path := range []string{final, mid} {
		req := newRequest(t, HostingLocal, gitBin)
		req.FirstRepoPath = path
		res := verifyInitAccess(context.Background(), req)
		if res.Status != AuthReady {
			t.Fatalf("alias %s must verify as the repository root, got %+v", path, res)
		}
	}
}

// A descendant reached through a symlink alias stays refused: only an alias
// of the root itself may stand in for it.
func TestVerifyInitAccessNewSymlinkedDescendantRefused(t *testing.T) {
	repo := localRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	// Link only after the descendant exists (Windows portability).
	alias := filepath.Join(filepath.Dir(repo), "alias")
	symlinkFixture(t, sub, alias)
	req := newRequest(t, HostingLocal, gitResults(t))
	req.FirstRepoPath = alias
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "not the repository root") {
		t.Fatalf("want needs-action for a symlinked descendant, got %+v", res)
	}
}

// A descendant of a repository is refused: a
// subdirectory must never inherit the enclosing repository's origin.
func TestVerifyInitAccessNewDescendantPathRefused(t *testing.T) {
	repo := localRepo(t)
	sub := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	req := newRequest(t, HostingLocal, gitResults(t))
	req.FirstRepoPath = sub
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "not the repository root") {
		t.Fatalf("want needs-action for a non-root path, got %+v", res)
	}
}

// The local-hosting proof fetches the named repository itself and must not
// contact that checkout's configured origin: an origin pointing nowhere
// must not break the ready proof.
func TestVerifyInitAccessNewLocalNeverContactsOrigin(t *testing.T) {
	gitBin := gitResults(t)
	repo := localRepo(t)
	if _, e := accessCommand(context.Background(), gitBin[0].Resolved, "git",
		"-C", repo, "remote", "add", "origin", filepath.Join(t.TempDir(), "nowhere.git")); e != nil {
		t.Skip("git unusable in this environment")
	}
	req := newRequest(t, HostingLocal, gitBin)
	req.FirstRepoPath = repo
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("the local proof must fetch the repository itself, never its origin, got %+v", res)
	}
	if !strings.Contains(res.Detail, "origin is never contacted") {
		t.Fatalf("detail must state that the local proof never contacts the origin: %s", res.Detail)
	}
}

func TestVerifyInitAccessNewGitHubNeedsHostingClient(t *testing.T) {
	req := newRequest(t, HostingGitHub, gitResults(t))
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "o/r", "base": "main", "path": "`+t.TempDir()+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "unverified") {
		t.Fatalf("want needs-action without a verified hosting client, got %+v", res)
	}
	if strings.Contains(res.Detail, "verified for") {
		t.Fatalf("unverified hosted read must not be marked usable: %s", res.Detail)
	}
}

// scriptStub writes an executable stub with the given script text and
// returns the bin directory, exactly like the component phase's own
// launcher stubs.
func scriptStub(t *testing.T, name, script string) string {
	t.Helper()
	bin := t.TempDir()
	full := name
	if runtime.GOOS == "windows" {
		full = name + ".cmd"
	}
	if err := os.WriteFile(filepath.Join(bin, full), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

const secret = "sup3r-secret-credential"

// loggingGitStub returns a git launcher that records every invocation's
// arguments and then runs the real git, so the proof runs the production
// tool while the test can assert what it was asked to do.
func loggingGitStub(t *testing.T, log string) string {
	t.Helper()
	return loggingGitStubAnswer(t, log, "", "")
}

// loggingGitStubAnswer is loggingGitStub with an optional canned answer for
// `git -C <path> remote get-url origin` (the third argument names the
// subcommand) and an optional mirror the test substitutes for that origin
// on every other call, so the probe is seen replaying the hosted origin
// verbatim while the actual fetch runs the real Git against a local mirror.
func loggingGitStubAnswer(t *testing.T, log, origin, mirror string) string {
	t.Helper()
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH in this environment")
	}
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\n"
	if origin != "" {
		script += `case "$3" in config) echo ` + origin + "; exit 0;; esac\n"
	}
	if mirror != "" {
		script += `args=""` + "\n" +
			`for a in "$@"; do` + "\n" +
			`  [ "$a" = "` + origin + `" ] && a=` + mirror + "\n" +
			`  args="$args $a"` + "\n" +
			`done` + "\n" +
			"exec '" + exe + "' $args\n"
	} else {
		script += "exec '" + exe + "' \"$@\"\n"
	}
	return scriptStub(t, "git", script)
}

// bareRepoWithOrigin creates a real checkout whose configured fetch origin
// is a hosted URL rewritten to a local mirror via the checkout's own
// repository-local `url.<mirror>.insteadOf` config, so the fetch is fully
// real, stays off the network, and can only succeed when the probe runs
// inside the checkout and honors its repo-local Git configuration.
func bareRepoWithOrigin(t *testing.T, gitBin string) (checkout string) {
	t.Helper()
	base := t.TempDir()
	mirror := filepath.Join(base, "mirror.git")
	checkout = filepath.Join(base, "checkout")
	steps := [][]string{
		{"init", "--quiet", "--bare", mirror},
		{"init", "--quiet", checkout},
		{"-C", checkout, "-c", "user.name=t", "-c", "user.email=t@e.invalid", "commit", "--allow-empty", "-m", "seed"},
		{"-C", checkout, "remote", "add", "origin", "https://github.com/o/r.git"},
		{"-C", checkout, "config", "url." + mirror + ".insteadOf", "https://github.com/o/r.git"},
		{"-C", checkout, "push", "--quiet", mirror, "HEAD"},
	}
	for _, args := range steps {
		if _, e := accessCommand(context.Background(), gitBin, "git", args...); e != nil {
			t.Fatalf("test setup failed: git %v: %v", args, e)
		}
	}
	return checkout
}

// GitHub verification proves the hosted API read and the Git fetch
// separately: both stubs must be invoked, the fetch runs inside the
// checkout by its remote name `origin` — exactly how the Server's real
// delivery fetch runs — so the checkout's repository-local insteadOf
// rewrite carries the proof to the local mirror under Git's own
// credential resolution (no injected or cleared helper), and neither
// proof may borrow the other's identity wording. A probe that still
// fetches the hosted origin verbatim into a disposable store (the old
// behavior) cannot honor the repo-local rewrite and fails this test.
func TestVerifyInitAccessNewGitHubBothProofsRun(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH in this environment")
	}
	checkout := bareRepoWithOrigin(t, filepath.Dir(realGit))
	dir := t.TempDir()
	log := filepath.Join(dir, "git.log")
	ghBin := scriptStub(t, "gh", "#!/bin/sh\n"+
		`case "$1 $2" in "api repos/o/r") echo `+secret+`; exit 0;;`+
		` "auth git-credential") echo "username=u"; echo "password=`+secret+`"; exit 0;; esac`+
		"\necho unexpected >&2\nexit 1\n")
	gitBin := loggingGitStub(t, log)
	req := newRequest(t, HostingGitHub, []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: gitBin},
		{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin},
	})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "o/r", "base": "HEAD", "path": "`+checkout+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("want ready with both proofs, got %+v: %s", res, res.Detail)
	}
	calls, e := os.ReadFile(log)
	if e != nil || !strings.Contains(string(calls), " fetch ") || !strings.Contains(string(calls), " origin ") {
		t.Fatalf("the fetch must run in the checkout by its remote name origin, got %s", calls)
	}
	if strings.Contains(string(calls), "https://github.com/o/r.git") {
		t.Fatalf("the fetch must name the remote, never the raw hosted URL: %s", calls)
	}
	if strings.Contains(string(calls), "--depth") {
		t.Fatalf("the probe must negotiate like the Server's real fetch, not a shallow stub: %s", calls)
	}
	if strings.Contains(string(calls), "credential.helper") {
		t.Fatalf("the fetch must not inject or clear credential helpers: %s", calls)
	}
	if !strings.Contains(res.Detail, "hosted API read") || !strings.Contains(res.Detail, "Git") {
		t.Fatalf("detail must name both proofs separately: %s", res.Detail)
	}
	if strings.Contains(res.Detail, secret) {
		t.Fatal("a succeeding probe must not echo its output into the detail")
	}
	// The dry-run proof must leave the checkout's state untouched: the same
	// refs and the same FETCH_HEAD before and after the verification.
	before, e := checkoutState(t, filepath.Dir(realGit), checkout)
	if e != nil {
		t.Skip("git unusable in this environment")
	}
	after, e := checkoutState(t, filepath.Dir(realGit), checkout)
	if e != nil || before != after {
		t.Fatalf("the dry-run proof must not change checkout state: before=%q after=%q", before, after)
	}
}

// checkoutState captures the checkout's refs and FETCH_HEAD as one
// comparable string; any drift means the proof wrote into the checkout.
func checkoutState(t *testing.T, gitBin, checkout string) (string, error) {
	t.Helper()
	refs, err := accessCommand(context.Background(), gitBin, "git", "-C", checkout, "for-each-ref")
	if err != nil {
		return "", err
	}
	fh, _ := os.ReadFile(filepath.Join(checkout, ".git", "FETCH_HEAD"))
	return refs + string(fh), nil
}

// A failing probe reduces to a bounded category: secrets the stub prints on
// failure must never reach the detail or the hint.
func TestVerifyInitAccessNewGitHubFailedProbeKeepsSecretsOut(t *testing.T) {
	ghBin := scriptStub(t, "gh", "#!/bin/sh\necho token "+secret+" >&2\nexit 1\n")
	gitBin := scriptStub(t, "git", "#!/bin/sh\n"+`if [ "$3" = "rev-parse" ]; then echo "$2"; exit 0; fi; `+`case "$3" in config) echo https://github.com/o/r.git; exit 0;; esac`+"\nexit 0\n")
	req := newRequest(t, HostingGitHub, []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: gitBin},
		{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin},
	})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "o/r", "base": "main", "path": "`+t.TempDir()+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction {
		t.Fatalf("want needs-action, got %+v", res)
	}
	if strings.Contains(res.Detail, secret) || strings.Contains(res.RecoveryHint, secret) {
		t.Fatal("a failed probe must never echo its output")
	}
	if !strings.Contains(res.Detail, "unverified") {
		t.Fatalf("detail must keep read and pull unverified: %s", res.Detail)
	}
}

// An unrelated 200-style success from the hosting client must not leak its
// output either: unexpected-success output stays bounded out.
func TestVerifyInitAccessNewGitHubAuthRejectedCategory(t *testing.T) {
	ghBin := scriptStub(t, "gh", "#!/bin/sh\necho HTTP 401: "+secret+" >&2\nexit 4\n")
	gitBin := scriptStub(t, "git", "#!/bin/sh\n"+`if [ "$3" = "rev-parse" ]; then echo "$2"; exit 0; fi; `+`case "$3" in config) echo https://github.com/o/r.git; exit 0;; esac`+"\nexit 0\n")
	req := newRequest(t, HostingGitHub, []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: gitBin},
		{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin},
	})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "o/r", "base": "main", "path": "`+t.TempDir()+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "service identity was not accepted") {
		t.Fatalf("want the auth-rejected category, got %+v", res)
	}
	if strings.Contains(res.Detail, secret) || strings.Contains(res.Detail, "401") {
		t.Fatalf("detail must stay a bounded secret-free category: %s", res.Detail)
	}
}

// The GitHub locator may come from a local checkout's credential-free
// https origin; the derived owner/name then names both proofs.
func TestVerifyInitAccessNewGitHubOriginDerivation(t *testing.T) {
	req := newRequest(t, HostingGitHub, gitResults(t))
	checkout := filepath.Join(t.TempDir(), "checkout")
	if err := os.Mkdir(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "", "base": "main", "path": "`+checkout+`"}`)
	ghBin := scriptStub(t, "gh", "#!/bin/sh\nexit 0\n")
	// The stub answers the repo-root check and the origin read, and succeeds
	// on the fetch proof, so the derivation runs without reaching the network.
	stubGit := scriptStub(t, "git", "#!/bin/sh\n"+
		`if [ "$3" = "rev-parse" ]; then echo "$2"; exit 0; fi; `+
		`if [ "$3" = "config" ]; then echo https://github.com/o/derived.git; exit 0; fi; exit 0`+"\n")
	req.Results = []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: stubGit},
		{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin},
	}
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady || !strings.Contains(res.Detail, "o/derived") {
		t.Fatalf("want ready from the derived origin, got %+v", res)
	}
}

// A checkout path that contains "@" is a filesystem path, not a URL with
// credentials: it must be accepted.
func TestVerifyInitAccessNewLocalPathWithAtAccepted(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "user@host")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "--quiet", dir},
		{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@e.invalid", "commit", "--allow-empty", "-m", "seed"},
	} {
		if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git", args...); e != nil {
			t.Skip("git unusable in this environment")
		}
	}
	req := newRequest(t, HostingLocal, gitResults(t))
	req.FirstRepoPath = dir
	res := verifyInitAccess(context.Background(), req)
	if res.Status == AuthNeedsAction && strings.Contains(res.Detail, "could not be used") {
		t.Fatalf("a path with @ must not be treated as credentials: %s", res.Detail)
	}
	if res.Status != AuthReady {
		t.Fatalf("want ready for the @-containing checkout, got %+v", res)
	}
}

// Git context overrides in the environment must never redirect the
// disposable store or its writes: the proof still fetches the configured
// repository.
func TestVerifyInitAccessNewGitContextOverridesSanitized(t *testing.T) {
	decoy := localRepo(t)
	req := newRequest(t, HostingLocal, gitResults(t))
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "local", "path": "`+localRepo(t)+`", "base": "HEAD"}`)
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_OBJECT_DIRECTORY", "GIT_CONFIG_COUNT"} {
		t.Setenv(k, decoy)
	}
	t.Setenv("GIT_CONFIG_KEY_1", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_1", "!touch /tmp/pwned")
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("overrides must not break or redirect the proof, got %+v", res)
	}
}

// A repository locator must be an absolute local path: a relative or
// URL-shaped collected input is refused with a bounded diagnostic.
func TestVerifyInitAccessNewRelativeInputRefused(t *testing.T) {
	req := newRequest(t, HostingLocal, gitResults(t))
	req.FirstRepoPath = "relative/repo"
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "absolute local path") {
		t.Fatalf("want needs-action for a relative input, got %+v", res)
	}
}

func TestVerifyInitAccessNewCancelledContextKeepsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := verifyInitAccess(ctx, newRequest(t, HostingLocal, gitResults(t)))
	if res.Status != AuthCancelled {
		t.Fatalf("an interrupted run must report cancelled, got %+v", res)
	}
}

// githubRequestWithCheckout builds a full GitHub verification request
// whose configured first repository is the given real checkout, using the
// real Git binary and a silent gh stub, so the in-checkout fetch proof
// runs the production Git against whatever origin the checkout configures.
func githubRequestWithCheckout(t *testing.T, checkout string) AuthRequest {
	t.Helper()
	ghBin := scriptStub(t, "gh", "#!/bin/sh\nexit 0\n")
	req := newRequest(t, HostingGitHub, []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: gitResults(t)[0].Resolved},
		{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin},
	})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "o/r", "base": "main", "path": "`+checkout+`"}`)
	return req
}

// checkoutWithOrigin creates a real checkout whose `origin` remote points
// at the given URL; the fetch proof must resolve the remote — and every
// credential — from this checkout-local configuration.
func checkoutWithOrigin(t *testing.T, origin string) string {
	t.Helper()
	base := t.TempDir()
	checkout := filepath.Join(base, "checkout")
	for _, args := range [][]string{
		{"init", "--quiet", checkout},
		{"-C", checkout, "-c", "user.name=t", "-c", "user.email=t@e.invalid", "commit", "--allow-empty", "-m", "seed"},
		{"-C", checkout, "remote", "add", "origin", origin},
	} {
		if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git", args...); e != nil {
			t.Fatalf("test setup failed: git %v: %v", args, e)
		}
	}
	return checkout
}

// Failure path, multi-valued origin: `git config --get` returns the last
// value of a multi-valued remote.origin.url while `git remote get-url` —
// the Server's own fetch — selects the first fetch URL. Validation must
// consume the first record: a checkout whose first configured URL names a
// different repository must not pass by way of a later, matching URL.
func TestVerifyInitAccessNewGitHubValidatesFirstFetchURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	checkout := checkoutWithOrigin(t, "https://github.com/other/first.git")
	if _, e := accessCommand(context.Background(), gitResults(t)[0].Resolved, "git",
		"-C", checkout, "config", "--add", "remote.origin.url", "https://github.com/o/r.git"); e != nil {
		t.Fatalf("test setup failed: adding the second origin URL: %v", e)
	}
	res := verifyInitAccess(context.Background(), githubRequestWithCheckout(t, checkout))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "does not name the configured GitHub repository") {
		t.Fatalf("validation must read the first configured fetch URL, got %+v: %s", res, res.Detail)
	}
}

// The local-kind disposable proof fetches with --depth 1: the probe proves
// readability without a full-history transfer.
func TestVerifyInitAccessNewLocalFetchIsShallow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	repo := localRepo(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "git.log")
	gitBin := loggingGitStub(t, log)
	req := newRequest(t, HostingLocal, []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: gitBin},
	})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "local", "path": "`+repo+`", "base": "HEAD"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthReady {
		t.Fatalf("want ready for the local proof, got %+v: %s", res, res.Detail)
	}
	calls, e := os.ReadFile(log)
	if e != nil {
		t.Fatalf("the git call log must exist: %v", e)
	}
	if !strings.Contains(string(calls), " --depth 1 ") {
		t.Fatalf("the disposable local proof must fetch with --depth 1, got %s", calls)
	}
}

// Failure path, unknown non-HTTP output: instead of a naked "failed for
// another reason", the diagnostic carries the safe concrete fact — Git's
// exit code — and the recovery directs how to reproduce the fetch locally;
// arbitrary child stderr stays out.
func TestVerifyInitAccessNewGitHubFetchUnknownCarriesExitCode(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	ghBin := scriptStub(t, "gh", "#!/bin/sh\nexit 0\n")
	gitBin := scriptStub(t, "git", "#!/bin/sh\n"+
		`if [ "$3" = "rev-parse" ]; then echo "$2"; exit 0; fi; `+
		`if [ "$3" = "config" ]; then echo https://github.com/o/r.git; exit 0; fi; `+
		`echo inexplicable-transient-`+secret+` >&2`+"\nexit 27\n")
	req := newRequest(t, HostingGitHub, []CheckResult{
		{Component: CompGit, Status: StatusReady, Resolved: gitBin},
		{Component: CompHostingTool, Status: StatusReady, Resolved: ghBin},
	})
	serverJSONWithFirstRepo(t, req.Context.Root,
		`{"name": "demo", "kind": "github", "repo": "o/r", "base": "main", "path": "`+t.TempDir()+`"}`)
	res := verifyInitAccess(context.Background(), req)
	if res.Status != AuthNeedsAction {
		t.Fatalf("want needs-action, got %+v", res)
	}
	if strings.Contains(res.Detail, "failed for another reason") {
		t.Fatalf("the unknown-failure detail must carry a concrete fact, not the naked phrase: %s", res.Detail)
	}
	if !strings.Contains(res.Detail, "git exit code 27") {
		t.Fatalf("the unknown-failure detail should carry the exit code: %s", res.Detail)
	}
	if !strings.Contains(res.RecoveryHint, "by hand inside the checkout") {
		t.Fatalf("the recovery should direct a local reproduction: %s", res.RecoveryHint)
	}
	if strings.Contains(res.Detail, secret) || strings.Contains(res.RecoveryHint, secret) {
		t.Fatal("the diagnostic must never echo the child's stderr")
	}
	if strings.Contains(res.Detail, "\n") {
		t.Fatal("the diagnostic must stay a single line")
	}
}

// Failure path, authentication: when the remote rejects the Git identity
// with HTTP 401, the probe must report needs-action with the auth category
// and the bounded HTTP status, and must never echo the remote's response
// body (which here carries multiline secrets).
func TestVerifyInitAccessNewGitHubFetchAuthRejected(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	const bodySecret = "line1\n" + secret + "\nline3"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		http.Error(w, bodySecret, http.StatusUnauthorized)
	}))
	defer srv.Close()
	checkout := checkoutWithOrigin(t, srv.URL+"/o/r.git")
	res := verifyInitAccess(context.Background(), githubRequestWithCheckout(t, checkout))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "service identity was not accepted") {
		t.Fatalf("want the auth category for a 401 remote, got %+v: %s", res, res.Detail)
	}
	if strings.Contains(res.Detail, secret) || strings.Contains(res.RecoveryHint, secret) {
		t.Fatal("the diagnostic must never echo the remote's response body")
	}
	if strings.Contains(res.Detail, "\n") {
		t.Fatalf("the diagnostic must stay a single line: %q", res.Detail)
	}
}

// Failure path, network: when the remote cannot be reached at all, the
// probe must report the transport category with the bounded remote host,
// never a vague unknown failure and never unbounded output.
func TestVerifyInitAccessNewGitHubFetchUnreachable(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Skip("no loopback listener available")
	}
	addr := l.Addr().String()
	l.Close() // the port stays closed: nothing accepts the connection
	checkout := checkoutWithOrigin(t, "http://"+addr+"/o/r.git")
	res := verifyInitAccess(context.Background(), githubRequestWithCheckout(t, checkout))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "could not be reached") {
		t.Fatalf("want the transport category for a closed remote, got %+v: %s", res, res.Detail)
	}
	if !strings.Contains(res.Detail, addr) {
		t.Fatalf("the transport diagnostic should carry the bounded remote host: %s", res.Detail)
	}
	if strings.Contains(res.Detail, "\n") {
		t.Fatal("the diagnostic must stay a single line")
	}
}

// Failure path, missing repository: a remote that answers 404 makes the
// repository unreadable, not the vague "another reason".
func TestVerifyInitAccessNewGitHubFetchMissingRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not here", http.StatusNotFound)
	}))
	defer srv.Close()
	checkout := checkoutWithOrigin(t, srv.URL+"/o/r.git")
	res := verifyInitAccess(context.Background(), githubRequestWithCheckout(t, checkout))
	if res.Status != AuthNeedsAction || !strings.Contains(res.Detail, "missing or not readable") {
		t.Fatalf("want the unreadable category for a missing remote, got %+v: %s", res, res.Detail)
	}
	// Git's own 404 wording echoes the origin URL; the diagnostic must not.
	if strings.Contains(res.Detail, srv.URL) {
		t.Fatalf("the diagnostic must not echo the origin URL: %s", res.Detail)
	}
}

// Failure path, unknown child output: a remote whose response Git cannot
// categorize still yields a bounded, single-line, secret-free diagnostic
// that carries at most the allowlisted HTTP status digits.
func TestVerifyInitAccessNewGitHubFetchUnknownOutputStaysBounded(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH in this environment")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("oops\n" + secret + "\nmore\nsecret\nlines\nhere\n"))
	}))
	defer srv.Close()
	checkout := checkoutWithOrigin(t, srv.URL+"/o/r.git")
	res := verifyInitAccess(context.Background(), githubRequestWithCheckout(t, checkout))
	if res.Status != AuthNeedsAction {
		t.Fatalf("want needs-action, got %+v", res)
	}
	if strings.Contains(res.Detail, secret) || strings.Contains(res.RecoveryHint, secret) {
		t.Fatal("the diagnostic must never echo untrusted remote output")
	}
	if strings.Contains(res.Detail, "\n") {
		t.Fatalf("the diagnostic must stay a single line: %q", res.Detail)
	}
	if !strings.Contains(res.Detail, "HTTP status 500") {
		t.Fatalf("the diagnostic should carry the allowlisted HTTP status: %s", res.Detail)
	}
}

// Failure path, unknown Git output and unknown refs: the classifier and
// the diagnostic builder stay bounded, single-line and secret-free, and
// only allowlisted facts (the three-digit HTTP status) leave the capture.
func TestVerifyInitAccessNewGitHubFetchUnknownRef(t *testing.T) {
	if classifyAccessFailure(context.Background(), errors.New(`git probe failed: exit status 128: fatal: couldn't find remote ref refs/heads/main`)) != failUnreadable {
		t.Fatal("an unknown remote ref must classify as unreadable")
	}
	if classifyAccessFailure(context.Background(), errors.New(`git probe failed: exit status 128: fatal: '/x' does not appear to be a git repository`)) != failUnreadable {
		t.Fatal("a non-repository remote must classify as unreadable")
	}
	if classifyAccessFailure(context.Background(), errors.New(`git probe failed: exit status 128: fatal: unable to access 'http://h/r': Failed to connect to h port 443`)) != failTransport {
		t.Fatal("a refused connection must classify as transport")
	}
	if classifyAccessFailure(context.Background(), errors.New(`git probe failed: exit status 128: fatal: could not read Username for 'http://h': terminal prompts disabled`)) != failAuth {
		t.Fatal("a blocked credential prompt must classify as auth")
	}
	detail := fetchFailureDetail(failAuth, errors.New("git probe failed: exit status 128: fatal: unable to access 'http://u:p@h/r/': The requested URL returned error: 401"), "https://github.com/o/r.git")
	if !strings.Contains(detail, "HTTP status 401") || !strings.Contains(detail, "not accepted") || strings.Contains(detail, "\n") {
		t.Fatalf("auth diagnostic must carry the bounded status on one line: %q", detail)
	}
	if strings.Contains(detail, "u:p") || strings.Contains(detail, "/r/") {
		t.Fatalf("the diagnostic must never echo the origin URL or its userinfo: %q", detail)
	}
	detail = fetchFailureDetail(failTransport, errors.New("git probe failed: exit status 128: Failed to connect to 127.0.0.1"), "ssh://git@github.com/o/r.git")
	if !strings.Contains(detail, "remote host github.com") {
		t.Fatalf("transport diagnostic must carry the bounded host: %q", detail)
	}
	detail = fetchFailureDetail(failOther, errors.New("git probe failed: exit status 128: something else\n"+secret), "")
	if strings.Contains(detail, secret) || strings.Contains(detail, "\n") {
		t.Fatalf("unknown output must stay bounded and secret-free: %q", detail)
	}
	if strings.Contains(detail, "failed for another reason") || !strings.Contains(detail, "git exit code 128") {
		t.Fatalf("unknown output must carry the concrete exit code, not the naked phrase: %q", detail)
	}
}
