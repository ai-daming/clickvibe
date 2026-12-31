// Repository declaration discovery (issue #1164 wave 1): derive the managed
// toolchain declarations of a checkout from the declaration files themselves
// — never from project.checks and never by executing repository code.
//
// Discovery only locates declaration entry points; every semantic decision is
// delegated to the existing resolver rules (Resolve) so there is one parser,
// one conflict rule and one fact representation. The result is an ordinary
// Snapshot: one synthetic Entry per (declaration directory, managed family),
// facts carrying their file and entry origin, conflicts from the resolver's
// own provable-empty rule, and unknowns that classify declarations which
// could not be established (truncated or errored reads, or an explicit
// declaration no rule can interpret, or a family declared without a version).
// A directory that declares nothing of a managed family contributes no entry
// and no unknown.
//
// Facts from different directories stay separate entries: two modules may
// legitimately declare different versions and are never compared against each
// other. A Conflict is reported only when declarations provably cannot be
// satisfied together: inside one declaration directory by the resolver, and
// across directories by discoverCrossDirectoryConflicts (a single default
// PATH per family serves the whole repository). Go keeps its minimum-version
// semantics, so a larger Go minimum simply satisfies a smaller one.
package checkenv

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"
)

// Discovery limits. Discovery walks at most maxDiscoverDepth directory
// levels below the root and inspects at most maxDiscoverDirs directories;
// each candidate file is read through the Reader's bounded Read.
const (
	maxDiscoverDepth = 6
	maxDiscoverDirs  = 256
)

// skippedDeclDirs are never descendant declaration roots: generated,
// vendored or tool-owned trees whose manifests do not describe the project.
var skippedDeclDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "target": true,
	"build": true, "dist": true, ".gradle": true, ".venv": true, "venv": true,
	"__pycache__": true, "out": true, ".idea": true, ".next": true,
}

// DirLister is an optional Reader capability: it lists the directories under
// dir (repository-relative, excluding dir itself) up to maxDepth levels. A
// Reader without it is still served: discovery then probes the root's
// declaration files only.
type DirLister interface {
	Dirs(ctx context.Context, dir string, maxDepth int) ([]string, error)
}

// DiscoverDeclarations derives the managed toolchain declarations of the
// repository served by r. It scans the root and a bounded set of descendant
// directories for the fixed declaration file names and resolves each
// directory that declares a managed family through Resolve with one synthetic
// Entry per declared family. Repository code is never executed.
//
//   - go.mod declares Go (the existing go directive rule);
//   - .node-version or a package.json engines field declares Node/npm; a
//     package.json packageManager pin declares its manager (pnpm);
//   - .python-version declares Python;
//   - .java-version, a Gradle build file pin or a Gradle wrapper declares the
//     JDK: a recognized literal pin (.java-version, sourceCompatibility,
//     targetCompatibility, languageVersion = JavaLanguageVersion.of(21),
//     jvmToolchain(21)) is a hard version fact; an explicit Java version
//     declaration whose value is a dynamic expression stays an unparsed
//     unknown naming the file (never a silent default); a Gradle project
//     with no version declaration at all is an unknown with cause missing —
//     the JDK is needed but no version is suggested;
//   - a Gradle build file with a literal Exec task invoking python/python3
//     (processResources) declares the Python requirement of that task graph.
//
// The synthetic argv are ["go","version"], ["node","--version"],
// ["pnpm","--version"], ["python3","--version"], ["java","-version"] and,
// for a Gradle build file with a literal Python Exec task graph,
// ["./gradlew","test"]; their Entry.Dir is the declaration directory, so the
// resolver's nearest-ancestor rules apply to that module unchanged.
func DiscoverDeclarations(ctx context.Context, r Reader) Snapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	var snap Snapshot
	if r == nil {
		return snap
	}
	for _, dir := range declarationDirs(ctx, r) {
		entries, unknowns := planDeclarations(ctx, r, dir)
		if len(entries) == 0 && len(unknowns) == 0 {
			continue
		}
		base := len(snap.Entries)
		local := make([]Entry, 0, len(entries))
		for i, e := range entries {
			e.Index = i
			local = append(local, e)
		}
		// The resolver's snapshot per directory keeps conflict detection
		// scoped to that directory; merge its output rebased onto ours. Its
		// entry indexes are 0..len(entries)-1, so the rebase is +base.
		sub := Resolve(ctx, r, local)
		for i, e := range entries {
			e.Index = base + i
			snap.Entries = append(snap.Entries, e)
		}
		absorb(&snap, sub, base)
		for _, u := range unknowns {
			if base < len(snap.Entries) {
				u.Origin.Entry = base
			}
			snap.Unknowns = appendUnknown(snap.Unknowns, u)
		}
	}
	discoverCrossDirectoryConflicts(&snap)
	return snap
}

