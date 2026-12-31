// Tests for the first-repository import target-branch derivation
// (Issue #1165): a GitHub project must persist the origin default branch as
// a short branch name the Server's Github Host.Base can fetch
// ("refs/heads/<base>"), never a remote-tracking ref like
// "refs/remotes/origin/main"; a missing, unusable or anomalous origin
// default-branch reference is a reported failure, and the checked-out
// local branch never establishes the remote default. The fixtures use a
// real Git remote so the same names stay compatible with the existing
// Host.Base refspec.
package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// githubRemoteFixture builds one bare remote, one clone of it and pushes
// the given branches; it returns the clone's path. The remote HEAD is left
// on the first branch, so `git remote set-head origin -a` inside the clone
// resolves refs/remotes/origin/HEAD against a real remote default.
func githubRemoteFixture(t *testing.T, branches ...string) string {
	t.Helper()
	git := gitResults(t)[0].Resolved
	run := func(dir string, args ...string) {
		t.Helper()
		if _, e := accessCommand(context.Background(), git, "git",
			append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@e.invalid"}, args...)...); e != nil {
			t.Fatalf("git %v failed: %v", args, e)
		}
	}
	remote := filepath.Join(t.TempDir(), "remote.git")
	if _, e := accessCommand(context.Background(), git, "git", "init", "--quiet", "--bare", "-b", branches[0], remote); e != nil {
		t.Skipf("git unusable in this environment: %v", e)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	run(filepath.Dir(clone), "clone", "--quiet", remote, clone)
	for _, br := range branches {
		run(clone, "checkout", "--quiet", "-b", br, "--")
		if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
			"-c", "user.name=t", "-c", "user.email=t@e.invalid",
			"commit", "--quiet", "--allow-empty", "-m", br); e != nil {
			t.Skipf("git commit unusable in this environment: %v", e)
		}
		run(clone, "push", "--quiet", "origin", br)
	}
	run(clone, "fetch", "--quiet", "origin")
	run(clone, "remote", "set-head", "origin", "-a")
	return clone
}

// testGit runs one real Git command in dir and returns its trimmed stdout.
func testGit(t *testing.T, git, dir string, args ...string) string {
	t.Helper()
	out, e := accessCommand(context.Background(), git, "git",
		append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@e.invalid"}, args...)...)
	if e != nil {
		t.Fatalf("git %v failed: %v", args, e)
	}
	return strings.TrimSpace(out)
}

func githubCandidate(checkout string) importCandidate {
	return importCandidate{
		entry: repoEntry{checkout: checkout},
		kind:  "github",
		repo:  "acme/demo",
		name:  "demo",
	}
}

// The origin default branch is persisted as the short branch name, not the
// remote-tracking ref, and the name stays fetchable through the exact
// Github Host.Base refspec.
func TestDeriveBaseBranchGithubNormalizesOriginHEAD(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	cand := githubCandidate(clone)
	base, err := deriveBaseBranch(context.Background(), git, cand)
	if err != nil {
		t.Fatalf("derive failed: %v", err)
	}
	if base != "main" {
		t.Fatalf("want short branch main, got %q", base)
	}
	if strings.Contains(base, "refs/") {
		t.Fatalf("the base must never be a remote-tracking ref: %q", base)
	}
	verifyHostBaseRefspec(t, git, clone, base)
}

// Nested branch names are preserved whole: only the refs/remotes/origin/
// prefix is stripped, never a path component of the branch itself.
func TestDeriveBaseBranchGithubPreservesNestedBranchName(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main", "feature/nested")
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/feature/nested"); e != nil {
		t.Fatalf("set-head failed: %v", e)
	}
	base, err := deriveBaseBranch(context.Background(), git, githubCandidate(clone))
	if err != nil {
		t.Fatalf("derive failed: %v", err)
	}
	if base != "feature/nested" {
		t.Fatalf("want feature/nested, got %q", base)
	}
	verifyHostBaseRefspec(t, git, clone, base)
}

// A missing origin default-branch reference is a failure with an actionable
// recovery hint, even though the clone has a checked-out local branch: a
// local checkout never establishes the remote default.
func TestDeriveBaseBranchGithubMissingOriginHEADFailsWithoutLocalFallback(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"); e != nil {
		t.Fatalf("deleting origin/HEAD failed: %v", e)
	}
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"checkout", "--quiet", "-b", "dev"); e != nil {
		t.Fatalf("checkout failed: %v", e)
	}
	_, err := deriveBaseBranch(context.Background(), git, githubCandidate(clone))
	if err == nil {
		t.Fatal("a missing origin/HEAD must fail derivation")
	}
	if strings.Contains(err.Error(), "dev") {
		t.Fatalf("the checked-out local branch must not become the base: %v", err)
	}
}

