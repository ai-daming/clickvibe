package team

// Member sandbox toolchain acceptance tests for issue #1164, driven through
// the real product entry: (*toolSession).run — the same start path
// execution composes sandboxCommandReadOnly from — with a locally
// controlled shell subprocess standing in for the model CLI. The real
// product startup, the real member environment and the real sandbox
// boundary are all exercised; only the model itself is a fixture, because
// the real model needs the model network.
//
// Evidence layers (stated per test):
//   - REAL ENTRY. Every member launch below goes through
//     newSession(...).run: the production per-member startup that calls
//     assembleMemberToolchains on the member worktree, folds the additions
//     into the launch environment, and hands the selections to the launch
//     boundary as explicit read grants (withToolReadGrants inside run).
//     No substitute entry (toolchainEnv, preparePlanToolchain, a
//     hand-constructed sandboxCommand) is driven: those unit seams stay
//     covered by toolentry's own tests.
//   - Real Acquire: every JDK acquisition drives the production
//     provisionAcquire seam delegating to provision.Acquire itself; the
//     releases are pre-published fixture JDKs (controlled supply fixture:
//     real shell executables). A re-download attempt fails these tests:
//     the pre-published release makes real Acquire refuse to overwrite.
//   - SHELL FIXTURE SCOPE. The fixture JDK validates assembly (PATH/
//     JAVA_HOME additions, argv preservation, supply reuse) and the
//     diagnostics flow. Real JDK compile evidence must come from the
//     official binaries; this fixture never claims it.
//   - ISOLATION. The real sandbox isolation assertions (a release-internal
//     sentinel is readable from inside the authorized launch while a write
//     to the same path fails and the parent reads it back unchanged) live
//     in member_sandbox_toolchain_1164_accept_test.go and run by default:
//     no gate, no direct-exec fallback — on a host that denies the
//     boundary they fail with the recorded cause (the project's existing
//     boundary premise).

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// stagingPrefix mirrors provision's staging prefix: reuse must leave none.
const test1164StagingPrefix = ".staging-"

// countAcquire wraps the production supply seam with a counter while
// delegating to the real provision.Acquire: every launch prepares through
// the genuine cache-first supply path, and the counter proves how many
// task launches asked for a release.
func countAcquire(t *testing.T) *int {
	t.Helper()
	calls := 0
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		calls++
		return provision.Acquire(ctx, layout, spec)
	}
	t.Cleanup(func() { provisionAcquire = saved })
	return &calls
}

