package node

// Focused regression (#1021 wave 3 wiring): a platform-verification command
// that only provably wraps a managed family — a shell script invoking node —
// has that family prepared through the shared CheckEntryFamilies helper and
// ExtraFamilies, exactly through the production runVerifyCommand path, while
// the wrapper argv stays explicit: the wrapper itself is still resolved
// against the controlled PATH, only the provably invoked node release is
// dispatched, and the incompatible host toolchain never executes.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func TestVerifyWrappedCommandPreparesExtraFamilyKeepsWrapperArgv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture harness is Unix-shaped")
	}
	requireRealVerifySandbox(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("22.14.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "run.sh"), []byte("#!/bin/sh\nnode -p 'process.version'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The host node is incompatible (v20 vs the exact 22.14.0 pin): it may
	// answer the probe but must never execute the wrapped command.
	hostRan := filepath.Join(work, "host-ran")
	scratch, env, toolPath := verifyTestEnv(t, work)
	prefixVerifyHostNode(t, "v20.0.0", hostRan)
	cache, closeCache := verifyToolCache(filepath.Join(t.TempDir(), "go-build"), work, scratch)
	defer closeCache()
	managedRan := filepath.Join(work, "managed-ran")
	releaseNode := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo v22.14.0; exit 0; fi\n" +
		"printf started > " + shQuoted(managedRan) + "\n" +
		"echo v22.14.0-from-managed\n" +
		"exit 0\n"
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec.Tool != toolenv.Node || spec.Version != "22.14.0" {
			t.Errorf("acquire spec = %s %s, want node 22.14.0", spec.Tool, spec.Version)
		}
		return &provision.Installation{Dir: writeVerifyFakeRelease(t, layout.Path, spec, releaseNode, verifyFakeNPMVersionOnly)}, nil
	})
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "wrapped-node",
		Argv: []string{"bash", "run.sh"},
	}, cache, time.Minute)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("wrapped command must pass through the prepared extra family: %+v", res)
	}
	// The wrapper argv stays explicit: the receipt keeps the requested
	// command exactly as asked, and only a bare family argv[0] is ever
	// pinned.
	if res.Argv == nil || res.Argv[0] != "bash" || res.Argv[1] != "run.sh" {
		t.Fatalf("wrapper argv rewritten in receipt: %+v", res.Argv)
	}
	if _, err := os.Stat(managedRan); err != nil {
		t.Fatalf("the provably invoked node family did not run: %v", err)
	}
	if _, err := os.Stat(hostRan); !os.IsNotExist(err) {
		t.Fatalf("the incompatible host node executed a wrapped command: %v", err)
	}
	// The prepared extra family travels in the receipt's tool evidence as
	// the managed release, alongside the untouched wrapper.
	var nodeSel bool
	for _, tool := range res.Tools {
		if tool.Tool == "node" && tool.Source == "managed" && tool.Version == "22.14.0" {
			nodeSel = true
		}
		if tool.Tool == "bash" {
			t.Fatalf("the wrapper must not be reported as a selected toolchain: %+v", res.Tools)
		}
	}
	if !nodeSel {
		t.Fatalf("wrapped node family missing from tool evidence: %+v", res.Tools)
	}
}
