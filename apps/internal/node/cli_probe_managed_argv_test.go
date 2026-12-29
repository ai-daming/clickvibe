package node

// Issue #1079: the AI CLI probe's executable selection when no custom
// cli_paths declaration names the CLI — the managed install recorded in
// runner.json (the normal clickvibe-init output) carries absolute model
// launch argvs that may not be in the Runner PATH, and must be probed ahead
// of the PATH lookup. The version self-check itself runs through the same
// verified native launch grants the real model launch carries
// (team.SandboxArgvReadLaunch), never a widened grant set. Everything here
// runs on script fixtures; no real CLI and no model is invoked.

import (
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestProbeCLIManagedArgvSelectedWithoutPath: with no cli_paths declaration
// and a PATH that lacks (or holds a different) pi, the probe selects the
// configured absolute managed argv and probes THAT executable — the CLI is
// never not-found because the managed install is off PATH. Where the real
// boundary is usable, the reported version is the managed executable's own
// sandboxed output, proving the PATH binary was not substituted.
func TestProbeCLIManagedArgvSelectedWithoutPath(t *testing.T) {
	isolateCLIFixtureEnv(t)
	managedDir := t.TempDir()
	managedExe := filepath.Join(managedDir, "pi")
	writeFixtureScript(t, managedExe, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "pi 7.7.7 managed"; exit 0; fi
exit 0
`)
	pathDir := t.TempDir()
	writeFixtureScript(t, filepath.Join(pathDir, "pi"), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "pi 1.0.0 path"; exit 0; fi
exit 0
`)
	t.Setenv("PATH", pathDir)

	cfg := probeConfig(t, nil, nil)
	cfg.Models.Worker = []string{managedExe, "--model", "glm-x"}
	res := probeCLICapabilities(t.Context(), cfg)
	validateResult(t, res)
	pi := toolObservation(res, p.CLIToolPi)
	if pi == nil {
		t.Fatal("pi observation missing")
	}
	if pi.Reason == p.CLIReasonNotFound {
		t.Fatalf("managed install off PATH reported not-found: %+v", pi)
	}
	if provider, model := configuredModelSelector(cfg, p.CLIToolPi, managedExe); provider != "" || model != "glm-x" {
		t.Fatalf("configured selector for the managed executable = (%q, %q), want (%q, %q)", provider, model, "", "glm-x")
	}
	if !sandboxBoundaryUsable() {
		// This contained host cannot apply the boundary: the selection
		// verdict above (not-found vs found) still ran natively; the
		// sandboxed version content is covered where the boundary works.
		t.Skip("real sandbox boundary not usable in this environment; selection verdicts still verified natively")
	}
	if pi.State != p.ObservationAvailable || pi.Version != "pi 7.7.7 managed" {
		t.Fatalf("managed pi = %+v, want available with the managed executable's own sandboxed version", pi)
	}
}

// TestProbeCLIManagedArgvRequiresCLIAbsoluteExecutable: only an absolute
// argv[0] that names the CLI identity and exists as a regular executable
// file is selected; bare names stay a PATH matter, missing or
// non-executable absolute entries are skipped, and a non-CLI basename never
// grants a CLI identity — all three leave pi not-found.
func TestProbeCLIManagedArgvRequiresCLIAbsoluteExecutable(t *testing.T) {
	isolateCLIFixtureEnv(t)
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	base := t.TempDir()

	cases := []struct {
		name string
		argv []string
	}{
		{"bare name", []string{"pi", "--model", "m"}},
		{"missing absolute path", []string{filepath.Join(base, "missing", "pi")}},
		{"non-executable file", func() []string {
			exe := filepath.Join(base, "notexec", "pi")
			if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return []string{exe}
		}()},
		{"non-CLI basename", func() []string {
			exe := filepath.Join(base, "other")
			writeFixtureScript(t, exe, "#!/bin/sh\nexit 0\n")
			return []string{exe, "--model", "m"}
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := probeConfig(t, nil, nil)
			cfg.Models.Worker = tc.argv
			res := probeCLICapabilities(t.Context(), cfg)
			validateResult(t, res)
			pi := toolObservation(res, p.CLIToolPi)
			if pi == nil || pi.Reason != p.CLIReasonNotFound {
				t.Fatalf("pi = %+v, want unavailable/not-found for %q selection", pi, tc.name)
			}
		})
	}
}
