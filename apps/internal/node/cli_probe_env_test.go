package node

// Issue #1131: the probe environment stays isolated from the host — only
// PATH, the probe-local HOME/TMPDIR scratch, and LANG cross the boundary,
// regardless of platform-specific PATH assembly.

import (
	"strings"
	"testing"
)

func TestProbeEnvIsolationUnchanged(t *testing.T) {
	scratch := t.TempDir()
	env := probeEnvWithDirs(scratch, "/usr/bin/pi", nil)
	if len(env) != 4 {
		t.Fatalf("probe env = %v, want exactly PATH/HOME/TMPDIR/LANG", env)
	}
	want := map[string]string{
		"HOME":   scratch,
		"TMPDIR": scratch,
		"LANG":   "C",
	}
	seen := map[string]bool{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if k == "PATH" {
			seen[k] = true
			continue
		}
		wantV, allowed := want[k]
		if !allowed || seen[k] {
			t.Fatalf("probe env carries unexpected or duplicate %q (%q)", k, kv)
		}
		if v != wantV {
			t.Fatalf("%s = %q, want %q", k, v, wantV)
		}
		seen[k] = true
	}
	for k := range want {
		if !seen[k] {
			t.Fatalf("probe env missing %s: %v", k, env)
		}
	}
	if !seen["PATH"] {
		t.Fatalf("probe env missing PATH: %v", env)
	}
}
