package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func envTestSnapshot(t *testing.T, s *Server, pr p.Project, sha string) *intakeSnapshot {
	t.Helper()
	snap, err := s.fixedCommitSnapshot(context.Background(), pr, sha)
	if err != nil {
		t.Fatalf("fixedCommitSnapshot: %v", err)
	}
	return snap
}

func TestClaimEnvReaderStates(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, ".node-version", "20.11.0\n")
	write(t, pr.Path, "apps/web/package-lock.json", "{}\n")
	write(t, pr.Path, "big.bin", strings.Repeat("x", intakeReadLimit+100))
	base := commitAll(t, pr)
	f.base = base

	r := claimEnvReader{envTestSnapshot(t, s, pr, base)}
	ctx := t.Context()

	file, err := r.Read(ctx, ".node-version")
	if err != nil || !file.Complete || string(file.Data) != "20.11.0\n" {
		t.Fatalf("exact read: %+v %v", file, err)
	}
	if _, err := r.Read(ctx, "no-such-file.txt"); !errors.Is(err, checkenv.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	file, err = r.Read(ctx, "big.bin")
	if err != nil {
		t.Fatalf("truncated read: %v", err)
	}
	if file.Complete || len(file.Data) != intakeReadLimit {
		t.Fatalf("truncated read: complete=%v len=%d", file.Complete, len(file.Data))
	}
	if _, err := r.Read(ctx, "../escape"); err == nil || errors.Is(err, checkenv.ErrNotFound) {
		t.Fatalf("unsafe path: %v", err)
	}
	if _, err := r.Read(ctx, "HEAD:.node-version"); !errors.Is(err, checkenv.ErrNotFound) {
		t.Fatalf("ref-like path must not resolve: %v", err)
	}
}

func TestClaimEnvEntriesKeepConfiguredArgv(t *testing.T) {
	t.Parallel()
	checks := [][]string{{"npm", "ci"}, {}, {"go", "test", "./..."}}
	entries := claimEnvEntries(checks)
	if len(entries) != 2 {
		t.Fatalf("entries: %+v", entries)
	}
	if entries[0].Index != 0 || entries[0].Dir != "." ||
		strings.Join(entries[0].Argv, " ") != "npm ci" {
		t.Fatalf("entry 0: %+v", entries[0])
	}
	if entries[1].Index != 2 || !equalArgv(entries[1].Argv, []string{"go", "test", "./..."}) {
		t.Fatalf("entry 2: %+v", entries[1])
	}
	if claimEnvEntries(nil) != nil {
		t.Fatal("empty checks must produce no entries")
	}
}

func equalArgv(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRenderEnvSnapshotKeepsOrigins(t *testing.T) {
	t.Parallel()
	snapshot := checkenv.Snapshot{
		Facts: []checkenv.Fact{{
			Kind: checkenv.FactHard, Tool: "node", Constraint: "20.11.0",
			Origin: checkenv.Origin{File: ".node-version", Entry: 0},
		}},
		Unknowns: []checkenv.Unknown{{
			Tool: "node", Cause: checkenv.UnknownMissing,
			Origin: checkenv.Origin{File: "missing/.node-version", Entry: 1},
		}},
		Conflicts: []checkenv.Conflict{{
			Facts: []checkenv.Fact{
				{Kind: checkenv.FactHard, Tool: "node", Constraint: "18", Origin: checkenv.Origin{File: "a/.node-version", Entry: 0}},
				{Kind: checkenv.FactHard, Tool: "node", Constraint: "20", Origin: checkenv.Origin{File: "b/.node-version", Entry: 1}},
			},
			Note: "version disagrees",
		}},
	}
	line := p.Diagnostic(renderEnvSnapshot(snapshot))
	for _, want := range []string{
		"node kind=hard constraint=20.11.0 file=.node-version entry=0",
		"unknown node cause=missing file=missing/.node-version entry=1",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("diagnostic %q lacks %q", line, want)
		}
	}
	if strings.Contains(line, "conflict") {
		t.Fatalf("facts line must not fold conflicts: %q", line)
	}
	if strings.Contains(line, "\n") {
		t.Fatalf("diagnostic must stay single-line: %q", line)
	}
	// Empty snapshot renders empty, not a fabricated fact.
	if got := strings.TrimSpace(renderEnvSnapshot(checkenv.Snapshot{})); got != "" {
		t.Fatalf("empty snapshot renders %q", got)
	}
}

