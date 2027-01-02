package node

// Platform-verify execution preparation tests (#1021): a fresh candidate's
// declared tool requirement is resolved from the fetched checkout, missing
// prerequisites or a refused cache are explicit pre-start untested gaps
// (never command exits or passes), a provisioned tool really runs in the
// candidate checkout under the attempt's isolation and private home, and a
// genuine executed failure keeps its real exit window and output.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// realPath resolves a path to its true location so comparisons against
// evidence from the child process stay exact on macOS, where /var is a
// symlink to /private/var. A resolution failure fails the test instead of
// silently weakening the assertion.
func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolve real path of %s: %v", path, err)
	}
	return resolved
}

func shQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func stubVerifyProvision(t *testing.T, fn func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error)) {
	t.Helper()
	saved := verifyProvisionAcquire
	verifyProvisionAcquire = fn
	t.Cleanup(func() { verifyProvisionAcquire = saved })
}

// prefixVerifyHostNode puts a fake host node first on PATH, reporting the
// given version. Any non-probe invocation appends to marker when non-empty.
func prefixVerifyHostNode(t *testing.T, version, marker string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "host-bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo " + shQuoted(version) + "; exit 0; fi\n"
	if marker != "" {
		script += "echo executed >> " + shQuoted(marker) + " 2>/dev/null || true\n"
	}
	script += "exit 9\n"
	writeExecutable(t, filepath.Join(dir, "node"), script)
	writeExecutable(t, filepath.Join(dir, "npm"), verifyFakeNPMVersionOnly)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// verifyFakeNPMVersionOnly answers the companion npm version probe without
// doing any work, so a complete fake Node distribution stays usable under
// the shared selection contract.
const verifyFakeNPMVersionOnly = "#!/bin/sh\n" +
	"if [ \"$1\" = \"--version\" ] || [ \"$1\" = \"-v\" ]; then echo 11.20.0; exit 0; fi\n" +
	"exit 42\n"

// writeVerifyFakeRelease publishes a fixture release for spec under root
// through the real toolenv layout and manifest contract.
func writeVerifyFakeRelease(t *testing.T, root string, spec toolenv.Spec, nodeScript, npmScript string) string {
	t.Helper()
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	name := "go"
	if spec.Tool == toolenv.Node {
		name = "node"
	}
	writeExecutable(t, filepath.Join(toolenv.BinDir(dir), name), nodeScript)
	if npmScript != "" {
		writeExecutable(t, filepath.Join(toolenv.BinDir(dir), "npm"), npmScript)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runVerifyFixture(t *testing.T, f *verifyFixture, req p.PlatformVerifyRequest, cfg Config) *p.PlatformVerifyReceipt {
	t.Helper()
	f.mu.Lock()
	f.claimAck = func() (int, any) { return 200, f.claimResponse(t, req, 1) }
	f.mu.Unlock()
	if _, err := f.client.runPlatformVerify(t.Context(), cfg, mustClaim(t, f, req)); err != nil {
		t.Fatalf("runPlatformVerify: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.receipts) != 1 {
		t.Fatalf("receipts: %d, want 1", len(f.receipts))
	}
	return &f.receipts[0]
}

// Scenario A: the candidate's exact .node-version requires a release the
// incompatible host cannot supply, preparation attempts the authorized
// cache/provision path, and the provision failure becomes an explicit
// pre-start untested receipt bound to the exact candidate/platform/command —
// not a command exit and not a pass.
func TestPlatformVerifyMissingPrerequisiteIsUntestedPerCandidate(t *testing.T) {
	f, req := newVerifyFixtureFiles(t, "issue-missing-tool", map[string]string{
		".node-version": "22.14.0\n",
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "node-check", Argv: []string{"node", "probe.js"}}}
	marker := filepath.Join(t.TempDir(), "host-ran")
	prefixVerifyHostNode(t, "v20.0.0", marker)
	var calls int
	var gotSpec toolenv.Spec
	var gotLayout gocache.Layout
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		calls++
		gotSpec, gotLayout = spec, layout
		return nil, errors.New("dependency source unreachable")
	})
	cachePath := filepath.Join(t.TempDir(), "go-build")
	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime"), GoBuildCache: cachePath}

	r := runVerifyFixture(t, f, req, cfg)
	if err := r.ValidateFor(req, 1); err != nil {
		t.Fatalf("receipt does not answer the bound request: %v", err)
	}
	if r.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("outcome = %s, want untested: %+v", r.Outcome, r)
	}
	if r.Actual.HostOS != runtime.GOOS || r.Actual.HostArch != runtime.GOARCH ||
		r.Entry != p.PlatformVerifyEntry || r.Binding != req.Binding || r.Scope != req.Scope {
		t.Fatalf("receipt lost executing platform/entry/binding/scope: %+v", r)
	}
	if !r.StartedAt.IsZero() || !r.EndedAt.IsZero() {
		t.Fatalf("an all-untested receipt must carry no execution window: %+v", r)
	}
	res := r.Commands[0]
	if res.Outcome != p.PlatformVerifyUntested || !res.StartedAt.IsZero() || !res.EndedAt.IsZero() || res.ExitCode != nil {
		t.Fatalf("missing prerequisite must stay unexecuted untested: %+v", res)
	}
	for _, want := range []string{verifyMissingPrefix, "node", "22.14.0", "provision stage", `command "node"`, "dependency source unreachable"} {
		if !strings.Contains(res.Cause, want) {
			t.Fatalf("command cause %q misses %q", res.Cause, want)
		}
	}
	if len(r.Gaps) != 1 {
		t.Fatalf("gaps = %v, want one typed pre-start gap", r.Gaps)
	}
	for _, want := range []string{"missing prerequisite before start", "node-check", "node", "22.14.0", "provision stage", "dependency source unreachable"} {
		if !strings.Contains(r.Gaps[0], want) {
			t.Fatalf("gap %q misses %q", r.Gaps[0], want)
		}
	}
	if !strings.Contains(r.Cause, "missing prerequisite") || !strings.Contains(r.Cause, "22.14.0") {
		t.Fatalf("receipt cause does not name the missing prerequisite: %q", r.Cause)
	}
	if calls != 1 {
		t.Fatalf("Acquire attempts = %d, want 1", calls)
	}
	if gotSpec.Tool != toolenv.Node || gotSpec.Version != "22.14.0" {
		t.Fatalf("Acquire spec = %+v, want node 22.14.0 from .node-version", gotSpec)
	}
	if gotLayout.Path != gocache.ToolsLayout(cachePath).Path {
		t.Fatalf("Acquire layout = %q, want validated shared layout %q", gotLayout.Path, gocache.ToolsLayout(cachePath).Path)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the acceptance command executed despite the missing prerequisite: %v", err)
	}
}

// A partial attempt keeps the executed command's real passed evidence while
// the command whose prerequisite is missing stays explicitly untested; the
// receipt is all-untested only when no requested command launched, so a
// partial result is not auto-replayed and the missing argv can be requested
// separately with the same candidate/platform binding.
func TestPlatformVerifyPartialMissingKeepsPassedEvidence(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-partial-missing", map[string]string{
		".node-version": "22.14.0\n",
	})
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "smoke", Argv: []string{"sh", "-c", "printf ok"}},
		{Name: "node-check", Argv: []string{"node", "probe.js"}},
	}
	prefixVerifyHostNode(t, "v20.0.0", "")
	stubVerifyProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		return nil, errors.New("dependency source unreachable")
	})
	cachePath := filepath.Join(t.TempDir(), "go-build")
	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime"), GoBuildCache: cachePath}
	r := runVerifyFixture(t, f, req, cfg)
	if err := r.ValidateFor(req, 1); err != nil {
		t.Fatalf("receipt does not answer the bound request: %v", err)
	}
	if r.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("outcome = %s, want untested because one command never started: %+v", r.Outcome, r)
	}
	if r.Binding != req.Binding || r.Actual.HostOS != runtime.GOOS || r.Actual.HostArch != runtime.GOARCH || r.Entry != p.PlatformVerifyEntry {
		t.Fatalf("receipt lost platform/platform entry/binding: %+v", r)
	}
	passed, missing := r.Commands[0], r.Commands[1]
	if passed.Outcome != p.PlatformVerifyPassed || passed.ExitCode == nil || *passed.ExitCode != 0 ||
		passed.StartedAt.IsZero() || passed.EndedAt.Before(passed.StartedAt) {
		t.Fatalf("executed command lost its passed evidence: %+v", passed)
	}
	if missing.Outcome != p.PlatformVerifyUntested || !missing.StartedAt.IsZero() || !missing.EndedAt.IsZero() || missing.ExitCode != nil {
		t.Fatalf("missing-prerequisite command must stay unexecuted untested: %+v", missing)
	}
	for _, want := range []string{verifyMissingPrefix, "node", "22.14.0", "provision stage", "dependency source unreachable"} {
		if !strings.Contains(missing.Cause, want) {
			t.Fatalf("missing cause %q misses %q", missing.Cause, want)
		}
	}
	if !r.StartedAt.Equal(passed.StartedAt) || !r.EndedAt.Equal(passed.EndedAt) {
		t.Fatalf("receipt window must be the executed command's real window: receipt %v..%v command %v..%v", r.StartedAt, r.EndedAt, passed.StartedAt, passed.EndedAt)
	}
	if len(r.Gaps) != 1 || !strings.Contains(r.Gaps[0], "missing prerequisite before start") || !strings.Contains(r.Gaps[0], "node-check") {
		t.Fatalf("partial gaps = %v, want only the missing command gap", r.Gaps)
	}
}

