//go:build linux

package intake

// Live boundary evidence for the read-only init model probe (#1026): the
// probe is a real configured model launch, so it must run inside the same
// fsbox isolation as the production authorized entry even though it
// archives no call evidence. An actual bubblewrap launch through
// ProbeModelTool proves with real allow/deny records that unrelated host
// content is unreadable and /tmp is not writable under the probe, while
// the probe's own tool channel still succeeds. Skipped only when the host
// cannot run the primitive at all; the skip states the unverified scope.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeModelToolBoundaryLive(t *testing.T) {
	requireModelSandboxLive(t)

	// Secret content outside every grant, in the real test ambient home.
	secretDir := filepath.Join(ambientHome(t), fmt.Sprintf("cv-intake-probe-boundary-%d", os.Getpid()))
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(secretDir)
	secret := filepath.Join(secretDir, "secret")
	if err := os.WriteFile(secret, []byte("TOPSECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	scratch := t.TempDir()
	record := filepath.Join(scratch, "record.txt")
	out := filepath.Join(scratch, "out.txt")
	// A unique sandbox /tmp probe name per run so concurrent live tests
	// never race on the host /tmp.
	probeName := fmt.Sprintf("/tmp/cv-intake-probe-live-%d", os.Getpid())
	_ = os.RemoveAll(probeName)
	// The probe CLI reads the host secret, probes the sandbox /tmp both
	// ways, writes the granted scratch, then performs the real probe tool
	// call so the run itself stays a valid successful probe.
	pi := intakeRoleFakeCLI(t, "pi", intakeRoleEnvGuard(t)+fmt.Sprintf(`
{
  printf 'secret: '; cat "$FAKE_PROBE_SECRET" 2>&1 || true
  if (echo probe > %[1]s); then echo tmpwrite-succeeded; else echo tmpwrite-denied; fi
  if cat %[1]s; then echo tmpread-succeeded; else echo tmpread-denied; fi
  printf 'scratch: '; (echo written > "$FAKE_PROBE_OUT") 2>&1 || echo denied
} > "$FAKE_PROBE_RECORD" 2>&1
`, probeName)+intakeProbePiCall)
	t.Setenv("FAKE_PROBE_SECRET", secret)
	t.Setenv("FAKE_PROBE_RECORD", record)
	t.Setenv("FAKE_PROBE_OUT", out)

	cfg := Config{Server: "http://127.0.0.1:1", Model: []string{pi, "-p"}, ModelTimeout: 30}
	res := ProbeModelTool(context.Background(), cfg, ModelToolProbeOptions{Timeout: 30 * time.Second})
	if !res.OK || !res.ToolCalled || !res.ToolSucceeded {
		t.Fatalf("probe under the fsbox boundary = %+v, want a successful tool call", res)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read boundary record: %v", err)
	}
	rec := string(raw)
	for _, c := range []struct{ name, want string }{
		{"secret", "secret: cat: "},
		{"tmpwrite-denied", "tmpwrite-denied"},
		{"tmpread-denied", "tmpread-denied"},
		{"scratch", "scratch: "},
	} {
		if !strings.Contains(rec, c.want) {
			t.Fatalf("boundary record missing %s (%q):\n%s", c.name, c.want, rec)
		}
	}
	if strings.Contains(rec, "tmpwrite-succeeded") || strings.Contains(rec, "tmpread-succeeded") {
		t.Fatalf("sandbox /tmp probe write or read-back succeeded under the init probe, boundary broken:\n%s", rec)
	}
	if strings.Contains(rec, "TOPSECRET") {
		t.Fatalf("the secret crossed the probe boundary:\n%s", rec)
	}
	written, err := os.ReadFile(out)
	if err != nil || strings.TrimSpace(string(written)) != "written" {
		t.Fatalf("granted scratch write failed under the probe: %v %q", err, written)
	}
	if _, err := os.Stat(probeName); !os.IsNotExist(err) {
		t.Fatalf("the probe sandbox /tmp leaked to the host: %v", err)
	}
	// Fail-closed evidence, kept separately when an artifact channel is
	// configured.
	if p := os.Getenv("CV_ARTIFACT_DIR"); p != "" {
		_ = os.WriteFile(filepath.Join(p, "role-probe-boundary-record.txt"), raw, 0o644)
	}
}
