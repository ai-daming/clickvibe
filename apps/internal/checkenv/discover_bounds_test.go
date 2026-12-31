package checkenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// countingReader counts every Read call so a test can prove the work budget
// is applied while traversing rather than after listing everything. It also
// implements the optional directory lister like the worktree reader.
type countingReader struct {
	files map[string]string
	dirs  []string
	reads int
	// readeOrder records every path read, in order.
	readOrder []string
}

func (r *countingReader) Read(_ context.Context, p string) (File, error) {
	r.reads++
	r.readOrder = append(r.readOrder, p)
	src, ok := r.files[p]
	if !ok {
		return File{}, ErrNotFound
	}
	return File{Data: []byte(src), Complete: true}, nil
}

func (r *countingReader) Dirs(_ context.Context, dir string, maxDepth int) ([]string, error) {
	if dir != "." && dir != "" {
		return nil, nil
	}
	return append([]string(nil), r.dirs...), nil
}

// A workspace with more directories than the discovery budget only enters
// maxDiscoverDirs directories, and the unread remainder is recorded as one
// bounded unknown naming the first directory not entered instead of being
// silently dropped.
func TestDiscoverDirectoryBudgetIsBoundedAndVisible(t *testing.T) {
	files := map[string]string{}
	dirs := []string{}
	for i := 0; i < maxDiscoverDirs+40; i++ {
		name := "pkg" + pad4(i)
		dirs = append(dirs, name)
		files[name+"/go.mod"] = "module m" + pad4(i) + "\n\ngo 1.23.0\n"
	}
	r := &countingReader{files: files, dirs: dirs}
	s := DiscoverDeclarations(context.Background(), r)
	if len(s.Entries) > maxDiscoverDirs {
		t.Fatalf("entered %d entries, budget %d", len(s.Entries), maxDiscoverDirs)
	}
	if len(s.Entries) == 0 {
		t.Fatalf("expected some entries")
	}
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownTruncated && u.Tool == "" && u.Origin.Entry == -1 && strings.HasPrefix(u.Origin.File, "pkg") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a bounded budget unknown naming the unentered directory, got %+v", s.Unknowns)
	}
	// The walk stops reading once the budget is spent; it does not read every
	// package's go.mod it listed.
	limit := (maxDiscoverDirs + 1) * (len(declareCandidates) + 2)
	if r.reads > limit {
		t.Fatalf("read %d files, expected bounded work (<= %d)", r.reads, limit)
	}
	if len(s.Facts) > maxDiscoverDirs {
		t.Fatalf("facts %d exceed directory budget %d", len(s.Facts), maxDiscoverDirs)
	}
}

func pad4(i int) string {
	const digits = "0123456789"
	if i == 0 {
		return "0000"
	}
	out := ""
	for i > 0 {
		out = string(digits[i%10]) + out
		i /= 10
	}
	for len(out) < 3 {
		out = "0" + out
	}
	return out
}

// A truncated read in a directory that declares several families never lands
// on an unrelated family's entry: the unknown names the family it belongs
// to and its entry, or stays entryless when no entry of that family exists.
func TestDiscoverUnknownToolAndEntryOwnership(t *testing.T) {
	// build.gradle is truncated in a directory that also declares a go.mod.
	// The limit belongs to the JDK family of the java entry, never to the go
	// entry.
	r := newDiscoverMap(map[string]string{
		"apps/x/go.mod":              "module x\n\ngo 1.23.0\n",
		"apps/x/build.gradle":        "java { sourceCompatibility = \"21\" }",
		"apps/x/.python-version":     "3.12.4\n",
		"apps/x/.node-version":       "26.13.0\n",
		"apps/x/gradlew":             "#!/bin/sh\n",
		"apps/x/pkg/go.mod":          "module p\n\ngo 1.23.0\n",
		"apps/only/go.mod":           "module only\n\ngo 1.23.0\n",
		"apps/only/build.gradle":     "java { sourceCompatibility = \"21\" }",
		"apps/only2/.python-version": "3.12.4\n",
		"apps/only2/go.mod":          "module only2\n\ngo 1.23.0\n",
		"apps/only2/.java-version":   "17\n",
	}, "apps", "apps/x", "apps/x/pkg", "apps/only", "apps/only2")
	r.truncated = map[string]bool{"apps/x/build.gradle": true}
	s := DiscoverDeclarations(context.Background(), r)

	// Locate the jdk entry of apps/x and the go entry of apps/x.
	var jdkEntry, goEntry = -1, -1
	for i, e := range s.Entries {
		if e.Dir != "apps/x" {
			continue
		}
		switch toolOfFamily(e.Argv) {
		case "jdk":
			jdkEntry = i
		case "go":
			goEntry = i
		}
	}
	if jdkEntry < 0 || goEntry < 0 {
		t.Fatalf("expected jdk and go entries for apps/x, got %+v", s.Entries)
	}
	found := false
	for _, u := range s.Unknowns {
		if u.Origin.File != "apps/x/build.gradle" {
			continue
		}
		found = true
		if u.Cause != UnknownTruncated {
			t.Fatalf("build.gradle truncation cause: %+v", u)
		}
		if u.Origin.Entry == goEntry {
			t.Fatalf("jdk truncated unknown attached to the go entry: %+v", u)
		}
		if u.Tool != "jdk" {
			t.Fatalf("truncated jdk declaration must name tool jdk, got %+v", u)
		}
		if u.Origin.Entry != jdkEntry {
			t.Fatalf("truncated build.gradle unknown must point at the jdk entry %d, got %+v", jdkEntry, u)
		}
	}
	if !found {
		t.Fatalf("expected a truncated unknown for apps/x/build.gradle, got %+v", s.Unknowns)
	}
}

