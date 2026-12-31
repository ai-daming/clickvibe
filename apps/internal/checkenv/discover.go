// Repository declaration discovery (issue #1164): derive the managed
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

// Discovery limits. Discovery enters at most maxDiscoverDirs directories
// (the root included), at most maxDiscoverDepth levels below the root, and
// reads at most maxDiscoverReads declaration files; each read goes through
// the Reader's bounded Read. The limits are applied while walking, never
// after the fact: a walk that reaches the budget stops descending and the
// snapshot records an explicit bounded unknown (Tool "" — the limit is a
// discovery-wide condition, not a property of one tool) naming the first
// declaration file the walk did not read.
const (
	maxDiscoverDepth = 6
	maxDiscoverDirs  = 256
	maxDiscoverReads = 1024
)

// declareCandidates are the files probed in every visited directory to find
// the managed toolchain families a directory declares.
var declareCandidates = []string{
	"go.mod",
	".node-version",
	"package.json",
	".python-version",
	".java-version",
	"build.gradle",
	"build.gradle.kts",
	"gradlew",
	"gradle/wrapper/gradle-wrapper.properties",
}

// skippedDeclDirs are never declaration roots: generated, vendored or
// tool-owned trees whose manifests do not describe the project.
var skippedDeclDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "target": true,
	"build": true, "dist": true, ".gradle": true, ".venv": true, "venv": true,
	"__pycache__": true, "out": true, ".idea": true, ".next": true,
}

// DirLister is the optional Reader capability that lets discovery see
// directories below the root. Its signature is the one the worktree reader
// serves (Dirs(ctx, dir, maxDepth)); discovery calls it once for the root and
// bounds its own work whatever the reader returns.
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
//   - .java-version, a Gradle build file (build.gradle or build.gradle.kts)
//     pin or a Gradle wrapper declares the JDK: a recognized literal pin
//     (.java-version, sourceCompatibility, targetCompatibility,
//     languageVersion = JavaLanguageVersion.of(21) or
//     languageVersion.set(JavaLanguageVersion.of(21)), jvmToolchain(21)) is
//     a hard version fact; an explicit Java version declaration whose value
//     is a dynamic expression stays an unparsed unknown naming the file
//     (never a silent default, even beside a literal pin); a Gradle project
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
//
// The walk is bounded while it walks: at most maxDiscoverDirs directories are
// entered, at most maxDiscoverDepth levels below the root, and at most
// maxDiscoverReads declaration files are read. A limit reached is recorded
// once as a bounded unknown (Tool "", Entry -1) naming the first directory or
// file the walk did not enter or read; the walk stops there rather than
// truncating a large repository silently.
//
// Every Unknown that constrains a managed family names that family in Tool
// and points at the entry of that family in the declaration directory; a
// discovery-wide condition (a limit reached, a listing failure) is recorded
// once with Tool "" and Entry -1.
func DiscoverDeclarations(ctx context.Context, r Reader) Snapshot {
	if ctx == nil {
		ctx = context.Background()
	}
	var snap Snapshot
	if r == nil || ctx.Err() != nil {
		return snap
	}
	w := &discoverWalk{ctx: ctx, r: r, reads: maxDiscoverReads}
	var rootExhausted bool
	snap, rootExhausted = w.probeDir(".")
	visited := 1 // the root is one entered directory

	var listed []string
	if !rootExhausted && ctx.Err() == nil {
		listed = w.listDirs()
	}
	for _, d := range listed {
		if ctx.Err() != nil {
			break
		}
		if visited >= maxDiscoverDirs {
			// Directory budget reached while walking: stop before probing
			// the next directory and say so once, naming it.
			w.note(Unknown{Tool: "", Cause: UnknownTruncated, Origin: Origin{File: d, Entry: -1}})
			break
		}
		visited++
		local, exhausted := w.probeDir(d)
		if exhausted {
			break
		}
		if len(local.Entries) == 0 {
			snap.Unknowns = appendUniqueUnknowns(snap.Unknowns, local.Unknowns)
			continue
		}
		w.absorb(&snap, local)
	}
	if w.budgetHit != "" {
		w.note(Unknown{Tool: "", Cause: UnknownTruncated, Origin: Origin{File: w.budgetHit, Entry: -1}})
	}
	snap.Unknowns = appendUniqueUnknowns(snap.Unknowns, w.notices)
	if snap.Entries == nil {
		snap.Entries = []Entry{}
	}
	discoverCrossDirectoryConflicts(&snap)
	return snap
}

