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
//     lines derive facts with the script's file origin. The resolver never
//     executes repository code and never interprets control flow.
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
	prog := programName(e.Argv[0])
	switch prog {
	case "npm", "npx", "node", "pnpm", "yarn":
		r.nodeEntry(e, prog, e.Dir, false)
	case "go":
		r.goEntry(e, e.Dir)
	case "python", "python3":
		r.pythonEntry(e, prog, e.Dir)
	case "bash", "sh":
		if len(e.Argv) > 1 {
			r.traceArg(e, e.Argv[1], 0)
		}
	default:
		r.traceArg(e, e.Argv[0], 0)
	}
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
		return
	}
	var pkg struct {
		Engines struct {
			Node string   `json:"node"`
			OS   []string `json:"os"`
			CPU  []string `json:"cpu"`
		} `json:"engines"`
	}
	if err := json.Unmarshal([]byte(src), &pkg); err != nil {
		r.addUnknown(e, "", UnknownUnparsed, p)
		return
	}
	if pkg.Engines.Node != "" {
		r.addFact(e, p, Fact{Kind: FactHard, Tool: "node", Constraint: pkg.Engines.Node})
	}
	for _, osName := range pkg.Engines.OS {
		r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: "os=" + osName})
	}
	for _, cpu := range pkg.Engines.CPU {
		r.addFact(e, p, Fact{Kind: FactHard, Tool: "platform", Constraint: "cpu=" + cpu})
	}
	// packageManager pins only its own manager's entries, and pnpm/corepack
	// resolve it up the workspace tree: walk ancestors for the nearest
	// package.json that declares it.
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
// the Team can supplement it.
func (r *resolver) traceArg(e Entry, arg string, depth int) {
	if r.budget <= 0 || depth > maxTraceDepth {
		return
	}
	prog := programName(arg)
	switch {
	case strings.HasSuffix(prog, ".sh"), strings.HasSuffix(prog, ".bash"),
		strings.HasSuffix(prog, ".py"), strings.HasSuffix(prog, ".mjs"),
		strings.HasSuffix(prog, ".js"):
		r.traceScript(e, arg)
	default:
		// gradle, make, go run of generated code, anything dynamic: not a
		// rule failure — an explicit unknown for Team-level review.
		r.addUnknown(e, prog, UnknownUnparsed, "")
	}
}

// traceScript reads a script file and derives facts from its top-level
// known-tool invocations. It never executes the script and stops at the
// bounded line and file budgets. Unreadable scripts become unknowns.
func (r *resolver) traceScript(e Entry, arg string) {
	// The argv is written from the entry's cwd: resolve the argument
	// against the entry's Dir first, then the repository root.
	p := path.Join(e.Dir, arg)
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
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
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
		case "bash", "sh":
			if len(fields) > 1 && r.budget > 0 {
				r.traceArg(e, fields[1], 1)
			}
		}
	}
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

// recordConflicts groups a step's hard facts by tool and reports the ones
// that disagree, keeping every source's fact and naming the files.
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
		seen := map[string]bool{}
		for _, f := range fs {
			seen[f.Constraint] = true
		}
		if len(seen) < 2 {
			continue
		}
		var files []string
		for _, f := range fs {
			files = append(files, f.Origin.File)
		}
		r.snap.Conflicts = append(r.snap.Conflicts, Conflict{
			Facts: fs,
			Note:  "same step declares different values: " + strings.Join(files, ", "),
		})
	}
}