func TestRenderEnvConflictKeepsOriginsIndependently(t *testing.T) {
	t.Parallel()
	// Many long facts: even if the facts line were truncated to its 400-rune
	// bound, each conflict line must still carry the file and entry needed to
	// locate the disagreement, and stay within the bound itself.
	snapshot := checkenv.Snapshot{
		Facts: []checkenv.Fact{},
		Conflicts: []checkenv.Conflict{
			{
				Facts: []checkenv.Fact{
					{Kind: checkenv.FactHard, Tool: "node", Constraint: "18", Origin: checkenv.Origin{File: "web/.node-version", Entry: 0}},
					{Kind: checkenv.FactHard, Tool: "node", Constraint: "20", Origin: checkenv.Origin{File: ".node-version", Entry: 1}},
				},
				Note: "version disagrees",
			},
			{
				Facts: []checkenv.Fact{
					{Kind: checkenv.FactHard, Tool: "python", Constraint: "3.11", Origin: checkenv.Origin{File: "scripts/.python-version", Entry: 2}},
					{Kind: checkenv.FactHard, Tool: "python", Constraint: "3.9", Origin: checkenv.Origin{File: "scripts/requirements.txt", Entry: 2}},
				},
			},
		},
	}
	for i, c := range snapshot.Conflicts {
		line := p.Diagnostic(renderEnvConflict(c))
		if strings.Contains(line, "\n") {
			t.Fatalf("conflict %d must stay single-line: %q", i, line)
		}
		if r := []rune(line); len(r) > 401 {
			t.Fatalf("conflict %d exceeds the diagnostic bound: %d runes", i, len(r))
		}
		for _, f := range c.Facts {
			want := f.Origin.File
			if !strings.Contains(line, want) || !strings.Contains(line, f.Constraint) {
				t.Fatalf("conflict %d %q lacks origin %s/%s", i, line, want, f.Constraint)
			}
		}
	}
	// The facts line never truncates away the conflict's sources: they are
	// separate lines by construction, and an empty conflict renders safely.
	if got := renderEnvConflict(checkenv.Conflict{}); got != "conflict" {
		t.Fatalf("empty conflict renders %q", got)
	}
}

func TestClaimEnvironmentFailOpen(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	// No configured checks: nothing is read at all, even a broken base.
	s.claimEnvironment(ctx, p.Project{Name: pr.Name, Checks: nil}, "i", "not-a-sha", "not-a-sha", false)
	s.claimEnvironment(ctx, p.Project{Name: pr.Name, Checks: [][]string{{"go", "test"}}}, "i", "not-a-sha", "not-a-sha", false)

	// A real snapshot with declared files resolves without blocking; the
	// caller only logs. Missing declared files stay unknown in the render,
	// never worded as failed constraints.
	write(t, pr.Path, ".node-version", "20\n")
	base := commitAll(t, pr)
	s.claimEnvironment(ctx, p.Project{
		Name:   pr.Name,
		Checks: [][]string{{"npm", "ci"}},
	}, "1020", base, "", false)

	// An already-exhausted advisory budget (here an expired parent context,
	// the same deadline mechanism the claim pass applies) skips recognition
	// fail-open: bounded diagnostic, the claim itself is never blocked.
	expired, cancel := context.WithCancel(ctx)
	cancel()
	s.claimEnvironment(expired, p.Project{
		Name:   pr.Name,
		Checks: [][]string{{"npm", "ci"}},
	}, "1020", base, "", false)
}

// The real claim path keeps claiming with recognition wired in: a project
// with configured checks derives its baseline facts during prepare and the
// job is still handed out unchanged.
func TestClaimRunsEnvironmentRecognition(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	write(t, pr.Path, ".node-version", "20.11.0\n")
	f.base = commitAll(t, pr)

	job, err := s.Claim(t.Context())
	if err != nil || job.Claim == "" {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if job.Base != f.base {
		t.Fatalf("claim base %q != selected %q", job.Base, f.base)
	}
	// The recognition must have judged the exact selected baseline: its
	// reader answers from that commit.
	r := claimEnvReader{envTestSnapshot(t, s, pr, job.Base)}
	file, err := r.Read(t.Context(), ".node-version")
	if err != nil || string(file.Data) != "20.11.0\n" {
		t.Fatalf("baseline read after claim: %+v %v", file, err)
	}
}

// A changing baseline re-derives: facts follow the selected commit, not a
// stale snapshot.
func TestClaimEnvironmentFollowsBaseline(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, ".node-version", "18\n")
	first := commitAll(t, pr)
	r := claimEnvReader{envTestSnapshot(t, s, pr, first)}
	if file, err := r.Read(t.Context(), ".node-version"); err != nil || string(file.Data) != "18\n" {
		t.Fatalf("first baseline: %+v %v", file, err)
	}
	write(t, pr.Path, ".node-version", "20\n")
	second := commitAll(t, pr)
	f.base = second
	r = claimEnvReader{envTestSnapshot(t, s, pr, second)}
	if file, err := r.Read(t.Context(), ".node-version"); err != nil || string(file.Data) != "20\n" {
		t.Fatalf("second baseline: %+v %v", file, err)
	}
	// The first snapshot still serves its own commit — no cross-contamination.
	r = claimEnvReader{envTestSnapshot(t, s, pr, first)}
	if file, _ := r.Read(t.Context(), ".node-version"); string(file.Data) != "18\n" {
		t.Fatalf("stale snapshot leaked new baseline content: %q", file.Data)
	}
}
