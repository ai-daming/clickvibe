package checkenv

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Resolve derives per-step environment facts for the given ordered entries
// from a snapshot's declared files (design §3). It applies only explicit,
// statically traceable declarations:
//
//   - nearest ancestor .node-version / .python-version constrains the
//     matching interpreter family;
//   - nearest ancestor go.mod's go directive constrains `go`;
//   - nearest ancestor .java-version and literal build.gradle Java
//     compatibility declarations constrain the JDK for java/javac and
//     Gradle Wrapper entries; a literal Gradle Exec task invoking Python
//     that processResources depends on constrains Python for the wrapper
//     task graph entry that reaches processResources;
//   - nearest ancestor package.json's engines (node, os, cpu) and
//     packageManager constrain the matching package-manager entry. A
//     packageManager for one manager never applies to another manager's
//     entry (root pnpm does not override an npm entry);
//   - the lock file matching the entry's package manager, in the entry's
//     directory or an ancestor, is recorded; a missing one is an unknown,
//     not a failed constraint;
//   - a script named by the argv (shell, Python, .mjs/.js) is traced
//     statically and bounded: known tool invocations on its top-level
//     lines derive facts with the script's file origin. A shell script
//     inherits the caller's working directory; its own directory is
//     selected only by a recognized `cd` (a literal path, the
//     `cd "$(dirname "$0")"` script-dir idiom, or an absolute literal
//     path). A subshell `( ... )` scopes its cd changes: at `)` the
//     outer directory is restored, so a subshell's cd never leaks into
//     later commands. Anything dynamic leaves the cwd unknown. A .mjs/.js
//     script named by a node entry is branch-aware: a simple `identifier
//     === "literal"` guard selects a branch only when the identifier is
//     provably argv-bound (a top-level `const/let/var ident =
//     process.argv[N]`) and the entry's token at that argv position equals
//     the literal; guards on other variables, and bodies of functions the
//     entry does not provably call, are never treated as entry control
//     flow. An if/else-if chain executes exactly one branch: a chain
//     member after an already matched member is dead, so its body —
//     including any platform guard inside it — yields no fact. A braceless
//     guard scopes its single next significant statement, not itself.
//     A process.platform / process.arch guard on that proven path is
//     a hard platform constraint only when a mismatch provably terminates
//     — the guard's own consequence statement (same-line remainder, or a
//     braceless guard's next significant line) throws or exits, and the
//     throw is not recovered by a local catch clause (a guard inside a
//     try with catch does not provably terminate) — and only
//     when the comparisons are joined by `||` (an `&&` guard proves no
//     single dimension hard); a non-terminating comparison stays an
//     explicit unknown; unmatched or absent selections stay unknown.
//     Argv bindings are scope-respecting: a binding declared inside a
//     function body selects guards only within that function, never
//     across same-named identifiers in other scopes. A terminating
//     statement (`process.exit(...)`, an unrecovered `throw`, a bare
//     `return`) reached on the proven path makes every later line
//     unreachable — no fact or unknown is derived from them.
//     Comments (line and block) and template-literal text are never code:
//     comment stripping happens before any recognition, so a pseudo
//     statement inside a comment or template text yields nothing. A
//     constant condition is decided statically (`if (false)` is provably
//     dead — its body is skipped without an unknown; `if (true)` is
//     provably on the path); any other single-line conditional whose
//     condition is neither a provable selector nor a platform guard opens
//     an unproven branch — its body is skipped, not negated, and the
//     branch stays an explicit unknown. An argv binding survives only
//     while no provable reassignment (`id = ...`, compound assignment,
//     `id++`, or a fresh declaration) of the identifier occurs earlier on
//     a control-reachable path; a guard on a reassigned identifier is
//     unprovable and never selects a branch. The resolver never executes
//     repository code and never interprets beyond these conservative
//     patterns.
//
// Conflict detection compares only same-dimension constraints (a version,
// an os or a cpu pin) and only when it can prove the intersection empty
// (two different exact pins of the same dimension). A lock-file existence
// fact is a different dimension from a version pin and is never compared
// against one; constraints whose intersection cannot be proven empty stay
// as facts, not conflicts.
//
// Everything else — gradle/make-style tools, conditional branches, anything
// requiring execution — is recorded as Unknown (unparsed) for the Team to
// supplement. Unknowns never block claiming and are never reported as
// missing hard constraints. Conflicts list every source's fact, per step.
//
// The result is derived fresh per snapshot; callers re-resolve after any
// version file, command, directory, uncommitted change or synthesized
// candidate change.
func Resolve(ctx context.Context, reader Reader, entries []Entry) Snapshot {
	r := &resolver{ctx: ctx, reader: reader}
	r.snap.Entries = append([]Entry(nil), entries...)
	for _, e := range entries {
		r.resolveEntry(e)
	}
	r.recordConflicts()
	return r.snap
}

// Bounded static trace limits. A trace never reads more files or lines than
// these caps; a hit cap leaves the rest unknown.
const (
	maxAncestorDepth = 16 // directories walked up from an entry's Dir
	maxTraceFiles    = 8  // files read per entry's static trace
	maxTraceDepth    = 2  // script -> script recursion cap
	maxTraceLines    = 400
)

type readStatus int

const (
	readOK readStatus = iota
	readMissing
	readTruncated
	readError
)

type resolver struct {
	ctx    context.Context
	reader Reader
	snap   Snapshot
	budget int // files left in the current entry's trace budget
}

func (r *resolver) addFact(e Entry, file string, f Fact) {
	f.Origin.Entry = e.Index
	if file != "" {
		f.Origin.File = file
	}
	// A script traced at several lines may reach the same declaration
	// twice; one fact with provenance is enough.
	for _, g := range r.snap.Facts {
		if g == f {
			return
		}
	}
	r.snap.Facts = append(r.snap.Facts, f)
}

func (r *resolver) addUnknown(e Entry, tool string, cause UnknownCause, file string) {
	u := Unknown{Tool: tool, Cause: cause, Origin: Origin{File: file, Entry: e.Index}}
	for _, g := range r.snap.Unknowns {
		if g == u {
			return
		}
	}
	r.snap.Unknowns = append(r.snap.Unknowns, u)
}

// readFile reads one declared file, recording a truncated/error unknown for
// the current entry when the read is bounded or fails. Missing is returned
// to the caller, which decides the unknown's tool and origin.
func (r *resolver) readFile(e Entry, p string) (string, readStatus) {
	f, err := r.reader.Read(r.ctx, p)
	switch {
	case err == nil && f.Complete:
		return string(f.Data), readOK
	case err == nil:
		r.addUnknown(e, "", UnknownTruncated, p)
		return string(f.Data), readTruncated
	case errors.Is(err, ErrNotFound):
		return "", readMissing
	default:
		r.addUnknown(e, "", UnknownError, p)
		return "", readError
	}
}

// resolveEntry derives facts for one entry from its argv and working
// directory, plus a bounded static trace of any script it names.
func (r *resolver) resolveEntry(e Entry) {
	if len(e.Argv) == 0 {
		return
	}
	r.budget = maxTraceFiles
	r.resolveArgv(e, e.Argv, e.Dir)
}

// resolveArgv derives facts for one argv run in dir. dir is the entry's
// working directory, or a directory derived from an unambiguous `cd` in a
// `sh -c` command string.
func (r *resolver) resolveArgv(e Entry, argv []string, dir string) {
	if len(argv) == 0 {
		return
	}
	prog := programName(argv[0])
	switch prog {
	case "npm", "npx", "node", "pnpm", "yarn":
		r.nodeEntry(e, prog, dir, false)
		// A node entry naming a .mjs/.js file is traced with its
		// subcommand arguments so a simple branch guard can be matched.
		if prog == "node" && len(argv) > 1 {
			r.traceArg(e, argv[1], 0, dir, argv[2:])
		}
	case "go":
		r.goEntry(e, dir)
	case "python", "python3":
		r.pythonEntry(e, prog, dir)
	case "java", "javac":
		r.javaEntry(e, dir)
	case "gradle", "gradlew":
		r.gradleEntry(e, argv, dir)
	case "bash", "sh":
		switch {
		case len(argv) > 2 && argv[1] == "-c":
			r.shDashC(e, argv[2], dir)
		case len(argv) > 1:
			r.traceArg(e, argv[1], 0, dir, nil)
		}
	default:
		r.traceArg(e, argv[0], 0, dir, nil)
	}
}

