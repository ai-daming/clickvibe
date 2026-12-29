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
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// pinNodeRequirement pins every Node entry to an exact exotic release no
// host can satisfy, so the real check phase goes down the managed-cache
// path deterministically. Restored by cleanup.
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

	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}
	// No managed cache in the context: the real preparation finds no usable
	// host (exact pin) and no configured cache — the deterministic
	// currently-missing fact.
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
	if m.Tool != "node" || m.Version != "99.99.99" || m.Stage != protocol.EnvStageCache {
		t.Fatalf("typed fact lost on the wire: %+v", m)
	}
	// The real typed cache-unconfigured failure carries the positive
	// marker; it is never inferred, so a non-cache stage must leave it
	// false (asserted in the other producer cases below).
	if !m.CacheUnconfigured {
		t.Fatalf("typed cache-unconfigured gap lost the positive marker: %+v", m)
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
func TestQueueVerifyGenericAcquisitionFailureStaysFailed(t *testing.T) {
	repo := initRepo(t)
	candBase := gitOut2(t, repo, "rev-parse", "main")
	newCandidateBranch(t, repo, "clickvibe/tq")
	cand := commitFile(t, repo, "clickvibe/tq", "cand.txt", "candidate\n", "candidate")
	tip := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	j := missingNodeQueueJob(t, repo, "clickvibe/tq", cand, candBase, tip)
	pinNodeRequirement(t)

	cache := filepath.Join(t.TempDir(), "go-cache")
	l := gocache.Layout{Path: cache, Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	oldAcquire := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, context.DeadlineExceeded
	}
	t.Cleanup(func() { provisionAcquire = oldAcquire })

	sink := &memSink{repo: repo, artifactRoot: t.TempDir()}
	res, err := QueueVerify(gocache.WithCache(t.Context(), cache), j, protocol.Models{}, t.TempDir(), sink)
	if err == nil {
		t.Fatalf("a generic acquisition failure must keep the failure path: %+v", res)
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