// Scenario B: after preparation the provisioned Node release really runs the
// command in the exact fetched candidate checkout under the attempt's
// private home and isolation, pinned to the release's own executable — the
// receipt carries the executing platform, candidate binding, command and
// real success window.
func TestPlatformVerifyProvisionedNodeRunsInCheckout(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-provisioned-node", map[string]string{
		".node-version": "22.14.0\n",
		"probe.js":      "// checkout-local probe file\n",
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "node-probe", Argv: []string{"node", "probe.js"}}}
	prefixVerifyHostNode(t, "v20.0.0", "")
	cachePath := filepath.Join(t.TempDir(), "go-build")
	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime"), GoBuildCache: cachePath}
	parent, err := filepath.EvalSymlinks(filepath.Dir(cfg.Runtime))
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(parent, filepath.Base(cfg.Runtime), verifyDirName, req.RequestID+"-1", "work")
	hostHome := os.Getenv("HOME")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo v22.14.0; exit 0; fi\n" +
		"if [ \"$1\" = \"probe.js\" ]; then\n" +
		"  [ \"$(pwd -P)\" = " + shQuoted(work) + " ] || exit 12\n" +
		"  [ -f probe.js ] || exit 13\n" +
		"  [ \"$HOME\" != " + shQuoted(hostHome) + " ] || exit 14\n" +
		"  echo verified-probe\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 15\n"
	var acquired int
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		acquired++
		return &provision.Installation{Dir: writeVerifyFakeRelease(t, layout.Path, spec, script, verifyFakeNPMVersionOnly)}, nil
	})
	r := runVerifyFixture(t, f, req, cfg)
	if err := r.ValidateFor(req, 1); err != nil {
		t.Fatalf("receipt does not answer the bound request: %v", err)
	}
	if r.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("outcome = %s, want passed: %+v", r.Outcome, r)
	}
	if r.Actual.HostOS != runtime.GOOS || r.Actual.HostArch != runtime.GOARCH || r.Binding != req.Binding {
		t.Fatalf("receipt lost executing platform/binding: %+v", r)
	}
	res := r.Commands[0]
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("provisioned node probe did not pass: %+v", res)
	}
	if res.StartedAt.IsZero() || res.EndedAt.Before(res.StartedAt) {
		t.Fatalf("passed command lost its ordered execution window: %+v", res)
	}
	if strings.Join(res.Argv, "\x00") != strings.Join(req.Commands[0].Argv, "\x00") {
		t.Fatalf("receipt argv changed from the request: %v vs %v", res.Argv, req.Commands[0].Argv)
	}
	if acquired != 1 {
		t.Fatalf("acquire count = %d, want 1", acquired)
	}
	if len(r.Gaps) != 0 {
		t.Fatalf("unexpected gaps on a fully executed pass: %v", r.Gaps)
	}
}