// shDashC resolves a `sh -c '<command>'` entry only when the command is
// one of the conservative static forms parsed by ParseSimpleCommand: a
// single bare command, or `cd <literal-path> && <single command>`. Anything
// else (variables, pipes, command substitution, compound statements) is
// dynamic cwd — an explicit unknown, never a guess.
func (r *resolver) shDashC(e Entry, cmd, dir string) {
	tokens, workdir, ok := ParseSimpleCommand(cmd, dir)
	if !ok {
		r.addUnknown(e, "-c", UnknownUnparsed, "")
		return
	}
	r.resolveArgv(e, tokens, workdir)
}

// simplePath reports whether p is a plain literal path: alphanumerics and
// ./-_ only, no quotes, variables, globs or shell metacharacters.
func simplePath(p string) bool {
	if p == "" {
		return false
	}
	for _, c := range p {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '/', c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// programName strips directory and "./" prefixes from an argv program.
func programName(p string) string {
	return strings.TrimPrefix(path.Base(strings.TrimSpace(p)), "./")
}

// nodeEntry applies the Node-family rules to one entry. dir is the working
// directory the rules resolve against — the entry's Dir, or the directory
// of a traced script. traced marks facts reached through a script's static
// trace: their absence is recorded but a missing lock or package.json
// there stays quiet to keep traced noise bounded.
func (r *resolver) nodeEntry(e Entry, prog, dir string, traced bool) {
	// Nearest ancestor version file is a hard constraint; a missing one is
	// an unknown, never a failed hard constraint.
	if v, st, file := r.nearestFile(e, dir, ".node-version"); st == readOK {
		r.addFact(e, file, Fact{Kind: FactHard, Tool: "node", Constraint: firstField(v)})
	} else if st == readMissing {
		r.addUnknown(e, "node", UnknownMissing, nearestPath(dir, ".node-version"))
	}
	// package.json engines and packageManager.
	r.packageJSON(e, dir, prog, traced)
	// Lock file matched to the entry's package manager. Different managers
	// keep different locks; a missing lock is an unknown, never a failed
	// hard constraint. A plain `node` entry picks no lock itself.
	lock := map[string]string{
		"npm": "package-lock.json", "npx": "package-lock.json",
		"pnpm": "pnpm-lock.yaml", "yarn": "yarn.lock",
	}[prog]
	if lock == "" {
		return
	}
	if _, st, file := r.nearestFile(e, dir, lock); st == readOK {
		r.addFact(e, file, Fact{Kind: FactHard, Tool: prog, Constraint: "lockfile " + file})
	} else if st == readMissing && !traced {
		r.addUnknown(e, prog, UnknownMissing, nearestPath(dir, lock))
	}
}

// packageJSON reads the nearest ancestor package.json and derives engines
// and packageManager facts. The packageManager constrains only entries run
// with the same package manager; engines constrain any Node-family entry
// that resolves to this package.json.
func (r *resolver) packageJSON(e Entry, dir, prog string, traced bool) {
	p := nearestPath(dir, "package.json")
	src, st := r.readFile(e, p)
	if st != readOK {
		if st == readMissing && !traced {
			r.addUnknown(e, "", UnknownMissing, p)
		}
	} else {
		var pkg struct {
			Engines struct {
				Node string   `json:"node"`
				OS   []string `json:"os"`
				CPU  []string `json:"cpu"`
			} `json:"engines"`
		}
		if err := json.Unmarshal([]byte(src), &pkg); err != nil {
			r.addUnknown(e, "", UnknownUnparsed, p)
		} else {
			if pkg.Engines.Node != "" {
				r.addFact(e, p, Fact{Kind: FactHard, Tool: "node", Constraint: pkg.Engines.Node})
			}
			r.addEngineListFact(e, p, "os", pkg.Engines.OS)
			r.addEngineListFact(e, p, "cpu", pkg.Engines.CPU)
		}
	}
	// packageManager pins only its own manager's entries, and pnpm/corepack
	// resolve it up the workspace tree: walk ancestors for the nearest
	// package.json that declares it. This lookup runs even when the entry's
	// own directory has no package.json.
	if manager, ver, ok := r.packageManagerUp(dir); ok && manager == prog {
		r.addFact(e, ver.file, Fact{Kind: FactHard, Tool: manager, Constraint: ver.value})
	}
}

// addEngineListFact records an engines os/cpu list as one set-valued hard
// fact: the elements are alternatives (npm set semantics), not mutually
// exclusive pins. An exclusion list (every element prefixed "!") keeps
// the exclusion semantics in the constraint; a mixed inclusion/exclusion
// list or a non-token element cannot be interpreted statically and stays
// an unknown.
func (r *resolver) addEngineListFact(e Entry, p, dim string, vals []string) {
	if len(vals) == 0 {
		return
	}
	excl := false
	for _, v := range vals {
		if strings.HasPrefix(v, "!") {
			excl = true
		}
	}
	set := make([]string, 0, len(vals))
	for _, v := range vals {
		if excl != strings.HasPrefix(v, "!") || !plainToken(strings.TrimPrefix(v, "!")) {
			r.addUnknown(e, "platform", UnknownUnparsed, p)
			return
		}
		set = append(set, strings.TrimPrefix(v, "!"))
	}
	sort.Strings(set)
	sep := "="
	if excl {
		sep = "!="
	}
	r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: dim + sep + strings.Join(set, "|")})
}

// packageManagerUp walks dir's ancestors for the nearest package.json with
// a packageManager field. It returns the manager, its version and the file.
type decl struct{ file, value string }

func (r *resolver) packageManagerUp(dir string) (string, decl, bool) {
	d := dir
	for i := 0; i <= maxAncestorDepth; i++ {
		p := nearestPath(d, "package.json")
		if src, st := r.readFileQuiet(p); st == readOK {
			var pkg struct {
				PackageManager string `json:"packageManager"`
			}
			if err := json.Unmarshal([]byte(src), &pkg); err == nil && pkg.PackageManager != "" {
				manager, ver, _ := strings.Cut(pkg.PackageManager, "@")
				return manager, decl{file: p, value: ver}, true
			}
		}
		if d == "." || d == "/" || d == "" {
			break
		}
		d = path.Dir(d)
	}
	return "", decl{}, false
}

// goEntry applies the Go rules against dir: nearest ancestor go.mod's go
// directive.
func (r *resolver) goEntry(e Entry, dir string) {
	src, st, file := r.nearestFile(e, dir, "go.mod")
	if st == readOK {
		if v, ok := goDirective(src); ok {
			r.addFact(e, file, Fact{Kind: FactHard, Tool: "go", Constraint: v})
		} else {
			r.addUnknown(e, "go", UnknownUnparsed, file)
		}
	} else if st == readMissing {
		r.addUnknown(e, "go", UnknownMissing, nearestPath(dir, "go.mod"))
	}
}

// goDirective returns the verbatim version from a go.mod `go` line.
func goDirective(src string) (string, bool) {
	for _, line := range strings.Split(src, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 2 && fields[0] == "go" {
			return fields[1], true
		}
	}
	return "", false
}

// pythonEntry applies the Python rules: the invoked program names the
// interpreter and a nearest ancestor .python-version pins the version.
func (r *resolver) pythonEntry(e Entry, prog, dir string) {
	if v, st, file := r.nearestFile(e, dir, ".python-version"); st == readOK {
		r.addFact(e, file, Fact{Kind: FactHard, Tool: "python", Constraint: firstField(v)})
	} else {
		r.addFact(e, "", Fact{Kind: FactHard, Tool: "python", Constraint: prog})
	}
}

// traceArg statically traces a script argument when it names a traceable
// file in the snapshot; otherwise the program is recorded as unparsed so
// the Team can supplement it. args are the argv tokens after the script
// path, used to match a simple branch guard in a traced .mjs/.js file.
func (r *resolver) traceArg(e Entry, arg string, depth int, dir string, args []string) {
	if r.budget <= 0 || depth > maxTraceDepth {
		return
	}
	prog := programName(arg)
	switch {
	case strings.HasSuffix(prog, ".sh"), strings.HasSuffix(prog, ".bash"),
		strings.HasSuffix(prog, ".py"), strings.HasSuffix(prog, ".mjs"),
		strings.HasSuffix(prog, ".js"):
		r.traceScript(e, arg, dir, args)
	default:
		// gradle, make, go run of generated code, anything dynamic: not a
		// rule failure — an explicit unknown for Team-level review.
		r.addUnknown(e, prog, UnknownUnparsed, "")
	}
}

