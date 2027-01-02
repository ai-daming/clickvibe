package team

// Public-entry regression tests for #1030 through the production
// configured-check and cv_exec entries: plan-served families (JDK, Python,
// pnpm, Gradle Wrapper and proven extra families) must carry their real
// selections and explicit managed release read grants, while Go/Node short
// compatibility lines must resolve through the shared execution-preparation
// entry instead of bypassing it.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

type capturedLaunch struct {
	argv   []string
	grants []string
}

// captureCheckBuild records the argv and explicit tool read grants each
// non-snapshot boundary construction receives, and returns a successful
// no-op process so the production check-bookkeeping path completes.
func captureCheckBuild(calls *[]capturedLaunch) isolatedCommand {
	return func(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
		if len(argv) > 0 && argv[0] == "git" {
			return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 0"), func() error { return nil }, nil
		}
		*calls = append(*calls, capturedLaunch{argv: append([]string(nil), argv...), grants: append([]string(nil), toolReadGrants(ctx)...)})
		return exec.CommandContext(ctx, "/bin/sh", "-c", "exit 0"), func() error { return nil }, nil
	}
}

// normalCheckMeta mirrors the production checks loop's requirement and
// wrapper-family derivation for one entry.
func normalCheckMeta(t *testing.T, wt string, index int, argv []string) checkEvidenceRun {
	t.Helper()
	entry := checkenv.Entry{Index: index, Argv: append([]string(nil), argv...), Dir: "."}
	req, reqErr := checkEntryRequirement(context.Background(), wt, entry)
	families := CheckEntryFamilies(context.Background(), wt, entry)
	return checkEvidenceRun{Index: index, Phase: "review", Requirement: req, RequirementErr: reqErr, Families: families}
}