// The executed command is pinned to the provisioned release binary, runs in
// the candidate worktree as cwd, and sees the attempt's private HOME.
func TestVerifyCommandManagedRunUsesCheckoutCwdAndPrivateHome(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("22.14.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "probe.js"), []byte("// probe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scratch, env, toolPath := verifyTestEnv(t, work)
	prefixVerifyHostNode(t, "v20.0.0", "")
	cachePath := filepath.Join(t.TempDir(), "go-build")
	cache, closeCache := verifyToolCache(cachePath, work, scratch)
	defer closeCache()
	var releaseDir string
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then echo v22.14.0; exit 0; fi\n" +
			"if [ \"$1\" = \"probe.js\" ]; then\n" +
			"  printf 'cwd=%s\\nhome=%s\\nself=%s\\n' \"$PWD\" \"$HOME\" \"$0\" > probe.out\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 4\n"
		releaseDir = writeVerifyFakeRelease(t, layout.Path, spec, script, verifyFakeNPMVersionOnly)
		return &provision.Installation{Dir: releaseDir}, nil
	})
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "managed-probe",
		Argv: []string{"node", "probe.js"},
	}, cache, 30*time.Second)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("managed run failed: %+v", res)
	}
	data, err := os.ReadFile(filepath.Join(work, "probe.out"))
	if err != nil {
		t.Fatalf("sandboxed managed command did not write in the checkout: %v", err)
	}
	out := string(data)
	// The child prints $PWD (kernel-resolved, so /private/var/... on macOS)
	// but $HOME and $0 arrive verbatim through procenv.Prepare (so /var/...).
	// Compare each of the three exact probe fields with both sides resolved
	// to their real locations, failing closed on any resolution error, so
	// path aliases never weaken the strict equality checks.
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("managed run evidence has a malformed line %q:\n%s", line, out)
		}
		if _, dup := fields[k]; dup {
			t.Fatalf("managed run evidence repeats field %q:\n%s", k, out)
		}
		fields[k] = v
	}
	want := map[string]string{
		"cwd":  work,
		"home": filepath.Join(scratch, "home"),
		"self": filepath.Join(toolenv.BinDir(releaseDir), "node"),
	}
	for _, k := range []string{"cwd", "home", "self"} {
		got, ok := fields[k]
		if !ok {
			t.Fatalf("managed run evidence misses %s= field:\n%s", k, out)
		}
		delete(fields, k)
		if realPath(t, got) != realPath(t, want[k]) {
			t.Fatalf("managed run evidence %s=%s does not match the fixture root %s:\n%s", k, got, want[k], out)
		}
	}
	if len(fields) != 0 {
		t.Fatalf("managed run evidence has unexpected fields %v:\n%s", fields, out)
	}
}