// traceScript reads a script file and derives facts from its top-level
// known-tool invocations. It never executes the script and stops at the
// bounded line and file budgets. Unreadable scripts become unknowns.
func (r *resolver) traceScript(e Entry, arg string, dir string, args []string) {
	// The argv is written from a cwd: resolve the argument against the
	// (possibly cd-derived) dir first, then the entry's Dir, then the
	// repository root.
	p := path.Join(dir, arg)
	if _, st := r.readFileQuiet(p); st == readMissing && dir != e.Dir {
		p = path.Join(e.Dir, arg)
	}
	if _, st := r.readFileQuiet(p); st == readMissing {
		p = arg
	}
	r.budget--
	src, st := r.readFile(e, p)
	if st == readMissing {
		r.addUnknown(e, "", UnknownMissing, p)
		return
	}
	if st != readOK {
		return // truncated/error already recorded
	}
	// A traced Python script statically requires a Python interpreter.
	if strings.HasSuffix(arg, ".py") {
		r.pythonEntry(e, "python3", path.Dir(p))
	}
	lines := strings.Split(src, "\n")
	if len(lines) > maxTraceLines {
		lines = lines[:maxTraceLines]
	}
	if strings.HasSuffix(arg, ".mjs") || strings.HasSuffix(arg, ".js") {
		r.traceJS(e, p, lines, args)
		return
	}
	// Shell script: track the working directory across unambiguous `cd`
	// lines. The script inherits the caller's working directory; its own
	// directory is selected only by a recognized cd (the script-dir idiom
	// or an absolute literal path). A subshell `( ... )` scopes its cd
	// changes: at `)` the outer directory is restored, so a subshell's cd
	// never leaks into later commands. A dynamic cd leaves the cwd unknown;
	// subsequent commands then derive no directory-relative facts rather
	// than wrong ones, and only a later recognized cd (absolute or the
	// script-dir idiom) selects a directory again.
	cwd := dir
	cwdKnown := true
	scriptDir := path.Dir(p)
	type shellScope struct {
		cwd   string
		known bool
	}
	var stack []shellScope
	pop := func() {
		if len(stack) == 0 {
			return
		}
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		cwd, cwdKnown = top.cwd, top.known
	}
	var run func(seg string)
	run = func(seg string) {
		seg = strings.TrimSpace(seg)
		if seg == "" || strings.HasPrefix(seg, "#") {
			return
		}
		fields := strings.Fields(seg)
		if len(fields) == 0 {
			return
		}
		if fields[0] == "cd" {
			rest := strings.TrimSpace(strings.TrimPrefix(seg, "cd"))
			tail := ""
			if i := strings.Index(rest, "&&"); i >= 0 {
				tail = strings.TrimSpace(rest[i+2:])
				rest = strings.TrimSpace(rest[:i])
			}
			switch {
			case isScriptDirIdiom(rest):
				cwd, cwdKnown = scriptDir, true
			case strings.HasPrefix(rest, "/") && simplePath(rest):
				cwd, cwdKnown = rest, true
			case simplePath(rest) && cwdKnown:
				cwd = path.Join(cwd, rest)
			case simplePath(rest):
				// A relative cd with an unknown cwd stays unknown.
			default:
				cwdKnown = false
				r.addUnknown(e, "cwd", UnknownUnparsed, p)
			}
			if tail != "" {
				run(tail)
			}
			return
		}
		if !cwdKnown {
			return
		}
		switch programName(fields[0]) {
		case "npm", "npx", "node", "pnpm", "yarn":
			r.nodeEntry(e, programName(fields[0]), cwd, true)
		case "go":
			r.goEntry(e, cwd)
		case "python", "python3":
			r.pythonEntry(e, programName(fields[0]), cwd)
		case "bash", "sh":
			if len(fields) > 1 && r.budget > 0 {
				r.traceArg(e, fields[1], 1, cwd, nil)
			}
		}
	}
	// Subshell boundaries. Any `(` group scopes its cd changes: the body
	// runs in a child directory scope and the matching `)` restores the
	// outer directory — whether the group closes on the same line
	// (`( cd web && npm ci )`, with or without spaces), spans several
	// lines, or nests (`( cd web; ( cd nested; ) ... )`): one scanner
	// carries the group stack across lines, so each group enters and
	// exits its own scope and an inner close never pops an outer one.
	// Quoted text and command substitutions (`$(...)`) never open a
	// group. A line this scanner cannot scope (an unterminated quote or
	// a stray close) narrows to an explicit unknown and stops deriving
	// directory facts: it derives no directory-relative facts rather
	// than wrong ones.
	var groups shellGroupState
	scoped := true
	var runSegments func(seg string)
	runSegments = func(seg string) {
		seg = strings.TrimSpace(seg)
		for {
			i := strings.Index(seg, "&&")
			if i < 0 {
				run(seg)
				return
			}
			run(strings.TrimSpace(seg[:i]))
			seg = strings.TrimSpace(seg[i+2:])
		}
	}
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !scoped {
			break
		}
		acts, ok := groups.scanLine(line)
		if !ok {
			scoped = false
			r.addUnknown(e, "cwd", UnknownUnparsed, p)
			for range groups.depth() {
				pop()
			}
			break
		}
		for _, a := range acts {
			if a.text != "" {
				runSegments(a.text)
			}
			if a.open {
				stack = append(stack, shellScope{cwd, cwdKnown})
			}
			if a.close {
				pop()
			}
		}
	}
}

// isScriptDirIdiom reports whether tok is the unambiguous `cd
// "$(dirname "$0")"` idiom (with any single-level quoting): the command
// runs in the script's own directory, which is statically known.
func isScriptDirIdiom(tok string) bool {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(tok), "\"", ""), "'", "") == "$(dirname $0)"
}

