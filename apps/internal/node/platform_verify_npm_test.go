package node

// Platform-verify explicit npm dependency preparation (#1222): dependency
// preparation is the project's own business. A fresh candidate names its own
// `npm ci` ahead of the consuming command in the requested verification
// commands, and the platform never infers a hidden restore ahead of any
// command. Every configured command keeps its real outcome: a failing ci is
// that command's own failed exit, a command whose dependencies are missing
// fails with its own real exit — never a planner refusal, a rewritten argv
// or a skipped original.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const verifyNPMTestPackageJSON = `{"name":"verify-fixture","version":"1.0.0"}` + "\n"

const verifyNPMTestLockJSON = `{"lockfileVersion":3,"packages":{"":{"name":"verify-fixture","version":"1.0.0"},"node_modules/ms":{"version":"1.0.0","resolved":"https://registry.example.invalid/ms/-/ms-1.0.0.tgz","integrity":"sha512-AAAA"}}}` + "\n"

// prefixVerifyHostNPM puts fake compatible host node and npm executables
// first on PATH. The companion npm lives beside node in the same host
// distribution directory, matching the shared tool selection contract.
func prefixVerifyHostNPM(t *testing.T, npmScript string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "host-bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	nodeScript := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v26.13.1; exit 0; fi\nexit 9\n"
	writeExecutable(t, filepath.Join(dir, "node"), nodeScript)
	writeExecutable(t, filepath.Join(dir, "npm"), npmScript)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// runVerifyAttemptDirect drives executePlatformVerify against the fixture
// and keeps the attempt directory so tests can inspect checkout side effects.
func runVerifyAttemptDirect(t *testing.T, f *verifyFixture, req p.PlatformVerifyRequest, cachePath string) (*p.PlatformVerifyReceipt, string) {
	t.Helper()
	f.mu.Lock()
	f.claimAck = func() (int, any) { return 200, f.claimResponse(t, req, 1) }
	f.mu.Unlock()
	claim := mustClaim(t, f, req)
	dir := filepath.Join(t.TempDir(), "attempt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if cachePath != "" {
		ctx = gocache.WithCache(ctx, cachePath)
	}
	r := f.client.executePlatformVerify(ctx, dir, claim)
	if err := r.ValidateFor(req, claim.Attempt); err != nil {
		t.Fatalf("receipt does not answer the request: %v", err)
	}
	return r, filepath.Join(dir, "work")
}

// Explicitly configured ci then test on a fresh worktree: the ci command
// materializes the locked tree and the configured test consumes it, each as
// its own real command with its own argv, window and exit — the platform
// adds no command of its own.
func TestPlatformVerifyExplicitNPMCiRunsBeforeTestOnFreshWorktree(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-npm-explicit-ci-test", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "npm-ci", Argv: []string{"npm", "ci"}},
		{Name: "npm-test", Argv: []string{"npm", "test"}},
	}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then\n" +
		"  printf 'ci\\n' >> npm-log\n" +
		"  mkdir -p node_modules/ms\n" +
		"  echo '{\"name\":\"ms\",\"version\":\"1.0.0\"}' > node_modules/ms/package.json\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"test\" ]; then\n" +
		"  [ -f node_modules/ms/package.json ] || exit 33\n" +
		"  printf 'test\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	r, work := runVerifyAttemptDirect(t, f, req, "")
	if r.Outcome != p.PlatformVerifyPassed || len(r.Commands) != 2 {
		t.Fatalf("explicit ci then test should pass: %+v", r)
	}
	ci, test := r.Commands[0], r.Commands[1]
	if ci.Outcome != p.PlatformVerifyPassed || ci.ExitCode == nil || *ci.ExitCode != 0 ||
		test.Outcome != p.PlatformVerifyPassed || test.ExitCode == nil || *test.ExitCode != 0 {
		t.Fatalf("both configured commands must keep their real passed exits: %+v / %+v", ci, test)
	}
	if strings.Join(ci.Argv, "\x00") != "npm\x00ci" || strings.Join(test.Argv, "\x00") != "npm\x00test" {
		t.Fatalf("receipt recorded a rewritten argv: %v / %v", ci.Argv, test.Argv)
	}
	if ci.StartedAt.IsZero() || test.StartedAt.Before(ci.StartedAt) || test.EndedAt.Before(test.StartedAt) {
		t.Fatalf("configured commands must run in request order with real windows: %+v / %+v", ci, test)
	}
	log, err := os.ReadFile(filepath.Join(work, "npm-log"))
	if err != nil {
		t.Fatalf("read npm invocation log: %v", err)
	}
	if got := string(log); got != "ci\ntest\n" {
		t.Fatalf("npm calls = %q, want exactly the configured ci then the configured test", got)
	}
	if _, err := os.Stat(filepath.Join(work, "node_modules", "ms", "package.json")); err != nil {
		t.Fatalf("the explicit ci did not materialize the dependency tree: %v", err)
	}
	if ci.Restore != nil || test.Restore != nil {
		t.Fatalf("no platform-planned restore may appear on explicitly prepared commands: %+v / %+v", ci.Restore, test.Restore)
	}
	if len(r.Gaps) != 0 {
		t.Fatalf("successful explicit preparation must not add gaps: %v", r.Gaps)
	}
}