// discoverWalk owns the bounded walk state shared by every visited
// directory: the context, the read budget, the first unread file and the
// discovery-wide notices (a limit reached, a listing failure).
type discoverWalk struct {
	ctx       context.Context
	r         Reader
	reads     int
	budgetHit string
	notices   []Unknown
}

// note records a discovery-wide notice once.
func (w *discoverWalk) note(u Unknown) {
	w.notices = appendUnknown(w.notices, u)
}

// appendUniqueUnknowns appends the unknowns of list that dst does not
// already carry, keeping the first recorded provenance.
func appendUniqueUnknowns(dst, list []Unknown) []Unknown {
	for _, u := range list {
		dst = appendUnknown(dst, u)
	}
	return dst
}

// probeDir reads the declaration candidates of one directory, plans the
// families it declares and resolves them through the existing Resolve rules,
// returning the directory's snapshot to be merged into the caller's. It
// reports exhausted=true when the walk's read budget ran out inside the
// directory: the directory's partial view is then not resolved and the walk
// stops, recording the limit once.
func (w *discoverWalk) probeDir(dir string) (out Snapshot, exhausted bool) {
	files, probeUnknowns := w.probe(dir)
	entries, unknownList := planDeclarations(dir, files)
	probeUnknowns = append(probeUnknowns, unknownList...)
	if w.budgetHit != "" {
		// The budget ran out while probing this directory: a partial
		// directory view is not a trustworthy declaration set, so nothing
		// is resolved from it.
		return Snapshot{}, true
	}
	if len(entries) == 0 {
		for _, u := range probeUnknowns {
			u.Origin.Entry = -1
			out.Unknowns = appendUnknown(out.Unknowns, u)
		}
		return out, false
	}
	local := make([]Entry, 0, len(entries))
	for i, e := range entries {
		e.Index = i
		local = append(local, e)
	}
	sub := Resolve(w.ctx, w.r, local)
	for i := range entries {
		entries[i].Index = i
	}
	out = Snapshot{Entries: entries, Facts: sub.Facts, Unknowns: sub.Unknowns, Conflicts: sub.Conflicts, Invoked: sub.Invoked}
	// The probe records the same read failure the resolver's generic read
	// helper records with an empty tool; the probe's entry carries the
	// family that file declares. Drop the untyped duplicate so a file's
	// failure is recorded once, with its tool and entry.
	for _, u := range probeUnknowns {
		u.Origin.Entry = unknownEntry(entries, u)
		if u.Tool == "" {
			u.Tool = toolOfEntry(entries, u.Origin.Entry)
		}
		if u.Tool != "" {
			out.Unknowns = removeUntypedDuplicate(out.Unknowns, u)
		}
		out.Unknowns = appendUnknown(out.Unknowns, u)
	}
	return out, false
}

// removeUntypedDuplicate drops an untyped unknown the resolver recorded for
// the same file and cause as the typed probe-level unknown u.
func removeUntypedDuplicate(list []Unknown, u Unknown) []Unknown {
	out := list[:0]
	for _, g := range list {
		if g.Tool == "" && g.Cause == u.Cause && g.Origin.File == u.Origin.File && g.Origin.Entry == u.Origin.Entry {
			continue
		}
		out = append(out, g)
	}
	return out
}