// traceJS derives facts from a bounded .mjs/.js listing. Branch selection
// is provable, not heuristic: a guard selects a branch only when its
// identifier is argv-bound (`ident = process.argv[N]`) and the entry's
// token at that position equals the literal; function bodies are never
// treated as entry control flow. Declarations under an unmatched or
// unprovable branch are skipped, not negated. A script with selector
// guards none of which is argv-bound and matched leaves the branch
// dimension explicitly unknown for Team review.
func (r *resolver) traceJS(e Entry, p string, lines []string, args []string) {
	// Comments and template-literal text are never code. code[i] is line
	// i's code-only text (comments and template text removed); live[i]
	// reports whether any code remains. Every recognition step below works
	// on code, never on the raw text.
	code, live := jsStripComments(lines)
	// Brace depth before each line, and after it, for branch containment
	// only. Lines with no code contribute no braces.
	depth := make([]int, len(lines))
	after := make([]int, len(lines))
	d := 0
	for i := range lines {
		depth[i] = d
		if live[i] {
			d += strings.Count(code[i], "{") - strings.Count(code[i], "}")
		}
		after[i] = d
	}
	// Provable argv bindings: only a provably reachable statement of the
	// exact shapes below proves that a guard on the bound identifier is
	// selected by the entry's argv. Reachable statements are top-level
	// lines and the direct body of a top-level function the file invokes
	// as its entry (see entryFnRanges). Guards on any other variable are
	// not provably tied to the entry and can never select a branch.
	declared := map[string]int{}
	for i := range lines {
		if depth[i] != 0 || !live[i] {
			continue
		}
		if name, ok := jsFuncDecl(code[i]); ok {
			if _, seen := declared[name]; !seen {
				declared[name] = i
			}
		}
	}
	// Direct entry functions: a top-level declared function invoked by a
	// brace-depth-0 statement `NAME(...)` (direct execution, e.g. the
	// run-as-main idiom `main().catch(...)` reached from a top-level
	// guard) is entry control flow; any other function body stays
	// unreachable — reachability of calls is not provable statically.
	var entryFnRanges [][2]int
	for i := range lines {
		if depth[i] != 0 || !live[i] {
			continue
		}
		t := strings.TrimSpace(code[i])
		if _, ok := jsFuncDecl(t); ok {
			continue
		}
		if callee, ok := jsDirectCall(t); ok {
			if start, ok2 := declared[callee]; ok2 {
				end := len(lines)
				for j := start + 1; j < len(lines); j++ {
					if after[j] <= depth[start] {
						end = j
						break
					}
				}
				entryFnRanges = append(entryFnRanges, [2]int{start, end})
			}
		}
	}
	// Bindings are function-scoped: a binding declared at depth 0 applies
	// everywhere at top level; a binding declared inside a function body
	// applies only within that function's range (a same-named binding in
	// another scope must never select a guard outside it — cross-function
	// same-name identifiers otherwise leak one scope's argv position into
	// another's guard and can spuriously match an unentered branch).
	type jsBinding struct {
		n       int
		fnRange [2]int // valid only inside this range; [-1,-1] = top level
	}
	bind := map[string][]jsBinding{}
	addBinding := func(id string, b jsBinding) {
		bind[id] = append(bind[id], b)
	}
	lookupBinding := func(id string, i int) (int, bool) {
		cands, ok := bind[id]
		if !ok {
			return 0, false
		}
		inFn := -1
		for _, rg := range entryFnRanges {
			if i > rg[0] && i < rg[1] {
				inFn = rg[0]
				break
			}
		}
		var found *jsBinding
		for k := range cands {
			c := &cands[k]
			if c.fnRange == [2]int{-1, -1} {
				if inFn >= 0 {
					continue // top-level binding does not scope into a function
				}
				found = c // later top-level binding overwrites earlier
				continue
			}
			if inFn >= 0 && c.fnRange[0] == inFn {
				found = c // later binding in the same function overwrites earlier
			}
		}
		if found == nil {
			return 0, false
		}
		return found.n, true
	}
	for i, c := range code {
		reachable := depth[i] == 0
		fnLo, fnHi := -1, -1
		if !reachable && depth[i] == 1 {
			for _, rg := range entryFnRanges {
				if i > rg[0] && i < rg[1] {
					reachable = true
					fnLo, fnHi = rg[0], rg[1]
					break
				}
			}
		}
		if !reachable {
			continue
		}
		for id, n := range jsArgvBindings(c) {
			if fnLo >= 0 {
				addBinding(id, jsBinding{n: n, fnRange: [2]int{fnLo, fnHi}})
			} else {
				addBinding(id, jsBinding{n: n, fnRange: [2]int{-1, -1}})
			}
		}
	}
	// An identifier whose provable argv binding has been overwritten by a
	// reassignment earlier on a control-reachable path is dead: guards on
	// it are no longer provably argv-bound. Reassignments inside function
	// bodies (invocation not provable) and provably dead branches cannot
	// have run before the guard and are ignored.
	dead := map[string]bool{}
	// Early termination on the selected path: once a provably reached,
	// terminating statement (`process.exit(...)`, an unrecovered `throw`,
	// or a bare `return`) executes on the entry's path, every later line
	// of the file is unreachable on that path — guards there can never
	// constrain the entry, so no fact or unknown may be derived from them.
	terminated := false
	// Control-flow regions: each selector guard, function body, static
	// condition or `try` block opens a region at its line's pre-depth; the
	// region ends on the first later line whose after-depth returns to that
	// pre-depth (the closing `}` or an `} else if` chain member). A braceless
	// region covers its single next significant body statement (and a block
	// body until the depth returns). A line is provably on the entry's path
	// only when every open region is (a) a selector region whose guard is
	// argv-bound and matched by the entry's argv, (b) not a function body —
	// reachability of function calls is not proven statically — and (c) not
	// a chain member superseded by an already matched earlier member: an
	// if/else-if chain executes exactly one branch, so a member later in
	// the chain is dead once an earlier member is provably selected.
	type region struct {
		pre       int
		lit       string
		matched   bool
		fn        bool
		dead      bool
		braceless bool
		bodySeen  bool
		tryOpen   bool
		caught    bool
	}
	// A multi-line `if`/`else if` condition: while it is open its
	// continuation lines are condition text, not statements, and the
	// eventual consequence is guarded by a condition this tracer cannot
	// classify. On the closing parenthesis the consequence opens as an
	// unproven branch region (matched:false) with one explicit branch
	// unknown — exactly the treatment a single-line unclassifiable
	// condition already gets — so a guarded `throw` is never taken as an
	// unconditional early exit of the entry.
	var condOpen bool
	var condPre, condBal int
	var condQuote byte
	var condText string
	// chainMatch records, per chain level, whether a member of the active
	// if/else-if chain at that level has been provably matched. It is reset
	// when the chain's closing depth pops its region.
	chainMatch := map[int]bool{}
	var stack []region
	onPath := func(i int) bool {
		for _, f := range stack {
			if f.fn {
				return false // inside a function body: not entry control flow
			}
			if !f.matched {
				return false // inside an unselected or unprovable branch
			}
		}
		return true
	}
	type guardRecord struct {
		ident          string
		bound, matched bool
	}
	var guards []guardRecord
	for i := range lines {
		line := strings.TrimSpace(code[i])
		if !live[i] {
			continue
		}
		// Close regions ended by this line. A selector guard line of an
		// `} else if` chain carries the closing braces of the previous
		// branch, so its chain level is the line's depth minus the leading
		// close braces; every region at or outside that level ends here.
		// Any other line ends the regions whose depth returns to (or
		// below) the region's pre-depth after the line.
		// Once the selected path has provably terminated, nothing later can
		// constrain the entry: skip all recognition and reporting.
		if terminated {
			continue
		}
		// Advance an open multi-line condition. On its closing parenthesis
		// the joined condition is classified like a single-line guard: a
		// matched selector member opens a selected region, anything else
		// opens an unproven branch region (with an explicit branch unknown
		// only when the condition is not classifiable).
		if condOpen {
			var closeIdx int
			condBal, condQuote, closeIdx = jsParenBalance(code[i], condBal, condQuote)
			if condBal <= 0 {
				condOpen = false
				rest := ""
				cond := condText
				if closeIdx >= 0 {
					cond += code[i][:closeIdx]
					rest = strings.TrimSpace(code[i][closeIdx+1:])
				} else {
					cond += code[i]
				}
				// A condition that reduces to the same selector shape as a
				// single-line guard is provably classifiable: join the
				// lines and apply the identical guard logic, so a chain
				// member like `} else if (\n command === "package"\n)`
				// selects or rejects exactly like its one-line form.
				braceless := rest == ""
				classified := false
				if ident, lit, ok := jsGuardIdent("if (" + cond + ")"); ok {
					classified = true
					n, bound := lookupBinding(ident, i)
					if dead[ident] {
						bound = false
					}
					matched := false
					if bound && n-2 >= 0 && n-2 < len(args) {
						matched = args[n-2] == lit
					}
					if chainMatch[condPre] {
						matched = false // superseded by an earlier chain member
					}
					chainMatch[condPre] = matched
					guards = append(guards, guardRecord{ident, bound, matched})
					stack = append(stack, region{pre: condPre, lit: lit, matched: matched, braceless: braceless && !matched})
					if matched {
						// A provably selected branch carries no branch
						// unknown — the condition is proven, not guessed.
						continue
					}
				}
				if !classified {
					r.addUnknown(e, "branch", UnknownUnparsed, p)
				} else if rest != "" && !strings.Contains(rest, "{") {
					// A classified, provably unmatched member's inline
					// consequence is the whole body: no region waits for a
					// body, and the next statement stays on the entry's path.
					continue
				}
				stack = append(stack, region{pre: condPre, matched: false, braceless: braceless})
			} else {
				condText += " " + code[i]
			}
			continue
		}
		chainPre := -1
		if _, _, ok := jsGuardIdent(code[i]); ok {
			chainPre = depth[i] - strings.Count(line[:len(line)-len(strings.TrimLeft(line, "} "))], "}")
		}
		for idx := len(stack) - 1; idx >= 0; idx-- {
			top := stack[idx]
			if top.braceless && top.bodySeen {
				if top.pre >= after[i] {
					delete(chainMatch, top.pre)
				}
				stack = stack[:idx]
				continue
			}
			if top.tryOpen {
				if top.pre >= after[i] {
					if strings.HasPrefix(line, "} catch") {
						stack[idx].caught = true // the catch clause keeps the region open
						continue
					}
					delete(chainMatch, top.pre)
					stack = stack[:idx]
					continue
				}
				break
			}
			if top.braceless && !top.bodySeen {
				break // a braceless region stays open until its body statement
			}
			if chainPre >= 0 {
				if top.pre >= chainPre {
					stack = stack[:idx]
					continue
				}
				break
			}
			if top.pre >= after[i] {
				delete(chainMatch, top.pre)
				stack = stack[:idx]
				continue
			}
			break
		}
		// A braceless region's body is the next significant statement: the
		// first live line after the guard marks it seen; the region closes
		// once that statement's depth (and any block it opens) returns.
		if n := len(stack); n > 0 && stack[n-1].braceless && !stack[n-1].bodySeen {
			stack[n-1].bodySeen = true
		}
		// A provable reassignment on a control-reachable line kills the
		// affected identifiers' argv bindings from here on. Lines inside a
		// function body (invocation not provable) or a provably dead branch
		// cannot have executed before the guard and are ignored.
		inFn, inDead := false, false
		for _, f := range stack {
			if f.fn {
				inFn = true
			}
			if f.dead {
				inDead = true
			}
		}
		if !inFn && !inDead {
			for id := range bind {
				if jsReassigned(line, id) {
					dead[id] = true
				}
			}
		}
		// Termination detection: a terminating statement on the proven path,
		// outside any try block (a try-with-catch recovers throws), proves
		// the rest of the entry unreachable. Nothing after this line may
		// contribute a fact or an unknown.
		if !terminated && !inFn && !inDead && onPath(i) {
			inTry := false
			for _, f := range stack {
				if f.tryOpen {
					inTry = true
					break
				}
			}
			if !inTry && jsTerminatingStatement(line) {
				terminated = true
				continue
			}
		}
		// A multi-line `if`/`else if` condition opens here: its own line
		// and the condition continuation lines are handled by the pending
		// state above. Balanced conditions fall through to the normal
		// guard handling below.
		if bal, quote, text, opens := jsConditionOpens(code[i]); opens {
			// The region's pre-depth is the depth before the line's leading
			// close braces: on `} else if (` the previous chain member's
			// block already closed on this line, and the consequence block
			// following the closing parenthesis lives at that outer depth.
			// Counting the leading `}` would end the region at its first
			// body statement and leak the unselected member's guards as
			// hard facts or let its throw terminate the entry's path.
			pre := depth[i]
			for t := strings.TrimSpace(code[i]); strings.HasPrefix(t, "}"); t = strings.TrimSpace(t[1:]) {
				pre--
			}
			condOpen, condPre, condBal, condQuote, condText = true, pre, bal, quote, text
			continue
		}
		// A selector guard line opens a region (and closes the previous
		// member of its chain above).
		if ident, lit, ok := jsGuardIdent(code[i]); ok {
			if chainPre < 0 {
				chainPre = depth[i]
			}
			n, bound := lookupBinding(ident, i)
			if dead[ident] {
				bound = false
			}
			matched := false
			if bound && n-2 >= 0 && n-2 < len(args) {
				matched = args[n-2] == lit
			}
			// An if/else-if chain executes exactly one branch: once an earlier
			// member of the chain at this level is provably matched, every
			// later member is dead and its body cannot be entry control flow.
			earlierMatched := chainMatch[chainPre]
			if earlierMatched {
				matched = false
				guards = append(guards, guardRecord{ident, bound, false})
				stack = append(stack, region{pre: chainPre, lit: lit, dead: true})
				continue
			}
			chainMatch[chainPre] = matched
			guards = append(guards, guardRecord{ident, bound, matched})
			stack = append(stack, region{pre: chainPre, lit: lit, matched: matched})
			continue
		}
		// A function declaration opens a region: a direct entry function's
		// body is entry control flow (provably invoked); any other function
		// body is unreachable — reachability of its calls is not proven.
		if jsOpensFunction(line) {
			fn := true
			if depth[i] == 0 {
				if _, ok := jsFuncDecl(line); ok {
					for _, rg := range entryFnRanges {
						if rg[0] == i {
							fn = false
							break
						}
					}
				}
			}
			stack = append(stack, region{pre: depth[i], fn: fn, matched: !fn})
			continue
		}
		// A platform guard `if` is fully handled by jsPlatformGuard below
		// (its own fact or unknown); it opens no generic branch region.
		// A `try {` block opens a region: its body executes normally, but a
		// `throw` inside it is recovered by a following catch clause, so a
		// platform guard inside a try-with-catch provably does NOT terminate
		// on mismatch — the consequence must stay an explicit unknown.
		if t := strings.TrimPrefix(strings.TrimSpace(line), "export "); t == "try {" || strings.HasPrefix(t, "try {") {
			stack = append(stack, region{pre: depth[i], matched: true, tryOpen: true})
			continue
		}
		if _, _, saw := jsPlatformGuard(line); !saw {
			if cond, ok := jsIfCondition(line); ok {
				// A single-line condition decided statically: `false` is
				// provably dead (body skipped, no unknown), `true` is
				// provably on the path. Any other non-selector condition is
				// an unproven branch: the body is skipped, not negated, and
				// the branch stays an explicit unknown. A condition spanning
				// several lines is not classified — no region opens.
				// A braceless guard's body is its next significant statement;
				// the region must cover that line, not close on it.
				braceless := !strings.Contains(line, "{")
				switch strings.TrimSpace(strings.Trim(cond, "()")) {
				case "false":
					stack = append(stack, region{pre: depth[i], matched: false, dead: true, braceless: braceless})
					continue
				case "true":
					stack = append(stack, region{pre: depth[i], matched: true, braceless: braceless})
					continue
				default:
					stack = append(stack, region{pre: depth[i], matched: false, braceless: braceless})
					r.addUnknown(e, "branch", UnknownUnparsed, p)
					continue
				}
			}
		}
		if !onPath(i) {
			continue
		}
		// A direct runtime platform comparison on a selected, provably
		// reachable line is a hard platform constraint with the script as
		// origin only when a mismatch provably terminates: the guard's own
		// consequence statement (same-line remainder, or for a braceless
		// guard the next significant line) throws or exits. An `&&` chain
		// of comparisons does not prove each dimension individually hard —
		// only an `||` (or single) guard does. A non-terminating comparison
		// stays an explicit unknown for Team review.
		if facts, conj, saw := jsPlatformGuard(line); saw {
			caught := false
			for _, f := range stack {
				if f.tryOpen && f.caught {
					caught = true
				}
			}
			// The catch clause of an enclosing try appears after the throw in
			// a single pass: scan forward inside each enclosing try block for
			// its `} catch` before trusting a terminating throw.
			for _, f := range stack {
				if !f.tryOpen || caught {
					continue
				}
				for j := i + 1; j < len(code); j++ {
					if after[j] < f.pre {
						break
					}
					// The catch line's after-depth stays pre+1 (its `}` closes
					// the try, its `{` opens the catch), so the prefix decides.
					if strings.HasPrefix(strings.TrimSpace(code[j]), "} catch") {
						caught = true
						break
					}
				}
			}
			if len(facts) > 0 && (conj == "" || conj == "||") && jsGuardTerminates(code, i) && !caught {
				for _, pf := range facts {
					r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: pf})
				}
			} else {
				r.addUnknown(e, "platform", UnknownUnparsed, p)
			}
		}
		if jsExecsPython(line) {
			r.pythonEntry(e, "python3", path.Dir(p))
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch programName(fields[0]) {
		case "npm", "npx", "node", "pnpm", "yarn":
			r.nodeEntry(e, programName(fields[0]), path.Dir(p), true)
		case "go":
			r.goEntry(e, path.Dir(p))
		case "python", "python3":
			r.pythonEntry(e, programName(fields[0]), path.Dir(p))
		}
	}
	// Branch selection: if the script has selector guards but none is
	// argv-bound and matched by this entry, the branch dimension is
	// explicitly unknown — never a hard fact the entry may not reach.
	if len(guards) > 0 {
		matched := false
		for _, g := range guards {
			if g.bound && g.matched {
				matched = true
			}
		}
		if !matched {
			tool := ""
			for _, g := range guards {
				if !g.bound {
					tool = g.ident // an unprovably bound selector variable
					break
				}
			}
			if tool == "" && len(args) > 0 {
				tool = args[0]
			}
			r.addUnknown(e, tool, UnknownUnparsed, p)
		}
	}
}