// A genuinely executed acceptance failure keeps its real window, exit code
// and output, both for the command and the receipt — never downgraded to
// untested.
func TestPlatformVerifyManagedCommandFailureKeepsExecutedFailure(t *testing.T) {
	requireRealVerifySandbox(t)
	f, req := newVerifyFixtureFiles(t, "issue-managed-failure", map[string]string{
		".node-version": "22.14.0\n",
		"fail.js":       "// failing probe\n",
	})
	req.Commands = []p.PlatformVerifyCommand{{Name: "node-fail", Argv: []string{"node", "fail.js"}}}
	prefixVerifyHostNode(t, "v20.0.0", "")
	cachePath := filepath.Join(t.TempDir(), "go-build")
	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime"), GoBuildCache: cachePath}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo v22.14.0; exit 0; fi\n" +
		"echo 'assertion failed: expected 2' >&2\n" +
		"exit 5\n"
	stubVerifyProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: writeVerifyFakeRelease(t, layout.Path, spec, script, verifyFakeNPMVersionOnly)}, nil
	})
	r := runVerifyFixture(t, f, req, cfg)
	if err := r.ValidateFor(req, 1); err != nil {
		t.Fatalf("receipt does not answer the bound request: %v", err)
	}
	if r.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("outcome = %s, want failed: %+v", r.Outcome, r)
	}
	if r.Actual.HostOS != runtime.GOOS || r.Actual.HostArch != runtime.GOARCH || r.Binding != req.Binding {
		t.Fatalf("receipt lost executing platform/binding: %+v", r)
	}
	res := r.Commands[0]
	if res.Outcome != p.PlatformVerifyFailed || res.ExitCode == nil || *res.ExitCode != 5 {
		t.Fatalf("failing command lost real exit: %+v", res)
	}
	if res.StartedAt.IsZero() || res.EndedAt.Before(res.StartedAt) || !res.EndedAt.After(res.StartedAt) {
		t.Fatalf("failing command lost its real ordered window: %+v", res)
	}
	if !strings.Contains(res.Cause, "assertion failed") || !strings.Contains(res.Cause, "exit status 5") {
		t.Fatalf("failing command cause lost output/exit: %q", res.Cause)
	}
	if !strings.Contains(r.Cause, "node-fail") || !strings.Contains(r.Cause, "assertion failed") {
		t.Fatalf("receipt cause lost the failing command: %q", r.Cause)
	}
	if len(r.Gaps) != 0 {
		t.Fatalf("a genuine executed failure must not be reported as a pre-start gap: %v", r.Gaps)
	}
}

