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
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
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
			res, err := prepareEntryNormal(context.Background(), tk, tc.argv, wt, tmp, []string{"TMPDIR=" + tmp})
			if tc.wantHost != "" {
				if err != nil {
					t.Fatalf("compatible host line reuse failed: %v", err)
				}
				defer res.Close()
				if acquired {
					t.Fatalf("compatible host %s on the declared line must be reused without provisioning", tc.wantHost)
				}
				if want := filepath.Join(hostBinDir, tc.wantHost); res.Launch[0] != want {
					t.Fatalf("launch entry %q, want host %q", res.Launch[0], want)
				}
				wantVersion := tc.wantSpec.Version
				if wantVersion == "" {
					if v := strings.TrimSpace(tc.files[".node-version"]); v != "" {
						wantVersion = v
					}
					if strings.Contains(tc.files["go.mod"], "go 1.27") {
						// The go directive is a minimum (#1021): a satisfying
						// host is kept as the concrete selected version.
						wantVersion = "1.27.4"
					}
				}
				if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceHost || res.Selections[0].Version != wantVersion {
					t.Fatalf("host selection = %+v, want host on line %s", res.Selections, wantVersion)
				}
				return
			}
			if err != nil {
				t.Fatalf("normal entry preparation failed: %v", err)
			}
			defer res.Close()
			if !acquired {
				t.Fatalf("no compatible host: expected Acquire with the compatibility line, got selections=%+v", res.Selections)
			}
			if gotSpec != tc.wantSpec {
				t.Fatalf("Acquire spec = %+v, want %+v", gotSpec, tc.wantSpec)
			}
			if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceManaged || res.Selections[0].Release != filepath.Join(root, "toolchain", string(tc.wantSpec.Tool), runtime.GOOS+"-"+runtime.GOARCH, tc.release) {
				t.Fatalf("managed selection = %+v, want release %s", res.Selections, tc.release)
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

// TestEntryRealProvisionShortVersionLine reproduces the review-finding F1
// scenario against the real official distributions through the production
// configured-check entry (derived shared requirement + shared preparation):
// go.mod declares the two-part line `go 1.27`, .node-version declares `22`
// beside package.json engines `>=22.14.0 <23`, and no host Go/Node exists
// (empty PATH). Both must resolve a real exact published release on their
// line (never a bare line directory), run it, record the actual selection,
// and reuse the same release on the second run. Gated like the other
// real-provision tests:
//
//	CV_TOOLENTRY_REAL_PROVISION=1 go test ./internal/team -run '^TestEntryRealProvisionShortVersionLine$' -v -count=1
func TestEntryRealProvisionShortVersionLine(t *testing.T) {
	_, cachePath := realProvisionTestBase(t)
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	tk, wt, _ := unitToolchainTeam(t, cachePath)
	tk.sink = &memSink{}
	writeTextFile(t, filepath.Join(wt, "go.mod"), "module example\n\ngo 1.27\n", 0o644)
	writeTextFile(t, filepath.Join(wt, ".node-version"), "22\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"line-fixture","engines":{"node":">=22.14.0 <23"}}`, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	run := func(t *testing.T, argv []string, index, seq int) (string, checkReport) {
		t.Helper()
		journal := &capturingJournal{}
		ident := EvidenceIdent{Kind: EvidenceCheck, Session: "real-line", Member: "@checks", Seq: seq}
		meta := normalCheckMeta(t, wt, index, argv)
		out, err := tk.runCheckEvidence(ctx, argv, wt, journal, ident, meta)
		if err != nil {
			t.Fatalf("configured check %v failed: %v\n%s", argv, err, out)
		}
		if len(journal.reports) != 1 {
			t.Fatalf("reports for %v = %d, want 1", argv, len(journal.reports))
		}
		return out, journal.reports[0]
	}

	goArgv := []string{"go", "version"}
	goOut, goReport := run(t, goArgv, 0, 1)
	t.Logf("go line first run output=%s tools=%+v", strings.TrimSpace(goOut), goReport.Tools)
	if !strings.Contains(goOut, "go version go1.27.") {
		t.Fatalf("go line output = %q, want a real exact 1.27.x release", goOut)
	}
	if len(goReport.Tools) != 1 {
		t.Fatalf("go tools = %+v, want one", goReport.Tools)
	}
	goTool := goReport.Tools[0]
	if goTool.Tool != "go" || goTool.Version != "1.27" || goTool.Source != execprep.SourceManaged || goTool.Entry == "" {
		t.Fatalf("go selection = %+v, want managed line 1.27 release", goTool)
	}
	goRelease := filepath.Dir(filepath.Dir(goTool.Entry))
	if base := filepath.Base(goRelease); !strings.HasPrefix(base, "1.27.") {
		t.Fatalf("go release dir %q is not an exact 1.27.x release", base)
	}
	if goTool.Entry != filepath.Join(toolenv.BinDir(goRelease), "go") {
		t.Fatalf("go entry = %q, want inside release %q", goTool.Entry, goRelease)
	}
	// Second run must reuse the same exact release without re-downloading.
	goOut2, goReport2 := run(t, goArgv, 0, 2)
	if strings.TrimSpace(goOut2) != strings.TrimSpace(goOut) || len(goReport2.Tools) != 1 || goReport2.Tools[0].Entry != goTool.Entry {
		t.Fatalf("go reuse changed selection: first=%+v second=%+v out=%q", goReport.Tools, goReport2.Tools, goOut2)
	}
	t.Logf("go line reuse selected the same release: %s", goRelease)

	nodeArgv := []string{"node", "--version"}
	nodeOut, nodeReport := run(t, nodeArgv, 1, 3)
	t.Logf("node line first run output=%s tools=%+v", strings.TrimSpace(nodeOut), nodeReport.Tools)
	if !strings.HasPrefix(strings.TrimSpace(nodeOut), "v22.") {
		t.Fatalf("node line output = %q, want a real exact 22.x release", nodeOut)
	}
	if len(nodeReport.Tools) != 1 {
		t.Fatalf("node tools = %+v, want one", nodeReport.Tools)
	}
	nodeTool := nodeReport.Tools[0]
	if nodeTool.Tool != "node" || nodeTool.Version != "22" || nodeTool.Source != execprep.SourceManaged || nodeTool.Entry == "" {
		t.Fatalf("node selection = %+v, want managed line 22 release", nodeTool)
	}
	nodeRelease := filepath.Dir(filepath.Dir(nodeTool.Entry))
	if base := filepath.Base(nodeRelease); !strings.HasPrefix(base, "22.") || strings.Count(base, ".") != 2 {
		t.Fatalf("node release dir %q is not an exact 22.x.y release", base)
	}
	if nodeTool.Actual == "" || !strings.HasPrefix(nodeTool.Actual, "22.") {
		t.Fatalf("node actual version = %q, want real 22.x actual", nodeTool.Actual)
	}
	// The engines filter requires >=22.14.0: verify the reported actual is
	// on the declared line and inside the filter interval.
	parts := strings.Split(strings.TrimPrefix(nodeTool.Actual, "v"), ".")
	if len(parts) < 3 || parts[0] != "22" {
		t.Fatalf("node actual %q is not on line 22", nodeTool.Actual)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 14 {
		t.Fatalf("node actual %q is outside engines filter >=22.14.0 <23", nodeTool.Actual)
	}
	nodeOut2, nodeReport2 := run(t, nodeArgv, 1, 4)
	if strings.TrimSpace(nodeOut2) != strings.TrimSpace(nodeOut) || len(nodeReport2.Tools) != 1 || nodeReport2.Tools[0].Entry != nodeTool.Entry {
		t.Fatalf("node reuse changed selection: first=%+v second=%+v", nodeReport.Tools, nodeReport2.Tools)
	}
	t.Logf("node line reuse selected the same release: %s", nodeRelease)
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
			res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
			if tc.wantHost {
				if err != nil {
					t.Fatalf("host inside the constraints must be reused: %v", err)
				}
				defer res.Close()
				if acquired {
					t.Fatal("host inside the constraints must be reused without provisioning")
				}
				if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceHost {
					t.Fatalf("host selection = %+v, want host", res.Selections)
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
			defer res.Close()
			if !acquired || gotSpec != (toolenv.Spec{Tool: toolenv.Node, Version: "22"}) {
				t.Fatalf("expected Acquire of the line 22, got spec=%+v acquired=%v", gotSpec, acquired)
			}
			if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceManaged || res.Selections[0].Version != "22" || res.Selections[0].Release != filepath.Join(root, "toolchain", string(toolenv.Node), runtime.GOOS+"-"+runtime.GOARCH, tc.release) {
				t.Fatalf("managed line selection = %+v, want release %s", res.Selections, tc.release)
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