// absorb merges one directory's resolved snapshot into dst, rebasing its
// entry indexes so facts from different directories stay distinguishable.
func (w *discoverWalk) absorb(dst *Snapshot, src Snapshot) {
	base := len(dst.Entries)
	for i := range src.Entries {
		src.Entries[i].Index = base + i
	}
	dst.Entries = append(dst.Entries, src.Entries...)
	for _, f := range src.Facts {
		f.Origin.Entry = rebase(f.Origin.Entry, base)
		dst.Facts = append(dst.Facts, f)
	}
	for _, u := range src.Unknowns {
		u.Origin.Entry = rebase(u.Origin.Entry, base)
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

// probe reads the fixed candidate files of one directory. A file that reads
// completely is recorded; a missing one is simply absent. A truncated or
// errored read is recorded as an unknown on the directory, never silently
// dropped. Once the read budget is exhausted the directory is not probed and
// the first file not read names the limit.
func (w *discoverWalk) probe(dir string) (map[string]string, []Unknown) {
	files := map[string]string{}
	var unknowns []Unknown
	for _, name := range declareCandidates {
		if w.ctx.Err() != nil {
			break
		}
		if w.reads <= 0 {
			if w.budgetHit == "" {
				w.budgetHit = joinDir(dir, name)
			}
			break
		}
		w.reads--
		p := joinDir(dir, name)
		f, err := w.r.Read(w.ctx, p)
		switch {
		case err == nil && f.Complete:
			files[name] = string(f.Data)
		case err == nil:
			unknowns = appendUnknown(unknowns, Unknown{Tool: "", Cause: UnknownTruncated, Origin: Origin{File: p, Entry: -1}})
		case errors.Is(err, ErrNotFound):
		default:
			unknowns = appendUnknown(unknowns, Unknown{Tool: "", Cause: UnknownError, Origin: Origin{File: p, Entry: -1}})
		}
	}
	return files, unknowns
}

// listDirs returns the directories to visit below the root, in sorted order,
// using the Reader's optional listing capability. The result is bounded to
// the directory budget and the depth limit here, not only after the fact; a
// listing that fails is recorded as a bounded unknown instead of being
// silently empty.
func (w *discoverWalk) listDirs() []string {
	lister, ok := w.r.(DirLister)
	if !ok {
		return nil
	}
	listed, err := lister.Dirs(w.ctx, ".", maxDiscoverDepth)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			// A listing that failed is a bounded, visible unknown: discovery
			// still serves the root it could read, but never pretends the
			// unreadable subtree declared nothing.
			w.note(Unknown{Tool: "", Cause: UnknownError, Origin: Origin{File: ".", Entry: -1}})
		}
		return nil
	}
	sort.Strings(listed)
	out := make([]string, 0, len(listed))
	for _, d := range listed {
		if d == "." || d == "" || !filepathLocal(d) {
			continue
		}
		clean := path.Clean(d)
		skip := false
		depth := 0
		for _, seg := range strings.Split(clean, "/") {
			depth++
			if skippedDeclDirs[seg] {
				skip = true
				break
			}
		}
		if skip || depth > maxDiscoverDepth {
			continue
		}
		out = append(out, clean)
	}
	if len(out) > maxDiscoverDirs {
		out = out[:maxDiscoverDirs]
	}
	return out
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

// planDeclarations plans the synthetic entries for the families a directory
// declares and the family-level unknowns that do not come from the resolver:
// a Gradle project with no JDK version declaration at all is an unknown with
// cause missing (the JDK is needed, no version is suggested).
func planDeclarations(dir string, files map[string]string) ([]Entry, []Unknown) {
	var unknowns []Unknown
	var families []declarationFamily
	declared := map[string]bool{}
	add := func(argv ...string) {
		key := strings.Join(argv, " ")
		if declared[key] {
			return
		}
		declared[key] = true
		families = append(families, declarationFamily{argv: argv})
	}
	has := func(name string) bool { _, ok := files[name]; return ok }

	if has("go.mod") {
		add("go", "version")
	}
	if has(".node-version") {
		add("node", "--version")
	}
	if src, ok := files["package.json"]; ok {
		if pkgDeclaresNode(src) {
			add("node", "--version")
		}
		if mgr, _, ok := pkgManager(src); ok && mgr == "pnpm" {
			add("pnpm", "--version")
		}
	}
	if has(".python-version") {
		add("python3", "--version")
	}

	// JDK and Gradle. A Gradle build file with a literal Python Exec task
	// graph is resolved through the real wrapper entry so the existing
	// processResources rule applies; otherwise a bare java entry reads the
	// nearest .java-version and build.gradle Java pins. Both paths use the
	// same resolver rules and never execute repository code.
	gradleBuild, gradleSource := "", ""
	gradlePython := false
	for _, name := range gradleBuildNames {
		if src, ok := files[name]; ok {
			if gradleBuild == "" {
				gradleBuild = name
				gradleSource = src
			}
			if len(gradleExecPythonTasks(src)) > 0 {
				gradlePython = true
			}
		}
	}
	wrapper := ""
	for _, name := range []string{"gradlew", "gradle/wrapper/gradle-wrapper.properties"} {
		if has(name) {
			wrapper = name
			break
		}
	}
	javaVersion := has(".java-version")
	gradleDeclaresJDK := gradleBuild != "" && len(gradleJavaDeclarations(gradleSource)) > 0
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

// toolOfFamily maps a synthetic entry's argv to the managed family it
// resolves, so an Unknown that constrains that family names its tool.
func toolOfFamily(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	switch path.Base(argv[0]) {
	case "go":
		return "go"
	case "node", "npm":
		return "node"
	case "pnpm":
		return "pnpm"
	case "python3", "python":
		return "python"
	case "java", "javac", "gradlew", "gradle":
		return "jdk"
	}
	return ""
}

// toolOfEntry returns the tool of the entry at local index entry within one
// directory's entries, or "" when no such entry exists.
func toolOfEntry(entries []Entry, entry int) string {
	if entry < 0 || entry >= len(entries) {
		return ""
	}
	return toolOfFamily(entries[entry].Argv)
}

// unknownEntry picks the directory entry a probe-level unknown belongs to.
// A declaration file named by the unknown is attributed to the entry of the
// family that file declares; when that family is not declared by the
// directory the unknown stays entryless (-1) rather than being attached to
// an unrelated family (a truncated build.gradle must never land on a Go or
// Node entry). A missing-version Gradle unknown names jdk explicitly.
func unknownEntry(entries []Entry, u Unknown) int {
	if u.Tool != "" {
		for i, e := range entries {
			if toolOfFamily(e.Argv) == u.Tool {
				return i
			}
		}
		return -1
	}
	if u.Origin.File == "" {
		return -1
	}
	switch path.Base(u.Origin.File) {
	case "go.mod":
		for i, e := range entries {
			if toolOfFamily(e.Argv) == "go" {
				return i
			}
		}
	case ".node-version":
		for i, e := range entries {
			if toolOfFamily(e.Argv) == "node" {
				return i
			}
		}
	case "package.json":
		for i, e := range entries {
			if t := toolOfFamily(e.Argv); t == "node" || t == "pnpm" {
				return i
			}
		}
	case ".python-version":
		for i, e := range entries {
			if toolOfFamily(e.Argv) == "python" {
				return i
			}
		}
	case ".java-version", "build.gradle", "build.gradle.kts", "gradlew", "gradle-wrapper.properties":
		for i, e := range entries {
			if toolOfFamily(e.Argv) == "jdk" {
				return i
			}
		}
	}
	return -1
}

// joinDir joins a repository-relative directory with a file name, keeping
// the root spelled without a leading "./".
func joinDir(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return path.Join(dir, name)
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

// packageJSONDecl is the one package.json shape the resolver and discovery
// interpret. Decoding through one struct makes "which fields describe a
// managed declaration" the same question in both places.
type packageJSONDecl struct {
	Engines        pkgEnginesDecl `json:"engines"`
	PackageManager string         `json:"packageManager"`
}

// decodePackageJSON decodes package.json source once for both the resolver's
// packageJSON rule and declaration discovery.
func decodePackageJSON(src string) (packageJSONDecl, error) {
	var pkg packageJSONDecl
	err := json.Unmarshal([]byte(src), &pkg)
	return pkg, err
}

// splitPackageManager splits a packageManager field ("pnpm@10.34.10") into
// manager and version; a leading "@" scope ("@scope/pkg@1") is kept with
// the manager name, and the version is empty when no "@version" follows.
func splitPackageManager(field string) (manager, version string, ok bool) {
	if field == "" {
		return "", "", false
	}
	at := strings.LastIndex(field, "@")
	if at <= 0 {
		return field, "", true
	}
	return field[:at], field[at+1:], true
}

// pkgDeclaresNode reports whether package.json carries any engines field the
// resolver interprets.
func pkgDeclaresNode(src string) bool {
	pkg, err := decodePackageJSON(src)
	if err != nil {
		return false
	}
	e := pkg.Engines
	return e.Node != "" || e.NPM != "" || len(e.OS) > 0 || len(e.CPU) > 0
}

// pkgManager decodes package.json's packageManager field.
func pkgManager(src string) (manager, version string, ok bool) {
	pkg, err := decodePackageJSON(src)
	if err != nil {
		return "", "", false
	}
	return splitPackageManager(pkg.PackageManager)
}
