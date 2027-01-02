package team

// Public-entry regression tests for #1030 through the production
// configured-check and cv_exec entries, host-only per #1222: plan-served
// families (JDK, Python, pnpm, Gradle Wrapper and proven extra families)
// carry their real host selections and explicit read grants, while Go/Node
// short compatibility lines resolve through the shared
// execution-preparation entry instead of bypassing it. Nothing downloads:
// every fixture is a fake host toolchain on the controlled PATH, and an
// unsatisfiable declaration is a typed missing-tool gap naming the
// Runner's toolchain_paths configuration.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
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
	base := canonicalFixtureDir(t)
	jdkBin := publishFamilyFixture(t, base, "jdk-21", map[string]string{
		"java":  "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n",
		"javac": "#!/bin/sh\necho 'javac 21.0.5'\n",
	})
	pyBin := publishFamilyFixture(t, base, "py-3124", map[string]string{
		"python3": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Python 3.12.4'; else exit 0; fi\n",
	})
	nodeBin := publishFamilyFixture(t, base, "node-26", map[string]string{
		"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; else exit 0; fi\n",
	})
	t.Setenv("PATH", "/usr/bin:/bin")
	tk, wt, _ := unitToolchainTeamWithDirs(t, "", []string{jdkBin, pyBin, nodeBin})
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
	if len(journal.reports) != 1 {
		t.Fatalf("evidence reports = %d, want 1", len(journal.reports))
	}
	report := journal.reports[0]
	if report.Outcome != CheckPassed {
		t.Fatalf("check outcome = %s (%s), want passed", report.Outcome, report.Cause)
	}
	realJDK, err := filepath.EvalSymlinks(jdkBin)
	if err != nil {
		t.Fatal(err)
	}
	wantTools := map[string]struct{ version, actual, entry string }{
		"jdk":  {"", "21.0.5", filepath.Join(jdkBin, "java")},
		"node": {"26.13.0", "26.13.0", filepath.Join(nodeBin, "node")},
	}
	if len(report.Tools) != len(wantTools) {
		t.Fatalf("recorded tools = %+v, want %d plan families", report.Tools, len(wantTools))
	}
	for _, got := range report.Tools {
		want, ok := wantTools[got.Tool]
		if !ok {
			t.Fatalf("unexpected recorded tool %+v", got)
		}
		if got.Version != want.version || got.Actual != want.actual || got.Source != execprep.SourceHost || got.Entry != want.entry {
			t.Fatalf("recorded tool %+v, want host selection %+v", got, want)
		}
	}
	// The explicit read grants travel with the host selections: the JDK
	// home the JVM loads from, plus the exact selected entry files.
	grants := calls[0].grants
	if len(grants) != 2 || !slices.Contains(grants, realJDK) || !slices.Contains(grants, filepath.Join(nodeBin, "node")) {
		t.Fatalf("read grants must name the verified JDK and Node: %v", grants)
	}
}

func TestProductionCheckBarePythonSelectionAndReadGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()
	pyBin := publishFamilyFixture(t, base, "py-3124", map[string]string{
		"python3": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Python 3.12.4'; else exit 0; fi\n",
	})
	t.Setenv("PATH", pyBin)
	tk, wt, _ := unitToolchainTeam(t, "")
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
	wantEntry := filepath.Join(pyBin, "python3")
	if calls[0].argv[0] != wantEntry || strings.Join(calls[0].argv[1:], " ") != "script.py" {
		t.Fatalf("bare python launch argv = %v, want pinned %s with args", calls[0].argv, wantEntry)
	}
	report := journal.reports[0]
	if len(report.Tools) != 1 {
		t.Fatalf("recorded tools = %+v, want python selection", report.Tools)
	}
	got := report.Tools[0]
	if got.Tool != "python" || got.Version != "3.12.4" || got.Actual != "3.12.4" || got.Source != execprep.SourceHost || got.Entry != wantEntry {
		t.Fatalf("recorded python tool = %+v, want host selection %s", got, wantEntry)
	}
	if len(calls[0].grants) != 1 || calls[0].grants[0] != wantEntry {
		t.Fatalf("explicit read grants = %v, want the exact host entry %s", calls[0].grants, wantEntry)
	}
}

func TestProductionExecPlanFamilySelectionAndRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()
	pyBin := publishFamilyFixture(t, base, "py-3124", map[string]string{
		"python3": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Python 3.12.4'; else echo cv-exec-python-ok; fi\n",
	})
	t.Setenv("PATH", pyBin+string(os.PathListSeparator)+"/usr/bin:/bin")
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "script.py"), "print('ok')\n", 0o644)
	tk := &team{dir: filepath.Join(base, "claim"), sink: &memSink{}}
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
		t.Fatalf("cv_exec did not run the selected host Python: %q", out)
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
	if got.Tool != "python" || got.Version != "3.12.4" || got.Actual != "3.12.4" || got.Source != execprep.SourceHost || got.Entry != filepath.Join(pyBin, "python3") {
		t.Fatalf("cv_exec python tool = %+v, want host selection %s", got, pyBin)
	}
}

func TestProductionCheckShortLineGoAndNodeNormalEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell probes")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()

	runCheck := func(t *testing.T, wt string, hostBin string, argv []string, seq int) (capturedLaunch, checkReport, error) {
		t.Helper()
		t.Setenv("PATH", hostBin)
		tk, _, _ := unitToolchainTeam(t, "")
		tk.sink = &memSink{}
		var calls []capturedLaunch
		journal := &capturingJournal{}
		ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: seq}
		meta := normalCheckMeta(t, wt, 0, argv)
		_, err := tk.runCheckEvidenceWith(captureCheckBuild(&calls), context.Background(), argv, wt, journal, ident, meta)
		if err == nil {
			if len(calls) != 1 || len(journal.reports) != 1 {
				t.Fatalf("calls=%d reports=%d, want one each", len(calls), len(journal.reports))
			}
			return calls[0], journal.reports[0], nil
		}
		return capturedLaunch{}, checkReport{}, err
	}

	t.Run("go-line-1.27-gap-names-declared-minimum", func(t *testing.T) {
		wt := filepath.Join(base, "wt-go-line")
		writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.test/line\n\ngo 1.27\n", 0o644)
		host := filepath.Join(base, "host-go-1.26")
		writeHostTool(t, host, "go", "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.26.5 linux/amd64'\n")
		_, _, err := runCheck(t, wt, host, []string{"go", "version"}, 3)
		if err == nil {
			t.Fatal("host go 1.26.5 must not satisfy the declared go 1.27 minimum")
		}
		var missing *execprep.MissingError
		if !errors.As(err, &missing) || missing.Tool != "go" {
			t.Fatalf("refusal must be the typed go gap, got %v", err)
		}
		if !strings.Contains(err.Error(), "1.27") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Fatalf("gap must name the declared minimum and the repair path, got %v", err)
		}
	})

	t.Run("go-line-1.27-reuses-newer-minimum-host", func(t *testing.T) {
		wt := filepath.Join(base, "wt-go-newer")
		writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.test/newer\n\ngo 1.27\n", 0o644)
		host := filepath.Join(base, "host-go-1.28")
		writeHostTool(t, host, "go", "#!/bin/sh\n[ \"$1\" = version ] && echo 'go version go1.28.0 linux/amd64'\n")
		call, report, err := runCheck(t, wt, host, []string{"go", "version"}, 7)
		if err != nil {
			t.Fatalf("newer minimum host must be reused: %v", err)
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
		call, report, err := runCheck(t, wt, host, []string{"go", "version"}, 4)
		if err != nil {
			t.Fatalf("same-line host must be reused: %v", err)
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
		_, _, err := runCheck(t, wt, host, []string{"node", "x.js"}, 5)
		if err == nil {
			t.Fatal("host node 26.13.1 must not satisfy the declared 22 line with engines")
		}
		var missing *execprep.MissingError
		if !errors.As(err, &missing) || missing.Tool != "node" {
			t.Fatalf("refusal must be the typed node gap, got %v", err)
		}
		if !strings.Contains(err.Error(), "22") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Fatalf("gap must name the declared line and the repair path, got %v", err)
		}
	})

	t.Run("node-exact-pin-stays-exact", func(t *testing.T) {
		wt := filepath.Join(base, "wt-node-pin")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "22.14.0\n", 0o644)
		host := filepath.Join(base, "host-node-22.15")
		writeHostTool(t, host, "node", "#!/bin/sh\n[ \"$1\" = --version ] && echo v22.15.0\n")
		_, _, err := runCheck(t, wt, host, []string{"node", "x.js"}, 6)
		if err == nil {
			t.Fatal("host node 22.15.0 must not satisfy the exact pin 22.14.0")
		}
		var missing *execprep.MissingError
		if !errors.As(err, &missing) || !strings.Contains(err.Error(), "22.14.0") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Fatalf("exact pin gap must name the pin and the repair path, got %v", err)
		}
	})
}

