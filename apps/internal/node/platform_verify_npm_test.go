package node

// Platform-verify locked npm dependency restoration (#1021): a fresh exact
// candidate without node_modules gets one authorized `npm ci --ignore-scripts`
// restore through the same prepared toolchain/environment/sandbox identity
// before the requested npm command runs; a restore failure is separate
// preparation-stage evidence and the requested command never starts.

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

func TestPlatformVerifyLockedNPMRestoreRunsOnceBeforeOriginal(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-npm-restore", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "npm-test", Argv: []string{"npm", "test"}}}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then\n" +
		"  [ \"$2\" = \"--ignore-scripts\" ] || exit 30\n" +
		"  [ ! -f .restore-count ] || exit 31\n" +
		"  printf 'ci' > .restore-count\n" +
		"  mkdir -p node_modules/ms\n" +
		"  echo '{\"name\":\"ms\",\"version\":\"1.0.0\"}' > node_modules/ms/package.json\n" +
		"  printf 'ci\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"test\" ]; then\n" +
		"  [ \"$(cat .restore-count 2>/dev/null)\" = \"ci\" ] || exit 32\n" +
		"  [ -f node_modules/ms/package.json ] || exit 33\n" +
		"  printf 'test\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	cachePath := filepath.Join(t.TempDir(), "go-build")
	r, work := runVerifyAttemptDirect(t, f, req, cachePath)
	if r.Outcome != p.PlatformVerifyPassed || len(r.Commands) != 1 || r.Commands[0].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("npm restore + test should pass: %+v", r)
	}
	res := r.Commands[0]
	if strings.Join(res.Argv, "\x00") != "npm\x00test" {
		t.Fatalf("receipt recorded a rewritten argv: %v", res.Argv)
	}
	if res.ExitCode == nil || *res.ExitCode != 0 || res.StartedAt.IsZero() || res.EndedAt.Before(res.StartedAt) {
		t.Fatalf("original npm test did not record its real window/exit: %+v", res)
	}
	log, err := os.ReadFile(filepath.Join(work, "npm-log"))
	if err != nil {
		t.Fatalf("read npm invocation log: %v", err)
	}
	if got := string(log); got != "ci\ntest\n" {
		t.Fatalf("npm calls = %q, want exactly one restore then the original test", got)
	}
	if _, err := os.Stat(filepath.Join(work, "node_modules", "ms", "package.json")); err != nil {
		t.Fatalf("restored dependency tree missing in the candidate: %v", err)
	}
	if len(r.Gaps) != 0 {
		t.Fatalf("successful preparation must not add gaps: %v", r.Gaps)
	}
}

func TestPlatformVerifyLockedNPMRestoreFailureSkipsOriginal(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-npm-restore-fail", map[string]string{
		"package.json":      verifyNPMTestPackageJSON,
		"package-lock.json": verifyNPMTestLockJSON,
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "npm-test", Argv: []string{"npm", "test"}}}
	npmScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
		"if [ \"$1\" = \"ci\" ]; then\n" +
		"  printf 'ci\\n' >> npm-log\n" +
		"  echo 'registry temporarily unavailable' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"if [ \"$1\" = \"test\" ]; then\n" +
		"  printf 'test\\n' >> npm-log\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 34\n"
	prefixVerifyHostNPM(t, npmScript)
	cachePath := filepath.Join(t.TempDir(), "go-build")
	r, work := runVerifyAttemptDirect(t, f, req, cachePath)
	if r.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("restore failure must leave the original untested: %+v", r)
	}
	res := r.Commands[0]
	if res.Outcome != p.PlatformVerifyUntested || !res.StartedAt.IsZero() || !res.EndedAt.IsZero() || res.ExitCode != nil {
		t.Fatalf("original command must not have started: %+v", res)
	}
	for _, want := range []string{verifyPrepPrefix, "dependency restore npm ci --ignore-scripts", "exit 1", "registry temporarily unavailable", "original command did not run"} {
		if !strings.Contains(res.Cause, want) {
			t.Fatalf("preparation failure cause %q misses %q", res.Cause, want)
		}
	}
	if len(r.Gaps) != 1 {
		t.Fatalf("gaps = %v, want one preparation-stage gap", r.Gaps)
	}
	for _, want := range []string{"preparation failed before start", "npm-test", "dependency restore npm ci --ignore-scripts", "registry temporarily unavailable", "original command did not run"} {
		if !strings.Contains(r.Gaps[0], want) {
			t.Fatalf("preparation gap %q misses %q", r.Gaps[0], want)
		}
	}
	if !strings.Contains(r.Cause, verifyPrepPrefix) || !strings.Contains(r.Cause, "dependency restore") {
		t.Fatalf("receipt cause lost the preparation stage: %q", r.Cause)
	}
	log, err := os.ReadFile(filepath.Join(work, "npm-log"))
	if err != nil {
		t.Fatalf("read npm invocation log: %v", err)
	}
	if got := string(log); got != "ci\n" {
		t.Fatalf("npm calls = %q, want one failed restore and no original test", got)
	}
}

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
		"  exit 0\n" +
		"fi\n" +
		"exit 41\n"
	prefixVerifyHostNPM(t, npmScript)
	cachePath := filepath.Join(t.TempDir(), "go-build")
	r, _ := runVerifyAttemptDirect(t, f, req, cachePath)
	if r.Outcome != p.PlatformVerifyPassed || len(r.Commands) != 1 || r.Commands[0].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("explicit npm ci must run unchanged without an automatic restore: %+v", r)
	}
}
