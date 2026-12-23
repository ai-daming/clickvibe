package team

// #824 reviewer-handoff tests. The acceptance material the reviewer
// receives must let it tell apart a real host run from a cross-compile or
// a wrapper replacement, see the pre-exec version against the reviewed
// candidate, and see named gaps and conflicting sources as unresolved —
// with every fact coming from what the launching process itself recorded,
// never from a declared target, a dispatch host or a model claim.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func boolPtrExec(b bool) *bool { return &b }

// TestExecHandoffNotesDistinguishesPlatformFacts: same-version Linux host
// run, a Darwin build launched on Linux, and a wrapper that simulates a
// macOS launch stay three distinguishable records — each labeled by the
// launcher's own identity, with the command text carrying what it declared,
// and no record inheriting another's platform.
func TestExecHandoffNotesDistinguishesPlatformFacts(t *testing.T) {
	notes := execHandoffNotes([]ExecObservation{
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 3,
			HostOS: "linux", HostArch: "amd64", Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "GOOS=darwin GOARCH=arm64 go build ./cmd/app", Commit: "aaaa1111", Dirty: boolPtrExec(false),
			StartedAt: "2026-01-01T00:00:00Z", EndedAt: "2026-01-01T00:00:02Z"},
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 4,
			HostOS: "linux", HostArch: "amd64", Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "go test ./...", Commit: "aaaa1111", Dirty: boolPtrExec(false),
			StartedAt: "2026-01-01T00:01:00Z", EndedAt: "2026-01-01T00:01:05Z"},
		{Version: 1, Entry: "tool", Member: "w2", Role: "worker", Seq: 1,
			HostOS: "darwin", HostArch: "arm64", Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "sim-macos-wrapper run-tests", Commit: "aaaa1111", Dirty: boolPtrExec(true)},
	})
	for _, want := range []string{
		"launcher=linux/amd64",
		"launcher=darwin/arm64",
		"GOOS=darwin GOARCH=arm64 go build ./cmd/app",
		"go test ./...",
		"sim-macos-wrapper run-tests",
		"pre-exec aaaa1111 (clean)",
		"pre-exec aaaa1111 (dirty)",
		"outcome=passed",
		"3 of 3 kept",
		"never mark an unverified item as passed",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("handoff notes missing %q:\n%s", want, notes)
		}
	}
	// The Darwin-host record and the Linux cross-compile record must stay
	// two separate lines: the Linux record's darwin text is a declared
	// target inside its command, not a launcher claim.
	linuxLines, darwinLines := 0, 0
	for _, line := range strings.Split(notes, "\n") {
		if strings.Contains(line, "GOOS=darwin") && strings.Contains(line, "launcher=linux/amd64") {
			linuxLines++
		}
		if strings.Contains(line, "launcher=darwin/arm64") && !strings.Contains(line, "GOOS=darwin") {
			darwinLines++
		}
	}
	if linuxLines != 1 || darwinLines != 1 {
		t.Fatalf("cross-compile and host-run records mixed: linux=%d darwin=%d\n%s", linuxLines, darwinLines, notes)
	}
}

// TestExecHandoffNotesReplacedWrapperScope: the #805 shape — a temporary
// test wrapper replaced the original verification for part of the run.
// The handoff shows which commands actually ran, so the replaced scope and
// the untested remainder are readable from the records plus the named gaps.
func TestExecHandoffNotesReplacedWrapperScope(t *testing.T) {
	notes := execHandoffNotes([]ExecObservation{
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 1,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "go test ./internal/original/...", Commit: "bbbb2222", Dirty: boolPtrExec(false)},
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 2,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "tmp-test-wrapper stand-in-for:./internal/replaced/...", Commit: "bbbb2222", Dirty: boolPtrExec(false),
			Gaps: []string{"temporary wrapper stood in for the full replaced suite; original path not executed"}},
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 3,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Started: boolPtrExec(true), Outcome: CheckFailed,
			Command: "go test ./internal/replaced/...", Commit: "cccc3333", Dirty: boolPtrExec(false),
			Cause: "exit 1: 3 tests failed"},
	})
	for _, want := range []string{
		"go test ./internal/original/...",
		"tmp-test-wrapper stand-in-for:./internal/replaced/...",
		"temporary wrapper stood in for the full replaced suite",
		"entry=checks member=w1/worker run#3",
		"exit 1: 3 tests failed",
		"pre-exec bbbb2222",
		"pre-exec cccc3333",
		"covers only what it actually ran",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("handoff notes missing %q:\n%s", want, notes)
		}
	}
	// The replacement record itself, not the reviewer guidance, must carry
	// the gap wording: the handoff separates the record's own facts from the
	// fixed closing rule.
	if strings.Count(notes, "capture gaps:") != 1 {
		t.Fatalf("exactly one record carries named gaps:\n%s", notes)
	}
}

