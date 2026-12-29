package execprep

// Issue #1025 wave 2: the claim-poll host observation reuses the
// selection's own authorized PATH lookup and bounded version probe, so
// the observed facts match what Prepare would resolve. Absence of a
// family binary is a real observable fact (empty Version), and a tool
// that becomes available between polls is observed — the recovery shape
// the Server watches for.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func TestObserveHostFindsRealHostTools(t *testing.T) {
	// The test host has a real go (the suite builds with it); whatever
	// the probe reports must be a bounded version token, and the family
	// order stays Go-then-Node even when node is absent.
	facts := ObserveHost(context.Background(), "", nil)
	if len(facts) != 2 || facts[0].Tool != toolenv.Go || facts[1].Tool != toolenv.Node {
		t.Fatalf("unexpected fact order: %+v", facts)
	}
	if _, err := exec.LookPath("go"); err == nil && facts[0].Version == "" {
		t.Fatalf("real host go present but observation reports no version")
	}
}

func TestObserveHostReportsMissingToolsAsEmptyVersions(t *testing.T) {
	// An authorized but empty PATH is the environment after a tool
	// disappears: the fact list stays complete and ordered, each missing
	// family carrying an empty version instead of being dropped.
	empty := t.TempDir()
	facts := ObserveHost(context.Background(), "", []string{"PATH=" + empty})
	if len(facts) != 2 || facts[0].Tool != toolenv.Go || facts[1].Tool != toolenv.Node {
		t.Fatalf("missing tools changed the fact list: %+v", facts)
	}
	for _, f := range facts {
		if f.Version != "" {
			t.Errorf("%s: version %q reported without an authorized host binary", f.Tool, f.Version)
		}
	}
}

func TestObserveHostRecoversWhenToolReappears(t *testing.T) {
	// Recovery shape: the same PATH observation that was empty reports a
	// version once the family binary exists there. A tiny probe fixture
	// is built once with the host toolchain, so the launcher runs on
	// every platform and reports a fixed go version line.
	bin := filepath.Join(t.TempDir(), "bin")
	// Before recovery: the authorized PATH holds no family binary.
	empty := ObserveHost(context.Background(), "", []string{"PATH=" + bin})
	if len(empty) != 2 || empty[0].Tool != toolenv.Go || empty[0].Version != "" {
		t.Fatalf("observation before recovery wrong: %+v", empty)
	}
	// After recovery: the same binary appears on the same PATH.
	if err := buildVersionFixture(bin, "go"); err != nil {
		t.Skipf("cannot build a probe fixture: %v", err)
	}
	facts := ObserveHost(context.Background(), "", []string{"PATH=" + bin})
	if len(facts) != 2 || facts[0].Tool != toolenv.Go {
		t.Fatalf("unexpected fact list: %+v", facts)
	}
	if facts[0].Version != "1.22.0" {
		t.Fatalf("recovered go at %s observed as %q, want 1.22.0", bin, facts[0].Version)
	}
}

// buildVersionFixture builds a tiny launcher named name into dir that
// prints the go version line the Go probe expects.
func buildVersionFixture(dir, name string) error {
	if _, err := exec.LookPath("go"); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	src := filepath.Join(dir, "fixture_main.go")
	if err := os.WriteFile(src, []byte("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"go version go1.22.0 test/amd64\") }\n"), 0o644); err != nil {
		return err
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, name), src)
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off")
	if _, err := cmd.CombinedOutput(); err != nil {
		return err
	}
	os.Remove(src)
	return nil
}
