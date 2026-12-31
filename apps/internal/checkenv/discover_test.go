package checkenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// discoverMap is a mapReader that also implements the optional DirLister
// capability, derived from the file map's directory prefixes.
type discoverMap struct {
	*mapReader
	dirs []string
}

func (d *discoverMap) Dirs(_ context.Context, dir string, maxDepth int) ([]string, error) {
	if dir != "." && dir != "" {
		return nil, nil
	}
	var out []string
	for _, p := range d.dirs {
		if p != "." {
			out = append(out, p)
		}
	}
	return out, nil
}

func newDiscoverMap(files map[string]string, dirs ...string) *discoverMap {
	return &discoverMap{mapReader: &mapReader{files: files}, dirs: dirs}
}

func factsByDir(s Snapshot, tool string) map[string][]Fact {
	out := map[string][]Fact{}
	for _, f := range s.Facts {
		if f.Tool != tool {
			continue
		}
		dir := s.Entries[f.Origin.Entry].Dir
		out[dir] = append(out[dir], f)
	}
	return out
}

func wantFactForDir(t *testing.T, s Snapshot, dir, tool, constraint, file string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Tool == tool && f.Constraint == constraint && f.Origin.File == file && s.Entries[f.Origin.Entry].Dir == dir {
			if f.Kind != FactHard {
				t.Fatalf("fact %+v must be hard", f)
			}
			return
		}
	}
	t.Fatalf("missing fact %s=%s from %s in dir %q; got %+v (entries %+v)", tool, constraint, file, dir, s.Facts, s.Entries)
}

func noToolFact(t *testing.T, s Snapshot, tool string) {
	t.Helper()
	for _, f := range s.Facts {
		if f.Tool == tool {
			t.Fatalf("unexpected %s fact %+v", tool, f)
		}
	}
}

// The mamamate shape from the design snapshot: a root Node/pnpm declaration,
// a nested Gradle Java project, three independent Go modules, and nested
// package.json files without managed declarations. Discovery must report
// each declared family in its own directory with file provenance, keep the
// independent Go modules as separate facts (no cross-module conflict), and
// stay silent about package.json files that declare nothing.
func TestDiscoverMamamateShape(t *testing.T) {
	files := map[string]string{
		".node-version":            "26.13.0\n",
		"package.json":             `{"packageManager":"pnpm@10.34.10","scripts":{"test":"echo"}}`,
		"pnpm-lock.yaml":           "lockfileVersion: 9\n",
		"apps/server/build.gradle": mamaMateBuildGradle,
		"apps/server/gradlew":      "#!/bin/sh\n",
		"apps/server/gradle/wrapper/gradle-wrapper.properties": "distributionUrl=x\n",
		"apps/channel-gateway/go.mod":                          "module gateway\n\ngo 1.27.3\n",
		"apps/ai-agent/go.mod":                                 "module agent\n\ngo 1.23.0\n",
		"apps/wechat-gateway/go.mod":                           "module wx\n\ngo 1.23.0\n",
		"apps/web-admin-dashboard/package.json":                `{"name":"dashboard","dependencies":{"lodash":"4"}}`,
		"apps/mamamate-dsh-host/package.json":                  `{"name":"host","engines":{"node":">=24"}}`,
	}
	dirs := []string{
		"apps", "apps/server", "apps/server/gradle/wrapper",
		"apps/channel-gateway", "apps/ai-agent", "apps/wechat-gateway",
		"apps/web-admin-dashboard", "apps/mamamate-dsh-host",
		"node_modules", "node_modules/x", "apps/server/build",
	}
	r := newDiscoverMap(files, dirs...)
	s := DiscoverDeclarations(context.Background(), r)

	wantFactForDir(t, s, ".", "node", "26.13.0", ".node-version")
	wantFactForDir(t, s, ".", "pnpm", "10.34.10", "package.json")
	wantFactForDir(t, s, "apps/server", "jdk", "21", "apps/server/build.gradle")
	wantFactForDir(t, s, "apps/server", "python", "python3", "")
	wantFactForDir(t, s, "apps/channel-gateway", "go", "1.27.3", "apps/channel-gateway/go.mod")
	wantFactForDir(t, s, "apps/ai-agent", "go", "1.23.0", "apps/ai-agent/go.mod")
	wantFactForDir(t, s, "apps/wechat-gateway", "go", "1.23.0", "apps/wechat-gateway/go.mod")
	wantFactForDir(t, s, "apps/mamamate-dsh-host", "node", ">=24", "apps/mamamate-dsh-host/package.json")

	// Independent Go modules never conflict with each other.
	if len(s.Conflicts) != 0 {
		t.Fatalf("independent modules must not conflict: %+v", s.Conflicts)
	}
	// package.json without managed declarations contributes no entry/fact.
	for _, e := range s.Entries {
		if e.Dir == "apps/web-admin-dashboard" {
			t.Fatalf("silent package.json produced entry %+v", e)
		}
	}
	// Generated trees are never scanned.
	for _, e := range s.Entries {
		if strings.HasPrefix(e.Dir, "node_modules") || e.Dir == "apps/server/build" {
			t.Fatalf("scanned generated tree: %+v", e)
		}
	}
	// Every version fact carries a source file; the bare python3 line of a
	// Gradle Python task graph is the existing resolver's tool-only fact.
	for _, f := range s.Facts {
		if f.Origin.File == "" && f.Tool != "python" {
			t.Fatalf("fact without file origin: %+v", f)
		}
	}
}