// jsArgvBindings returns the provable argv bindings declared on one
// line: either the exact shape `const|let|var IDENT = process.argv[N];`
// (one binding) or the destructuring `const|let|var [A, B, ...] =
// process.argv.slice(N);` (positional bindings from N). Anything else
// (computed indices, arbitrary expressions) is not a provable argv
// binding and yields nil. Reachability is the caller's concern: only
// provably reachable statements may be scanned.
func jsArgvBindings(line string) map[string]int {
	s := strings.TrimSpace(line)
	for _, kw := range []string{"const ", "let ", "var "} {
		if !strings.HasPrefix(s, kw) {
			continue
		}
		rest := strings.TrimSpace(s[len(kw):])
		id, rhs, ok := strings.Cut(rest, "=")
		if !ok {
			return nil
		}
		id = strings.TrimSpace(id)
		rhs = strings.TrimSuffix(strings.TrimSpace(rhs), ";")
		// Destructuring: `const [a, b, ...] = process.argv.slice(N)` binds
		// each identifier positionally from N.
		if strings.HasPrefix(id, "[") {
			j := strings.Index(id, "]")
			if j < 0 {
				return nil
			}
			ids := strings.Split(id[1:j], ",")
			for _, one := range ids {
				if !isIdentifier(strings.TrimSpace(one)) {
					return nil
				}
			}
			if !strings.HasPrefix(rhs, "process.argv.slice(") || !strings.HasSuffix(rhs, ")") {
				return nil
			}
			n := rhs[len("process.argv.slice(") : len(rhs)-1]
			v, err := strconv.Atoi(strings.TrimSpace(n))
			if err != nil || strings.TrimSpace(n) != strconv.Itoa(v) {
				return nil
			}
			out := map[string]int{}
			for i, one := range ids {
				out[strings.TrimSpace(one)] = v + i
			}
			return out
		}
		if strings.Contains(id, ",") {
			return nil
		}
		if !isIdentifier(id) {
			return nil
		}
		if strings.HasPrefix(rhs, "process.argv[") && strings.HasSuffix(rhs, "]") {
			n := rhs[len("process.argv[") : len(rhs)-1]
			if v, err := strconv.Atoi(n); err == nil && strings.TrimSpace(n) == strconv.Itoa(v) {
				return map[string]int{id: v}
			}
		}
		return nil
	}
	return nil
}

