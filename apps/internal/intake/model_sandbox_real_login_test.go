//go:build linux

package intake

// Genuine provider login through the sandboxed production entry (#1017).
// Everything else in this package runs protocol fixtures; this test is the
// real-model counterpart: with CV_INTAKE_REAL_MODEL set to the actual
// configured CLI argv, the production invoke launches the logged-in provider
// CLI under the Linux filesystem isolation and must get a real model reply —
// proving the #1015 identity grants (ambient CLI configuration linked into
// the private state directory and granted read-only) and the system runtime
// grants are sufficient for a genuine login, not just a fixture. Skipped
// when the variable is unset or the host cannot run the primitive; the skip
// states the unverified scope.

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

func TestModelSandboxRealProviderLoginLive(t *testing.T) {
	argv := strings.Fields(os.Getenv("CV_INTAKE_REAL_MODEL"))
	if len(argv) == 0 {
		t.Skip("CV_INTAKE_REAL_MODEL 未设置，真实模型登录未经实测")
	}
	if err := fsbox.Available(); err != nil {
		t.Skipf("fsbox unavailable on this host, real login unverified: %v", err)
	}
	// The ambient CLI configuration (login state) lives in the host home;
	// point the provisioning source back at it for this one launch.
	t.Setenv("HOME", realUserHome)
	argv[0] = exePathInRealHome(argv[0])

	cfg := Config{DataDir: t.TempDir(), ModelTimeout: 600}
	q := dialog.Request{Scope: "real-login-live"}
	rc := newRoundCapture(cfg, "", q, nil)
	mr := &modelRunner{argv: argv, timeout: 10 * time.Minute, capture: rc, requireEvidence: true}
	reply, err := mr.invoke(context.Background(), "discussion", "请只回复两个字：正常", modeltools.Handler{Definitions: []modeltools.Definition{{Name: "cv_read", Description: "read", Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}}})
	if err != nil {
		t.Fatalf("sandboxed real model login: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(reply), "正常") {
		t.Fatalf("real model reply = %q, want 正常", reply)
	}
}

// exePathInRealHome rewrites a ~-anchored or home-relative configured
// executable to its absolute host path, because the test process PATH is
// the controlled test path, not the user's.
func exePathInRealHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		return realUserHome + strings.TrimPrefix(p, "~")
	}
	return p
}