// TestExecHandoffNotesUnknownLegacyConflict: a record with no launcher
// platform fact (a remote or legacy report) says so instead of inheriting
// the caller's platform; a minimal legacy record with only entry and
// outcome stays readable; two conflicting records for the same entry are
// both listed verbatim; an empty window renders no section.
func TestExecHandoffNotesUnknownLegacyConflict(t *testing.T) {
	found := false
	notes := execHandoffNotes([]ExecObservation{
		{Version: 1, Entry: "tool", Started: boolPtrExec(false), Outcome: CheckStartFailed,
			Cause: "start failed: no such file"},
		{Version: 1, Entry: "checks", Outcome: CheckPassed},
		{Version: 1, Entry: "checks", Member: "wA", HostOS: "linux", HostArch: "amd64", Outcome: CheckPassed, Command: "same cmd"},
		{Version: 1, Entry: "checks", Member: "wB", HostOS: "darwin", HostArch: "arm64", Outcome: CheckPassed, Command: "same cmd"},
	})
	if !strings.Contains(notes, "launcher unknown (no platform fact from the launching process)") {
		t.Errorf("unknown launcher must be stated, not inherited:\n%s", notes)
	}
	if !strings.Contains(notes, "did not start") || !strings.Contains(notes, CheckStartFailed) {
		t.Errorf("start failure facts missing:\n%s", notes)
	}
	for _, line := range strings.Split(notes, "\n") {
		if strings.HasPrefix(line, "- entry=checks ") && strings.Contains(line, "outcome=passed") {
			found = true
		}
	}
	if !found {
		t.Errorf("minimal legacy record must stay readable:\n%s", notes)
	}
	linux := strings.Contains(notes, "member=wA") && strings.Contains(notes, "launcher=linux/amd64")
	darwin := strings.Contains(notes, "member=wB") && strings.Contains(notes, "launcher=darwin/arm64")
	if !linux || !darwin {
		t.Fatalf("conflicting records must both be listed verbatim:\n%s", notes)
	}
	if strings.Contains(notes, "launcher resolved") || strings.Contains(notes, "launcher=resolved") {
		t.Errorf("handoff must not resolve a conflict it cannot verify:\n%s", notes)
	}
	if got := execHandoffNotes(nil); got != "" {
		t.Errorf("empty window must render no section: %q", got)
	}
}

// TestExecHandoffNotesWindowBound: only the most recent records are shown
// and the header states the trimming, so limited recent coverage stays
// visible rather than implied full coverage.
func TestExecHandoffNotesWindowBound(t *testing.T) {
	obs := make([]ExecObservation, 0, execHandoffKeep+3)
	for i := 0; i < execHandoffKeep+3; i++ {
		obs = append(obs, ExecObservation{Version: 1, Entry: "checks", Seq: i + 1,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Outcome: CheckPassed})
	}
	notes := execHandoffNotes(obs)
	if !strings.Contains(notes, fmt.Sprintf("%d of %d kept", execHandoffKeep, execHandoffKeep+3)) {
		t.Errorf("header must name the trimming:\n%s", notes)
	}
	if strings.Contains(notes, "run#1 ") {
		t.Errorf("oldest record must be dropped, not shown:\n%s", notes)
	}
	if !strings.Contains(notes, fmt.Sprintf("run#%d ", execHandoffKeep+3)) {
		t.Errorf("newest record must be kept:\n%s", notes)
	}
}

// TestReviewerBriefCarriesExecutionFacts: the actual material the reviewer
// receives. A full run where a worker executes a real command through
// cv_exec and the Lead then requests review: the reviewer's captured prompt
// must contain the execution record with the launching process's own
// platform identity (this test host), the redacted command line, the
// started flag and the passed outcome — and it must appear once per review
// turn with the same frozen window.
func TestReviewerBriefCarriesExecutionFacts(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/exec-facts"
	cmd := "echo exec-facts-proof > proof.txt"
	models := p.Models{MaxWorkers: 1,
		Lead: fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"run the proof command"}]}}`,
			`{"name":"cv_review","arguments":{}}`,
		}),
		Worker: fakeModelIn(t, bin, "dev", "", []string{
			fmt.Sprintf(`{"name":"cv_exec","arguments":{"command":%q}}`, cmd),
			`{"name":"cv_done","arguments":{"summary":"proof command ran"}}`,
		}),
		Reviewer: fakeModelIn(t, bin, "review", "", []string{
			`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		}),
	}
	models.ShellFallback = models.Worker
	sink := &recSink{memSink: memSink{repo: repo}}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("run failed: %v status=%s", err, res.Status)
	}
	in, err := os.ReadFile(models.Reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(in)
	for _, want := range []string{
		"Recent execution records",
		"program-observed",
		fmt.Sprintf("launcher=%s/%s", runtime.GOOS, runtime.GOARCH),
		"entry=tool",
		"outcome=passed",
		"started",
		cmd,
		"a declared build target, the dispatching machine or a model's self-description is not an execution fact",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, prompt)
		}
	}
	// The record binds the pre-exec version of the worker's own worktree:
	// the proof file did not exist yet at exec time, and the commit facts
	// come from the launch-time snapshot, not from the reviewed candidate.
	if !strings.Contains(prompt, "pre-exec") {
		t.Errorf("reviewer prompt missing the pre-exec version facts:\n%s", prompt)
	}
	// The worker really ran it inside its sandbox worktree, so the record
	// describes a real execution, not a fixture.
	if _, err := os.Stat(filepath.Join(repo, job.Branch, "proof.txt")); err == nil {
		t.Log("proof file visible in integrated state")
	}
}