// jsOpensFunction reports whether a line starts a function declaration or
// expression whose body is a brace block: `function name(...) {`,
// `async function ... {`, `name = function (...) {` or an arrow
// `(...) => {` / `x => {`. Reachability of such a body is not proven.
// jsFuncDecl reports whether a line declares a named function —
// `function NAME(...)` or `async function NAME(...)` — and returns the
// name.
func jsFuncDecl(line string) (string, bool) {
	t := strings.TrimPrefix(line, "export ")
	if rest, ok := strings.CutPrefix(t, "async function "); ok {
		t = rest
	} else if rest, ok := strings.CutPrefix(t, "function "); ok {
		t = rest
	} else {
		return "", false
	}
	name, rest, _ := strings.Cut(t, "(")
	name = strings.TrimSpace(name)
	if !isIdentifier(name) || !strings.HasPrefix(rest, ")") {
		return "", false
	}
	return name, true
}

// jsDirectCall reports whether a statement is a direct invocation of a
// named function — `NAME(...` at statement start, allowing a `.catch`
// chain (e.g. the run-as-main idiom `main().catch(...)`). Control keywords
// are excluded.
func jsDirectCall(line string) (string, bool) {
	t := strings.TrimSpace(line)
	t = strings.TrimPrefix(t, "await ")
	name := ""
	for _, c := range t {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '$' || c >= '0' && c <= '9' && name != "" {
			name += string(c)
			continue
		}
		break
	}
	switch name {
	case "", "if", "for", "while", "switch", "catch", "return", "throw", "function", "await", "const", "let", "var":
		return "", false
	}
	if strings.HasPrefix(t[len(name):], "(") {
		return name, true
	}
	return "", false
}

func jsOpensFunction(line string) bool {
	t := strings.TrimPrefix(line, "export ")
	t = strings.TrimPrefix(t, "default ")
	if strings.HasPrefix(t, "function ") || strings.HasPrefix(t, "async function ") {
		return true
	}
	if strings.Contains(t, "= function") {
		return true
	}
	return strings.Contains(t, "=> {")
}

// jsGuardIdent reports whether a line opens a branch with the simple
// guard `identifier === "literal"` (either operand order) and returns the
// identifier and literal. Quotes, operators or extra comparisons beyond
// this exact shape yield no match — the branch then stays unknown.
func jsGuardIdent(line string) (string, string, bool) {
	s := strings.TrimSpace(line)
	// Strip the `}` / `else` / `if` chain prefixes one trimmed token at a
	// time, so any `} else if (...)` leading shape reduces to the bare
	// condition.
	for {
		t := strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(t, "}"):
			s = strings.TrimSpace(strings.TrimPrefix(t, "}"))
		case strings.HasPrefix(t, "else "):
			s = strings.TrimSpace(strings.TrimPrefix(t, "else"))
		case strings.HasPrefix(t, "if "), strings.HasPrefix(t, "if("):
			s = strings.TrimSpace(strings.TrimPrefix(t, "if"))
		default:
			s = t
			goto stripped
		}
	}
stripped:
	s = strings.TrimPrefix(s, "(")
	if i := strings.Index(s, ")"); i >= 0 && !strings.Contains(strings.TrimPrefix(s, "("), "(") {
		s = s[:i]
	} else {
		s = strings.TrimSuffix(s, " {")
	}
	for _, op := range []string{"===", "=="} {
		lhs, rest, found := strings.Cut(s, op)
		if !found {
			continue
		}
		if op == "==" {
			rest = strings.TrimPrefix(rest, "=") // == vs ===
		}
		rhs := rest
		lhs, rhs = strings.TrimSpace(lhs), strings.TrimSpace(rhs)
		if isIdentifier(lhs) && isQuotedLiteral(rhs) {
			return lhs, unquote(rhs), true
		}
		if isIdentifier(rhs) && isQuotedLiteral(lhs) {
			return rhs, unquote(lhs), true
		}
	}
	return "", "", false
}

// nextSignificantLine returns the next non-empty, non-comment line after
// index i — the continuation line of an if statement whose guard ends the
// line — or "".
func nextSignificantLine(lines []string, i int) string {
	for j := i + 1; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		return t
	}
	return ""
}

// jsTerminates was replaced by jsGuardTerminates (provable ownership of
// the terminating statement and conjunction semantics).