// A provably conflicting candidate declaration is a typed pre-start refusal:
// the command is untested with provenance, not failed or started.
func TestVerifyCommandConstraintConflictIsPreStartUntested(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("20.11.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "package.json"), []byte(`{"engines":{"node":">=23"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	scratch, env, toolPath := verifyTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "conflict",
		Argv: []string{"node", "probe.js"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("outcome = %s, want untested: %+v", res.Outcome, res)
	}
	if !res.StartedAt.IsZero() || !res.EndedAt.IsZero() || res.ExitCode != nil {
		t.Fatalf("conflict result must carry no execution facts: %+v", res)
	}
	for _, want := range []string{verifyConstraintPrefix, "conflicting hard node constraints", ".node-version", "package.json"} {
		if !strings.Contains(res.Cause, want) {
			t.Fatalf("conflict cause %q misses %q", res.Cause, want)
		}
	}
}

// A refused shared tool cache (foreign ownership or overlap with the attempt
// workspace) never starts a download, never adopts/writes the cache, and
// reports a redacted bounded cache-stage gap.
func TestVerifyToolCacheRefusalNeverDownloads(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, work string) (cachePath string, layout gocache.Layout)
	}{
		{
			name: "foreign-unmarked",
			setup: func(t *testing.T, work string) (string, gocache.Layout) {
				t.Helper()
				cachePath := filepath.Join(t.TempDir(), "go-build")
				layout := gocache.ToolsLayout(cachePath)
				if err := os.MkdirAll(layout.Path, 0o700); err != nil {
					t.Fatal(err)
				}
				return cachePath, layout
			},
		},
		{
			name: "overlaps-workspace",
			setup: func(t *testing.T, work string) (string, gocache.Layout) {
				t.Helper()
				cachePath := filepath.Join(work, "go-build")
				return cachePath, gocache.ToolsLayout(cachePath)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			if err := os.WriteFile(filepath.Join(work, ".node-version"), []byte("22.14.0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			scratch, env, toolPath := verifyTestEnv(t, work)
			prefixVerifyHostNode(t, "v20.0.0", "")
			cachePath, layout := tc.setup(t, work)
			cache, closeCache := verifyToolCache(cachePath, work, scratch)
			defer closeCache()
			var acquired int
			stubVerifyProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				acquired++
				return nil, errors.New("must not download with a refused cache")
			})
			res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
				Name: "cache-refused",
				Argv: []string{"node", "probe.js"},
			}, cache, 30*time.Second)
			if res.Outcome != p.PlatformVerifyUntested {
				t.Fatalf("outcome = %s, want untested: %+v", res.Outcome, res)
			}
			for _, want := range []string{verifyMissingPrefix, "cache stage", "[tool-cache]", "22.14.0"} {
				if !strings.Contains(res.Cause, want) {
					t.Fatalf("cache refusal cause %q misses %q", res.Cause, want)
				}
			}
			if strings.Contains(res.Cause, cachePath) || strings.Contains(res.Cause, layout.Path) {
				t.Fatalf("cache refusal leaked a cache path: %q", res.Cause)
			}
			if acquired != 0 {
				t.Fatalf("Acquire ran %d times with a refused cache", acquired)
			}
			if _, err := os.Stat(layout.Path); tc.name == "overlaps-workspace" && !os.IsNotExist(err) {
				t.Fatalf("overlapping cache was created inside the workspace: %v", err)
			}
			if tc.name == "foreign-unmarked" {
				entries, err := os.ReadDir(layout.Path)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("foreign cache was written to: %v", entries)
				}
			}
		})
	}
}
