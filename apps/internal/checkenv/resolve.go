package checkenv

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"sort"
	"strings"
)

// Resolve derives per-step environment facts for the given ordered entries
// from a snapshot's declared files (design §3). It applies only explicit,
// statically traceable declarations:
//
//   - nearest ancestor .node-version / .python-version constrains the
//     matching interpreter family;
//   - nearest ancestor go.mod's go directive constrains `go`;
//   - nearest ancestor package.json's engines (node, os, cpu) and
//     packageManager constrain the matching package-manager entry. A
//     packageManager for one manager never applies to another manager's
//     entry (root pnpm does not override an npm entry);
//   - the lock file matching the entry's package manager, in the entry's
//     directory or an ancestor, is recorded; a missing one is an unknown,
//     not a failed constraint;
//   - a script named by the argv (shell, Python, .mjs/.js) is traced
//     statically and bounded: known tool invocations on its top-level
//     lines derive facts with the script's file origin. Shell scripts
//     shift the working directory on unambiguous `cd` lines only (a
//     literal path, or the `cd "$(dirname "$0")"` script-dir idiom);
//     anything dynamic leaves the cwd unknown. A .mjs/.js script named
//     by a node entry is branch-aware: a simple `identifier ===
//     "literal"` guard matched by the entry's first extra argv token
//     selects that branch's own declarations (a direct process.platform
//     / process.arch guard there is a hard platform constraint);
//     unmatched or absent selections stay unknown. The resolver never
//     executes repository code and never interprets beyond these
//     conservative patterns.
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

// shDashC resolves a `sh -c '<command>'` entry when the command is the
// common deterministic form `cd <literal-path> && <tool ...>`: the
// sub-directory is unambiguous, so the remaining argv is resolved in it.
// Anything else (variables, pipes, multiple statements) is dynamic cwd —
// an explicit unknown, never a guess.
func (r *resolver) shDashC(e Entry, cmd, dir string) {
	tokens := strings.Fields(cmd)
	if len(tokens) >= 4 && tokens[0] == "cd" && tokens[2] == "&&" && simplePath(tokens[1]) {
		r.resolveArgv(e, tokens[3:], path.Join(dir, tokens[1]))
		return
	}
	r.addUnknown(e, "-c", UnknownUnparsed, "")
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
			for _, osName := range pkg.Engines.OS {
				r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=" + osName})
			}
			for _, cpu := range pkg.Engines.CPU {
				r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=" + cpu})
			}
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
	// lines. A dynamic cd leaves the cwd unknown; subsequent commands then
	// derive no directory-relative facts rather than wrong ones.
	cwd := path.Dir(p)
	cwdKnown := true
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "cd" {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "cd"))
			switch {
			case isScriptDirIdiom(rest):
				cwd = path.Dir(p)
			case simplePath(rest):
				cwd = path.Join(cwd, rest)
			default:
				cwdKnown = false
				r.addUnknown(e, "cwd", UnknownUnparsed, p)
			}
			continue
		}
		if !cwdKnown {
			continue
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
}

// isScriptDirIdiom reports whether tok is the unambiguous `cd
// "$(dirname "$0")"` idiom (with any single-level quoting): the command
// runs in the script's own directory, which is statically known.
func isScriptDirIdiom(tok string) bool {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(tok), "\"", ""), "'", "") == "$(dirname $0)"
}