// A repository with no managed declaration yields an empty snapshot: no
// facts, no unknowns, no entries.
func TestDiscoverNoDeclarationsIsQuiet(t *testing.T) {
	r := newDiscoverMap(map[string]string{
		"README.md":           "# repo\n",
		"package.json":        `{"name":"x"}`,
		"apps/web/index.html": "<html/>",
	}, "apps", "apps/web")
	s := DiscoverDeclarations(context.Background(), r)
	if len(s.Facts) != 0 || len(s.Unknowns) != 0 || len(s.Conflicts) != 0 || len(s.Entries) != 0 {
		t.Fatalf("expected empty snapshot, got %+v", s)
	}
}

// A version declaration whose value cannot be recognized is an explicit
// unknown with its source file, not a hard fact and not a silent default.
func TestDiscoverUnrecognizedVersionIsUnknown(t *testing.T) {
	files := map[string]string{
		"build.gradle": `java {
    toolchain {
        languageVersion = JavaLanguageVersion.of(javaVersion)
    }
}`,
		"go.mod":        "module m\n",
		".node-version": "lts-iron\n",
	}
	r := newDiscoverMap(files)
	s := DiscoverDeclarations(context.Background(), r)

	// Dynamic Gradle toolchain expression: unparsed unknown naming the file.
	found := false
	for _, u := range s.Unknowns {
		if u.Tool == "jdk" && u.Cause == UnknownUnparsed && u.Origin.File == "build.gradle" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected jdk unparsed unknown for dynamic toolchain, got %+v", s.Unknowns)
	}
	noToolFact(t, s, "jdk")

	// go.mod without a go directive: fact rule reports the file as unparsed.
	found = false
	for _, u := range s.Unknowns {
		if u.Tool == "go" && u.Cause == UnknownUnparsed && u.Origin.File == "go.mod" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected go unparsed unknown for directive-less go.mod, got %+v", s.Unknowns)
	}
	noToolFact(t, s, "go")

	// .node-version is a hard fact even when its value is not a version the
	// downstream can resolve: checkenv records the declared constraint and
	// lets the consumer report the unrecognized value with provenance.
	wantFactForDir(t, s, ".", "node", "lts-iron", ".node-version")
}

