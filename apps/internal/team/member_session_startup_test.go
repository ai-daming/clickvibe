//go:build darwin || linux

package team

// Member session startup tests for issue #1222, driven through the real
// product entry: (*toolSession).run — the same start path execution
// composes sandboxCommandReadOnly from — with a locally controlled shell
// subprocess standing in for the model CLI. The real product startup, the
// real member environment and the real sandbox boundary are all exercised;
// only the model itself is a fixture, because the real model needs the
// model network.
//
// Member startup no longer discovers repository declarations or assembles
// managed tool families (#1222): every role launches through the same
// startup on the trusted toolchain PATH composed once from the run's
// frozen development-tool directory snapshot (#1220), on the project
// managed HOME (#1216), with cv_exec reloading the live snapshot per
// command, and startup states the fixed sandbox environment facts (the
// Docker boundary) as bounded notes.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cvSessionTeam builds a team with a worker, a reviewer and a custom
// specialist member on the same frozen development-tool directory
// snapshot, the same shape a Runner run gives a team.
func cvSessionTeam(t *testing.T, dirs []string) (*team, *memSink) {
	t.Helper()
	clearToolchainTestEnv(t)
	sink := &memSink{}
	sink.artifactRoot = t.TempDir()
	tm := &team{
		sink:    sink,
		dir:     filepath.Join(t.TempDir(), "claim"),
		session: "sess",
		members: map[string]*member{
			"w1":  {id: "w1", role: "worker"},
			"rev": {id: "rev", role: "reviewer"},
			"pi":  {id: "pi", role: "specialist"},
		},
		inbox: map[string][]msg{},
	}
	tm.job.ToolchainDirs = &p.ToolchainDirs{Revision: 3, Dirs: dirs}
	return tm, sink
}

// cvSessionModelCLI writes the locally controlled model CLI stand-in: a
// shell script that appends its report (given as shell lines) into the
// member's own CV_ARTIFACT_DIR — a directory the real launch boundary
// grants writable — then prints a stream-json result line and exits 0.
// The model network is never touched; the product startup, environment
// composition and sandbox boundary around it are real.
func cvSessionModelCLI(t *testing.T, reportLines string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		`report="$CV_ARTIFACT_DIR/cvsession-$1.txt"` + "\n" +
		"{\n" + reportLines + "\n} > \"$report\" 2>&1\n" +
		`echo '{"type":"result","is_error":false,"result":"cvsession ok"}'` + "\n" +
		"exit 0\n"
	path := filepath.Join(dir, "cvsession-model-cli")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// cvSessionRun drives the real member launch entry exactly as production
// does: newSession(...).run with the fixture CLI, the member's worktree as
// the task directory, and an empty input. The label argument doubles as
// argv-preservation evidence.
func cvSessionRun(t *testing.T, tm *team, id, bin, wt string) error {
	t.Helper()
	m := tm.members[id]
	if m == nil {
		t.Fatalf("no member %s", id)
	}
	m.wt = wt
	m.argv = []string{bin, id}
	_, _, err := newSession(t.Context(), tm, m, false).run(m.argv, wt, "", launchSwitch{})
	return err
}

// cvSessionReport reads the report one member's fixture CLI wrote inside
// the sandboxed launch.
func cvSessionReport(t *testing.T, tm *team, id string) string {
	t.Helper()
	path := filepath.Join(tm.dir, "artifacts", id, "cvsession-"+id+".txt")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("fixture CLI report for %s: %v", id, err)
	}
	return string(b)
}

// cvSessionNotes collects the note events one team recorded.
func cvSessionNotes(sink *memSink) []string {
	var notes []string
	for _, e := range sink.events {
		if e.Kind == "note" {
			notes = append(notes, e.Text)
		}
	}
	return notes
}

// TestMemberSessionStartupTrustedPathStatesSandboxFacts drives the real
// entry for a worker, a reviewer and a custom specialist — the shared
// startup every role launches through, regardless of id or role. With the
// run's frozen development-tool directories configured and no declaration
// discovery or family assembly anymore, each launch:
//
//  1. runs on the trusted toolchain PATH: the configured directory leads
//     PATH inside the sandboxed launch, observed from the launch itself,
//     not hand-fed by the test;
//  2. invents no managed tool additions: JAVA_HOME stays unset (the
//     project's own trusted environment and build commands decide);
//  3. states the fixed sandbox environment facts (the Docker boundary)
//     exactly once as bounded notes.
func TestMemberSessionStartupTrustedPathStatesSandboxFacts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tools")
	nodeBin := filepath.Join(dir, "node")
	writeRealScript(t, nodeBin, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; fi\n")
	// The launch PATH carries the resolved directory: macOS presents the
	// temp root through /private/var, so every assertion compares resolved.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	} else {
		t.Fatalf("resolve fixture dir: %v", err)
	}
	nodeBin = filepath.Join(dir, "node")
	tm, sink := cvSessionTeam(t, []string{dir})
	// The ambient PATH is a distinguished empty directory: a PATH hit could
	// never supply node here, so the leading trusted directory is the only
	// source the report can show.
	t.Setenv("PATH", emptyHostPath(t))

	bin := cvSessionModelCLI(t,
		`echo "path0=${PATH%%:*}"`+"\n"+
			`if [ -n "${JAVA_HOME:-}" ]; then echo "java_home=$JAVA_HOME"; else echo java_home=unset; fi`+"\n"+
			`echo "node=$(command -v node)"`+"\n")
	for _, id := range []string{"w1", "rev", "pi"} {
		wt := t.TempDir()
		if err := cvSessionRun(t, tm, id, bin, wt); err != nil {
			t.Fatalf("member %s real launch: %v; notes: %v", id, err, cvSessionNotes(sink))
		}
		report := cvSessionReport(t, tm, id)
		if fieldValue := reportValue(report, "path0"); fieldValue != dir {
			t.Fatalf("member %s launch PATH must lead with the trusted directory %s, report:\n%s", id, dir, report)
		}
		if fieldValue := reportValue(report, "java_home"); fieldValue != "unset" {
			t.Fatalf("member %s launch must invent no managed JAVA_HOME, got %q, report:\n%s", id, fieldValue, report)
		}
		if fieldValue := reportValue(report, "node"); fieldValue != nodeBin {
			t.Fatalf("member %s must resolve node on the trusted PATH to %s, got %q, report:\n%s", id, nodeBin, fieldValue, report)
		}
	}

	// The sandbox environment facts (Docker daemon never mounted) are
	// stated as notes: exactly one fact note per launch — three members,
	// three notes — and no per-family assembly diagnostics beside them.
	notes := cvSessionNotes(sink)
	factNotes := 0
	for _, n := range notes {
		if strings.Contains(n, "sandbox environment fact") && strings.Contains(n, "Docker") {
			factNotes++
		}
	}
	if factNotes != 3 {
		t.Fatalf("three member launches must state the Docker sandbox environment fact exactly once each, got %d fact notes: %+v", factNotes, notes)
	}
}

// reportValue reads one `key=value` line from a fixture report.
func reportValue(report, key string) string {
	for _, line := range strings.Split(report, "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
