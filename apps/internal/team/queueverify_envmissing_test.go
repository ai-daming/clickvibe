package team

// Issue #1025 wave 2, Runner producer: a proved pre-start missing-tool fact
// at a formal check of the synthesized commit produces the queue's wait
// result with protocol.EnvMissing, while every unproved case — a generic
// acquisition failure, a started script's exit, a cancellation, a dirty
// checkout — keeps the ordinary failure path. The archived execution
// records and the ready/import path are unchanged.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// pinNodeRequirement supplies a specific requested version for Node checks.
func pinNodeRequirement(t *testing.T) {
	t.Helper()
	old := checkEntryRequirement
	checkEntryRequirement = func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		return func(tool toolenv.Tool, hostVersion string) (execprep.Constraint, bool) {
			if tool == toolenv.Node {
				return execprep.Constraint{Version: "99.99.99", Exact: true}, true
			}
			return execprep.Constraint{}, false
		}, nil
	}
	t.Cleanup(func() { checkEntryRequirement = old })
}

// missingNodeQueueJob builds a queue dispatch whose single configured check
// is a real Node-family entry.
func missingNodeQueueJob(t *testing.T, repo, branch, head, candBase, tip string) protocol.Job {
	t.Helper()
	j := queueJob(t, repo, branch, head, candBase, tip)
	j.Project.Checks = [][]string{{"node", "--version"}}
	return j
}

func TestQueueVerifyMissingToolWaitsWithEnvMissing(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tq")
	cand := commitFile(t, repo, "clickvibe/tq", "cand.txt", "candidate\n", "candidate")
	tip := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := missingNodeQueueJob(t, repo, "clickvibe/tq", cand, candBase, tip)
	pinNodeRequirement(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	onlyGit := t.TempDir()
	if err := os.Symlink(git, filepath.Join(onlyGit, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", onlyGit)

	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), sink)
	if err != nil {
		t.Fatalf("queue verify must return the wait result, not an error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("status = %q, want wait (%+v)", res.Status, res)
	}
	m := res.EnvMissing
	if m == nil || !m.Valid() {
		t.Fatalf("a proved gap must ride a valid EnvMissing report: %+v", m)
	}
	if m.Base != tip || m.Head != cand || m.CandidateBase != candBase {
		t.Fatalf("report is not bound to the lease: %+v", m)
	}
	if m.CheckIndex != 0 || m.ArgvDigest != protocol.EnvMissingArgvDigest([]string{"node", "--version"}) {
		t.Fatalf("report does not name the exact configured check: %+v", m)
	}
	if m.Tool != "node" || m.Version != "99.99.99" || m.Stage != protocol.EnvStageHostEntry {
		t.Fatalf("typed fact lost on the wire: %+v", m)
	}
	if m.CacheUnconfigured {
		t.Fatalf("missing host tool says nothing about cache configuration: %+v", m)
	}
	if m.Cause == "" || strings.ContainsAny(m.Cause, "\n\r") {
		t.Fatalf("cause must be a bounded single line: %q", m.Cause)
	}
	if m.Platform != (protocol.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}) {
		t.Fatalf("platform must be the Runner process's own: %+v", m.Platform)
	}
	// Nothing was imported: a wait result must not present the synthesis
	// as a ready head, and the objects stay out of the repository.
	if res.Head != "" {
		t.Fatalf("a wait result must not present the synthesis as a ready head: %+v", res)
	}
	if m.Synth == "" || m.Synth == cand || m.Synth == tip {
		t.Fatalf("report must name this run's own synthesized commit: %+v", m)
	}
	// Nothing moved in the project repository: no import happened on the
	// wait path.
	if b := gitOut2(t, repo, "rev-parse", "refs/heads/clickvibe/tq"); b != cand {
		t.Fatalf("the candidate branch moved: %s", b)
	}
	if b := gitOut2(t, repo, "rev-parse", "refs/heads/main"); b != tip {
		t.Fatalf("the project branch moved: %s", b)
	}
	// The archived execution record is unchanged: one start-failed check
	// record whose process never started.
	summaries, _ := journalKinds(sink)
	found := 0
	for _, e := range summaries {
		var s protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &s) != nil || s.Kind != EvidenceCheck {
			continue
		}
		found++
		if s.Outcome != CheckStartFailed || s.Cause == "" {
			t.Fatalf("check evidence must keep the real start-failed record: %+v", s)
		}
		for _, en := range s.Files {
			if en.Rel != "bodies/report.json" {
				continue
			}
			body, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
			var rep checkReport
			if err := json.Unmarshal(body, &rep); err != nil {
				t.Fatalf("report json: %v", err)
			}
			if rep.Outcome != CheckStartFailed || rep.Started == nil || *rep.Started {
				t.Fatalf("the record must show a process that never started: %+v", rep)
			}
			if rep.Commit != m.Synth {
				t.Fatalf("the archived record must name this run's synthesized commit %s, got %s", m.Synth, rep.Commit)
			}
		}
	}
	if found != 1 {
		t.Fatalf("one start-failed check record expected, got %d", found)
	}
}