// The literal Gradle toolchain forms are now recognized by the shared
// parser and reported as hard JDK facts.
func TestDiscoverGradleToolchainLiteral(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
	}{
		{"of int", "java { toolchain { languageVersion = JavaLanguageVersion.of(21) } }", "21"},
		{"of string", "java {\n  toolchain {\n    languageVersion = JavaLanguageVersion.of(\"17\")\n  }\n}", "17"},
		{"toVersion", `sourceCompatibility = JavaVersion.toVersion("11")`, "11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDiscoverMap(map[string]string{"build.gradle": tc.src}, "sub")
			s := DiscoverDeclarations(context.Background(), r)
			wantFactForDir(t, s, ".", "jdk", tc.want, "build.gradle")
		})
	}
}

// A Gradle wrapper without a build file still declares the JDK family; with
// no version declaration at all the family is recorded as an unknown with
// cause missing naming the wrapper, never as a silent default and never as
// an unparsed error (the version was not stated, not unreadable).
func TestDiscoverWrapperWithoutVersionIsUnknown(t *testing.T) {
	r := newDiscoverMap(map[string]string{"gradlew": "#!/bin/sh\n"})
	s := DiscoverDeclarations(context.Background(), r)
	noToolFact(t, s, "jdk")
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownMissing && u.Tool == "jdk" && u.Origin.File == "gradlew" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected jdk missing unknown for versionless wrapper, got %+v", s.Unknowns)
	}
}

// Multiple declarations in the same directory that provably disagree are a
// conflict naming every source file; the facts keep their origins.
func TestDiscoverConflictNamesSources(t *testing.T) {
	files := map[string]string{
		"apps/server/build.gradle":  mamaMateBuildGradle, // jdk 21
		"apps/server/.java-version": "17\n",
	}
	r := newDiscoverMap(files, "apps", "apps/server")
	s := DiscoverDeclarations(context.Background(), r)
	if len(s.Conflicts) == 0 {
		t.Fatalf("expected jdk conflict, got none (facts %+v)", s.Facts)
	}
	if len(s.Conflicts) != 1 {
		t.Fatalf("expected exactly one jdk conflict, got %d: %+v", len(s.Conflicts), s.Conflicts)
	}
	c := s.Conflicts[0]
	if len(c.Facts) != 2 {
		t.Fatalf("conflict must carry both facts, got %+v", c.Facts)
	}
	filesSeen := map[string]bool{}
	for _, f := range c.Facts {
		filesSeen[f.Origin.File] = true
	}
	if !filesSeen["apps/server/.java-version"] {
		t.Fatalf("conflict missing .java-version source: %+v", c)
	}
	if !filesSeen["apps/server/build.gradle"] {
		t.Fatalf("conflict missing build.gradle source: %+v", c)
	}
	if !strings.Contains(c.Note, ".java-version") || !strings.Contains(c.Note, "build.gradle") {
		t.Fatalf("conflict note must name both files: %q", c.Note)
	}
}

// A root .java-version is inherited into the nested Gradle project by the
// resolver's nearest-ancestor rule, so the root's 17 and the project's 21
// cannot both hold: the conflict names both files and is not silently
// resolved by picking one directory.
func TestDiscoverInheritedRootJDKConflictsWithNestedGradle(t *testing.T) {
	files := map[string]string{
		".java-version":            "17\n",
		"apps/server/build.gradle": mamaMateBuildGradle, // jdk 21, python
	}
	r := newDiscoverMap(files, "apps", "apps/server")
	s := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, s, ".", "jdk", "17", ".java-version")
	wantFactForDir(t, s, "apps/server", "jdk", "21", "apps/server/build.gradle")
	if len(s.Conflicts) == 0 {
		t.Fatalf("inherited root JDK 17 vs project JDK 21 must be reported as a conflict; facts %+v", s.Facts)
	}
}

