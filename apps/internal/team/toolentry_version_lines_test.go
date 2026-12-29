package team

// Regression tests for the F1 review finding: short numeric declarations
// (go.mod "go 1.27", .node-version "22"/"22.14") are compatibility lines,
// never exact release tokens. A compatible host on the same line is
// reused; otherwise the line — not a bare-name archive — is requested
// from the managed cache. Exact three-part declarations, engines ranges
// and their combinations keep the existing behavior.

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func TestEntryShortVersionDeclarationsAreCompatibilityLines(t *testing.T) {
	cases := []struct {
		name       string
		files      map[string]string
		hostBin    string
		hostScript string
		argv       []string
		wantHost   string // non-empty: this host binary must be reused
		wantSpec   toolenv.Spec
		release    string // exact fixture release published by the stub
	}{
		{
			name:       "go-line-1.27-reuses-same-line-host",
			files:      map[string]string{"go.mod": "module example\n\ngo 1.27\n"},
			hostBin:    "go",
			hostScript: "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.27.4 linux/amd64'\n",
			argv:       []string{"go", "test", "./..."},
			wantHost:   "go",
		},
		{
			name:       "go-line-1.27-rejects-other-line-host",
			files:      map[string]string{"go.mod": "module example\n\ngo 1.27\n"},
			hostBin:    "go",
			hostScript: "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.26.5 linux/amd64'\n",
			argv:       []string{"go", "test", "./..."},
			wantSpec:   toolenv.Spec{Tool: toolenv.Go, Version: "1.27"},
			release:    "1.27.4",
		},
		{
			name:       "node-line-22-reuses-same-line-host",
			files:      map[string]string{".node-version": "22\n"},
			hostBin:    "node",
			hostScript: "#!/bin/sh\n[ \"$1\" = --version ] && echo v22.14.0\n",
			argv:       []string{"node", "x.js"},
			wantHost:   "node",
		},
		{
			name:       "node-line-22.14-reuses-same-line-host",
			files:      map[string]string{".node-version": "22.14\n"},
			hostBin:    "node",
			hostScript: "#!/bin/sh\n[ \"$1\" = --version ] && echo v22.14.0\n",
			argv:       []string{"node", "x.js"},
			wantHost:   "node",
		},
		{
			name:       "node-line-22-does-not-reuse-other-major-host",
			files:      map[string]string{".node-version": "22\n"},
			hostBin:    "node",
			hostScript: "#!/bin/sh\n[ \"$1\" = --version ] && echo v26.13.1\n",
			argv:       []string{"node", "x.js"},
			wantSpec:   toolenv.Spec{Tool: toolenv.Node, Version: "22"},
			release:    "22.14.0",
		},
		{
			name:       "exact-declaration-still-requires-that-major",
			files:      map[string]string{".node-version": "22.14.0\n"},
			hostBin:    "node",
			hostScript: "#!/bin/sh\n[ \"$1\" = --version ] && echo v26.13.1\n",
			argv:       []string{"node", "x.js"},
			wantSpec:   toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"},
			release:    "22.14.0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			base := t.TempDir()
			hostBinDir := filepath.Join(base, "hostbin")
			writeHostTool(t, hostBinDir, tc.hostBin, tc.hostScript)
			t.Setenv("PATH", hostBinDir)
			cachePath := filepath.Join(base, "go-build")
			root := ensureToolsLayout(t, cachePath)
			var gotSpec toolenv.Spec
			acquired := false
			stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
				acquired = true
				gotSpec = spec
				entries := map[string]string{
					tc.hostBin: "#!/bin/sh\necho fixture\n",
				}
				release := publishFamilyRelease(t, root, spec.Tool, tc.release, entries)
				return &provision.Installation{Dir: release}, nil
			})
			tk, wt, tmp := unitToolchainTeam(t, cachePath)
			for name, body := range tc.files {
				writeTextFile(t, filepath.Join(wt, name), body, 0o644)
			}
			launch, _, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
			if tc.wantHost != "" {
				if err != nil {
					t.Fatalf("compatible host line reuse failed: %v", err)
				}
				defer closeFn()
				if acquired {
					t.Fatalf("compatible host %s on the declared line must be reused without provisioning", tc.wantHost)
				}
				if want := filepath.Join(hostBinDir, tc.wantHost); launch[0] != want {
					t.Fatalf("launch entry %q, want host %q", launch[0], want)
				}
				return
			}
			if !acquired {
				t.Fatalf("no compatible host: expected Acquire with the compatibility line, got err=%v", err)
			}
			if gotSpec != tc.wantSpec {
				t.Fatalf("Acquire spec = %+v, want %+v", gotSpec, tc.wantSpec)
			}
		})
	}
}

