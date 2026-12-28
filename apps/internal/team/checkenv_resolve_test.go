package team

// Failure-path tests for the Team-side checkenv wiring (#1020): bounded
// original-file reads, escape and symlink isolation, and the fail-open
// contract — unknown or failed derivations never change the formal checks.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	big := strings.Repeat("a", checkenvReadCap+17)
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
	if err != nil || f.Complete || len(f.Data) != checkenvReadCap {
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

func TestCheckenvEntriesMirrorActualChecks(t *testing.T) {
	checks := [][]string{{"git", "diff", "--check", "HEAD^", "HEAD"}, {"npm", "ci"}}
	entries := checkenvEntries(checks, "/wt/root")
	if len(entries) != 2 {
		t.Fatalf("entries: got %d", len(entries))
	}
	for i, e := range entries {
		if e.Index != i {
			t.Fatalf("entry %d index %d", i, e.Index)
		}
		if strings.Join(e.Argv, " ") != strings.Join(checks[i], " ") {
			t.Fatalf("entry %d argv %v", i, e.Argv)
		}
		if e.Dir != "." {
			t.Fatalf("entry %d dir %q", i, e.Dir)
		}
	}
	// Entries are copies: mutating them must not touch the configured argv.
	entries[0].Argv[0] = "rewritten"
	if checks[0][0] != "git" {
		t.Fatalf("configured argv was rewritten: %v", checks[0])
	}
}

func TestCheckEnvRelDirStaysInsideRoot(t *testing.T) {
	root := t.TempDir()
	if got := checkEnvRelDir(root, filepath.Join(root, "apps", "web")); got != "apps/web" {
		t.Fatalf("subdir: got %q", got)
	}
	if got := checkEnvRelDir(root, "/elsewhere"); got != "." {
		t.Fatalf("outside: got %q", got)
	}
	if got := checkEnvRelDir(root, root); got != "." {
		t.Fatalf("root: got %q", got)
	}
}

func TestResolveCheckEnvFailOpenKeepsChecksUnchanged(t *testing.T) {
	root := t.TempDir() // empty copy: nothing declared, everything unknown
	sink := &memSink{}
	tm := &team{job: baseJob("repo"), dir: t.TempDir(), sink: sink, inbox: map[string][]msg{}}
	tm.job.Project.Checks = [][]string{{"git", "diff", "--check", "HEAD^", "HEAD"}}

	// Must not panic: unknown or unparsed leads stay inside the snapshot
	// and the formal checks proceed unchanged.
	tm.resolveCheckEnv(context.Background(), root)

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
		Unknowns: []checkenv.Unknown{{Tool: "npm", Cause: checkenv.UnknownMissing, Origin: checkenv.Origin{File: "apps/web/package-lock.json", Entry: 0}}},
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
		"unknown (missing, from apps/web/package-lock.json)",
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