func TestProductionCheckPlanFamiliesSelectionsAndReadGrants(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	jdkRelease := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
		"java":  "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n",
		"javac": "#!/bin/sh\nexit 0\n",
	})
	pyRelease := publishFamilyRelease(t, root, toolenv.Python, "3.12.4", map[string]string{
		"python3": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Python 3.12.4'; else exit 0; fi\n",
	})
	nodeRelease := publishFamilyRelease(t, root, toolenv.Node, "26.13.0", map[string]string{
		"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; else exit 0; fi\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		switch spec.Tool {
		case toolenv.JDK:
			return &provision.Installation{Dir: jdkRelease}, nil
		case toolenv.Python:
			return &provision.Installation{Dir: pyRelease}, nil
		case toolenv.Node:
			return &provision.Installation{Dir: nodeRelease}, nil
		}
		return nil, errors.New("unexpected spec")
	})
	probe := toolchainProbeSandbox
	t.Cleanup(func() { toolchainProbeSandbox = probe })
	toolchainProbeSandbox = func(ctx context.Context, argv []string, parse func(string) string, probeEnv, baseEnv []string, wt, tmp string, extraWritable []string, sels []execprep.Selection) (string, string, string) {
		if len(sels) > 0 && sels[0].Tool == toolenv.JDK {
			return "", "sandbox launch", "fixture uses the managed JDK"
		}
		return probe(ctx, argv, parse, probeEnv, baseEnv, wt, tmp, extraWritable, sels)
	}
	tk, wt, _ := unitToolchainTeam(t, cachePath)
	tk.sink = &memSink{}
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "build.gradle"), testGradleBuild, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "gradlew"), "#!/bin/sh\n", 0o755)
	argv := []string{"sh", "-c", "cd apps/server && ./gradlew test"}
	meta := normalCheckMeta(t, wt, 0, argv)
	// A proven extra wrapper family (node) is prepared additively too.
	meta.Families = []toolenv.Tool{toolenv.Node}
	var calls []capturedLaunch
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := tk.runCheckEvidenceWith(captureCheckBuild(&calls), ctx, argv, wt, journal, ident, meta); err != nil {
		t.Fatalf("configured check failed: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("boundary constructions = %d, want one check launch: %+v", len(calls), calls)
	}
	if strings.Join(calls[0].argv, "\x00") != strings.Join(argv, "\x00") {
		t.Fatalf("wrapper argv was rewritten: got %v want %v", calls[0].argv, argv)
	}
	if len(specs) != 3 {
		t.Fatalf("Acquire specs = %+v, want JDK 21, Python 3.12.4 and extra Node 26.13.0", specs)
	}
	wantSpecs := map[toolenv.Spec]bool{
		{Tool: toolenv.JDK, Version: "21"}:        true,
		{Tool: toolenv.Python, Version: "3.12.4"}: true,
		{Tool: toolenv.Node, Version: "26.13.0"}:  true,
	}
	for _, got := range specs {
		if !wantSpecs[got] {
			t.Fatalf("unexpected Acquire spec %+v in %+v", got, specs)
		}
		delete(wantSpecs, got)
	}
	if len(wantSpecs) != 0 {
		t.Fatalf("missing Acquire specs %+v (got %+v)", wantSpecs, specs)
	}
	if len(journal.reports) != 1 {
		t.Fatalf("evidence reports = %d, want 1", len(journal.reports))
	}
	report := journal.reports[0]
	if report.Outcome != CheckPassed {
		t.Fatalf("check outcome = %s (%s), want passed", report.Outcome, report.Cause)
	}
	wantTools := map[string]struct{ version, actual, entry, release string }{
		"jdk":    {"21", "21.0.5", filepath.Join(toolenv.BinDir(jdkRelease), "java"), jdkRelease},
		"python": {"3.12.4", "3.12.4", filepath.Join(toolenv.BinDir(pyRelease), "python3"), pyRelease},
		"node":   {"26.13.0", "26.13.0", filepath.Join(toolenv.BinDir(nodeRelease), "node"), nodeRelease},
	}
	if len(report.Tools) != len(wantTools) {
		t.Fatalf("recorded tools = %+v, want %d plan families", report.Tools, len(wantTools))
	}
	for _, got := range report.Tools {
		want, ok := wantTools[got.Tool]
		if !ok {
			t.Fatalf("unexpected recorded tool %+v", got)
		}
		if got.Version != want.version || got.Actual != want.actual || got.Source != execprep.SourceManaged || got.Entry != want.entry {
			t.Fatalf("recorded tool %+v, want %+v managed", got, want)
		}
		foundGrant := false
		for _, grant := range calls[0].grants {
			if grant == want.release {
				foundGrant = true
			}
		}
		if !foundGrant {
			t.Fatalf("managed release %s missing from explicit read grants %v", want.release, calls[0].grants)
		}
	}
}

func TestProductionCheckBarePythonSelectionAndReadGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	release := publishFamilyRelease(t, root, toolenv.Python, "3.12.4", map[string]string{
		"python3": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Python 3.12.4'; else exit 0; fi\n",
	})
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec != (toolenv.Spec{Tool: toolenv.Python, Version: "3.12.4"}) {
			t.Fatalf("Acquire spec = %+v, want Python 3.12.4", spec)
		}
		return &provision.Installation{Dir: release}, nil
	})
	tk, wt, _ := unitToolchainTeam(t, cachePath)
	tk.sink = &memSink{}
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
	argv := []string{"python3", "script.py"}
	meta := normalCheckMeta(t, wt, 0, argv)
	var calls []capturedLaunch
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 2}
	if _, err := tk.runCheckEvidenceWith(captureCheckBuild(&calls), context.Background(), argv, wt, journal, ident, meta); err != nil {
		t.Fatalf("configured check failed: %v", err)
	}
	if len(calls) != 1 || len(journal.reports) != 1 {
		t.Fatalf("calls=%d reports=%d, want one each", len(calls), len(journal.reports))
	}
	wantEntry := filepath.Join(toolenv.BinDir(release), "python3")
	if calls[0].argv[0] != wantEntry || strings.Join(calls[0].argv[1:], " ") != "script.py" {
		t.Fatalf("bare python launch argv = %v, want pinned %s with args", calls[0].argv, wantEntry)
	}
	report := journal.reports[0]
	if len(report.Tools) != 1 {
		t.Fatalf("recorded tools = %+v, want python selection", report.Tools)
	}
	got := report.Tools[0]
	if got.Tool != "python" || got.Version != "3.12.4" || got.Actual != "3.12.4" || got.Source != execprep.SourceManaged || got.Entry != wantEntry {
		t.Fatalf("recorded python tool = %+v, want managed release %s", got, release)
	}
	if len(calls[0].grants) != 1 || calls[0].grants[0] != release {
		t.Fatalf("explicit read grants = %v, want managed release %s", calls[0].grants, release)
	}
}

func TestProductionExecPlanFamilySelectionAndRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	release := publishFamilyRelease(t, root, toolenv.Python, "3.12.4", map[string]string{
		"python3": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Python 3.12.4'; else echo cv-exec-python-ok; fi\n",
	})
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec != (toolenv.Spec{Tool: toolenv.Python, Version: "3.12.4"}) {
			t.Fatalf("Acquire spec = %+v, want Python 3.12.4", spec)
		}
		return &provision.Installation{Dir: release}, nil
	})
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "script.py"), "print('ok')\n", 0o644)
	tk := &team{dir: filepath.Join(base, "claim"), cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	env, err := tk.memberEnv(&member{id: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	argv := []string{"python3", "script.py"}
	out, bodies, _, err := tk.runExecEvidence(ctx, argv, wt, env, nil, EvidenceIdent{Kind: EvidenceTool, Session: "s", Member: "dev", Seq: 1}, "python3 script.py", nil, nil)
	if err != nil {
		t.Fatalf("cv_exec fixture failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "cv-exec-python-ok") {
		t.Fatalf("cv_exec did not run the selected managed Python release: %q", out)
	}
	body, ok := bodies["bodies/report.json"]
	if !ok {
		t.Fatalf("cv_exec report body missing: %v", bodies)
	}
	var report checkReport
	if err := json.Unmarshal([]byte(body), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Tools) != 1 {
		t.Fatalf("cv_exec recorded tools = %+v, want python selection", report.Tools)
	}
	got := report.Tools[0]
	if got.Tool != "python" || got.Version != "3.12.4" || got.Actual != "3.12.4" || got.Source != execprep.SourceManaged || got.Entry != filepath.Join(toolenv.BinDir(release), "python3") {
		t.Fatalf("cv_exec python tool = %+v, want managed release %s", got, release)
	}
}

func TestProductionCheckShortLineGoAndNodeNormalEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell probes")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	goRelease := publishFamilyRelease(t, root, toolenv.Go, "1.27.3", map[string]string{
		"go": "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'go version go1.27.3 linux/amd64'; else exit 0; fi\n",
	})
	nodeRelease := publishFamilyRelease(t, root, toolenv.Node, "22.14.0", map[string]string{
		"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v22.14.0; else exit 0; fi\n",
		"npm":  "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.20.0; else exit 0; fi\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		switch spec {
		case toolenv.Spec{Tool: toolenv.Go, Version: "1.27"}:
			return &provision.Installation{Dir: goRelease}, nil
		case toolenv.Spec{Tool: toolenv.Node, Version: "22"}:
			return &provision.Installation{Dir: nodeRelease}, nil
		case toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}:
			return &provision.Installation{Dir: nodeRelease}, nil
		}
		return nil, errors.New("unexpected spec")
	})

	runCheck := func(t *testing.T, wt string, hostBin string, argv []string, seq int) (capturedLaunch, checkReport, []toolenv.Spec) {
		t.Helper()
		specs = nil
		t.Setenv("PATH", hostBin)
		tk, _, _ := unitToolchainTeam(t, cachePath)
		tk.sink = &memSink{}
		var calls []capturedLaunch
		journal := &capturingJournal{}
		ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: seq}
		meta := normalCheckMeta(t, wt, 0, argv)
		if _, err := tk.runCheckEvidenceWith(captureCheckBuild(&calls), context.Background(), argv, wt, journal, ident, meta); err != nil {
			t.Fatalf("normal check failed: %v", err)
		}
		if len(calls) != 1 || len(journal.reports) != 1 {
			t.Fatalf("calls=%d reports=%d, want one each", len(calls), len(journal.reports))
		}
		return calls[0], journal.reports[0], append([]toolenv.Spec(nil), specs...)
	}

	t.Run("go-line-1.27-rejects-host-below-minimum", func(t *testing.T) {
		wt := filepath.Join(base, "wt-go-line")
		writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.test/line\n\ngo 1.27\n", 0o644)
		host := filepath.Join(base, "host-go-1.26")
		writeHostTool(t, host, "go", "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.26.5 linux/amd64'\n")
		call, report, gotSpecs := runCheck(t, wt, host, []string{"go", "version"}, 3)
		if len(gotSpecs) != 1 || gotSpecs[0] != (toolenv.Spec{Tool: toolenv.Go, Version: "1.27"}) {
			t.Fatalf("Acquire specs = %+v, want compatibility line 1.27", gotSpecs)
		}
		if call.argv[0] != filepath.Join(toolenv.BinDir(goRelease), "go") {
			t.Fatalf("launch argv = %v, want pinned managed go entry", call.argv)
		}
		if len(report.Tools) != 1 {
			t.Fatalf("recorded tools = %+v, want go selection", report.Tools)
		}
		got := report.Tools[0]
		if got.Tool != "go" || got.Version != "1.27" || got.Actual != "1.27.3" || got.Source != execprep.SourceManaged || got.Entry != filepath.Join(toolenv.BinDir(goRelease), "go") {
			t.Fatalf("go tool = %+v, want managed line 1.27 release %s", got, goRelease)
		}
		if len(call.grants) != 1 || call.grants[0] != goRelease {
			t.Fatalf("go read grants = %v, want %s", call.grants, goRelease)
		}
	})

	t.Run("go-line-1.27-reuses-newer-minimum-host", func(t *testing.T) {
		wt := filepath.Join(base, "wt-go-newer")
		writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.test/newer\n\ngo 1.27\n", 0o644)
		host := filepath.Join(base, "host-go-1.28")
		writeHostTool(t, host, "go", "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.28.0 linux/amd64'\n")
		call, report, gotSpecs := runCheck(t, wt, host, []string{"go", "version"}, 7)
		if len(gotSpecs) != 0 {
			t.Fatalf("newer minimum host must be reused without Acquire, got %+v", gotSpecs)
		}
		got := report.Tools[0]
		if got.Tool != "go" || got.Version != "1.28.0" || got.Actual != "1.28.0" || got.Source != execprep.SourceHost || got.Entry != filepath.Join(host, "go") {
			t.Fatalf("go newer host tool = %+v, want host 1.28.0 per #1021 minimum", got)
		}
		if len(call.grants) != 1 || call.grants[0] != filepath.Join(host, "go") {
			t.Fatalf("host entry read grants = %v, want exact host go entry", call.grants)
		}
	})

	t.Run("go-line-1.27-reuses-same-line-host", func(t *testing.T) {
		wt := filepath.Join(base, "wt-go-host")
		writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.test/host\n\ngo 1.27\n", 0o644)
		host := filepath.Join(base, "host-go-1.27")
		writeHostTool(t, host, "go", "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.27.4 linux/amd64'\n")
		call, report, gotSpecs := runCheck(t, wt, host, []string{"go", "version"}, 4)
		if len(gotSpecs) != 0 {
			t.Fatalf("same-line host must be reused without Acquire, got %+v", gotSpecs)
		}
		got := report.Tools[0]
		if got.Tool != "go" || got.Version != "1.27.4" || got.Actual != "1.27.4" || got.Source != execprep.SourceHost || got.Entry != filepath.Join(host, "go") {
			t.Fatalf("go host tool = %+v, want host 1.27.4 kept per #1021 minimum", got)
		}
		if len(call.grants) != 1 || call.grants[0] != filepath.Join(host, "go") {
			t.Fatalf("host entry read grants = %v, want exact host go entry", call.grants)
		}
	})

	t.Run("node-line-22-engines-filter-out-of-line-host", func(t *testing.T) {
		wt := filepath.Join(base, "wt-node-line")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "22\n", 0o644)
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"engines":{"node":">=22.14.0 <23"}}`, 0o644)
		host := filepath.Join(base, "host-node-26")
		writeHostTool(t, host, "node", "#!/bin/sh\n[ \"$1\" = --version ] && echo v26.13.1\n")
		call, report, gotSpecs := runCheck(t, wt, host, []string{"node", "x.js"}, 5)
		if len(gotSpecs) != 1 || gotSpecs[0] != (toolenv.Spec{Tool: toolenv.Node, Version: "22"}) {
			t.Fatalf("Acquire specs = %+v, want compatibility line 22", gotSpecs)
		}
		if call.argv[0] != filepath.Join(toolenv.BinDir(nodeRelease), "node") {
			t.Fatalf("launch argv = %v, want pinned managed node entry", call.argv)
		}
		got := report.Tools[0]
		if got.Tool != "node" || got.Version != "22" || got.Actual != "22.14.0" || got.Source != execprep.SourceManaged || got.NPM != "11.20.0" || got.Entry != filepath.Join(toolenv.BinDir(nodeRelease), "node") {
			t.Fatalf("node tool = %+v, want managed line 22 release %s with companion npm evidence", got, nodeRelease)
		}
		if len(call.grants) != 1 || call.grants[0] != nodeRelease {
			t.Fatalf("node read grants = %v, want %s", call.grants, nodeRelease)
		}
	})

	t.Run("node-exact-pin-stays-exact", func(t *testing.T) {
		wt := filepath.Join(base, "wt-node-pin")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "22.14.0\n", 0o644)
		host := filepath.Join(base, "host-node-22.15")
		writeHostTool(t, host, "node", "#!/bin/sh\n[ \"$1\" = --version ] && echo v22.15.0\n")
		_, report, gotSpecs := runCheck(t, wt, host, []string{"node", "x.js"}, 6)
		if len(gotSpecs) != 1 || gotSpecs[0] != (toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}) {
			t.Fatalf("Acquire specs = %+v, want exact pin 22.14.0", gotSpecs)
		}
		got := report.Tools[0]
		if got.Version != "22.14.0" || got.Source != execprep.SourceManaged || got.Actual != "22.14.0" {
			t.Fatalf("exact pin tool = %+v, want managed 22.14.0", got)
		}
	})
}

func TestProductionCheckPnpmUsesSharedNodeSelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	for _, tc := range []struct {
		name           string
		nodeVersion    string
		engines        string
		hostVersion    string
		wantNodeSpec   toolenv.Spec
		wantNodeVer    string
		wantNodeActual string
	}{
		{
			name:           "line-22-engines-filter-out-of-line-host",
			nodeVersion:    "22\n",
			engines:        `"engines":{"node":">=22.14.0 <23"}`,
			hostVersion:    "v26.13.1",
			wantNodeSpec:   toolenv.Spec{Tool: toolenv.Node, Version: "22"},
			wantNodeVer:    "22",
			wantNodeActual: "22.14.0",
		},
		{
			name:           "exact-pin-rejects-newer-host-patch",
			nodeVersion:    "22.14.0\n",
			engines:        `"engines":{"node":">=22.14.0 <23"}`,
			hostVersion:    "v22.15.0",
			wantNodeSpec:   toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"},
			wantNodeVer:    "22.14.0",
			wantNodeActual: "22.14.0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			base := t.TempDir()
			host := filepath.Join(base, "host-bin")
			writeHostTool(t, host, "node", "#!/bin/sh\n[ \"$1\" = --version ] && echo "+tc.hostVersion+"\n")
			t.Setenv("PATH", host)
			cachePath := filepath.Join(base, "go-build")
			root := ensureToolsLayout(t, cachePath)
			nodeRelease := publishFamilyRelease(t, root, toolenv.Node, "22.14.0", map[string]string{
				"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v22.14.0; else exit 0; fi\n",
				"npm":  "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.20.0; else exit 0; fi\n",
			})
			pnpmRelease := publishFamilyRelease(t, root, toolenv.Pnpm, "10.34.10", map[string]string{
				"pnpm": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 10.34.10; else exit 0; fi\n",
			})
			var specs []toolenv.Spec
			stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
				specs = append(specs, spec)
				switch spec {
				case tc.wantNodeSpec:
					return &provision.Installation{Dir: nodeRelease}, nil
				case (toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}):
					return &provision.Installation{Dir: pnpmRelease}, nil
				}
				return nil, errors.New("unexpected spec: " + string(spec.Tool) + "@" + spec.Version)
			})
			var pnpmNodeExe string
			restoreNodeRuntime := withPnpmNodeRuntime
			withPnpmNodeRuntime = func(ctx context.Context, nodeExe string) context.Context {
				pnpmNodeExe = nodeExe
				return restoreNodeRuntime(ctx, nodeExe)
			}
			t.Cleanup(func() { withPnpmNodeRuntime = restoreNodeRuntime })
			tk, wt, _ := unitToolchainTeam(t, cachePath)
			tk.sink = &memSink{}
			writeTextFile(t, filepath.Join(wt, ".node-version"), tc.nodeVersion, 0o644)
			writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"pnpm-fixture","packageManager":"pnpm@10.34.10",`+tc.engines+`}`, 0o644)
			writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
			argv := []string{"pnpm", "--version"}
			meta := normalCheckMeta(t, wt, 0, argv)
			var calls []capturedLaunch
			journal := &capturingJournal{}
			ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 9}
			if _, err := tk.runCheckEvidenceWith(captureCheckBuild(&calls), context.Background(), argv, wt, journal, ident, meta); err != nil {
				t.Fatalf("pnpm configured check failed: %v", err)
			}
			if len(calls) != 1 || len(journal.reports) != 1 {
				t.Fatalf("calls=%d reports=%d, want one each", len(calls), len(journal.reports))
			}
			if want := filepath.Join(toolenv.BinDir(pnpmRelease), "pnpm"); calls[0].argv[0] != want {
				t.Fatalf("pnpm launch argv = %v, want %s", calls[0].argv, want)
			}
			if len(specs) != 2 || specs[0] != tc.wantNodeSpec || specs[1] != (toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}) {
				t.Fatalf("Acquire specs = %+v, want shared Node %+v then pnpm 10.34.10", specs, tc.wantNodeSpec)
			}
			if want := filepath.Join(toolenv.BinDir(nodeRelease), "node"); pnpmNodeExe != want {
				t.Fatalf("pnpm Node pairing = %q, want shared selected Node entry %q", pnpmNodeExe, want)
			}
			report := journal.reports[0]
			if len(report.Tools) != 2 {
				t.Fatalf("recorded tools = %+v, want Node and pnpm", report.Tools)
			}
			toolsByTool := map[string]checkToolFact{}
			for _, tool := range report.Tools {
				toolsByTool[tool.Tool] = tool
			}
			nodeTool, okNode := toolsByTool["node"]
			pnpmTool, okPnpm := toolsByTool["pnpm"]
			if !okNode || !okPnpm {
				t.Fatalf("recorded tools = %+v, want Node and pnpm", report.Tools)
			}
			if nodeTool.Version != tc.wantNodeVer || nodeTool.Actual != tc.wantNodeActual ||
				nodeTool.NPM != "11.20.0" || nodeTool.Source != execprep.SourceManaged || nodeTool.Entry != filepath.Join(toolenv.BinDir(nodeRelease), "node") {
				t.Fatalf("recorded shared Node tool = %+v, want line/exact %s release %s", nodeTool, tc.wantNodeVer, nodeRelease)
			}
			if pnpmTool.Version != "10.34.10" || pnpmTool.Actual != "10.34.10" || pnpmTool.Source != execprep.SourceManaged || pnpmTool.Entry != filepath.Join(toolenv.BinDir(pnpmRelease), "pnpm") {
				t.Fatalf("recorded pnpm tool = %+v, want managed 10.34.10", pnpmTool)
			}
			grants := calls[0].grants
			for _, want := range []string{nodeRelease, pnpmRelease} {
				found := false
				for _, g := range grants {
					if g == want {
						found = true
					}
				}
				if !found {
					t.Fatalf("managed release %s missing from read grants %v", want, grants)
				}
			}
		})
	}
}
