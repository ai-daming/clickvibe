//go:build linux

package node

// Regression for the verifySandboxArgv seam: a context carrying a prepared
// project HOME overlay (prepareVerifyProjectHome) once bypassed this hook
// entirely, so every stubbed acceptance run silently used the real boundary
// builder. The hook stays the single overlay-aware seam: with an overlay in
// the context the stub is still the entry exercised, and the real builder
// receives exactly that overlay. Runs on every Linux host — no bubblewrap
// or mount support required, the live overlay journey stays in
// platform_verify_exec_sandbox_live_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestVerifySandboxArgvStaysTheOverlayAwareHook(t *testing.T) {
	overlay := &fsbox.Overlay{Lower: "/cv-seam-lower", Upper: "/cv-seam-upper", Work: "/cv-seam-work", Box: "/home/cv-home-probe"}
	ctx := context.WithValue(t.Context(), verifyHomeOverlayKey{}, overlay)

	work := t.TempDir()
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}

	origSandbox := verifySandboxArgv
	t.Cleanup(func() { verifySandboxArgv = origSandbox })
	var gotCtx context.Context
	called := false
	// The stub answers with the plain argv — the same stand-in shape the
	// non-isolating platforms use — so nothing outside this test runs.
	verifySandboxArgv = func(ctx context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
		called, gotCtx = true, ctx
		return argv, nil
	}

	res := runVerifyCommand(ctx, work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "seam",
		Argv: []string{"sh", "-c", "echo ok"},
	}, nil, 10*time.Second)
	if !called {
		t.Fatal("overlay context bypassed the verifySandboxArgv hook: the acceptance command was sandboxed outside the seam")
	}
	if o, ok := gotCtx.Value(verifyHomeOverlayKey{}).(*fsbox.Overlay); !ok || o != overlay {
		t.Fatalf("hook context lost the project HOME overlay: %+v", o)
	}
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("stubbed hook must launch the command itself: %+v", res)
	}
}