// Two independent Gradle subprojects declaring different JDKs stay separate
// facts, and the incompatible pair is reported as a conflict (one default
// PATH cannot carry both).
func TestDiscoverIndependentGradleProjectsDisagree(t *testing.T) {
	files := map[string]string{
		"apps/a/build.gradle": mamaMateBuildGradle, // jdk 21
		"apps/b/build.gradle": `java { sourceCompatibility = JavaVersion.toVersion("17") }`,
	}
	r := newDiscoverMap(files, "apps", "apps/a", "apps/b")
	s := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, s, "apps/a", "jdk", "21", "apps/a/build.gradle")
	wantFactForDir(t, s, "apps/b", "jdk", "17", "apps/b/build.gradle")
	found := false
	for _, c := range s.Conflicts {
		if strings.Contains(c.Note, "different directories") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected cross-directory jdk conflict, got %+v", s.Conflicts)
	}
}

// Two independent Gradle subprojects that declare the same JDK produce no
// conflict; two Go modules with different minimums keep Go's minimum-version
// semantics and do not conflict.
func TestDiscoverCompatibleDeclarationsNoConflict(t *testing.T) {
	files := map[string]string{
		"apps/a/build.gradle": mamaMateBuildGradle,
		"apps/b/build.gradle": `java { sourceCompatibility = JavaVersion.toVersion("21") }`,
		"a/go.mod":            "module a\ngo 1.23.0\n",
		"b/go.mod":            "module b\ngo 1.27.3\n",
	}
	r := newDiscoverMap(files, "apps", "apps/a", "apps/b", "a", "b")
	s := DiscoverDeclarations(context.Background(), r)
	if len(s.Conflicts) != 0 {
		t.Fatalf("compatible declarations must not conflict: %+v", s.Conflicts)
	}
	wantFactForDir(t, s, "a", "go", "1.23.0", "a/go.mod")
	wantFactForDir(t, s, "b", "go", "1.27.3", "b/go.mod")
}

// A bounded read that hits the cap or fails is classified as an unknown,
// never as a hard fact and never silent.
func TestDiscoverTruncatedAndErrorReads(t *testing.T) {
	r := newDiscoverMap(map[string]string{".node-version": "26.13.0\n"})
	r.truncated = map[string]bool{".node-version": true}
	s := DiscoverDeclarations(context.Background(), r)
	noToolFact(t, s, "node")
	if len(unknownsFor(s, UnknownTruncated)) == 0 && len(unknownsFor(s, UnknownError)) == 0 {
		t.Fatalf("expected truncated/error unknown, got %+v", s.Unknowns)
	}

	// An erroring reader never fails discovery; it yields no facts.
	s = DiscoverDeclarations(context.Background(), errReader{err: os.ErrPermission})
	if len(s.Facts) != 0 {
		t.Fatalf("error reader produced facts: %+v", s.Facts)
	}
}