// publishFixtureJDK writes a fixture JDK release (bin/java, bin/javac,
// manifest) for the exact version. java handles `-version` and prints the
// file given as its first argument; javac only stamps an execution marker
// (the supply path validates a complete JDK: java and javac). SCOPE: the
// fixture validates assembly and diagnostics only — it is not compile
// evidence, which must come from the official binaries.
func publishFixtureJDK(t *testing.T, root, version string) string {
	t.Helper()
	spec := toolenv.Spec{Tool: toolenv.JDK, Version: version}
	dir := toolenv.HostDir(root, spec)
	bin := toolenv.BinDir(dir)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	java := "#!/bin/sh\n" +
		`if [ "$1" = "-version" ]; then echo 'openjdk version "` + version + `"'; exit 0; fi` + "\n" +
		`if [ -f "$1" ]; then cat "$1"; exit 0; fi` + "\n" +
		"echo \"fixture java unexpected args: $*\" >&2; exit 1\n"
	javac := "#!/bin/sh\n" +
		`if [ "$1" = "-version" ]; then echo 'javac ` + version + `'; exit 0; fi` + "\n" +
		"echo \"fixture javac is not a compiler: $*\" >&2; exit 1\n"
	for name, body := range map[string]string{"java": java, "javac": javac} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.JDK, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// gradleDeclModule is a Gradle build file whose only Java version pin is a
// literal toolchain declaration: exactly the shape of issue #1164.
const gradleDeclModule = "plugins { id 'java' }\n" +
	"java { toolchain { languageVersion = JavaLanguageVersion.of(21) } }\n" +
	"tasks.processResources { doLast { } }\n"

// writeGitOnlyChecksWorktree lays out a repository whose project.checks
// are `git diff --check` only (no build command anywhere) and whose JDK
// requirement lives solely in declaration files: a nested Gradle module
// with a toolchain pin and a wrapper, plus a second module with a bare
// wrapper and no version at all (an explicit unknown, never a silent
// default). checkenv sees only these files — project.checks never enters
// declaration derivation.
func writeGitOnlyChecksWorktree(t *testing.T, root string) string {
	t.Helper()
	mod := filepath.Join(root, "apps", "server")
	if err := os.MkdirAll(filepath.Join(mod, "gradle", "wrapper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "apps", "cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "apps", "cli", "gradlew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"apps/server/build.gradle":                             gradleDeclModule,
		"apps/server/gradlew":                                  "#!/bin/sh\n",
		"apps/server/gradle/wrapper/gradle-wrapper.properties": "distributionUrl=gradle\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return mod
}

// cv1164Team builds a team with a worker and a reviewer on the controlled
// managed cache, the same shape a Runner run gives a team.
func cv1164Team(t *testing.T, cachePath string) (*team, *memSink) {
	t.Helper()
	clearToolchainTestEnv(t)
	sink := &memSink{}
	sink.artifactRoot = t.TempDir()
	tm := &team{
		sink:      sink,
		dir:       filepath.Join(t.TempDir(), "claim"),
		cachePath: cachePath,
		session:   "sess",
		members: map[string]*member{
			"w1":  {id: "w1", role: "worker"},
			"rev": {id: "rev", role: "reviewer"},
		},
		inbox: map[string][]msg{},
	}
	return tm, sink
}

// cv1164ModelCLI writes the locally controlled model CLI stand-in: a shell
// script that appends its report (given as shell lines) into the member's
// own CV_ARTIFACT_DIR — a directory the real launch boundary grants
// writable — then prints a stream-json result line and exits 0. The model
// network is never touched; the product startup, environment composition
// and sandbox boundary around it are real.
func cv1164ModelCLI(t *testing.T, reportLines string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		`report="$CV_ARTIFACT_DIR/cv1164-$1.txt"` + "\n" +
		"{\n" + reportLines + "\n} > \"$report\" 2>&1\n" +
		`echo '{"type":"result","is_error":false,"result":"cv1164 ok"}'` + "\n" +
		"exit 0\n"
	path := filepath.Join(dir, "cv1164-model-cli")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// cv1164Run drives the real member launch entry exactly as production
// does: newSession(...).run with the fixture CLI, the member's worktree as
// the task directory, and an empty input. The label argument doubles as
// argv-preservation evidence.
func cv1164Run(t *testing.T, tm *team, id, bin, wt string) error {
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

// cv1164Report reads the report one member's fixture CLI wrote inside the
// sandboxed launch.
func cv1164Report(t *testing.T, tm *team, id string) string {
	t.Helper()
	path := filepath.Join(tm.dir, "artifacts", id, "cv1164-"+id+".txt")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("fixture CLI report for %s: %v", id, err)
	}
	return string(b)
}

// cv1164Notes collects the note events one team recorded.
func cv1164Notes(sink *memSink) []string {
	var notes []string
	for _, e := range sink.events {
		if e.Kind == "note" {
			notes = append(notes, e.Text)
		}
	}
	return notes
}

// Test1164GitOnlyChecksWorktreeDeclaresNestedGradleJDK proves the
// declaration source of the member-launch assembly: with project.checks
// carrying no build command, DiscoverDeclarations still derives a hard
// JDK 21 fact from the nested Gradle toolchain pin, and a Gradle project
// without any pin stays an explicit unknown (never a silent default).
func Test1164GitOnlyChecksWorktreeDeclaresNestedGradleJDK(t *testing.T) {
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)

	s := checkenv.DiscoverDeclarations(context.Background(), newWorktreeReader(wt))
	var sawHard bool
	for _, f := range s.Facts {
		if f.Tool == "jdk" && f.Kind == checkenv.FactHard && f.Constraint == "21" && s.Entries[f.Origin.Entry].Dir == "apps/server" {
			sawHard = true
		}
	}
	var sawWrapperUnknown bool
	for _, u := range s.Unknowns {
		if u.Tool == "jdk" && u.Cause == checkenv.UnknownMissing && u.Origin.File == filepath.Join("apps", "cli", "gradlew") {
			sawWrapperUnknown = true
		}
	}
	if !sawHard {
		t.Fatalf("nested Gradle toolchain pin must declare a hard JDK 21 fact, got %+v", s)
	}
	if !sawWrapperUnknown {
		t.Fatalf("the wrapper without its own version must stay an explicit unknown, got %+v", s)
	}
}

// Test1164MemberLaunchAssemblesDeclaredJDKAcrossWorkerAndReviewer drives
// the real entry for two members — Worker then Reviewer — in the
// git-only-checks repository with no system JDK: each launch gets PATH led
// by the managed release bin and JAVA_HOME naming the release (observed
// from inside the sandboxed launch, not hand-fed by the test), the release
// java answers through the launch PATH, the shared release is reused
// without re-downloading, and the sandbox environment facts (Docker) are
// stated once per launch as notes.
func Test1164MemberLaunchAssemblesDeclaredJDKAcrossWorkerAndReviewer(t *testing.T) {
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(canonicalFixtureDir(t), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)
	tm, sink := cv1164Team(t, cachePath)

	bin := cv1164ModelCLI(t,
		`echo "path0=${PATH%%:*}"`+"\n"+
			`echo "java_home=$JAVA_HOME"`+"\n"+
			"echo \"java=$(java -version 2>&1)\"\n")
	for _, id := range []string{"w1", "rev"} {
		if err := cv1164Run(t, tm, id, bin, wt); err != nil {
			t.Fatalf("member %s real launch through the declared toolchain: %v", id, err)
		}
		report := cv1164Report(t, tm, id)
		wantBin := toolenv.BinDir(releaseDir)
		if !strings.HasPrefix(fieldValue(report, "path0"), wantBin) {
			t.Fatalf("member %s launch PATH must lead with the release bin %s, report:\n%s", id, wantBin, report)
		}
		if filepath.Clean(fieldValue(report, "java_home")) != filepath.Clean(releaseDir) {
			t.Fatalf("member %s launch JAVA_HOME must name the release %s, report:\n%s", id, releaseDir, report)
		}
		if !strings.Contains(fieldValue(report, "java"), "21.0.5") {
			t.Fatalf("member %s release java must answer through the launch PATH, report:\n%s", id, report)
		}
	}

	// Two task launches asked the supply entry exactly twice and were both
	// served from the pre-published cache: any re-download is refused by
	// the real Acquire overwrite guard and fails the run.
	if *calls != 2 {
		t.Fatalf("supply entry calls = %d, want 2 (worker + reviewer)", *calls)
	}
	parent := filepath.Dir(releaseDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	var releaseEntries []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		if strings.HasPrefix(e.Name(), test1164StagingPrefix) {
			t.Fatalf("reuse must leave no staging directory, found %s", e.Name())
		}
		releaseEntries = append(releaseEntries, e.Name())
	}
	if len(releaseEntries) != 1 || releaseEntries[0] != "21.0.5" {
		t.Fatalf("reuse must serve the single published release, found %+v", releaseEntries)
	}

	// The sandbox environment facts (Docker daemon never mounted) are
	// stated as notes on both launches.
	notes := cv1164Notes(sink)
	for _, id := range []string{"w1", "rev"} {
		var stated bool
		for _, n := range notes {
			if strings.Contains(n, "sandbox environment fact") && strings.Contains(n, "Docker") {
				stated = true
			}
		}
		if !stated {
			t.Fatalf("member %s launch must state the Docker sandbox environment fact, notes: %+v", id, notes)
		}
	}
}

// Test1164ConflictingDeclarationsNoteWithoutBlockingMemberLaunch proves
// through the real entry that a provably conflicting JDK declaration is a
// bounded note naming every source file, with that family's assembly
// skipped while the member launch itself continues normally.
func Test1164ConflictingDeclarationsNoteWithoutBlockingMemberLaunch(t *testing.T) {
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, ".java-version"), []byte("17\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "build.gradle"), []byte("sourceCompatibility = 21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	ensureToolsLayout(t, cachePath)
	tm, sink := cv1164Team(t, cachePath)

	bin := cv1164ModelCLI(t, `echo "marker=ran-unrelated"`+"\n")
	if err := cv1164Run(t, tm, "w1", bin, wt); err != nil {
		t.Fatalf("member launch must continue despite the conflicting declaration: %v", err)
	}
	if got := fieldValue(cv1164Report(t, tm, "w1"), "marker"); got != "ran-unrelated" {
		t.Fatalf("the unrelated CLI must have run inside the launch, report missing")
	}
	var conflict bool
	for _, n := range cv1164Notes(sink) {
		if strings.Contains(n, "conflicting declared constraints") &&
			strings.Contains(n, ".java-version") && strings.Contains(n, "build.gradle") &&
			strings.Contains(n, "assembly skipped") {
			conflict = true
		}
	}
	if !conflict {
		t.Fatalf("the conflict note must name every source file and the skip, notes: %+v", cv1164Notes(sink))
	}
}

// Test1164ProvisionFailureNotesBoundedAndLaunchContinues proves through
// the real entry that an unresolvable supply request surfaces as one
// bounded, redacted note naming the tool, leaves the managed cache without
// a release directory, and never blocks the member launch.
func Test1164ProvisionFailureNotesBoundedAndLaunchContinues(t *testing.T) {
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, ".java-version"), []byte("99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, &boundedError{tool: string(spec.Tool), version: spec.Version}
	})
	tm, sink := cv1164Team(t, cachePath)

	bin := cv1164ModelCLI(t, `echo "marker=still-running"`+"\n")
	if err := cv1164Run(t, tm, "w1", bin, wt); err != nil {
		t.Fatalf("the member must keep launching after a supply failure: %v", err)
	}
	if got := fieldValue(cv1164Report(t, tm, "w1"), "marker"); got != "still-running" {
		t.Fatalf("the fixture CLI must have run inside the launch despite the supply failure")
	}
	var noted bool
	for _, n := range cv1164Notes(sink) {
		if strings.Contains(n, "official source lists no release for jdk") && strings.Contains(n, "assembly skipped") {
			noted = true
		}
		const maxNote = 600
		if len(n) > maxNote {
			t.Fatalf("diagnostic note must stay bounded (%d chars), got %d: %s", maxNote, len(n), n)
		}
	}
	if !noted {
		t.Fatalf("the supply failure must surface as a bounded note naming the tool, notes: %+v", cv1164Notes(sink))
	}
	if entries, err := os.ReadDir(filepath.Join(root, "jdk")); err == nil && len(entries) != 0 {
		t.Fatalf("a failed supply must leave no release directory, found %+v", entries)
	}
}

type boundedError struct{ tool, version string }

func (e *boundedError) Error() string {
	return "official source lists no release for " + e.tool + " " + e.version
}

// fieldValue reads `key=value` line from a fixture report.
func fieldValue(report, key string) string {
	for _, line := range strings.Split(report, "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return v
		}
	}
	return ""
}