// A dynamic version expression beside a literal pin is still an unknown: the
// literal pin stays, but discovery never silently settles the disagreement.
func TestDiscoverDynamicBesideLiteralIsStillUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, src string
	}{
		{"variable beside literal", `java {
    sourceCompatibility = JavaVersion.toVersion("17")
    targetCompatibility = JavaVersion.toVersion(rootProject.ext.javaVersion)
}`},
		{"jvmToolchain dynamic beside literal", `java {
    sourceCompatibility = "21"
}
kotlin {
    jvmToolchain(javaVersion)
}`},
		{"languageVersion dynamic beside literal", `java {
    sourceCompatibility = "17"
    toolchain {
        languageVersion = JavaLanguageVersion.of(javaVersion)
    }
}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDiscoverMap(map[string]string{"build.gradle": tc.src})
			s := DiscoverDeclarations(context.Background(), r)
			found := false
			for _, u := range s.Unknowns {
				if u.Tool == "jdk" && u.Cause == UnknownUnparsed && u.Origin.File == "build.gradle" {
					found = true
				}
			}
			if !found {
				t.Fatalf("dynamic Fix beside literal must stay an unparsed unknown: %+v", s.Unknowns)
			}
			if len(s.Facts) == 0 {
				t.Fatalf("the literal pin must still be a hard fact: %+v", s.Facts)
			}
		})
	}
}

// The Gradle Kotlin DSL build file and the jvmToolchain(N) shortcut are
// recognized through the same literal parser, in a real worktree.
func TestDiscoverGradleKtsAndJvmToolchainInWorktree(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("apps/a/build.gradle.kts", `plugins { java }
java {
    toolchain {
        languageVersion.set(JavaLanguageVersion.of(21))
    }
}
`)
	write("apps/b/build.gradle", `plugins { id 'java' }
java {
    sourceCompatibility = JavaVersion.toVersion("17")
}
kotlin { jvmToolchain(17) }
`)
	write("apps/c/build.gradle.kts", `plugins { kotlin("jvm") version "2.1.0" }
kotlin {
    jvmToolchain(11)
}
`)
	write("gradlew", "#!/bin/sh\n")
	write("gradle/wrapper/gradle-wrapper.properties", "distributionUrl=x\n")

	s := DiscoverDeclarations(context.Background(), NewWorktreeReader(root))
	for _, want := range []struct{ dir, constraint, file string }{
		{"apps/a", "21", "apps/a/build.gradle.kts"},
		{"apps/b", "17", "apps/b/build.gradle"},
		{"apps/c", "11", "apps/c/build.gradle.kts"},
	} {
		wantFactForDir(t, s, want.dir, "jdk", want.constraint, want.file)
	}
	for _, u := range s.Unknowns {
		if u.Cause == UnknownMissing && (u.Origin.File == "apps/a/build.gradle.kts" || u.Origin.File == "apps/b/build.gradle" || u.Origin.File == "apps/c/build.gradle.kts" || strings.HasPrefix(u.Origin.File, "apps/")) {
			t.Fatalf("literal Kotlin DSL/toolchain pins must not be reported missing: %+v", u)
		}
	}
	// The root gradlew with no declaration anywhere is a genuine missing
	// version and stays reported.
	miss := false
	for _, u := range s.Unknowns {
		if u.Tool == "jdk" && u.Cause == UnknownMissing && u.Origin.File == "gradlew" {
			miss = true
		}
	}
	if !miss {
		t.Fatalf("root gradlew without a version declaration must stay a missing unknown: %+v", s.Unknowns)
	}
}

// A Gradle Kotlin DSL file with a dynamic toolchain stays unknown, and a
// versionless Kotlin DSL file is a missing version.
func TestDiscoverGradleKtsDynamicAndMissing(t *testing.T) {
	r := newDiscoverMap(map[string]string{
		"apps/dyn/build.gradle.kts": `kotlin {
    jvmToolchain(JavaVersion.current().majorVersion.toInt())
}
`,
		"apps/none/build.gradle.kts": "plugins { java }\n",
	}, "apps", "apps/dyn", "apps/none")
	s := DiscoverDeclarations(context.Background(), r)
	foundDyn := false
	for _, u := range s.Unknowns {
		if u.Tool == "jdk" && u.Cause == UnknownUnparsed && u.Origin.File == "apps/dyn/build.gradle.kts" {
			foundDyn = true
		}
	}
	if !foundDyn {
		t.Fatalf("dynamic Kotlin DSL toolchain must be an unparsed unknown: %+v", s.Unknowns)
	}
	foundMissing := false
	for _, u := range s.Unknowns {
		if u.Tool == "jdk" && u.Cause == UnknownMissing && u.Origin.File == "apps/none/build.gradle.kts" {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("versionless Kotlin DSL build must be a missing unknown: %+v", s.Unknowns)
	}
}

// The worktree walk itself is bounded and context-aware: a cancelled context
// stops it at once, generated trees are never descended into, an in-repo
// symlink to an ancestor is visited once (not looped or duplicated), and a
// directory budget stops the walk instead of the walk listing everything.
func TestWorktreeDirsBoundedCtxAndSymlinkDedupe(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module root\n\ngo 1.23.0\n")
	write("apps/server/go.mod", "module server\n\ngo 1.23.0\n")
	write("node_modules/evil/go.mod", "module evil\n\ngo 1.18.0\n")
	write("vendor/lib/go.mod", "module vendored\n\ngo 1.18.0\n")
	write("apps/server/build/gen/go.mod", "module gen\n\ngo 1.18.0\n")
	// An in-repo symlink pointing back at an ancestor creates a cycle.
	if err := os.Symlink(filepath.Join(root, "apps"), filepath.Join(root, "apps", "server", "loop")); err != nil {
		t.Fatal(err)
	}
	r := NewWorktreeReader(root)
	dirs, err := r.(DirLister).Dirs(context.Background(), ".", maxDiscoverDepth)
	if err != nil {
		t.Fatalf("Dirs: %v", err)
	}
	seen := map[string]int{}
	for _, d := range dirs {
		seen[d]++
		if strings.Contains(d, "node_modules") || strings.Contains(d, "vendor") || strings.Contains(d, "build") {
			t.Fatalf("Dirs descended into generated tree: %q", d)
		}
		if strings.Count(d, "/") > maxDiscoverDepth*2 {
			t.Fatalf("Dirs parameter maxDepth not respected: %q", d)
		}
	}
	for d, n := range seen {
		if n > 1 {
			t.Fatalf("directory listed twice: %q", d)
		}
	}
	// A cancelled context stops the walk: either an error or no listing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.(DirLister).Dirs(ctx, ".", maxDiscoverDepth); err == nil {
		t.Fatalf("cancelled Dirs must return the context error")
	}
	// Discovery with a cancelled context returns at once and derives nothing.
	s := DiscoverDeclarations(ctx, r)
	if len(s.Facts) != 0 || len(s.Entries) != 0 {
		t.Fatalf("cancelled discovery still worked: %+v", s)
	}
	// Discovery over the worktree follows the same bounded walk: the loop
	// symlink never produces a duplicated module, and generated trees are
	// never scanned.
	s = DiscoverDeclarations(context.Background(), r)
	counts := map[string]int{}
	for _, f := range s.Facts {
		counts[f.Origin.File]++
		if strings.Contains(f.Origin.File, "loop") || strings.Contains(f.Origin.File, "node_modules") || strings.Contains(f.Origin.File, "vendor") || strings.Contains(f.Origin.File, "/build/") {
			t.Fatalf("discovery scanned a skipped tree or the loop symlink: %+v", f)
		}
	}
	for file, n := range counts {
		if n > 1 {
			t.Fatalf("duplicate fact for %s: %d", file, n)
		}
	}
}

// Discovery honours context cancellation before and during work.
func TestDiscoverCancelledContextStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := newDiscoverMap(map[string]string{"go.mod": "module m\n\ngo 1.23.0\n"}, "apps")
	s := DiscoverDeclarations(ctx, r)
	if len(s.Facts) != 0 {
		t.Fatalf("cancelled discovery derived facts: %+v", s.Facts)
	}
}

// Read failures in the root and in a descendant are visible unknowns, never
// silent. A failing directory listing is visible too, not an empty subtree.
type failingListReader struct{ *mapReader }

func (failingListReader) Dirs(context.Context, string, int) ([]string, error) {
	return nil, os.ErrPermission
}

func TestDiscoverReadAndListingFailuresAreVisible(t *testing.T) {
	r := &failingListReader{mapReader: &mapReader{files: map[string]string{"go.mod": "module m\ngo 1.23.0\n"}}}
	s := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, s, ".", "go", "1.23.0", "go.mod")
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownError && u.Tool == "" && u.Origin.File == "." && u.Origin.Entry == -1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("listing failure must be a visible bounded unknown: %+v", s.Unknowns)
	}
	// An erroring reader yields no facts and at least an error unknown.
	s = DiscoverDeclarations(context.Background(), errReader{err: os.ErrPermission})
	if len(s.Facts) != 0 {
		t.Fatalf("error reader produced facts: %+v", s.Facts)
	}
	if len(unknownsFor(s, UnknownError)) == 0 {
		t.Fatalf("error reader produced no errors: %+v", s.Unknowns)
	}
}

// package.json with a scoped packageManager (for example @pnpm/exe@10.0.0)
// and a package.json whose engines+packageManager both describe Node stay
// consistent between the resolver and discovery: one decode of the fields.
func TestDiscoverPackageJSONSharedSemantics(t *testing.T) {
	files := map[string]string{
		"apps/web/package.json":   `{"engines":{"node":">=24","npm":">=10"},"packageManager":"pnpm@10.34.10"}`,
		"apps/web/pnpm-lock.yaml": "lockfileVersion: 9\n",
	}
	r := newDiscoverMap(files, "apps", "apps/web")
	s := DiscoverDeclarations(context.Background(), r)
	wantFactForDir(t, s, "apps/web", "node", ">=24", "apps/web/package.json")
	wantFactForDir(t, s, "apps/web", "npm", ">=10", "apps/web/package.json")
	wantFactForDir(t, s, "apps/web", "pnpm", "10.34.10", "apps/web/package.json")

	// A broken package.json must not be interpreted through one path and
	// ignored by the other: discovery records no node fact and no pnpm fact.
	r = newDiscoverMap(map[string]string{"package.json": `{"engines":{"node":">=24",`}, "gesture")
	s = DiscoverDeclarations(context.Background(), r)
	noToolFact(t, s, "node")
	noToolFact(t, s, "pnpm")
}

// splitPackageManager keeps a scoped manager name together.
func TestSplitPackageManager(t *testing.T) {
	m, v, ok := splitPackageManager("@pnpm/exe@10.0.0")
	if !ok || m != "@pnpm/exe" || v != "10.0.0" {
		t.Fatalf("scoped manager: %q %q %v", m, v, ok)
	}
	if _, _, ok := splitPackageManager(""); ok {
		t.Fatalf("empty field must not be a manager")
	}
}

// The per-read budget is applied while walking: once exhausted, discovery
// stops probing and records one bounded unknown naming the first declaration
// file it did not read, instead of silently truncating or reading everything.
func TestDiscoverReadBudgetBoundedAndVisible(t *testing.T) {
	files := map[string]string{}
	dirs := []string{}
	for i := 0; i < maxDiscoverReads/len(declareCandidates)+10; i++ {
		name := "d" + pad4(i)
		dirs = append(dirs, name)
		files[name+"/go.mod"] = "module m\ngo 1.23.0\n"
	}
	r := &countingReader{files: files, dirs: dirs}
	s := DiscoverDeclarations(context.Background(), r)
	// Probe reads are bounded by the walk budget; the resolver's per-entry
	// reads come on top of it, bounded by the entries planned from the
	// probed directories (one per go.mod here).
	if r.reads > maxDiscoverReads+len(s.Entries) {
		t.Fatalf("discovery read %d files, bound %d (entries %d)", r.reads, maxDiscoverReads+len(s.Entries), len(s.Entries))
	}
	found := false
	for _, u := range s.Unknowns {
		if u.Cause == UnknownTruncated && u.Tool == "" && u.Origin.Entry == -1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("a read budget hit must be a visible bounded unknown: %+v", s.Unknowns)
	}
}