// declarationDirs returns the root ("."), then the sorted bounded descendant
// directories the Reader can list, skipping generated/vendored trees.
func declarationDirs(ctx context.Context, r Reader) []string {
	dirs := []string{"."}
	lister, ok := r.(DirLister)
	if !ok {
		return dirs
	}
	listed, err := lister.Dirs(ctx, ".", maxDiscoverDepth)
	if err != nil {
		return dirs
	}
	sort.Strings(listed)
	for _, d := range listed {
		if d == "." || d == "" || !filepathLocal(d) {
			continue
		}
		skip := false
		for _, seg := range strings.Split(d, "/") {
			if skippedDeclDirs[seg] {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		dirs = append(dirs, d)
		if len(dirs) >= maxDiscoverDirs {
			break
		}
	}
	return dirs
}

// filepathLocal reports whether a slash path is a plain relative path that
// cannot climb out of the repository root.
func filepathLocal(p string) bool {
	if p == "" || path.IsAbs(p) {
		return false
	}
	clean := path.Clean(p)
	return clean != ".." && !strings.HasPrefix(clean, "../")
}

// declarationFamily is one managed family a directory declares, before its
// synthetic entry is resolved.
type declarationFamily struct {
	argv []string
}

// planDeclarations probes one directory's fixed candidate files and returns
// the synthetic entries for the families it declares plus any unknown for a
// family whose declaration exists but states no version.
func planDeclarations(ctx context.Context, r Reader, dir string) ([]Entry, []Unknown) {
	var unknowns []Unknown
	read := func(name string) (string, bool) {
		p := joinDir(dir, name)
		f, err := r.Read(ctx, p)
		switch {
		case err == nil && f.Complete:
			return string(f.Data), true
		case err == nil:
			unknowns = appendUnknown(unknowns, Unknown{Tool: "", Cause: UnknownTruncated, Origin: Origin{File: p, Entry: -1}})
			return "", false
		case errors.Is(err, ErrNotFound):
			return "", false
		default:
			unknowns = appendUnknown(unknowns, Unknown{Tool: "", Cause: UnknownError, Origin: Origin{File: p, Entry: -1}})
			return "", false
		}
	}
	var families []declarationFamily
	declared := map[string]bool{}
	add := func(argv ...string) int {
		key := strings.Join(argv, " ")
		if declared[key] {
			return -1
		}
		declared[key] = true
		families = append(families, declarationFamily{argv: argv})
		return len(families) - 1
	}

	if _, ok := read("go.mod"); ok {
		add("go", "version")
	}
	if _, ok := read(".node-version"); ok {
		add("node", "--version")
	}
	if src, ok := read("package.json"); ok {
		if pkgDeclaresNode(src) {
			add("node", "--version")
		}
		if mgr, _, ok := pkgManager(src); ok && mgr == "pnpm" {
			add("pnpm", "--version")
		}
	}
	if _, ok := read(".python-version"); ok {
		add("python3", "--version")
	}

	// JDK and Gradle. A Gradle build file with a literal Python Exec task
	// graph is resolved through the real wrapper entry so the existing
	// processResources rule applies; otherwise a bare java entry reads the
	// nearest .java-version and build.gradle Java pins. Both paths use the
	// same resolver rules and never execute repository code.
	gradleBuild, gradleSource := "", ""
	gradlePython := false
	for _, name := range []string{"build.gradle", "build.gradle.kts"} {
		if src, ok := read(name); ok {
			gradleBuild = name
			gradleSource = src
			if len(gradleExecPythonTasks(src)) > 0 {
				gradlePython = true
			}
		}
	}
	wrapper := ""
	for _, name := range []string{"gradlew", "gradle/wrapper/gradle-wrapper.properties"} {
		if _, ok := read(name); ok {
			wrapper = name
			break
		}
	}
	javaVersion := false
	if _, ok := read(".java-version"); ok {
		javaVersion = true
	}
	gradleDeclaresJDK := gradleBuild != "" && (len(gradleJavaDeclarations(gradleSource)) > 0 || gradleDeclaresJavaToolchain(gradleSource))
	// The JDK is declared when a version file, a gradle build file or a
	// wrapper exists. One entry per directory resolves it: the bare java
	// entry reads the nearest .java-version and build.gradle pins through the
	// same jdkDeclarations rule the wrapper uses, without the wrapper's open
	// ended "gradlew unparsed" unknown. When the Gradle build file carries a
	// literal Python Exec task graph, the wrapper entry resolves both the
	// JDK and the Python path (the existing processResources rule) instead
	// of a second JDK entry duplicating the same facts.
	switch {
	case gradlePython:
		add("./gradlew", "test")
	case javaVersion || gradleBuild != "" || wrapper != "":
		add("java", "-version")
	}
	// A Gradle project (wrapper or build file) that declares no recognized
	// JDK version is a missing version: the family is needed, no version is
	// suggested. A dynamic Java version expression is reported by the
	// resolver as an unparsed unknown naming the file instead.
	if (wrapper != "" || gradleBuild != "") && !gradleDeclaresJDK && !javaVersion && !gradleJavaDynamic(gradleSource) {
		file := gradleBuild
		if wrapper != "" {
			file = wrapper
		}
		unknowns = append(unknowns, Unknown{Tool: "jdk", Cause: UnknownMissing, Origin: Origin{File: joinDir(dir, file), Entry: -1}})
	}

	entries := make([]Entry, 0, len(families))
	for _, f := range families {
		entries = append(entries, Entry{Argv: f.argv, Dir: dir})
	}
	return entries, unknowns
}

// joinDir joins a repository-relative directory with a file name, keeping
// the root spelled without a leading "./".
func joinDir(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return path.Join(dir, name)
}

// absorb merges one directory's resolved snapshot into dst, rebasing its
// entry indexes so facts from different directories stay distinguishable.
func absorb(dst *Snapshot, src Snapshot, base int) {
	for _, f := range src.Facts {
		f.Origin.Entry = rebase(f.Origin.Entry, base)
		dst.Facts = append(dst.Facts, f)
	}
	for _, u := range src.Unknowns {
		if u.Origin.Entry >= 0 {
			u.Origin.Entry = rebase(u.Origin.Entry, base)
		}
		dst.Unknowns = appendUnknown(dst.Unknowns, u)
	}
	for _, c := range src.Conflicts {
		facts := make([]Fact, 0, len(c.Facts))
		for _, f := range c.Facts {
			f.Origin.Entry = rebase(f.Origin.Entry, base)
			facts = append(facts, f)
		}
		dst.Conflicts = append(dst.Conflicts, Conflict{Facts: facts, Note: c.Note})
	}
	for _, inv := range src.Invoked {
		inv.Entry = rebase(inv.Entry, base)
		dst.Invoked = append(dst.Invoked, inv)
	}
}

func rebase(entry, base int) int {
	if entry < 0 {
		return entry
	}
	return entry + base
}

// appendUnknown adds u once, keeping the first recorded provenance.
func appendUnknown(list []Unknown, u Unknown) []Unknown {
	for _, g := range list {
		if g == u {
			return list
		}
	}
	return append(list, u)
}

// discoverCrossDirectoryConflicts reports declarations in different
// directories that provably cannot be satisfied by one default toolchain.
// Inside one directory the resolver's own conflict rule already applies; a
// nested project may legitimately declare another version, but a single
// default PATH serves the whole repository, so a provably empty intersection
// across directories must be told, never silently resolved by picking one
// directory. Go keeps its minimum-version semantics (a larger minimum
// satisfies a smaller one) and is not compared.
func discoverCrossDirectoryConflicts(snap *Snapshot) {
	byTool := map[string][]Fact{}
	var order []string
	for _, f := range snap.Facts {
		if f.Kind != FactHard || f.Tool == "" || f.Tool == "go" || f.Tool == "platform" {
			continue
		}
		if strings.HasPrefix(f.Constraint, "lockfile ") {
			continue
		}
		if _, seen := byTool[f.Tool]; !seen {
			order = append(order, f.Tool)
		}
		byTool[f.Tool] = append(byTool[f.Tool], f)
	}
	sort.Strings(order)
	for _, tool := range order {
		fs := byTool[tool]
		dirs := map[string]bool{}
		for _, f := range fs {
			if f.Origin.Entry >= 0 && f.Origin.Entry < len(snap.Entries) {
				dirs[snap.Entries[f.Origin.Entry].Dir] = true
			}
		}
		if len(dirs) < 2 {
			continue
		}
		files, empty := provableEmpty("version", fs)
		if !empty {
			continue
		}
		snap.Conflicts = append(snap.Conflicts, Conflict{
			Facts: fs,
			Note:  "declarations in different directories disagree on " + tool + ": " + strings.Join(files, ", "),
		})
	}
}

// pkgEnginesDecl is the package.json engines object the resolver interprets.
type pkgEnginesDecl struct {
	Node string   `json:"node"`
	NPM  string   `json:"npm"`
	OS   []string `json:"os"`
	CPU  []string `json:"cpu"`
}

// pkgDeclaresNode reports whether package.json carries any engines field the
// resolver interprets.
func pkgDeclaresNode(src string) bool {
	var pkg struct {
		Engines pkgEnginesDecl `json:"engines"`
	}
	if err := json.Unmarshal([]byte(src), &pkg); err != nil {
		return false
	}
	e := pkg.Engines
	return e.Node != "" || e.NPM != "" || len(e.OS) > 0 || len(e.CPU) > 0
}

// pkgManager decodes package.json's packageManager field.
func pkgManager(src string) (manager, version string, ok bool) {
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal([]byte(src), &pkg); err != nil || pkg.PackageManager == "" {
		return "", "", false
	}
	m, v, _ := strings.Cut(pkg.PackageManager, "@")
	return m, v, m != ""
}