// jsGuardTerminates reports whether the platform guard opening on line i
// provably terminates on mismatch: the guard's own consequence statement —
// the same-line remainder after the condition's closing parenthesis (for a
// block, the block's first significant statement; for a braceless guard
// with no same-line consequence, the next significant line) — is exactly a
// `throw ...` or `process.exit(...)` statement. Unrelated statements later
// in the enclosing block never count.
func jsGuardTerminates(lines []string, i int) bool {
	line := lines[i]
	open := strings.Index(line, "(")
	if open < 0 {
		return false
	}
	// Find the closing parenthesis that matches the guard's condition.
	closeIdx := -1
	for j, n := open+1, 1; j < len(line); j++ {
		switch line[j] {
		case '(':
			n++
		case ')':
			n--
			if n == 0 {
				closeIdx = j
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return false
	}
	rest := strings.TrimSpace(line[closeIdx+1:])
	rest = strings.TrimPrefix(rest, "{") // block form: first statement decides
	if rest != "" {
		return jsIsTerminating(rest)
	}
	return jsIsTerminating(nextSignificantLine(lines, i))
}

// jsIsTerminating reports whether s is exactly a terminating statement: a
// `throw ...` or `process.exit(...)` expression. A statement starting with
// anything else (console.warn, awaits, assignments) is not provable.
func jsIsTerminating(s string) bool {
	t := strings.TrimSpace(s)
	return strings.HasPrefix(t, "throw ") || strings.HasPrefix(t, "throw(") ||
		strings.HasPrefix(t, "process.exit(")
}

// jsPlatformGuard inspects an `if` guard line for process.platform /
// process.arch comparisons. It returns the provable hard constraints, how
// they are joined ("" single comparison, "||" disjunction — each
// comparison alone triggers the consequence, so each dimension is provably
// hard on termination — "&&" conjunction, or "mixed" both), and whether
// the condition contains any platform comparison at all, including shapes
// it cannot prove (non-literal operands, ===, conjunctions, mixed joins).
// Only `if` statements are branch guards; any other statement is not.
func jsPlatformGuard(line string) (facts []string, conj string, saw bool) {
	cond, ok := jsIfCondition(line)
	if !ok {
		return nil, "", false
	}
	parts := []string{""}
	for i := 0; i < len(cond); {
		switch {
		case strings.HasPrefix(cond[i:], "&&"):
			if conj == "||" {
				conj = "mixed"
			} else if conj == "" {
				conj = "&&"
			}
			parts = append(parts, "")
			i += 2
		case strings.HasPrefix(cond[i:], "||"):
			if conj == "&&" {
				conj = "mixed"
			} else if conj == "" {
				conj = "||"
			}
			parts = append(parts, "")
			i += 2
		default:
			parts[len(parts)-1] += cond[i : i+1]
			i++
		}
	}
	for _, part := range parts {
		t := strings.TrimSpace(part)
		if f, ok := platformComparison(t); ok {
			facts = append(facts, f)
			saw = true
		} else if mentionsPlatformComparison(t) {
			saw = true
		}
	}
	return facts, conj, saw
}

// jsIfCondition reports whether the line is an `if` statement — after
// stripping a `} else` chain prefix — and returns its parenthesized
// condition. Any other statement is not a branch guard.
func jsIfCondition(line string) (string, bool) {
	s := strings.TrimSpace(line)
	sawIf := false
	for {
		t := strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(t, "}"):
			s = strings.TrimSpace(strings.TrimPrefix(t, "}"))
		case strings.HasPrefix(t, "else "):
			s = strings.TrimSpace(strings.TrimPrefix(t, "else"))
		case strings.HasPrefix(t, "if "), strings.HasPrefix(t, "if("):
			s = strings.TrimSpace(strings.TrimPrefix(t, "if"))
			sawIf = true
		default:
			if !sawIf {
				return "", false
			}
			goto stripped
		}
	}
stripped:
	open := strings.Index(s, "(")
	if open < 0 {
		return "", false
	}
	closeIdx := -1
	for j, n := open+1, 1; j < len(s); j++ {
		switch s[j] {
		case '(':
			n++
		case ')':
			n--
			if n == 0 {
				closeIdx = j
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return "", false
	}
	return s[open+1 : closeIdx], true
}

// platformComparison parses exactly `process.platform|arch !== "lit"`
// (or `!=`) and returns the dimension constraint. Reversed operand order,
// === comparisons and non-literal operands are not provable hard facts.
func platformComparison(t string) (string, bool) {
	for _, kind := range [][2]string{{"process.platform", "os="}, {"process.arch", "cpu="}} {
		if !strings.HasPrefix(t, kind[0]) {
			continue
		}
		rest := strings.TrimSpace(t[len(kind[0]):])
		switch {
		case strings.HasPrefix(rest, "!=="):
			rest = strings.TrimSpace(rest[3:])
		case strings.HasPrefix(rest, "!="):
			rest = strings.TrimSpace(rest[2:])
		default:
			return "", false
		}
		if isQuotedLiteral(rest) {
			return kind[1] + unquote(rest), true
		}
		return "", false
	}
	return "", false
}

// mentionsPlatformComparison reports whether s compares process.platform
// or process.arch with an equality operator in a shape platformComparison
// cannot prove. A bare mention without an equality (e.g. concatenation)
// is not a comparison.
func mentionsPlatformComparison(s string) bool {
	if !strings.Contains(s, "process.platform") && !strings.Contains(s, "process.arch") {
		return false
	}
	return strings.Contains(s, "!") && strings.Contains(s, "=") || strings.Contains(s, "==")
}

func isIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == '$':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func isQuotedLiteral(s string) bool {
	return len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"')
}

func unquote(s string) string { return strings.Trim(s, "\"") }

// simpleLiteral reports whether s is a plain subcommand token usable for
// guard matching.
func simpleLiteral(s string) bool { return simplePath(s) } // retained for shell argv tokens

// jsExecsPython reports whether a line invokes python through a simple
// exec("python...", ...) call.
func jsExecsPython(line string) bool {
	i := strings.Index(line, "exec(")
	if i < 0 {
		return false
	}
	rest := strings.TrimSpace(line[i+len("exec("):])
	return isQuotedLiteral(rest) && strings.HasPrefix(unquote(rest), "python")
}

// readFileQuiet reads without recording unknowns (used for probing only).
func (r *resolver) readFileQuiet(p string) (string, readStatus) {
	f, err := r.reader.Read(r.ctx, p)
	switch {
	case err == nil && f.Complete:
		return string(f.Data), readOK
	case err == nil:
		return string(f.Data), readTruncated
	case errors.Is(err, ErrNotFound):
		return "", readMissing
	default:
		return "", readError
	}
}

// nearestFile reads name from dir or its nearest ancestor with the file.
// It returns the content, status and the path actually used. Truncated or
// errored reads are recorded as unknowns for the entry.
func (r *resolver) nearestFile(e Entry, dir, name string) (string, readStatus, string) {
	d := dir
	for i := 0; i <= maxAncestorDepth; i++ {
		p := nearestPath(d, name)
		f, err := r.reader.Read(r.ctx, p)
		if !errors.Is(err, ErrNotFound) {
			var st readStatus
			switch {
			case err == nil && f.Complete:
				return string(f.Data), readOK, p
			case err == nil:
				r.addUnknown(e, "", UnknownTruncated, p)
				st = readTruncated
			default:
				r.addUnknown(e, "", UnknownError, p)
				st = readError
			}
			return "", st, p
		}
		if d == "." || d == "/" || d == "" {
			break
		}
		d = path.Dir(d)
	}
	return "", readMissing, ""
}

// nearestPath joins dir and name relative to the repository root.
func nearestPath(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return path.Join(dir, name)
}

func firstField(src string) string {
	return strings.TrimSpace(strings.SplitN(src, "\n", 2)[0])
}

// traceLines splits a script into its bounded top-level lines.

// recordConflicts groups a step's hard facts by tool and dimension and
// reports a group only when it contains two different exact pins of the
// same dimension — the one case where the intersection is provably empty.
// Dimensions are kept separate: a lock-file existence fact, an os pin and
// a cpu pin are never compared against each other or against a version
// pin; constraints whose intersection cannot be proven empty (ranges,
// wildcards, mixed forms) stay as facts without a conflict, keeping the
// uncertainty instead of guessing. A conflict names every source, so a
// known empty intersection locates its files.
func (r *resolver) recordConflicts() {
	type key struct {
		entry int
		tool  string
	}
	byStep := map[key][]Fact{}
	var keys []key
	for _, f := range r.snap.Facts {
		if f.Kind != FactHard {
			continue
		}
		k := key{f.Origin.Entry, f.Tool}
		if _, seen := byStep[k]; !seen {
			keys = append(keys, k)
		}
		byStep[k] = append(byStep[k], f)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].entry != keys[j].entry {
			return keys[i].entry < keys[j].entry
		}
		return keys[i].tool < keys[j].tool
	})
	for _, k := range keys {
		fs := byStep[k]
		if len(fs) < 2 {
			continue
		}
		// Partition the step's facts into comparable dimensions: version
		// pins, os pins and cpu pins. A lock-file existence fact is its own
		// dimension and never conflicts with anything.
		dims := map[string][]Fact{}
		var order []string
		for _, f := range fs {
			dim, ok := factDimension(f)
			if !ok {
				continue
			}
			if _, seen := dims[dim]; !seen {
				order = append(order, dim)
			}
			dims[dim] = append(dims[dim], f)
		}
		for _, dim := range order {
			vers := dims[dim]
			seen := map[string]bool{}
			for _, f := range vers {
				seen[f.Constraint] = true
			}
			if len(vers) < 2 || len(seen) < 2 {
				continue
			}
			// Conflict only when the dimension's constraints provably have
			// an empty intersection: distinct exact pins, an exact pin that
			// violates a simple comparator range, or disjoint inclusion
			// sets. Otherwise the facts stay without a conflict verdict.
			files, ok := provableEmpty(dim, vers)
			if !ok {
				continue
			}
			r.snap.Conflicts = append(r.snap.Conflicts, Conflict{
				Facts: vers,
				Note:  "same step declares different exact " + dim + " values: " + strings.Join(files, ", "),
			})
		}
	}
}

// factDimension classifies a hard fact into one comparable dimension:
// "version", "os" or "cpu". Lock-file existence facts are not comparable
// and return false.
func factDimension(f Fact) (string, bool) {
	switch {
	case strings.HasPrefix(f.Constraint, "lockfile "):
		return "", false
	case strings.HasPrefix(f.Constraint, "os=") || strings.HasPrefix(f.Constraint, "os!="):
		return "os", true
	case strings.HasPrefix(f.Constraint, "cpu=") || strings.HasPrefix(f.Constraint, "cpu!="):
		return "cpu", true
	default:
		return "version", true
	}
}

// dimValue strips the dimension prefix ("os=", "cpu=") from a
// platform constraint, leaving the value to test for exactness. Version
// constraints are returned unchanged — a range like ">=22" must not lose
// its comparator.
func dimValue(dim, s string) string {
	if dim == "os" || dim == "cpu" {
		return strings.TrimPrefix(s, dim+"=")
	}
	return s
}

// plainToken reports whether s is a single plain identifier value (an os
// or cpu pin such as "linux", "win32", "x64") with no comparators,
// separators or wildcards.
func plainToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' || c == '.' || c == '-':
		default:
			return false
		}
	}
	return true
}