// Discovery reads only files inside the root (path traversal refused by the
// shared reader) and never executes repository code: a build file with an
// Exec task is only text to discovery.
func TestDiscoverDoesNotExecuteRepositoryCode(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	script := "#!/bin/sh\ntouch " + marker + "\n"
	if err := os.WriteFile(filepath.Join(root, "gradlew"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "build.gradle"), []byte(`
tasks.register('evil', Exec) {
    commandLine 'sh', '-c', 'touch `+marker+`'
}
java { sourceCompatibility = JavaVersion.toVersion("21") }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := DiscoverDeclarations(context.Background(), NewWorktreeReader(root))
	wantFactForDir(t, s, ".", "jdk", "21", "build.gradle")
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("discovery executed repository code: %s exists", marker)
	}
}

// The worktree reader's Dirs capability finds nested declaration
// directories and refuses symlinked directories that escape the root.
func TestDiscoverWorktreeReaderNestedAndEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "go.mod"), []byte("module evil\ngo 1.20.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("apps/server/build.gradle", mamaMateBuildGradle)
	write("node_modules/foo/go.mod", "module dep\ngo 1.18.0\n")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	s := DiscoverDeclarations(context.Background(), NewWorktreeReader(root))
	wantFactForDir(t, s, "apps/server", "jdk", "21", "apps/server/build.gradle")
	wantFactForDir(t, s, "apps/server", "python", "python3", "")
	for _, f := range s.Facts {
		if f.Tool == "go" {
			t.Fatalf("escaped/skipped go.mod produced a fact: %+v", f)
		}
		if strings.Contains(f.Origin.File, "../") {
			t.Fatalf("fact escaped the root: %+v", f)
		}
	}
}

// Discovery is a pure re-derivation: the same Reader yields the same facts
// in the same order, and a changed declaration is observed on the next call.
func TestDiscoverRederivesPerCall(t *testing.T) {
	files := map[string]string{"go.mod": "module m\ngo 1.23.0\n"}
	r := newDiscoverMap(files)
	first := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, first, ".", "go", "1.23.0", "go.mod")
	files["go.mod"] = "module m\ngo 1.27.3\n"
	second := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, second, ".", "go", "1.27.3", "go.mod")
}

// A Reader without the optional DirLister still works for the root.
func TestDiscoverReaderWithoutDirLister(t *testing.T) {
	r := &mapReader{files: map[string]string{".python-version": "3.12.4\n"}}
	s := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, s, ".", "python", "3.12.4", ".python-version")
}

// package.json packageManager for a manager other than pnpm is not a managed
// declaration and must not produce a pnpm fact.
func TestDiscoverOtherPackageManagerIgnored(t *testing.T) {
	r := newDiscoverMap(map[string]string{
		"package.json": `{"packageManager":"yarn@4.1.0"}`,
	})
	s := DiscoverDeclarations(context.Background(), r)
	noToolFact(t, s, "pnpm")
	if len(s.Entries) != 0 {
		t.Fatalf("unmanaged packageManager produced entries: %+v", s.Entries)
	}
}

// A Gradle project with no JDK version declaration at all is an unknown with
// cause missing: the JDK is needed, no version is suggested. An explicit but
// unrecognized version expression is cause unparsed instead: the version is
// not silently defaulted.
func TestDiscoverVersionlessGradleIsMissingNotNull(t *testing.T) {
	files := map[string]string{
		"apps/server/build.gradle": `plugins { id 'java' }`,
	}
	r := newDiscoverMap(files, "apps", "apps/server")
	s := DiscoverDeclarations(context.Background(), r)
	noToolFact(t, s, "jdk")
	var missing, unparsed int
	for _, u := range s.Unknowns {
		switch u.Cause {
		case UnknownMissing:
			if u.Tool == "jdk" {
				missing++
			}
		case UnknownUnparsed:
			unparsed++
		}
	}
	if missing == 0 || unparsed != 0 {
		t.Fatalf("want jdk missing unknown only, got %+v", s.Unknowns)
	}
}

// Snapshot helpers keep working on a discovery snapshot: StepFacts groups by
// directory entry, InvokedFamilies reports the entry's proven families.
func TestDiscoverSnapshotHelpers(t *testing.T) {
	r := newDiscoverMap(map[string]string{
		".node-version": "26.13.0\n",
		"apps/x/go.mod": "module x\n\ngo 1.24.0\n",
	}, "apps", "apps/x")
	s := DiscoverDeclarations(context.Background(), r)
	if len(s.Facts) != 2 {
		t.Fatalf("want 2 facts, got %+v", s.Facts)
	}
	if got := s.StepFacts(s.Facts[0].Origin.Entry); len(got) == 0 || got[0].Kind != FactHard {
		t.Fatalf("StepFacts broken: %+v", got)
	}
	if got := s.InvokedFamilies(s.Facts[0].Origin.Entry); len(got) == 0 {
		t.Fatalf("InvokedFamilies broken for %+v", s.Facts[0])
	}
}
