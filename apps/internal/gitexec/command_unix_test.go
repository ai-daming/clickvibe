//go:build !windows

package gitexec

import (
	"context"
	"strings"
	"testing"
)

// TestCommandEnvFilterIsCaseSensitive verifies that on non-Windows
// platforms the filter keeps exact-case semantics: mixed-case names
// like gIt_DiR and Lc_All are distinct from GIT_DIR and LC_ALL and are
// therefore preserved in the child environment.
func TestCommandEnvFilterIsCaseSensitive(t *testing.T) {
	t.Setenv("gIt_DiR", "irrelevant")
	t.Setenv("Lc_All", "irrelevant")

	cmd := Command(context.Background(), "config", "--get", "does.not.exist")
	foundDir, foundLC := false, false
	for _, kv := range cmd.Env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "gIt_DiR" {
			foundDir = true
		}
		if name == "Lc_All" {
			foundLC = true
		}
	}
	if !foundDir || !foundLC {
		t.Fatalf("case-variant names were filtered: gIt_DiR=%v Lc_All=%v", foundDir, foundLC)
	}
}