// traceJS derives facts from a bounded .mjs/.js listing. Branch selection
// is conservative: a guard line of the exact form `identifier ===
// "literal"` (either order) opens a branch; the branch applies only when
// its literal equals the entry's first extra argv token. Declarations
// under an unmatched branch are skipped, not negated. A script with
// guards whose argv selection is absent or matches no guard leaves the
// branch dimension explicitly unknown for Team review.
func (r *resolver) traceJS(e Entry, p string, lines []string, args []string) {
	// Brace depth before each line, and after it, for branch containment
	// only. Comment lines contribute no braces.
	depth := make([]int, len(lines))
	after := make([]int, len(lines))
	d := 0
	for i, line := range lines {
		depth[i] = d
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "//") {
			d += strings.Count(line, "{") - strings.Count(line, "}")
		}
		after[i] = d
	}
	type guard struct {
		line, inner int
		lit         string
	}
	var guards []guard
	for i, line := range lines {
		if lit, ok := jsGuardLiteral(line); ok {
			guards = append(guards, guard{i, after[i], lit})
		}
	}
	// innermostGuard returns the most recently opened guard that can
	// contain line i: the latest guard whose block depth is at or below
	// the line's. A zero result means the line is treated as top-level.
	innermostGuard := func(i int) (guard, bool) {
		var best guard
		found := false
		for _, g := range guards {
			if g.line >= i || g.inner > depth[i] {
				continue
			}
			if !found || g.line > best.line {
				best = g
				found = true
			}
		}
		return best, found
	}
	selected, haveSelection := "", false
	if len(args) > 0 && simpleLiteral(args[0]) {
		selected, haveSelection = args[0], true
	}
	if len(guards) > 0 {
		matched := false
		for _, g := range guards {
			if haveSelection && g.lit == selected {
				matched = true
			}
		}
		if !haveSelection || !matched {
			// Uncertain branch: leave unknown, never assert a hard fact
			// the entry may not reach.
			r.addUnknown(e, selected, UnknownUnparsed, p)
		}
	}
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if len(guards) > 0 {
			if g, ok := innermostGuard(i); ok && (!haveSelection || g.lit != selected) {
				continue // inside an unmatched branch: not selected here
			}
		}
		// A direct runtime platform guard on a selected line is a hard
		// platform constraint with the script as origin.
		for _, pf := range jsPlatformChecks(line) {
			r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: pf})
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
}

// jsGuardLiteral reports whether a line opens a branch with the simple
// guard `identifier === "literal"` (either operand order) and returns the
// literal. Quotes, operators or extra comparisons beyond this exact shape
// yield no match — the branch then stays unknown.
func jsGuardLiteral(line string) (string, bool) {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "} ")
	s = strings.TrimPrefix(s, "else ")
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "if "))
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
			return unquote(rhs), true
		}
		if isIdentifier(rhs) && isQuotedLiteral(lhs) {
			return unquote(lhs), true
		}
	}
	return "", false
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
func simpleLiteral(s string) bool { return simplePath(s) }

// jsPlatformChecks extracts hard platform constraints from a line that
// directly compares process.platform or process.arch with !== or !=.
// Comparisons with === (a positive branch) are not recognized — their
// meaning depends on the surrounding control flow.
func jsPlatformChecks(line string) []string {
	var out []string
	for _, kind := range [][2]string{{"platform", "os="}, {"arch", "cpu="}} {
		i := strings.Index(line, "process."+kind[0])
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(line[i+len(kind[0])+len("process."):])
		if !strings.HasPrefix(rest, "!==") && !strings.HasPrefix(rest, "!=") {
			continue
		}
		if strings.HasPrefix(rest, "!==") {
			rest = rest[3:]
		} else {
			rest = rest[2:]
		}
		// The compared value is the next quoted literal.
		rest = strings.TrimSpace(rest)
		if len(rest) > 0 && rest[0] == '"' {
			if j := strings.IndexByte(rest[1:], '"'); j >= 0 {
				out = append(out, kind[1]+rest[1:1+j])
			}
		}
	}
	return out
}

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
			// Conflict only when every value in the dimension is an exact
			// pin and at least two differ — provably an empty intersection.
			// Otherwise the facts stay without a conflict verdict.
			provable := true
			for _, f := range vers {
				v := dimValue(dim, f.Constraint)
				if dim == "version" && !exactVersion(v) || dim != "version" && !plainToken(v) {
					provable = false
				}
			}
			if !provable {
				continue
			}
			var files []string
			for _, f := range vers {
				files = append(files, f.Origin.File)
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
	case strings.HasPrefix(f.Constraint, "os="):
		return "os", true
	case strings.HasPrefix(f.Constraint, "cpu="):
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