// No inferred restore: with only the consuming command configured on a fresh
// worktree, nothing plans or runs an install ahead of it — the command runs
// directly once and its missing dependency surfaces as that command's own
// real exit, never as a preparation refusal.
func TestPlatformVerifyNoInferredRestoreOnFreshWorktree(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-npm-no-restore", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "npm-test", Argv: []string{"npm", "test"}}}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then\n" +
		"  printf 'ci\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"test\" ]; then\n" +
		"  [ -f node_modules/ms/package.json ] || exit 33\n" +
		"  printf 'test\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	r, work := runVerifyAttemptDirect(t, f, req, "")
	if r.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("a missing dependency is the command's own real failure: %+v", r)
	}
	res := r.Commands[0]
	if res.Outcome != p.PlatformVerifyFailed || res.ExitCode == nil || *res.ExitCode != 33 ||
		res.StartedAt.IsZero() || res.EndedAt.Before(res.StartedAt) {
		t.Fatalf("the consuming command must keep its own real exit: %+v", res)
	}
	for _, banned := range []string{verifyPrepPrefix, "dependency restore", "npm ci --ignore-scripts"} {
		if strings.Contains(res.Cause, banned) {
			t.Fatalf("cause must not carry an inferred-restore refusal %q: %q", banned, res.Cause)
		}
	}
	if len(r.Gaps) != 0 {
		t.Fatalf("a command that ran must not gain a pre-start gap: %v", r.Gaps)
	}
	if res.Restore != nil {
		t.Fatalf("no restore evidence may exist without an explicitly configured restore: %+v", res.Restore)
	}
	if _, err := os.Stat(filepath.Join(work, "npm-log")); !os.IsNotExist(err) {
		t.Fatalf("nothing may run ahead of the configured command: %v", err)
	}
}

// A failing explicit ci keeps its real failed exit as its own command
// result; the following configured command still runs as its own command and
// reports its own outcome — nothing is skipped, retried or masked as an
// environment gap.
func TestPlatformVerifyExplicitNPMCiFailureKeepsRealExit(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-npm-ci-failure", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "npm-ci", Argv: []string{"npm", "ci"}},
		{Name: "npm-test", Argv: []string{"npm", "test"}},
	}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then\n" +
		"  printf 'ci\\n' >> npm-log\n" +
		"  echo 'registry temporarily unavailable' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"if [ \"$1\" = \"test\" ]; then\n" +
		"  [ -f node_modules/ms/package.json ] || exit 33\n" +
		"  printf 'test\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	r, work := runVerifyAttemptDirect(t, f, req, "")
	if r.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("a failed configured command must fail the receipt: %+v", r)
	}
	ci, test := r.Commands[0], r.Commands[1]
	if ci.Outcome != p.PlatformVerifyFailed || ci.ExitCode == nil || *ci.ExitCode != 1 ||
		ci.StartedAt.IsZero() || ci.EndedAt.Before(ci.StartedAt) {
		t.Fatalf("the failing ci must keep its real failed exit: %+v", ci)
	}
	if !strings.Contains(ci.Cause, "registry temporarily unavailable") {
		t.Fatalf("the failing ci lost its own output: %q", ci.Cause)
	}
	if test.Outcome != p.PlatformVerifyFailed || test.ExitCode == nil || *test.ExitCode != 33 {
		t.Fatalf("the following command must run and report its own outcome: %+v", test)
	}
	log, err := os.ReadFile(filepath.Join(work, "npm-log"))
	if err != nil {
		t.Fatalf("read npm invocation log: %v", err)
	}
	// The ci logged its invocation; the test's own dependency-missing exit
	// (33) fires before its log line, so the log holds exactly the ci.
	if got := string(log); got != "ci\n" {
		t.Fatalf("npm calls = %q, want the failing ci and the independently run test", got)
	}
	if ci.Restore != nil || test.Restore != nil {
		t.Fatalf("no platform-planned restore may appear: %+v / %+v", ci.Restore, test.Restore)
	}
}

// An explicitly configured install command runs exactly as requested — its
// argv is never rewritten and no extra install runs ahead of or after it.
func TestPlatformVerifyExplicitNPMInstallIsNotRewritten(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-npm-explicit", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "npm-ci", Argv: []string{"npm", "ci"}}}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then\n" +
		"  [ -z \"$2\" ] || exit 40\n" +
		"  printf 'ci\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"printf 'other\\n' >> npm-log\n" +
		"exit 41\n"
	prefixVerifyHostNPM(t, npmScript)
	r, work := runVerifyAttemptDirect(t, f, req, "")
	if r.Outcome != p.PlatformVerifyPassed || len(r.Commands) != 1 || r.Commands[0].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("explicit npm ci must run unchanged without an automatic restore: %+v", r)
	}
	log, err := os.ReadFile(filepath.Join(work, "npm-log"))
	if err != nil {
		t.Fatalf("read npm invocation log: %v", err)
	}
	if got := string(log); got != "ci\n" {
		t.Fatalf("npm calls = %q, want exactly the one configured ci and nothing else", got)
	}
	if r.Commands[0].Restore != nil {
		t.Fatalf("no restore evidence without an explicitly configured restore: %+v", r.Commands[0].Restore)
	}
}
