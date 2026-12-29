package node

// Failure-path tests for the Runner's pre-start environment gap producer
// (#1024, Runner wave): each proved refusal names its stage and binds a
// valid task report; ordinary errors never become gaps, and an unproved
// shape keeps the conservative failure result.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func gapConfig(cli string) Config {
	c := Config{Runtime: string(filepath.Separator) + "tmp", Capacity: 1, PollSeconds: 1}
	c.Models.Lead = []string{cli, "--run"}
	c.Models.Worker = []string{cli, "--run"}
	c.Models.Reviewer = []string{cli, "--review"}
	return c
}

// A stub CLI entry (not resolvable, not a managed family) is never a
// pre-start gap: the Team's launch preparation may provision a release and
// extend PATH before the entry runs, so only the typed mid-run fact
// reports a CLI refusal.
func TestPrestartEnvGapStubCLINotAGap(t *testing.T) {
	if g := prestartEnvGap(context.Background(), t.TempDir(), gapConfig("definitely-missing-cli-xyz"), nil); g != nil {
		t.Fatalf("an unresolvable stub CLI must stay on the ordinary path, got %+v", g)
	}
}

// A claim temp directory that refuses a real write is a proved gap; an
// ordinary working environment produces no gap at all.
func TestPrestartEnvGapTmpDirAndCleanMachine(t *testing.T) {
	dir := t.TempDir()
	if g := prestartEnvGap(context.Background(), dir, gapConfig("go"), nil); g != nil {
		t.Fatalf("a healthy machine must produce no gap, got %+v", g)
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	g := prestartEnvGap(context.Background(), ro, gapConfig("go"), nil)
	if g == nil || g.stage != p.EnvStageTmpDir {
		if runtime.GOOS == "windows" {
			t.Skip("permission-bit refusal not reproducible on this platform")
		}
		t.Fatalf("expected a tmpdir gap, got %+v", g)
	}
	if g.tool != "" {
		t.Fatalf("the tmpdir stage names no command: %+v", g)
	}
	if strings.Contains(g.err.Error(), ro) {
		t.Fatalf("the cause must not disclose the runtime path: %q", g.err.Error())
	}
}

// The pre-start report is a valid task-scoped EnvMissing bound to the
// claim; an unusable baseline keeps the conservative failure result.
func TestEnvGapResultWireShapes(t *testing.T) {
	base := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	head := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	g := &prestartGap{stage: p.EnvStageCLI, tool: "claude", err: errors.New(`required CLI "claude" is not available on PATH`)}
	res := envGapResult(p.Job{Base: base, Head: head}, g)
	m := res.EnvMissing
	if m == nil || !m.Valid() {
		t.Fatalf("the pre-start report must be valid: %+v", m)
	}
	if m.Scope != p.EnvScopeTask || m.Base != base || m.Head != head {
		t.Fatalf("binding mismatch: %+v", m)
	}
	if m.ArgvDigest != "" || m.CheckIndex != 0 {
		t.Fatalf("the pre-start shape names no check: digest=%q index=%d", m.ArgvDigest, m.CheckIndex)
	}
	if res.Status != "wait" || res.Wait != nil || !strings.Contains(res.Evidence, "before the team started") {
		t.Fatalf("unexpected result: %+v", res)
	}
	// A report that cannot pass the wire's own Valid rule keeps failure.
	bad := envGapResult(p.Job{Base: "not-an-oid"}, g)
	if bad.Status != "failed" || bad.EnvMissing != nil {
		t.Fatalf("an unprovable baseline must keep the failure result: %+v", bad)
	}
}

// The git retest classification only fires when git itself cannot start.
func TestProbeGit(t *testing.T) {
	if err := probeGit(); err != nil {
		t.Fatalf("a healthy git must pass the retest: %v", err)
	}
}

// The git retest classifies a missing or unstartable git binary as the
// proved gap, so a broken git becomes the task wait instead of an
// ordinary prepareGit failure.
func TestProbeGitUnstartable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH-removal semantics differ on this platform")
	}
	t.Setenv("PATH", t.TempDir())
	if err := probeGit(); err == nil {
		t.Fatal("a machine without git must fail the retest")
	}
}
