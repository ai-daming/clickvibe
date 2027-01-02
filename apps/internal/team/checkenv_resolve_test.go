package team

// Failure-path tests for the Team-side checkenv wiring (#1020): bounded
// original-file reads, escape and symlink isolation, and the fail-open
// contract — unknown or failed derivations never change the formal checks.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

// sinkEvents extracts the logged texts from a memSink.s recorded events.
func sinkEvents(sink *memSink) []string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	events := sink.events
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Text)
	}
	return out
}

func TestWorktreeReaderReadsExactAndBounds(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".node-version"), []byte("26.13.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("a", checkenv.ReadCap+17)
	if err := os.WriteFile(filepath.Join(root, "apps", "web", "package-lock.json"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newWorktreeReader(root)
	ctx := context.Background()

	f, err := r.Read(ctx, ".node-version")
	if err != nil || !f.Complete || string(f.Data) != "26.13.0\n" {
		t.Fatalf("exact read: file=%+v err=%v", f, err)
	}

	f, err = r.Read(ctx, "apps/web/package-lock.json")
	if err != nil || f.Complete || len(f.Data) != checkenv.ReadCap {
		t.Fatalf("bounded read: complete=%v len=%d err=%v", f.Complete, len(f.Data), err)
	}
}

func TestWorktreeReaderMissingReturnsNotFound(t *testing.T) {
	root := t.TempDir()
	r := newWorktreeReader(root)
	if _, err := r.Read(context.Background(), "missing.lock"); !errors.Is(err, checkenv.ErrNotFound) {
		t.Fatalf("missing: want ErrNotFound, got %v", err)
	}
}

func TestWorktreeReaderRefusesEscapesAndSymlinks(t *testing.T) {
	root := t.TempDir()
	secret := t.TempDir()
	if err := os.WriteFile(filepath.Join(secret, "leak.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "sub", "escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	r := newWorktreeReader(root)
	ctx := context.Background()
	for _, path := range []string{
		"../outside.txt",
		"/abs/path.txt",
		"",
		"sub/escape/leak.txt", // symlink escaping the copy
	} {
		if _, err := r.Read(ctx, path); err == nil || errors.Is(err, checkenv.ErrNotFound) {
			t.Fatalf("path %q: want refusal, got err=%v", path, err)
		}
	}
}

func TestWorktreeReaderUnreadableFileIsError(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newWorktreeReader(root)
	if _, err := r.Read(context.Background(), "adir"); err == nil || errors.Is(err, checkenv.ErrNotFound) {
		t.Fatalf("directory read: want error, got %v", err)
	}
}

func TestCheckenvEntryMirrorsActualCheck(t *testing.T) {
	argv := []string{"git", "diff", "--check", "HEAD^", "HEAD"}
	entry := checkenvEntry(3, argv)
	if entry.Index != 3 {
		t.Fatalf("index %d", entry.Index)
	}
	if strings.Join(entry.Argv, " ") != strings.Join(argv, " ") || entry.Dir != "." {
		t.Fatalf("entry %+v", entry)
	}
	// The entry is a copy: mutating it must not touch the configured argv.
	entry.Argv[0] = "rewritten"
	if argv[0] != "git" {
		t.Fatalf("configured argv was rewritten: %v", argv)
	}
}

// TestLogCheckEnvSnapshotIsAdvisoryNotCheck: checkenv diagnostics ride the
// advisory "note" channel. kind=check is reserved for exactly one result per
// configured check command, bound to candidate and baseline (#1047 CI): an
// advisory emitted as kind=check breaks that one-command-one-result
// contract and pollutes check-evidence archives.
func TestLogCheckEnvSnapshotIsAdvisoryNotCheck(t *testing.T) {
	sink := &memSink{}
	tm := &team{sink: sink}
	snap := checkenv.Snapshot{
		Unknowns: []checkenv.Unknown{{Tool: "node", Cause: checkenv.UnknownError, Origin: checkenv.Origin{File: ".node-version", Entry: 0}}},
	}
	tm.logCheckEnvSnapshot("/wt", snap)
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) == 0 {
		t.Fatal("advisory was swallowed: diagnostics must stay visible")
	}
	for _, e := range sink.events {
		if e.Kind == "check" {
			t.Fatalf("checkenv advisory emitted as kind=check: %s", e.Text)
		}
		if e.Kind != "note" {
			t.Fatalf("checkenv advisory emitted as kind=%q, want note: %s", e.Kind, e.Text)
		}
		if !strings.Contains(e.Text, "checkenv unknown environment facts") {
			t.Fatalf("advisory text changed: %s", e.Text)
		}
	}
}

func TestResolveCheckEnvFailOpenKeepsChecksUnchanged(t *testing.T) {
	root := t.TempDir() // empty copy: nothing declared, everything unknown
	sink := &memSink{}
	tm := &team{job: baseJob("repo"), dir: t.TempDir(), sink: sink, inbox: map[string][]msg{}}

	// Must not panic: unknown or unparsed leads stay inside the snapshot
	// and the formal checks proceed unchanged.
	tm.resolveCheckEnv(context.Background(), root, newWorktreeReader(root), checkenvEntry(0, []string{"true"}))

	// Nothing declared in an empty copy: no hard fact may ever appear —
	// unknown must not be misreported as a missing hard constraint.
	joined := strings.Join(sinkEvents(sink), "\n")
	if strings.Contains(joined, "hard environment facts:") {
		t.Fatalf("empty copy must not produce hard facts: %s", joined)
	}
}

func TestLogCheckEnvSnapshotSectionsAreBoundedAndAttributed(t *testing.T) {
	sink := &memSink{}
	tm := &team{sink: sink}
	snap := checkenv.Snapshot{
		Entries: []checkenv.Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "apps/web"}},
		Facts: []checkenv.Fact{
			{Kind: checkenv.FactHard, Tool: "node", Constraint: "26.13.0", Origin: checkenv.Origin{File: ".node-version", Entry: 0}},
			{Kind: checkenv.FactRecommended, Tool: "npm", Constraint: ">=10", Origin: checkenv.Origin{File: "apps/web/package.json", Entry: 0}},
		},
		Unknowns: []checkenv.Unknown{{Tool: "npm", Cause: checkenv.UnknownTruncated, Origin: checkenv.Origin{File: "apps/web/package-lock.json", Entry: 0}}},
		Conflicts: []checkenv.Conflict{{
			Facts: []checkenv.Fact{
				{Kind: checkenv.FactHard, Tool: "node", Constraint: "26.13.0", Origin: checkenv.Origin{File: ".node-version", Entry: 0}},
				{Kind: checkenv.FactCIExample, Tool: "node", Constraint: "22", Origin: checkenv.Origin{File: ".github/workflows/ci.yml", Entry: 0}},
			},
			Note: "declared root vs CI example",
		}},
	}
	tm.logCheckEnvSnapshot("/wt", snap)
	joined := strings.Join(sinkEvents(sink), "\n")
	for _, want := range []string{
		"entry 0: node 26.13.0 (from .node-version)",
		"non-gating environment facts",
		"unknown (truncated, from apps/web/package-lock.json)",
		"environment fact conflicts",
		"declared root vs CI example",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in:\n%s", want, joined)
		}
	}
	// CI example stays non-gating: it must never appear as a hard fact.
	if strings.Contains(joined, "hard environment facts: entry 0: node 22") {
		t.Fatalf("CI example promoted to hard fact: %s", joined)
	}
}