func TestProductionCheckPnpmUsesSharedNodeSelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	for _, tc := range []struct {
		name        string
		nodeVersion string
		engines     string
		hostVersion string
		wantErr     bool
	}{
		{
			name:        "line-22-engines-select-matching-host",
			nodeVersion: "22\n",
			engines:     `"engines":{"node":">=22.14.0 <23"}`,
			hostVersion: "v22.14.0",
		},
		{
			name:        "exact-pin-rejects-newer-host-patch",
			nodeVersion: "22.14.0\n",
			engines:     `"engines":{"node":">=22.14.0 <23"}`,
			hostVersion: "v22.15.0",
			wantErr:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			base := t.TempDir()
			host := filepath.Join(base, "host-bin")
			writeHostTool(t, host, "node", "#!/bin/sh\n[ \"$1\" = --version ] && echo "+tc.hostVersion+"\n")
			writeHostTool(t, host, "npm", "#!/bin/sh\n[ \"$1\" = --version ] && echo 11.20.0\n")
			// The host pnpm launcher runs under the selected Node on PATH.
			writeHostTool(t, host, "pnpm", "#!/bin/sh\n[ \"$(node --version)\" = \""+tc.hostVersion+"\" ] || exit 1\n[ \"$1\" = --version ] && echo 10.34.10\n")
			t.Setenv("PATH", host)
			tk, wt, _ := unitToolchainTeam(t, "")
			tk.sink = &memSink{}
			writeTextFile(t, filepath.Join(wt, ".node-version"), tc.nodeVersion, 0o644)
			writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"pnpm-fixture","packageManager":"pnpm@10.34.10",`+tc.engines+`}`, 0o644)
			writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
			argv := []string{"pnpm", "--version"}
			meta := normalCheckMeta(t, wt, 0, argv)
			var calls []capturedLaunch
			journal := &capturingJournal{}
			ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 9}
			_, err := tk.runCheckEvidenceWith(captureCheckBuild(&calls), context.Background(), argv, wt, journal, ident, meta)
			if tc.wantErr {
				if err == nil {
					t.Fatal("host node failing the declared pin must refuse the pnpm check")
				}
				var missing *execprep.MissingError
				if !errors.As(err, &missing) || missing.Tool != "node" {
					t.Fatalf("refusal must be the typed node gap, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("pnpm configured check failed: %v", err)
			}
			if len(calls) != 1 || len(journal.reports) != 1 {
				t.Fatalf("calls=%d reports=%d, want one each", len(calls), len(journal.reports))
			}
			if want := filepath.Join(host, "pnpm"); calls[0].argv[0] != want {
				t.Fatalf("pnpm launch argv = %v, want %s", calls[0].argv, want)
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
			if nodeTool.Version != "22" || nodeTool.Actual != "22.14.0" ||
				nodeTool.NPM != "11.20.0" || nodeTool.Source != execprep.SourceHost || nodeTool.Entry != filepath.Join(host, "node") {
				t.Fatalf("recorded shared Node tool = %+v, want line-22 host node with companion npm evidence", nodeTool)
			}
			if pnpmTool.Version != "10.34.10" || pnpmTool.Actual != "10.34.10" || pnpmTool.Source != execprep.SourceHost || pnpmTool.Entry != filepath.Join(host, "pnpm") {
				t.Fatalf("recorded pnpm tool = %+v, want host pnpm 10.34.10", pnpmTool)
			}
			// The explicit read grants carry the exact selected entries.
			for _, want := range []string{filepath.Join(host, "node"), filepath.Join(host, "pnpm")} {
				found := false
				for _, g := range calls[0].grants {
					if g == want {
						found = true
					}
				}
				if !found {
					t.Fatalf("host entry %s missing from read grants %v", want, calls[0].grants)
				}
			}
		})
	}
}
