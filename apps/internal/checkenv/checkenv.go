// Package checkenv declares the shared contract for deriving per-step
// environment facts from a project's ordered actual check entries and its
// declared files (design §3 of docs/design/runner-environments.zh-CN.md).
//
// Wave 1 of issue #1020 ships only these compile-time types and interfaces:
// no parsing, no caller wiring, no sample projects. Wave 2 implements the
// parsers, the fixed-commit Reader on the Server snapshot and the worktree
// Reader on the Team copy.
//
// Invariants the contract encodes:
//   - Check entries stay argv-shaped, exactly as configured in
//     protocol.Job.Checks; the package never rewrites them.
//   - Every fact carries file and entry provenance so a conflict names the
//     file and the entry it belongs to.
//   - Hard constraints, recommended versions, CI example versions and
//     unknowns are distinct kinds; unknown is never reported as a missing
//     hard constraint and never blocks claiming or skips a check.
//   - Derived results live in memory only. Nothing here is persisted or
//     added to the wire protocol; snapshots are re-derived per candidate.
package checkenv

import (
	"context"
	"errors"
	"sort"
)

// Entry is one ordered actual check entry. Argv is the exact argv from the
// project's ordered checks (protocol.Job.Checks) — never rewritten. Index is
// that argv's zero-based position in protocol.Job.Checks; facts, unknowns
// and conflicts reference entries by this index. Dir is the working
// directory the entry runs in, relative to the repository root ("." for the
// root).
type Entry struct {
	Index int // position in the ordered checks
	Argv  []string
	Dir   string
}

// Reader gives read-only, exact access to the files of one snapshot being
// judged. Implementations serve the fixed-commit snapshot (Server, before
// claiming) and the uncommitted worktree copy (Team, after claiming) under
// the same contract. Implementations never execute repository code.
type Reader interface {
	// Read returns the file's exact content. Missing files return
	// [ErrNotFound]; a bounded read that hit its cap returns the partial
	// bytes with Complete=false; any other failure returns the error.
	Read(ctx context.Context, path string) (File, error)
}

// File is one file read from a snapshot.
type File struct {
	Data     []byte // exact content when Complete holds
	Complete bool   // false when the read was truncated
}

// ErrNotFound reports that the path does not exist in the snapshot. The
// caller treats the file as absent: no fact is derived from it (#1222) —
// it is never a failed hard constraint.
var ErrNotFound = errors.New("checkenv: file not found in snapshot")

// FactKind distinguishes the authority of one derived fact.
type FactKind string

const (
	// FactHard is a mandatory condition for the step: intersect hard facts
	// of the same step; failing one is reported, never silently relaxed.
	FactHard FactKind = "hard"
	// FactRecommended is a suggested tool version that does not gate the
	// step by itself.
	FactRecommended FactKind = "recommended"
	// FactCIExample is a version some CI job happened to select. The
	// parsing implementation must distinguish a mere CI example from a job
	// this round actually selected — only the selected case constrains the
	// entry (design §3.1).
	FactCIExample FactKind = "ci-example"
)

// Origin names where a fact came from: the repository-relative file and the
// entry it constrains. File is empty for facts derived from an entry alone;
// Entry is -1 for facts not tied to one specific entry.
type Origin struct {
	File  string
	Entry int
}

// Fact is one per-step environment fact with provenance.
type Fact struct {
	Kind       FactKind
	Tool       string // e.g. "node", "go", "python"; tool-level facts may be ""
	Constraint string // declared constraint, verbatim, e.g. ">=1.23.0"
	Origin     Origin
}

// UnknownCause classifies why a bounded read left a fact unknown. Static
// guessing is retired (#1222): content that no deterministic rule applies
// to yields no fact and no unknown at all — the unknown kinds cover only
// real bounded-read failures.
type UnknownCause string

const (
	UnknownTruncated UnknownCause = "truncated" // bounded read hit its cap
	UnknownError     UnknownCause = "error"     // read or decode failure
)

// Unknown is one step fact a bounded read could not establish — a
// truncated or errored read. Unknowns are recorded here, never as a Fact
// kind, so "not yet known" is never misreported as a missing requirement
// and never blocks claiming or reduces the real checks. Uncovered build
// files and custom scripts produce nothing at all: the entry runs as
// configured under the trusted environment and the project's own
// configuration (#1222).
type Unknown struct {
	Tool   string
	Cause  UnknownCause
	Origin Origin
}

// Conflict records declared facts that disagree for the same step. Facts
// keep their file and entry origins so the conflict can be located and, if
// the steps can select different versions, resolved per step.
type Conflict struct {
	Facts []Fact
	Note  string
}

// Invoked is one provable managed-family invocation: during the bounded
// static trace the entry — directly, or through a script on a provable
// path — invokes a tool of the family. It is execution-preparation
// metadata for the shared contract (#1021), never a version constraint:
// an invoked family with no declared fact keeps the default release.
type Invoked struct {
	Entry  int    // the entry index that provably invokes the family
	Family string // "go" or "node"
}

// Snapshot is the in-memory result of judging one snapshot's entries. It is
// derived per candidate and never persisted: after a version file, command,
// work directory, uncommitted copy or synthesized candidate changes, the
// caller re-derives instead of reusing an old snapshot.
type Snapshot struct {
	Entries   []Entry
	Facts     []Fact
	Unknowns  []Unknown
	Conflicts []Conflict
	// Invoked records, per entry, the managed Go/Node families the entry
	// provably invokes — including through its statically traceable shell
	// and JS scripts on provable paths. Additive metadata: it never gates,
	// never selects a version and is re-derived per snapshot.
	Invoked []Invoked
}

// InvokedFamilies returns the managed families one entry provably
// invokes, in stable alphabetical order.
func (s *Snapshot) InvokedFamilies(entry int) []string {
	var out []string
	for _, f := range s.Invoked {
		if f.Entry == entry {
			out = append(out, f.Family)
		}
	}
	sort.Strings(out)
	return out
}

// StepFacts returns the facts tied to one entry index, in original order.
// It is a read helper over Facts; callers filter further by Kind.
func (s *Snapshot) StepFacts(entry int) []Fact {
	var out []Fact
	for _, f := range s.Facts {
		if f.Origin.Entry == entry {
			out = append(out, f)
		}
	}
	return out
}