// A generic acquisition failure is never an environment fact: the queue
// job keeps the ordinary failure path, with no EnvMissing report.
// A host Node that exists but cannot prove its bundled npm is not a
// deterministic "tool absent" fact: the refusal stays on the ordinary
// failure path, with no EnvMissing report (#1222: no acquisition exists
// behind the command, so the only generic refusal left is the unprovable
// companion).
func TestQueueVerifyGenericHostRefusalStaysFailed(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tq")
	cand := commitFile(t, repo, "clickvibe/tq", "cand.txt", "candidate\n", "candidate")
	tip := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := missingNodeQueueJob(t, repo, "clickvibe/tq", cand, candBase, tip)
	// Pin the family and constrain the bundled npm so the candidate probe
	// must verify npm beside the probed host Node.
	old := checkEntryRequirement
	checkEntryRequirement = func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		return func(tool toolenv.Tool, hostVersion string) (execprep.Constraint, bool) {
			if tool == toolenv.Node {
				return execprep.Constraint{Version: defaultNodeVersion, Exact: true, NPMConstraints: []string{">=99"}}, true
			}
			return execprep.Constraint{}, false
		}, nil
	}
	t.Cleanup(func() { checkEntryRequirement = old })

	// A complete-looking host Node whose npm prints garbage: the bundled
	// npm cannot be verified, which is not a "tool absent" fact.
	binDir := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeHostBin(t, binDir, "node", "v"+defaultNodeVersion)
	if err := os.WriteFile(filepath.Join(binDir, "npm"), []byte("#!/bin/sh\necho not-a-version\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), sink)
	if err == nil {
		t.Fatalf("an unprovable host companion must keep the failure path: %+v", res)
	}
	if res.Status == "wait" || res.EnvMissing != nil {
		t.Fatalf("an unproved refusal must never carry an EnvMissing report: %+v", res)
	}
}

// A started script's exit and a dirty checkout never earn the disposition:
// after an earlier check tampered with the tree, a later check's typed
// missing-tool fact stays on the ordinary failure path.
func TestQueueVerifyDirtyCheckoutNotExemptedByMissingTool(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tq")
	cand := commitFile(t, repo, "clickvibe/tq", "cand.txt", "candidate\n", "candidate")
	tip := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := missingNodeQueueJob(t, repo, "clickvibe/tq", cand, candBase, tip)
	j.Project.Checks = [][]string{{"sh", "-c", "echo tampered > par.txt; exit 0"}, {"node", "--version"}}
	pinNodeRequirement(t)

	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), sink)
	if err == nil {
		t.Fatalf("a dirty checkout must not be exempted by a missing tool: %+v", res)
	}
	if res.Status == "wait" || res.EnvMissing != nil {
		t.Fatalf("a dirty checkout must never carry an EnvMissing report: %+v", res)
	}
}

// A cancelled run is an interruption, never an environment fact: the
// producer refuses outright, even for a typed deterministic gap.
func TestQueueEnvMissingRefusedOnCancellation(t *testing.T) {
	tw := &team{}
	cm := &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Node, Version: "99.99.99", Stage: execprep.StageReleaseEntry, Command: "node",
		Err: errors.New("provisioned release has no executable node"),
	}, index: 0, argv: []string{"node", "--version"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, ok := tw.queueEnvMissingResult(ctx, t.TempDir(), protocol.Job{}, "abcd", cm); ok {
		t.Fatalf("a cancellation must never produce an EnvMissing report: %+v", res)
	}
}

// Unproved stages keep the ordinary failure path even at the producer.
func TestQueueEnvMissingRefusedForGenericStage(t *testing.T) {
	tw := &team{}
	cm := &checkMissingError{missing: &execprep.MissingError{
		Tool: toolenv.Go, Version: "1.22.0", Stage: execprep.StageProvision, Command: "go",
		Err: errors.New("download failed"),
	}, index: 0, argv: []string{"go", "version"}}
	if _, ok := tw.queueEnvMissingResult(context.Background(), t.TempDir(), protocol.Job{}, "abcd", cm); ok {
		t.Fatal("a generic provision gap must never produce an EnvMissing report")
	}
}
