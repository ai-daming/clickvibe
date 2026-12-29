package provision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestAcquireRejectsFamiliesWithoutSourcesInThisWave pins the #1030 wave 1
// boundary: JDK, Python and pnpm are valid toolenv families, but no
// download source or functional verifier exists yet, so Acquire must fail
// explicitly before creating any lease, staging directory or release.
// The supply wave replaces this boundary with per-family source tests.
func TestAcquireRejectsFamiliesWithoutSourcesInThisWave(t *testing.T) {
	layout := newToolsLayout(t)
	specs := []toolenv.Spec{
		{Tool: toolenv.JDK, Version: "21.0.5+11"},
		{Tool: toolenv.Python, Version: "3.12.7"},
		{Tool: toolenv.Pnpm, Version: "10.34.10"},
	}
	for _, spec := range specs {
		inst, err := Acquire(context.Background(), layout, spec)
		if err == nil {
			if inst != nil {
				_ = inst.Close()
			}
			t.Fatalf("Acquire(%+v) succeeded, want not-provisioned failure", spec)
		}
		if !strings.Contains(err.Error(), string(spec.Tool)) {
			t.Errorf("Acquire(%+v) error %q does not name the tool", spec, err)
		}
		if !strings.Contains(err.Error(), "not provisioned in this wave") {
			t.Errorf("Acquire(%+v) error %q does not state the wave boundary", spec, err)
		}
		toolDir := filepath.Join(layout.Path, "toolchain", string(spec.Tool))
		if _, statErr := os.Lstat(toolDir); !os.IsNotExist(statErr) {
			t.Errorf("Acquire(%+v) must not create %s: %v", spec, toolDir, statErr)
		}
	}
}