func TestEntryDeclaredVersionLineCombinations(t *testing.T) {
	t.Setenv("PATH", "")
	makePlan := func(t *testing.T, argv []string, files map[string]string) (*toolPlan, error) {
		t.Helper()
		tk, wt, _ := unitToolchainTeam(t, "")
		for name, body := range files {
			writeTextFile(t, filepath.Join(wt, filepath.FromSlash(name)), body, 0o644)
		}
		return tk.buildToolchainPlan(context.Background(), argv, wt)
	}
	requestFor := func(p *toolPlan, tool toolenv.Tool) string {
		t.Helper()
		if r, ok := p.byTool[tool]; ok {
			return r.request
		}
		return ""
	}
	cases := []struct {
		name    string
		argv    []string
		files   map[string]string
		tool    toolenv.Tool
		want    string
		wantErr string
	}{
		{"node-line-satisfies-range", []string{"node", "x.js"}, map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=20"}}`}, toolenv.Node, "22", ""},
		{"node-line-below-range-fails", []string{"node", "x.js"}, map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=24"}}`}, toolenv.Node, "", ">=24"},
		{"node-exact-and-compatible-line", []string{"node", "x.js"}, map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":"22.14.0"}}`}, toolenv.Node, "22.14.0", ""},
		{"node-exact-and-conflicting-line", []string{"node", "x.js"}, map[string]string{".node-version": "24\n", "package.json": `{"engines":{"node":"22.14.0"}}`}, toolenv.Node, "", "conflict"},
		{"node-two-incompatible-lines", []string{"node", "x.js"}, map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":"24.4.0"},"packageManager":"pnpm@10.34.10"}`}, toolenv.Node, "", "conflict"},
		{"go-line-with-toolchain-exact", []string{"go", "test"}, map[string]string{"go.mod": "module example\n\ngo 1.27\n"}, toolenv.Go, "1.27", ""},
		{"go-default-without-declaration", []string{"go", "test"}, nil, toolenv.Go, defaultGoVersion, ""},
		{"node-default-without-declaration", []string{"node", "x.js"}, nil, toolenv.Node, defaultNodeVersion, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := makePlan(t, tc.argv, tc.files)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := requestFor(p, tc.tool); got != tc.want {
				t.Fatalf("%s request = %q, want %q", tc.tool, got, tc.want)
			}
		})
	}
}

func TestHostToolCompatibleCompatibilityLines(t *testing.T) {
	cases := []struct {
		tool      toolenv.Tool
		host      string
		requested string
		want      bool
	}{
		{toolenv.Go, "1.27.4", "1.27", true},
		{toolenv.Go, "1.28.0", "1.27", false}, // a next minor line is not assumed compatible
		{toolenv.Go, "1.26.5", "1.27", false},
		{toolenv.Go, "2.0.0", "1.27", false},
		{toolenv.Go, "go1.27.5-rc1", "1.27", false}, // pre-release host
		{toolenv.Go, "1.27.4", "1.27.4", true},
		{toolenv.Go, "1.27.5", "1.27.4", true},
		{toolenv.Go, "1.26.9", "1.27.4", false},
		{toolenv.Node, "22.14.0", "22", true},
		{toolenv.Node, "22.14.0", "22.14", true},
		{toolenv.Node, "26.13.1", "22", false},
		{toolenv.Node, "22.13.0", "22.14", false},
		{toolenv.Node, "v26.13.1", "26.13.0", true},
		{toolenv.Node, "v27.0.0", "26.13.0", false},
	}
	for _, tc := range cases {
		if got := hostToolCompatible(tc.tool, tc.host, tc.requested); got != tc.want {
			t.Errorf("hostToolCompatible(%s, %q, %q) = %v, want %v", tc.tool, tc.host, tc.requested, got, tc.want)
		}
	}
}

func TestChooseRequestedVersionShortTokens(t *testing.T) {
	// A no-op guard: the helper must keep rejecting non-numeric
	// declarations for Go instead of silently defaulting.
	if _, _, err := chooseRequestedVersion(toolenv.Go, []string{"latest"}); err == nil || !strings.Contains(err.Error(), "go") {
		t.Fatalf("non-numeric go declaration error = %v", err)
	}
	if v, _, err := chooseRequestedVersion(toolenv.Go, []string{"v1.27", "1.27"}); err != nil || v != "1.27" {
		t.Fatalf("duplicate line spellings = %q, %v", v, err)
	}
	if _, _, err := chooseRequestedVersion(toolenv.Go, []string{"1.26", "1.27"}); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("conflicting go lines error = %v", err)
	}
	if v, _, err := chooseRequestedVersion(toolenv.Node, []string{"22", "22.14"}); err != nil || v != "22.14" {
		t.Fatalf("nested node lines = %q, %v", v, err)
	}
}

// TestEntryRealProvisionShortVersionLine reproduces the exact review-finding
// F1 scenario against the real official distribution: go.mod declares the
// two-part line `go 1.27`, no host Go exists (empty PATH), and the
// production entry must provision a real exact release on that line (never
// a bare-name archive), run it, and reuse the same release on the second
// run. Gated like the other real-provision tests:
//
//	CV_TOOLENTRY_REAL_PROVISION=1 go test ./internal/team -run '^TestEntryRealProvisionShortVersionLine$' -v -count=1
func TestEntryRealProvisionShortVersionLine(t *testing.T) {
	_, cachePath := realProvisionTestBase(t)
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt, "go.mod"), "module example\n\ngo 1.27\n", 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	launch, _, close1, err := tk.toolchainEnv(ctx, []string{"go", "version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("entry with go.mod line 1.27 failed: %v", err)
	}
	out, err := exec.Command(launch[0], launch[1:]...).CombinedOutput()
	close1()
	if err != nil {
		t.Fatalf("selected go failed: %v (%s)", err, out)
	}
	t.Logf("first run: entry=%s output=%s", launch[0], strings.TrimSpace(string(out)))
	dir1 := filepath.Dir(filepath.Dir(launch[0]))
	if !strings.Contains(filepath.Base(dir1), "1.27") {
		t.Fatalf("release dir %q is not an exact 1.27.x release", dir1)
	}
	// Second run must reuse the same exact release without re-downloading.
	launch2, _, close2, err := tk.toolchainEnv(ctx, []string{"go", "version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("reuse run failed: %v", err)
	}
	defer close2()
	if launch2[0] != launch[0] {
		t.Fatalf("reuse run selected %q, want the same release entry %q", launch2[0], launch[0])
	}
	t.Logf("reuse run selected the same release: %s", launch[0])
}

// Review round: comparator engines constraints beside a compatibility
// line are never decided by the line minimum. A provable empty
// intersection is a conflict; any selectable combination records the
// ranges so the final concrete release (host, cache reuse, remote) is
// checked against them.
func TestEntryNodeLineRangeProvableRules(t *testing.T) {
	t.Setenv("PATH", "")
	makePlan := func(t *testing.T, files map[string]string) (*toolPlan, error) {
		t.Helper()
		tk, wt, _ := unitToolchainTeam(t, "")
		for name, body := range files {
			writeTextFile(t, filepath.Join(wt, filepath.FromSlash(name)), body, 0o644)
		}
		return tk.buildToolchainPlan(context.Background(), []string{"node", "x.js"}, wt)
	}
	cases := []struct {
		name      string
		files     map[string]string
		wantReq   string
		wantRange string // non-empty: this constraint must be recorded
		wantErr   string
	}{
		// Line minimum 22.0.0 does not satisfy >=22.14.0, yet releases on
		// the line do: no false conflict, the range stays a constraint.
		{"line-partially-above-minimum", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=22.14.0"}}`}, "22", ">=22.14.0", ""},
		// Line minimum satisfies <22.15.0, but the highest releases do not:
		// no early pass, the range stays a constraint.
		{"line-partially-below-maximum", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":"<22.15.0"}}`}, "22", "<22.15.0", ""},
		// Provable empty intersections stay accurate conflicts. checkenv
		// names the provably disjoint facts first (its numeric view of the
		// same rule); chooseRequestedVersion keeps the same verdict as
		// defense in depth for direct calls (tested below).
		{"disjoint-lower-bound", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=23.0.0"}}`}, "", "", ">=23.0.0"},
		{"disjoint-upper-bound", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":"<22.0.0"}}`}, "", "", "<22.0.0"},
		{"disjoint-equality", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":"=23.5.0"}}`}, "", "", "=23.5.0"},
		// An exact range bound inside the line is not a conflict.
		{"equality-inside-line", map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":"=22.5.0"}}`}, "22", "=22.5.0", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := makePlan(t, tc.files)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			req := p.byTool[toolenv.Node]

			if req.request != tc.wantReq {
				t.Fatalf("request = %q, want %q", req.request, tc.wantReq)
			}
			found := false
			for _, r := range req.ranges {
				if r == tc.wantRange {
					found = true
				}
			}
			if !found {
				t.Fatalf("ranges = %v, want %q recorded", req.ranges, tc.wantRange)
			}
		})
	}
}

// The recorded ranges gate the actual selection points: a host release on
// the declared line but outside a constraint is never reused, one inside
// them is; the provisioned manifest version must satisfy them too.
func TestEntryNodeRangeConstrainsConcreteSelection(t *testing.T) {
	cases := []struct {
		name       string
		engines    string
		hostScript string
		release    string // exact fixture release the stub publishes
		wantHost   bool
		wantErr    string
	}{
		{"host-inside-range-reused", ">=22.14.0", `[ "$1" = --version ] && echo v22.24.0`, "", true, ""},
		{"host-on-line-outside-range-not-reused", ">=22.14.0", `[ "$1" = --version ] && echo v22.13.0`, "22.14.0", false, ""},
		{"upper-range-blocks-high-host", "<22.15.0", `[ "$1" = --version ] && echo v22.24.0`, "22.14.0", false, ""},
		{"provisioned-manifest-violating-range-fails", "<22.15.0", "", "22.24.0", false, "declared constraints"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			base := t.TempDir()
			hostBinDir := filepath.Join(base, "hostbin")
			if tc.hostScript != "" {
				writeHostTool(t, hostBinDir, "node", "#!/bin/sh\n"+tc.hostScript+"\n")
			}
			t.Setenv("PATH", hostBinDir)
			cachePath := filepath.Join(base, "go-build")
			root := ensureToolsLayout(t, cachePath)
			var gotSpec toolenv.Spec
			acquired := false
			stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
				acquired = true
				gotSpec = spec
				entries := map[string]string{"node": "#!/bin/sh\necho fixture\n"}
				release := publishFamilyRelease(t, root, spec.Tool, tc.release, entries)
				return &provision.Installation{Dir: release}, nil
			})
			tk, wt, tmp := unitToolchainTeam(t, cachePath)
			writeTextFile(t, filepath.Join(wt, ".node-version"), "22\n", 0o644)
			writeTextFile(t, filepath.Join(wt, "package.json"), fmt.Sprintf(`{"engines":{"node":%q}}`, tc.engines), 0o644)
			launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
			_ = launch
			if tc.wantHost {
				if err != nil {
					t.Fatalf("host inside the constraints must be reused: %v", err)
				}
				defer closeFn()
				if acquired {
					t.Fatal("host inside the constraints must be reused without provisioning")
				}
				return
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			if !acquired || gotSpec != (toolenv.Spec{Tool: toolenv.Node, Version: "22"}) {
				t.Fatalf("expected Acquire of the line 22, got spec=%+v acquired=%v", gotSpec, acquired)
			}
		})
	}
}

// Defense in depth for direct calls: the same provable-disjoint rule
// backs the request selection when the checkenv conflict layer has not
// already rejected the facts.
func TestChooseRequestedVersionNodeLineRangeDisjoint(t *testing.T) {
	if _, _, err := chooseRequestedVersion(toolenv.Node, []string{"22", ">=23.0.0"}); err == nil || !strings.Contains(err.Error(), "no common release") {
		t.Fatalf("disjoint line/range error = %v", err)
	}
	if _, _, err := chooseRequestedVersion(toolenv.Node, []string{"22", "<22.0.0"}); err == nil || !strings.Contains(err.Error(), "no common release") {
		t.Fatalf("disjoint line/range error = %v", err)
	}
	if v, ranges, err := chooseRequestedVersion(toolenv.Node, []string{"22", ">=22.14.0"}); err != nil || v != "22" || len(ranges) != 1 || ranges[0] != ">=22.14.0" {
		t.Fatalf("selectable line/range = %q %v %v", v, ranges, err)
	}
}