// Recovery from a missing origin/HEAD uses the remote itself, not a local
// branch: the GitHub-specific hint (fetch origin, set-head origin -a)
// names the commands that actually repair the state, and running them lets
// the same import succeed. The origin stays GitHub-classified while a local
// URL rewrite keeps the fixture off the network.
func TestImportEntryGithubRefreshHintRecovers(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	localRemote := testGit(t, git, clone, "remote", "get-url", "origin")
	testGit(t, git, clone, "remote", "set-url", "origin", "https://github.com/acme/demo.git")
	testGit(t, git, clone, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")

	f := newImportFixture(t)
	res, out := runImport(t, f, clone, "\ny\n")
	if res.Status != StatusFailed {
		t.Fatalf("want failed before the refresh, got %+v\n%s", res, out)
	}
	for _, want := range []string{"run `git fetch origin`", "`git remote set-head origin -a`", "then re-run this entry"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("the GitHub hint must include %q, got %q", want, res.RecoveryHint)
		}
	}
	// A temporary local URL rewrite sends the hinted refresh commands to the
	// real local bare remote instead of the network; it is removed before the
	// re-run so the fixture keeps its GitHub-classified origin.
	testGit(t, git, clone, "config", "url."+localRemote+".insteadOf", "https://github.com/acme/demo.git")
	for _, args := range [][]string{{"fetch", "--quiet", "origin"}, {"remote", "set-head", "origin", "-a"}} {
		testGit(t, git, clone, args...)
	}
	testGit(t, git, clone, "config", "--unset-all", "url."+localRemote+".insteadOf")
	res2, out2 := runImport(t, f, clone, "\ny\n")
	if res2.Status != StatusReady {
		t.Fatalf("the hinted refresh must let the import succeed, got %+v\n%s", res2, out2)
	}
	pr := mustLoadConfig(t, f.serverPath).Projects[0]
	if pr.Kind != "github" || pr.Base != "main" {
		t.Fatalf("want github project with base main after recovery, got %+v", pr)
	}
}

// A dangling origin/HEAD — symbolic-ref pointing at a remote-tracking ref
// that does not exist — must also be refused: symbolic-ref alone succeeds,
// so the target ref is verified to resolve before it becomes the base.
func TestDeriveBaseBranchGithubDanglingOriginHEADFails(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/ghost"); e != nil {
		t.Fatalf("setting a dangling origin/HEAD failed: %v", e)
	}
	_, err := deriveBaseBranch(context.Background(), git, githubCandidate(clone))
	if err == nil {
		t.Fatal("a dangling origin/HEAD must fail derivation")
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("the failure must name the dangling target: %v", err)
	}
}

// An origin/HEAD that does not point into refs/remotes/origin/ is anomalous
// and is refused instead of leaking a non-branch ref as the base.
func TestDeriveBaseBranchGithubAnomalousOriginHEADFails(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"symbolic-ref", "refs/remotes/origin/HEAD", "refs/heads/main"); e != nil {
		t.Fatalf("setting origin/HEAD failed: %v", e)
	}
	_, err := deriveBaseBranch(context.Background(), git, githubCandidate(clone))
	if err == nil {
		t.Fatal("an anomalous origin/HEAD must fail derivation")
	}
}

// verifyHostBaseRefspec runs the exact refspec the Github Host.Base uses
// and checks the fetched ref resolves, proving the persisted base works
// with the Server's existing fetch protocol.
func verifyHostBaseRefspec(t *testing.T, git, checkout, base string) {
	t.Helper()
	if _, e := accessCommand(context.Background(), git, "git", "-C", checkout,
		"fetch", "origin", "+refs/heads/"+base+":refs/remotes/origin/"+base); e != nil {
		t.Fatalf("the Host.Base refspec must fetch the persisted base %q: %v", base, e)
	}
	out, e := accessCommand(context.Background(), git, "git", "-C", checkout,
		"rev-parse", "--verify", "refs/remotes/origin/"+base)
	if e != nil {
		t.Fatalf("the fetched base ref must resolve: %v", e)
	}
	if len(strings.TrimSpace(out)) != 40 {
		t.Fatalf("want a full object id, got %q", out)
	}
}

// The full import persists the short branch in server.json and shows it in
// the preview, so a confirmed import is claimable without manual edits.
func TestImportEntryGithubPersistsNormalizedBase(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	// Classify as github via a GitHub origin URL; the derivation still
	// reads the actual local refs, which mirror the real remote default.
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"remote", "set-url", "origin", "https://github.com/acme/demo.git"); e != nil {
		t.Fatalf("set-url failed: %v", e)
	}
	f := newImportFixture(t)
	res, out := runImport(t, f, clone, "\ny\n")
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v\n%s", res, out)
	}
	if !strings.Contains(out, "target branch:   main") {
		t.Fatalf("the preview must show the short branch name:\n%s", out)
	}
	pr := mustLoadConfig(t, f.serverPath).Projects[0]
	if pr.Kind != "github" || pr.Base != "main" {
		t.Fatalf("want github project with base main, got %+v", pr)
	}
}

// The failure path surfaces in the import entry too: an unusable origin
// default-branch reference fails the import without writing server.json.
func TestImportEntryGithubUnresolvableBaseFailsBeforeWrite(t *testing.T) {
	git := gitResults(t)[0].Resolved
	clone := githubRemoteFixture(t, "main")
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"); e != nil {
		t.Fatalf("deleting origin/HEAD failed: %v", e)
	}
	if _, e := accessCommand(context.Background(), git, "git", "-C", clone,
		"remote", "set-url", "origin", "https://github.com/acme/demo.git"); e != nil {
		t.Fatalf("set-url failed: %v", e)
	}
	f := newImportFixture(t)
	before, e := os.ReadFile(f.serverPath)
	if e != nil {
		t.Fatal(e)
	}
	res, out := runImport(t, f, clone, "\ny\n")
	if res.Status != StatusFailed {
		t.Fatalf("want failed, got %+v\n%s", res, out)
	}
	if res.RecoveryHint == "" {
		t.Fatalf("the failure must carry a recovery hint:\n%s", out)
	}
	for _, want := range []string{"git fetch origin", "git remote set-head origin -a"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("the GitHub hint must include %q, got %q", want, res.RecoveryHint)
		}
	}
	after, e := os.ReadFile(f.serverPath)
	if e != nil {
		t.Fatal(e)
	}
	if string(before) != string(after) {
		t.Fatalf("a failed import must not write server.json")
	}
}