// readCountingReader counts reads per path and delegates to a worktree
// reader, so a test can observe that a later derivation re-reads the copy
// instead of relying on a stale snapshot.
type readCountingReader struct {
	inner checkenv.Reader
	mu    sync.Mutex
	reads map[string]int
}

func (r *readCountingReader) Read(ctx context.Context, path string) (checkenv.File, error) {
	r.mu.Lock()
	r.reads[path]++
	r.mu.Unlock()
	return r.inner.Read(ctx, path)
}

// TestResolveCheckEnvRereadsAfterDeclarationChange: a later derivation must
// observe the current copy, not a snapshot frozen at the first call — a
// check that rewrites .node-version (e.g. a version-manager step) must be
// visible to the next step's derivation. The real Resolve must conclude a
// new hard fact from the new content: the first derivation logs node
// 26.13.0, the one after the rewrite logs node 24.4.0 — content facts, not
// just re-read counts.
func TestResolveCheckEnvRereadsAfterDeclarationChange(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".node-version"), []byte("26.13.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	tm := &team{dir: t.TempDir(), sink: sink, inbox: map[string][]msg{}}
	r := &readCountingReader{inner: newWorktreeReader(root), reads: map[string]int{}}

	tm.resolveCheckEnv(context.Background(), root, r, checkenvEntry(0, []string{"node", "build"}))
	if r.reads[".node-version"] == 0 {
		t.Fatalf("first derivation never read .node-version: %v", r.reads)
	}
	first := strings.Join(sinkEvents(sink), "\n")
	if !strings.Contains(first, "entry 0: node 26.13.0 (from .node-version)") {
		t.Fatalf("first derivation did not log the declared node fact: %s", first)
	}

	// The step-0 check rewrites the declaration; step 1 must re-read it and
	// derive the new version, not the stale one.
	if err := os.WriteFile(filepath.Join(root, ".node-version"), []byte("24.4.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := len(sinkEvents(sink))
	readsBefore := r.reads[".node-version"]
	tm.resolveCheckEnv(context.Background(), root, r, checkenvEntry(1, []string{"node", "test"}))
	if r.reads[".node-version"] <= readsBefore {
		t.Fatalf("derivation after the change did not re-read: %v", r.reads)
	}
	second := strings.Join(sinkEvents(sink)[before:], "\n")
	if !strings.Contains(second, "entry 1: node 24.4.0 (from .node-version)") {
		t.Fatalf("derivation after the change did not log the new declared version:\n%s", second)
	}
	if strings.Contains(second, "26.13.0") {
		t.Fatalf("stale version still reported after the change:\n%s", second)
	}
}

// TestChecksDeriveOncePerCheckBeforeExecution proves the loop wiring through
// the real formal entry with the real Resolve: one derivation per configured
// check, in order, each logged before that check's own result line, with the
// checks themselves unchanged (both pass). Step 0 rewrites go.mod with
// /bin/sh (portable: no Node needed in the test host); step 1 runs `go
// version`, an argv the real Resolve understands, so the derivation must
// log the rewritten version as a hard fact with go.mod provenance — the
// fact content of the modified copy, not merely a log-entry count. The
// rewrite target is the currently running toolchain's own version so the
// executed `go version` stays local and downloads nothing; the
// pre-change placeholder 1.21.0 must not be reported after the rewrite.
func TestChecksDeriveOncePerCheckBeforeExecution(t *testing.T) {
	tm, sink, journal, repo := checkEvidenceFixture(t)
	tm.launch = journal
	cur := strings.TrimPrefix(strings.Fields(runtime.Version())[0], "go")
	goRoot := runtime.GOROOT()
	t.Setenv("PATH", toolchainPath(filepath.Join(goRoot, "bin"), os.Getenv("PATH")))
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module copy\n\ngo 1.21.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tm.job.Project.Checks = [][]string{
		{"/bin/sh", "-c", "printf 'module copy\\ngo " + cur + "\\n' > go.mod"}, // step 0 changes the declaration
		{"go", "version"},
	}
	ctx := withToolReadGrants(context.Background(), nil, goRoot)
	if err := tm.checks(ctx, repo, "review"); err != nil {
		t.Fatal(err)
	}

	events := sinkEvents(sink)
	var derived, passed int
	for _, text := range events {
		switch {
		case strings.Contains(text, "checkenv "):
			derived++
			if passed >= derived {
				t.Fatalf("derivation %d logged after check %d result:\n%s", derived, passed, strings.Join(events, "\n"))
			}
		case strings.Contains(text, " passed at "):
			passed++
		}
	}
	if derived != len(tm.job.Project.Checks) || passed != len(tm.job.Project.Checks) {
		t.Fatalf("derivations=%d passed=%d, want %d each\n%s", derived, passed, len(tm.job.Project.Checks), strings.Join(events, "\n"))
	}
	// Real content fact from the modified copy: step 1's derivation reads
	// the rewritten go.mod and logs the new version as the step's hard
	// condition, in the persisted check channel the review handoff keeps.
	joined := strings.Join(events, "\n")
	if !strings.Contains(joined, "entry 1: go "+cur+" (from go.mod)") {
		t.Fatalf("derivation after the rewrite did not log the new go version fact:\n%s", joined)
	}
	if strings.Contains(joined, "go 1.21.0") {
		t.Fatalf("stale go version still reported after the rewrite:\n%s", joined)
	}
}

// failureReader stands in for a copy whose declaration reads go wrong in
// one specific way; the derivation must absorb each into unknowns, never
// panic and never produce a hard fact from it.
type failureReader struct{ err error }

func (r failureReader) Read(context.Context, string) (checkenv.File, error) {
	return checkenv.File{}, r.err
}

// TestResolveCheckEnvAbsorbsReaderFailures keeps the three read-failure
// modes independent: a missing declaration, a truncated one and a failing
// read each stay unknown-with-cause and never become a missing hard
// constraint. (These stub the Reader, not Resolve — Resolve itself runs.)
func TestResolveCheckEnvAbsorbsReaderFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"missing", checkenv.ErrNotFound},
		{"truncated", errors.New("read: truncated")},
		{"read failure", errors.New("permission denied")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &memSink{}
			tm := &team{dir: t.TempDir(), sink: sink, inbox: map[string][]msg{}}
			tm.resolveCheckEnv(context.Background(), "/wt", failureReader{err: tc.err}, checkenvEntry(0, []string{"npm", "ci"}))
			joined := strings.Join(sinkEvents(sink), "\n")
			if strings.Contains(joined, "hard environment facts:") {
				t.Fatalf("%s must not produce hard facts: %s", tc.name, joined)
			}
		})
	}
}