// exactVersion reports whether s is a bare exact version pin (e.g.
// "1.27.4", "v26.13.0") with no range, comparison or wildcard syntax.
func exactVersion(s string) bool {
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= '0' && c <= '9':
		case (c >= 'a' && c <= 'z' || c == '-' || c == '+' || c == '.') && i > 0:
		default:
			return false
		}
	}
	return true
}

// provableEmpty reports whether a dimension's hard facts provably have an
// empty intersection, and returns every source file either way. Version
// dimensions: distinct version pins conflict only when neither refines
// the other (a shorter pin is a compatibility line of a longer one); an
// exact pin that violates a simple comparator range (>=, >, <=, <, =)
// conflicts; ranges alone are not provable. Platform dimensions: disjoint
// inclusion sets conflict; exclusion lists and unrecognized values keep
// the uncertainty instead of guessing a verdict.
// versionPinRefines reports whether pin a is a compatibility line that
// pin b satisfies: every component of a matches b ("1.27" refines to
// "1.27.4"). Equal-length pins with identical numbers refine each other:
// distinct spellings of one release ("v22.14.0" beside "22.14.0", which
// string deduplication cannot collapse) are the same pin, never a
// conflict.
func versionPinRefines(a, b []int) bool {
	if len(a) > len(b) {
		return false
	}
	for i, v := range a {
		if b[i] != v {
			return false
		}
	}
	return true
}

func provableEmpty(dim string, fs []Fact) ([]string, bool) {
	var files []string
	for _, f := range fs {
		files = append(files, f.Origin.File)
	}
	if dim == "version" {
		var pins [][]int
		var ranges []verRange
		for _, f := range fs {
			v := f.Constraint
			if rg, ok := parseVerRange(v); ok {
				ranges = append(ranges, rg)
				continue
			}
			n := numericVersion(v)
			if n == nil {
				return files, false
			}
			pins = append(pins, n)
		}
		// A shorter numeric pin is a compatibility line of a longer one
		// (go.mod "go 1.27" beside engines "1.27.4", .node-version "22"
		// beside "22.14.0"): the intersection is the refined line, never
		// empty. Pins conflict only when neither refines the other. A short
		// pin beside a comparator range conflicts only when the range is
		// provably disjoint from the pin's whole line — the line's minimum
		// is neither the release actually selected nor its upper bound
		// ("22" beside ">=22.14.0" keeps releases on the line, "22" beside
		// "<22.15.0" excludes its upper ones).
		for i := 0; i < len(pins); i++ {
			for j := i + 1; j < len(pins); j++ {
				if !versionPinRefines(pins[i], pins[j]) && !versionPinRefines(pins[j], pins[i]) {
					return files, true
				}
			}
			for _, rg := range ranges {
				if len(pins[i]) < 3 {
					if lineRangeDisjoint(pins[i], rg) {
						return files, true
					}
					continue
				}
				if !satisfies(pins[i], rg) {
					return files, true
				}
			}
		}
		return files, false
	}
	// os/cpu: inclusion sets; an exclusion list never yields a verdict.
	var acc map[string]bool
	for _, f := range fs {
		if strings.HasPrefix(f.Constraint, dim+"!=") {
			return files, false
		}
		cur := map[string]bool{}
		for _, v := range strings.Split(dimValue(dim, f.Constraint), "|") {
			if !plainToken(v) {
				return files, false
			}
			cur[v] = true
		}
		if acc == nil {
			acc = cur
			continue
		}
		inter := map[string]bool{}
		for v := range cur {
			if acc[v] {
				inter[v] = true
			}
		}
		acc = inter
	}
	return files, len(acc) == 0
}

// verRange is a simple semver comparator range: operator and numeric
// version.
type verRange struct {
	op string
	v  []int
}

// parseVerRange parses a constraint of the form ">=1.2", ">2", "<=3.4.5",
// "<5" or "=6" (a leading "v" is allowed). Anything else — bare pins,
// wildcards, compound ranges — yields no match and stays unprovable.
func parseVerRange(s string) (verRange, bool) {
	s = strings.TrimSpace(s)
	var op string
	for _, cand := range []string{">=", "<=", ">", "<", "="} {
		if strings.HasPrefix(s, cand) {
			op = cand
			s = strings.TrimPrefix(s, cand)
			break
		}
	}
	if op == "" {
		return verRange{}, false
	}
	if n := numericVersion(s); n != nil {
		return verRange{op: op, v: n}, true
	}
	return verRange{}, false
}

// numericVersion parses a bare dotted numeric version ("26.13.0",
// "1.27"); nil when s is not one — ranges, wildcards and pre-release
// tags stay unprovable rather than guessed.
func numericVersion(s string) []int {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		if p == "" {
			return nil
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return nil
			}
			n = n*10 + int(c-'0')
		}
		out[i] = n
	}
	return out
}

// cmpVersions compares two dotted numeric versions, padding with zeros.
func cmpVersions(a, b []int) int {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// satisfies reports whether a numeric version satisfies a simple range.
func satisfies(v []int, rg verRange) bool {
	c := cmpVersions(v, rg.v)
	switch rg.op {
	case ">=":
		return c >= 0
	case ">":
		return c > 0
	case "<=":
		return c <= 0
	case "<":
		return c < 0
	default: // "="
		return c == 0
	}
}

// lineRangeDisjoint reports whether a comparator range provably has no
// common release with a short pin's compatibility line: the line covers
// [min(line), next line up) ("22" covers [22.0.0, 23.0.0), "22.14" covers
// [22.14.0, 22.15.0)), so the intersection is empty exactly when the
// range's bound lies wholly outside that interval.
func lineRangeDisjoint(pin []int, rg verRange) bool {
	if len(pin) == 0 || len(pin) >= 3 || len(rg.v) == 0 {
		return false
	}
	min := make([]int, 3)
	copy(min, pin)
	upper := make([]int, 3)
	copy(upper, pin)
	upper[len(pin)-1]++
	bound := make([]int, 3)
	copy(bound, rg.v)
	switch rg.op {
	case ">", ">=":
		// Every release on the line is below upper; the range is empty
		// exactly when its bound is at or above that boundary.
		return cmpVersions(bound, upper) >= 0
	case "<":
		return cmpVersions(bound, min) <= 0
	case "<=":
		return cmpVersions(bound, min) < 0
	default: // "="
		return cmpVersions(bound, min) < 0 || cmpVersions(bound, upper) >= 0
	}
}
