package team

// Regression tests for the F1 review finding: short numeric declarations
// (go.mod "go 1.27", .node-version "22"/"22.14") are compatibility lines,
// never exact release tokens. A compatible host on the same line is
// reused; a host off the declaration is a typed missing-tool gap naming
// the Runner's toolchain_paths configuration (#1222) — no download exists
// behind the command. Exact three-part declarations, engines ranges and
// their combinations keep the existing behavior.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// prepareEntryNormal drives the same shared preparation path the production
// check/exec entries use: derive the worktree requirement through
// execprep.Resolve, then prepare through prepareToolchain (which routes
// Go/Node to execprep rather than bypassing it).
func prepareEntryNormal(ctx context.Context, tk *team, argv []string, wt, tmp string, env []string) (execprep.Result, error) {
	entry := checkenv.Entry{Index: 0, Argv: append([]string(nil), argv...), Dir: "."}
	requirement, err := checkEntryRequirement(ctx, wt, entry)
	if err != nil {
		return execprep.Result{}, err
	}
	families := CheckEntryFamilies(ctx, wt, entry)
	return tk.prepareToolchain(ctx, argv, wt, tmp, env, nil, families, requirement)
}

func TestEntryShortVersionDeclarationsAreCompatibilityLines(t *testing.T) {
	cases := []struct {
		name       string
		files      map[string]string
		hostBin    string
		hostScript string
		argv       []string
		wantHost   string // non-empty: this host binary must be reused
		wantGap    string // non-empty: the declared line this host cannot satisfy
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
			name:       "go-line-1.27-gaps-other-line-host",
			files:      map[string]string{"go.mod": "module example\n\ngo 1.27\n"},
			hostBin:    "go",
			hostScript: "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.26.5 linux/amd64'\n",
			argv:       []string{"go", "test", "./..."},
			wantGap:    "1.27",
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
			name:       "node-line-22-gaps-other-major-host",
			files:      map[string]string{".node-version": "22\n"},
			hostBin:    "node",
			hostScript: "#!/bin/sh\n[ \"$1\" = --version ] && echo v26.13.1\n",
			argv:       []string{"node", "x.js"},
			wantGap:    "22",
		},
		{
			name:       "exact-declaration-gaps-other-release-host",
			files:      map[string]string{".node-version": "22.14.0\n"},
			hostBin:    "node",
			hostScript: "#!/bin/sh\n[ \"$1\" = --version ] && echo v26.13.1\n",
			argv:       []string{"node", "x.js"},
			wantGap:    "22.14.0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			base := t.TempDir()
			hostBinDir := filepath.Join(base, "hostbin")
			writeHostTool(t, hostBinDir, tc.hostBin, tc.hostScript)
			t.Setenv("PATH", hostBinDir)
			tk, wt, tmp := unitToolchainTeam(t, "")
			for name, body := range tc.files {
				writeTextFile(t, filepath.Join(wt, name), body, 0o644)
			}
			res, err := prepareEntryNormal(context.Background(), tk, tc.argv, wt, tmp, []string{"TMPDIR=" + tmp})
			if tc.wantHost != "" {
				if err != nil {
					t.Fatalf("compatible host line reuse failed: %v", err)
				}
				defer res.Close()
				if want := filepath.Join(hostBinDir, tc.wantHost); res.Launch[0] != want {
					t.Fatalf("launch entry %q, want host %q", res.Launch[0], want)
				}
				wantVersion := ""
				if v := strings.TrimSpace(tc.files[".node-version"]); v != "" {
					wantVersion = v
				}
				if strings.Contains(tc.files["go.mod"], "go 1.27") {
					// The go directive is a minimum (#1021): a satisfying
					// host is kept as the concrete selected version.
					wantVersion = "1.27.4"
				}
				if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceHost || res.Selections[0].Version != wantVersion {
					t.Fatalf("host selection = %+v, want host on %s", res.Selections, wantVersion)
				}
				return
			}
			if err == nil {
				res.Close()
				t.Fatalf("host off the declaration %q must refuse the command", tc.wantGap)
			}
			var missing *execprep.MissingError
			if !errors.As(err, &missing) {
				t.Fatalf("off-line host refusal must be the typed gap, got %v", err)
			}
			for _, want := range []string{tc.wantGap, "toolchain_paths"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("gap missing %q: %v", want, err)
				}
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
		{"no-go-declaration-no-request", []string{"go", "test"}, nil, toolenv.Go, "", ""},
		{"no-node-declaration-no-request", []string{"node", "x.js"}, nil, toolenv.Node, "", ""},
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
// them is; anything else is the typed gap (#1222: no supply exists behind
// the command).
func TestEntryNodeRangeConstrainsConcreteSelection(t *testing.T) {
	cases := []struct {
		name       string
		engines    string
		hostScript string
		wantHost   bool
	}{
		{"host-inside-range-reused", ">=22.14.0", `[ "$1" = --version ] && echo v22.24.0`, true},
		{"host-on-line-outside-range-gaps", ">=22.14.0", `[ "$1" = --version ] && echo v22.13.0`, false},
		{"upper-range-blocks-high-host", "<22.15.0", `[ "$1" = --version ] && echo v22.24.0`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			base := t.TempDir()
			hostBinDir := filepath.Join(base, "hostbin")
			writeHostTool(t, hostBinDir, "node", "#!/bin/sh\n"+tc.hostScript+"\n")
			t.Setenv("PATH", hostBinDir)
			tk, wt, tmp := unitToolchainTeam(t, "")
			writeTextFile(t, filepath.Join(wt, ".node-version"), "22\n", 0o644)
			writeTextFile(t, filepath.Join(wt, "package.json"), fmt.Sprintf(`{"engines":{"node":%q}}`, tc.engines), 0o644)
			res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
			if tc.wantHost {
				if err != nil {
					t.Fatalf("host inside the constraints must be reused: %v", err)
				}
				defer res.Close()
				if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceHost {
					t.Fatalf("host selection = %+v, want host", res.Selections)
				}
				return
			}
			if err == nil {
				res.Close()
				t.Fatalf("host outside the constraints %q must refuse the command", tc.engines)
			}
			var missing *execprep.MissingError
			if !errors.As(err, &missing) || !strings.Contains(err.Error(), "toolchain_paths") {
				t.Fatalf("out-of-range host refusal must be the typed toolchain_paths gap, got %v", err)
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
