package runner

// Composed regression (#517): the real review failure entry (runPhase's
// routeReviewCIError) driving the durable rerun state machine through the
// typed bridge (NewCIRerunGateway) in front of the REAL github.Client
// adapter, which talks only to one isolated fake gh process. No production
// Actions calls. The fixtures replay the sanitized #636 shape: a preparation
// step timed out at the runner deadline, the declared test steps sit behind
// it and never executed, the parallel browser job stayed green, and only the
// dependent aggregate went red.
//
// The fake gh is stateful across entries through phase marker files the test
// controls: phase 1 marks that the rerun POST landed (the run is then
// attempt 2, in progress), phase 2 marks the externally visible success
// (attempt 2 completed success, all bound evidence green). Every api
// invocation is recorded, so the tests prove the exactly-once POST to the
// exact failed-job endpoint and no rerun of the parallel pass or the
// aggregate job.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	bridgeRepo      = "testorg/project"
	bridgeRunID     = 49352243310
	bridgeRootJobID = 151876383478
	bridgeSuite     = 777
	bridgeMarker    = "The job running on runner has exceeded the maximum execution time of 10 minutes"
	bridgeWorkflow  = "name: CI\non: pull_request\njobs:\n  browser-tests:\n    steps: []\n  server-tests:\n    needs: []\n    steps: []\n  ci-summary:\n    needs: [server-tests]\n    steps: []\n"
	bridgeRerunPath = "repos/testorg/project/actions/jobs/151876383478/rerun"
)

func bridgePolicy(t *testing.T) *config.CIRerunPolicy {
	t.Helper()
	sum := sha256.Sum256([]byte(bridgeWorkflow))
	return &config.CIRerunPolicy{
		Enabled:            true,
		WorkflowPins:       []string{fmt.Sprintf(".github/workflows/ci.yml@sha256:%x", sum)},
		PreparationSteps:   []string{"Prepare FFmpeg"},
		TestSteps:          []string{"Run server tests"},
		AggregateJobs:      []string{"ci-summary"},
		TimeoutLogMarkers:  []string{bridgeMarker},
		PrepTimeoutSeconds: 600,
		Attestation:        "root job and its dependents are scheduling-only; scripts, actions and transitive execution publish and deploy nothing",
	}
}

// bridgeEnv holds the fixed fake gh phase marker and call record paths.
// The pre markers model external advance between admission and the final
// pre-POST read: preAdvance shows a strictly newer completed green attempt,
// preClosed shows the PR moved/closed, preUnknown fails the run read.
type bridgeEnv struct {
	calls      string
	phase1     string
	phase2     string
	preAdvance string
	preClosed  string
	preUnknown string
	cntPR      string
	cntRun     string
	cntJobs    string
	cntChecks  string
}

func touchPath(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("t"), 0600); err != nil {
		t.Fatal(err)
	}
}

// installBridgeGH installs the isolated fake gh serving the #636 evidence.
// onPost is the shell body executed for the rerun POST (after the invocation
// has been recorded); the placeholders @P1@/@P2@ expand to the phase marker
// paths. Endpoint read counters model external change between admission and
// the final pre-POST read: the FIRST read of an endpoint (Evaluate's
// admission evidence) always serves the original failed shape; later reads
// reflect the pre markers — preAdvance shows a strictly newer completed
// green attempt, preClosed shows the PR moved/closed, preUnknown fails the
// run read (transport/unknown before the send).
func installBridgeGH(t *testing.T, head, branch, onPost string) *bridgeEnv {
	t.Helper()
	pr := fmt.Sprintf(`{"state":"open","head":{"ref":%q,"sha":%q,"repo":{"full_name":%q}},"base":{"ref":"main"}}`,
		branch, head, bridgeRepo)
	closedPR := fmt.Sprintf(`{"state":"closed","head":{"ref":%q,"sha":%q,"repo":{"full_name":%q}},"base":{"ref":"main"}}`,
		branch, head, bridgeRepo)
	runs := fmt.Sprintf(`{"total_count":1,"workflow_runs":[{"id":%d,"status":"completed","conclusion":"failure","head_sha":%q,"path":".github/workflows/ci.yml","run_attempt":1}]}`,
		bridgeRunID, head)
	contents := fmt.Sprintf(`{"path":".github/workflows/ci.yml","encoding":"base64","content":%q}`,
		base64.StdEncoding.EncodeToString([]byte(bridgeWorkflow)))
	jobs1 := fmt.Sprintf(`{"total_count":3,"jobs":[
		{"id":100,"name":"browser-tests","status":"completed","conclusion":"success","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900001",
		 "steps":[{"name":"Prepare FFmpeg","number":1,"status":"completed","conclusion":"success","started_at":"2026-12-14T17:40:00Z","completed_at":"2026-12-14T17:40:14Z"}]},
		{"id":%d,"name":"server-tests","status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900002",
		 "steps":[{"name":"Set up Java","number":1,"status":"completed","conclusion":"success","started_at":"2026-12-14T17:49:00Z","completed_at":"2026-12-14T17:50:30Z"},
		          {"name":"Prepare FFmpeg","number":2,"status":"completed","conclusion":"failure","started_at":"2026-12-14T17:50:30Z","completed_at":"2026-12-14T18:00:38Z"},
		          {"name":"Run server tests","number":3,"status":"completed","conclusion":"skipped","started_at":null,"completed_at":null},
		          {"name":"Post Cache FFmpeg","number":4,"status":"completed","conclusion":"success","started_at":"2026-12-14T18:00:38Z","completed_at":"2026-12-14T18:00:39Z"}]},
		{"id":300,"name":"ci-summary","status":"completed","conclusion":"failure","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900003",
		 "steps":[{"name":"Run server tests","number":1,"status":"completed","conclusion":"skipped","started_at":null,"completed_at":null},
		          {"name":"Collect results","number":2,"status":"completed","conclusion":"failure","started_at":"2026-12-14T18:00:40Z","completed_at":"2026-12-14T18:00:41Z"}]}]}`,
		bridgeRootJobID)
	jobs2running := `{"total_count":2,"jobs":[
		{"id":151876400001,"name":"server-tests","status":"in_progress","conclusion":null,"check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900102"},
		{"id":151876400002,"name":"ci-summary","status":"queued","conclusion":null,"check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900103"}]}`
	jobs2done := `{"total_count":2,"jobs":[
		{"id":151876400001,"name":"server-tests","status":"completed","conclusion":"success","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900102"},
		{"id":151876400002,"name":"ci-summary","status":"completed","conclusion":"success","check_run_url":"https://api.github.com/repos/testorg/project/check-runs/900103"}]}`
	checks1 := fmt.Sprintf(`{"total_count":3,"check_runs":[
		{"id":900001,"name":"browser-tests","conclusion":"success","check_suite":{"id":%d}},
		{"id":900002,"name":"server-tests","conclusion":"failure","check_suite":{"id":%d}},
		{"id":900003,"name":"ci-summary","conclusion":"failure","check_suite":{"id":%d}}]}`,
		bridgeSuite, bridgeSuite, bridgeSuite)
	checks2running := fmt.Sprintf(`{"total_count":3,"check_runs":[
		{"id":900001,"name":"browser-tests","conclusion":"success","check_suite":{"id":%d}},
		{"id":900102,"name":"server-tests","conclusion":null,"check_suite":{"id":%d}},
		{"id":900103,"name":"ci-summary","conclusion":null,"check_suite":{"id":%d}}]}`,
		bridgeSuite, bridgeSuite, bridgeSuite)
	checks2done := fmt.Sprintf(`{"total_count":3,"check_runs":[
		{"id":900001,"name":"browser-tests","conclusion":"success","check_suite":{"id":%d}},
		{"id":900102,"name":"server-tests","conclusion":"success","check_suite":{"id":%d}},
		{"id":900103,"name":"ci-summary","conclusion":"success","check_suite":{"id":%d}}]}`,
		bridgeSuite, bridgeSuite, bridgeSuite)
	log := fmt.Sprintf(`printf '%%b\n' 'server-tests\tPrepare FFmpeg\t2026-12-14T18:00:38.0000000Z %s';`,
		bridgeMarker)
	run1 := fmt.Sprintf(`{"id":%d,"run_attempt":1,"status":"completed","conclusion":"failure","head_sha":%q,"head_branch":%q,"event":"pull_request","path":".github/workflows/ci.yml","check_suite_id":%d,"created_at":"2026-12-14T17:30:00Z","head_repository":{"full_name":%q}}`,
		bridgeRunID, head, branch, bridgeSuite, bridgeRepo)
	run2running := fmt.Sprintf(`{"id":%d,"run_attempt":2,"status":"in_progress","conclusion":null,"head_sha":%q,"head_branch":%q,"event":"pull_request","path":".github/workflows/ci.yml","check_suite_id":%d,"created_at":"2026-12-14T17:30:00Z","head_repository":{"full_name":%q}}`,
		bridgeRunID, head, branch, bridgeSuite, bridgeRepo)
	run2done := fmt.Sprintf(`{"id":%d,"run_attempt":2,"status":"completed","conclusion":"success","head_sha":%q,"head_branch":%q,"event":"pull_request","path":".github/workflows/ci.yml","check_suite_id":%d,"created_at":"2026-12-14T17:30:00Z","head_repository":{"full_name":%q}}`,
		bridgeRunID, head, branch, bridgeSuite, bridgeRepo)
	prLinks := fmt.Sprintf(`[{"number":17}]`)
	baseCommits := `[]` // live-verified shape: List Commits returns a bare array, [] when nothing matches
	legacy := `{"state":"success","statuses":[{"context":"lint","state":"success"}]}`

	env := &bridgeEnv{
		calls:      filepath.Join(t.TempDir(), "calls"),
		phase1:     filepath.Join(t.TempDir(), "phase1"),
		phase2:     filepath.Join(t.TempDir(), "phase2"),
		preAdvance: filepath.Join(t.TempDir(), "pre-advance"),
		preClosed:  filepath.Join(t.TempDir(), "pre-closed"),
		preUnknown: filepath.Join(t.TempDir(), "pre-unknown"),
		cntPR:      filepath.Join(t.TempDir(), "cnt-pr"),
		cntRun:     filepath.Join(t.TempDir(), "cnt-run"),
		cntJobs:    filepath.Join(t.TempDir(), "cnt-jobs"),
		cntChecks:  filepath.Join(t.TempDir(), "cnt-checks"),
	}
	onPost = strings.NewReplacer("@P1@", env.phase1, "@P2@", env.phase2).Replace(onPost)
	script := fmt.Sprintf(`#!/bin/sh
bump() { c=0; [ -f "$1" ] && c=$(cat "$1"); c=$((c+1)); echo "$c" > "$1"; }
case "$1 $2" in
  "run view")
    if [ "$3" != "%[1]d" ]; then exit 31; fi
    %[2]s
    exit 0;;
  *)
    echo "$4 $5 $6" >> "%[3]s"
    case "$4" in
      "%[4]s") %[5]s
        exit 0;;
      "repos/testorg/project/pulls/17")
        bump "%[23]s"
        if [ -f "%[24]s" ] && [ "$(cat "%[23]s")" -ge 2 ]; then printf '%%s' '%[25]s'; else printf '%%s' '%[6]s'; fi;;
      "repos/testorg/project/actions/runs?head_sha=%[7]s&branch="*"&per_page=100") printf '%%s' '%[9]s';;
      "repos/testorg/project/actions/runs/%[1]d")
        bump "%[26]s"
        if [ "$(cat "%[26]s")" -lt 2 ]; then printf '%%s' '%[14]s'; exit 0; fi
        if [ -f "%[27]s" ]; then exit 31; fi
        if [ -f "%[10]s" ]; then printf '%%s' '%[11]s'; elif [ -f "%[12]s" ]; then printf '%%s' '%[13]s'; elif [ -f "%[28]s" ]; then printf '%%s' '%[11]s'; else printf '%%s' '%[14]s'; fi;;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=%[7]s") printf '%%s' '%[15]s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=refs%%2Fpull%%2F17%%2Fmerge") printf '%%s' '%[15]s';;
      "repos/testorg/project/actions/runs/%[1]d/attempts/"*"jobs?per_page=100")
        bump "%[29]s"
        if [ "$(cat "%[29]s")" -lt 2 ]; then printf '%%s' '%[18]s'; exit 0; fi
        if [ -f "%[10]s" ]; then printf '%%s' '%[16]s'; elif [ -f "%[12]s" ]; then printf '%%s' '%[17]s'; elif [ -f "%[28]s" ]; then printf '%%s' '%[16]s'; else printf '%%s' '%[18]s'; fi;;
      "repos/testorg/project/commits/%[7]s/check-runs?per_page=100")
        bump "%[30]s"
        if [ "$(cat "%[30]s")" -lt 2 ]; then printf '%%s' '%[21]s'; exit 0; fi
        if [ -f "%[10]s" ]; then printf '%%s' '%[19]s'; elif [ -f "%[12]s" ]; then printf '%%s' '%[20]s'; elif [ -f "%[28]s" ]; then printf '%%s' '%[19]s'; else printf '%%s' '%[21]s'; fi;;
      "repos/testorg/project/commits/%[7]s/status") printf '%%s' '%[22]s';;
      "repos/testorg/project/commits/%[7]s/pulls") printf '%%s' '%[31]s';;
      "repos/testorg/project/contents/.github/workflows/ci.yml?ref=main") printf '%%s' '%[15]s';;
      "repos/testorg/project/commits?sha=main&path=.github%%2Fworkflows%%2Fci.yml&since=2026-12-14T17%%3A30%%3A00Z&per_page=1") printf '%%s' '%[32]s';;
      *) exit 31;;
    esac;;
esac
`,
		bridgeRunID, log, env.calls, bridgeRerunPath, onPost, pr, head, branch, runs,
		env.phase2, run2done, env.phase1, run2running, run1,
		contents,
		jobs2done, jobs2running, jobs1,
		checks2done, checks2running, checks1,
		legacy,
		env.cntPR, env.preClosed, closedPR,
		env.cntRun, env.preUnknown, env.preAdvance,
		env.cntJobs, env.cntChecks,
		prLinks, baseCommits)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return env
}

// callsList returns every recorded api invocation line.
func (e *bridgeEnv) callsList(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(e.calls)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// rerunCalls returns the recorded rerun POST invocations.
func (e *bridgeEnv) rerunCalls(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, call := range e.callsList(t) {
		if strings.Contains(call, bridgeRerunPath) {
			out = append(out, call)
		}
	}
	return out
}

// startBridgeReview seeds the approved reviewing candidate and wires the
// real adapter behind the typed gateway, the same construction the
// production daemon constructor (cmd/clickvibe-daemon serve → wireCIRerun)
// performs against the live github.Client and repo resolver.
func startBridgeReview(t *testing.T, onPost string) (*strictFixture, *ciGateHost, *reviewerGateAgent, *bridgeEnv) {
	t.Helper()
	f, host, agent, head, _ := startFailedCIReview(t, func(task *store.Task, h string) {
		task.ReviewedSHA, task.ReviewReport, task.ApprovedSHA = h, "approved: ok", h
	}, nil)
	env := installBridgeGH(t, head, strictIssueBranch, onPost)
	f.repo.CIRerun = bridgePolicy(t)
	client := github.New(nil)
	f.engine.CIRerun = NewCIRerunGateway(client, func(context.Context, string) (config.Repo, error) {
		return f.repo, nil
	})
	return f, host, agent, env
}

// TestCIRerunBridgeResolves636ThroughRealAdapter is the composed #636
// regression: real review entry → typed bridge → real adapter → fake gh.
// Exactly one POST hits the exact failed-job endpoint; the pending readback
// parks durably; the externally visible advance resolves through read-only
// adoption; the last approved review survives; no repair round is charged;
// the parallel pass and aggregate jobs are never separately rerun.
func TestCIRerunBridgeResolves636ThroughRealAdapter(t *testing.T) {
	f, host, agent, env := startBridgeReview(t, `touch "@P1@"`)
	id := f.taskID
	// Entry 1: the review fails on red checks, the adapter admits the #636
	// target, one POST lands, and the running attempt parks the episode.
	parked, err := driveUntilSettled(t, f, id, 1)
	waitParked(t, err)
	row := parked
	if row.State != store.Queued || row.ResumeState != store.Reviewing || row.WaitDue.IsZero() {
		t.Fatalf("parked row = %+v, want queued/reviewing behind the durable due gate", row)
	}
	journal := decodeCIRerunJournal(row.CIRerunJSON)
	if journal == nil || journal.Sends != 1 || journal.ObservedSends != 0 ||
		journal.RunID != bridgeRunID || journal.FailedJobID != bridgeRootJobID {
		t.Fatalf("parked journal = %+v, want one unproven send on the exact #636 target", journal)
	}
	if !journal.SkippedEvidence || journal.Step != "Prepare FFmpeg" || journal.JobKey != ".github/workflows/ci.yml:server-tests" {
		t.Fatalf("journal lost the #636 shape: %+v", journal)
	}
	// Exactly one POST, to the exact failed job endpoint only.
	reruns := env.rerunCalls(t)
	if len(reruns) != 1 {
		t.Fatalf("rerun POSTs recorded = %d (%v), want exactly 1", len(reruns), reruns)
	}
	for _, call := range env.callsList(t) {
		if strings.Contains(call, "/rerun") && !strings.Contains(call, bridgeRerunPath) {
			t.Fatalf("a job other than the exact failed one was rerun: %q", call)
		}
	}
	// The reviewer did not run again; the approval is still frozen.
	if agent.startedStarted() {
		t.Fatalf("reviewer ran again during the rerun episode")
	}
	if row.ApprovedSHA != row.ReviewedSHA || row.ReviewReport == "" {
		t.Fatalf("last approved review not preserved through the park: %+v", row)
	}
	if row.CIRepairRounds != 0 {
		t.Fatalf("CIRepairRounds = %d, want 0: an infrastructure retry never charges the budget", row.CIRepairRounds)
	}

	// Phase 2: the rerun completes green on GitHub's side.
	touchPath(t, env.phase2)
	host.setCI("green")
	if _, err := driveUntilSettled(t, f, id, 2); err != nil {
		t.Fatalf("resolved entry = %v, want nil", err)
	}
	row = taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("resolved rerun must clear the journal, got %q", row.CIRerunJSON)
	}
	if row.CIRepairRounds != 0 || row.ApprovedSHA != row.ReviewedSHA {
		t.Fatalf("resolution disturbed the frozen approval or budget: %+v", row)
	}
	if prompt, open := openAttentionPrompt(t, f, id); open && strings.Contains(prompt, "CI 重跑恢复") {
		t.Fatalf("resolved rerun escalated: %q", prompt)
	}
	if n := len(env.rerunCalls(t)); n != 1 {
		t.Fatalf("rerun POSTs after resolution = %d, want exactly 1 total", n)
	}
}

// TestCIRerunBridgeRefusedPostEscalatesOnce covers the cross-boundary
// definitive refusal: the adapter's typed 403 refusal escalates exactly
// once with the tests-skipped wording and valid recovery actions only, and
// the POST is never retried.
func TestCIRerunBridgeRefusedPostEscalatesOnce(t *testing.T) {
	f, _, _, env := startBridgeReview(t,
		`printf 'gh: Resource not accessible by integration (HTTP 403)' >&2; exit 1`)
	id := f.taskID
	result, err := driveUntilSettled(t, f, id, 3)
	if err != nil {
		t.Fatalf("refused entry = %v, want a handled escalation", err)
	}
	if result.State != store.NeedsInput || result.ResumeState != store.Reviewing {
		t.Fatalf("refused rerun state = %s/%s, want needs_input/reviewing", result.State, result.ResumeState)
	}
	prompt, open := openAttentionPrompt(t, f, id)
	if !open || !strings.Contains(prompt, "CI 重跑恢复") {
		t.Fatalf("refusal produced no escalation prompt: open=%v %q", open, prompt)
	}
	if !strings.Contains(prompt, "明确拒绝") {
		t.Fatalf("escalation lost the refusal cause: %q", prompt)
	}
	if !strings.Contains(prompt, "测试被跳过或运行器超时") {
		t.Fatalf("escalation lost the tests-skipped distinction: %q", prompt)
	}
	if !strings.Contains(prompt, "/resume") {
		t.Fatalf("escalation does not offer the valid recovery action: %q", prompt)
	}
	if journal := decodeCIRerunJournal(taskOf(t, f, id).CIRerunJSON); journal == nil || !journal.Escalated {
		t.Fatalf("escalation journal not persisted: %+v", journal)
	}
	if n := len(env.rerunCalls(t)); n != 1 {
		t.Fatalf("refused POST retried: %d POSTs recorded, want 1", n)
	}
}

// TestCIRerunBridgeLostResponseNeverReplays covers the cross-boundary lost
// response: an uncertain POST (no typed status reaches the adapter) is
// never replayed; the episode reconciles by read-only adoption of the
// externally advanced attempt.
func TestCIRerunBridgeLostResponseNeverReplays(t *testing.T) {
	// The POST loses its response AND touches phase 1: the write landed
	// despite the lost response, modeling an uncertain outcome.
	f, _, _, env := startBridgeReview(t, `exit 1`)
	id := f.taskID
	// Entry 1: uncertain POST outcome, then the readback shows the attempt
	// advanced in progress. The engine must park, not replay.
	parked, err := driveUntilSettled(t, f, id, 1)
	waitParked(t, err)
	_ = parked
	touchPath(t, env.phase1) // the external advance becomes visible now
	if n := len(env.rerunCalls(t)); n != 1 {
		t.Fatalf("uncertain POST replayed: %d POSTs recorded, want 1", n)
	}
	// Phase 2: the attempt completes green; read-only adoption resolves.
	touchPath(t, env.phase2)
	if _, err := driveUntilSettled(t, f, id, 2); err != nil {
		t.Fatalf("reconciled entry = %v", err)
	}
	row := taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("reconciled rerun must clear the journal, got %q", row.CIRerunJSON)
	}
	if n := len(env.rerunCalls(t)); n != 1 {
		t.Fatalf("reconciliation issued extra POSTs: %d, want 1", n)
	}
}

// TestCIRerunBridgeUnknownOutcomeWindowEscalates covers stale/missing
// evidence: an uncertain POST whose readback still shows the original
// failure stays unproven; when the persisted observation window is
// exhausted the episode pauses with exactly one escalation and still no
// second POST.
func TestCIRerunBridgeUnknownOutcomeWindowEscalates(t *testing.T) {
	f, _, _, env := startBridgeReview(t, `exit 1`)
	f.engine.CIWaitLimit = 300 * time.Millisecond
	id := f.taskID
	result, err := driveUntilSettled(t, f, id, 30)
	if err != nil {
		t.Fatalf("unproven episode = %v, want a handled escalation", err)
	}
	if result.State != store.NeedsInput {
		t.Fatalf("exhausted observation state = %s, want needs_input", result.State)
	}
	prompt, open := openAttentionPrompt(t, f, id)
	if !open || !strings.Contains(prompt, "仍无法确认") {
		t.Fatalf("observation-window escalation missing: open=%v %q", open, prompt)
	}
	if n := len(env.rerunCalls(t)); n != 1 {
		t.Fatalf("second POST issued despite unproven evidence: %d, want 1", n)
	}
}

// TestCIRerunBridgePreSendAdvanceAdoptsWithoutPost is the composed
// external-advance regression: between admission and the final pre-POST
// read the run visibly advanced to a strictly newer completed green
// attempt. Exactly zero POSTs; the advance is adopted read-only; the
// journal clears and the reviewing row keeps its frozen approval. The
// call record is the visible ordering event: a run-detail read happened,
// no rerun POST followed.
func TestCIRerunBridgePreSendAdvanceAdoptsWithoutPost(t *testing.T) {
	f, _, _, env := startBridgeReview(t, `exit 31`)
	id := f.taskID
	touchPath(t, env.preAdvance)
	row := taskOf(t, f, id)
	if err := runReviewEntry(t, f, &row); err != nil {
		t.Fatalf("advanced entry = %v, want handled adoption", err)
	}
	if n := len(env.rerunCalls(t)); n != 0 {
		t.Fatalf("externally advanced attempt produced %d POSTs, want 0", n)
	}
	sawRunRead := false
	for _, call := range env.callsList(t) {
		if strings.Contains(call, fmt.Sprintf("repos/%s/actions/runs/%d ", bridgeRepo, bridgeRunID)) {
			sawRunRead = true
		}
	}
	if !sawRunRead {
		t.Fatalf("no authenticated run readback recorded before the (absent) POST: %v", env.callsList(t))
	}
	row = taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("adopted advance must clear the journal, got %q", row.CIRerunJSON)
	}
	if row.State != store.Reviewing || row.ApprovedSHA != row.ReviewedSHA {
		t.Fatalf("resolved row disturbed: %+v", row)
	}
	if _, open := openAttentionPrompt(t, f, id); open {
		t.Fatal("read-only adoption must not escalate")
	}
}

// TestCIRerunBridgePreSendClosedPRStopsWithoutPost: the PR moved or closed
// between admission and the final read. The typed mismatch stops stale
// recovery with exactly zero POSTs and a cleared journal — the stale
// failure is never routed to repair or to Lead.
func TestCIRerunBridgePreSendClosedPRStopsWithoutPost(t *testing.T) {
	f, _, _, env := startBridgeReview(t, `exit 31`)
	id := f.taskID
	touchPath(t, env.preClosed)
	row := taskOf(t, f, id)
	if err := runReviewEntry(t, f, &row); err != nil {
		t.Fatalf("closed-PR entry = %v, want handled stop", err)
	}
	if n := len(env.rerunCalls(t)); n != 0 {
		t.Fatalf("moved candidate produced %d POSTs, want 0", n)
	}
	row = taskOf(t, f, id)
	if row.CIRerunJSON != "" {
		t.Fatalf("stale recovery stop must clear the journal, got %q", row.CIRerunJSON)
	}
	if _, open := openAttentionPrompt(t, f, id); open {
		t.Fatal("stale stop must not escalate")
	}
}

// TestCIRerunBridgePreSendUnknownParksWithoutPost: the pre-POST readback
// itself fails (transport/unknown evidence before the send). Zero POSTs,
// the claimed slot stays, and the bounded window ends in the single
// transactional escalation — never a blind reissue.
func TestCIRerunBridgePreSendUnknownParksWithoutPost(t *testing.T) {
	f, _, _, env := startBridgeReview(t, `exit 31`)
	f.engine.CIWaitLimit = 300 * time.Millisecond
	id := f.taskID
	touchPath(t, env.preUnknown)
	_, err := driveUntilSettled(t, f, id, 30)
	if err != nil {
		t.Fatalf("unproven pre-send episode = %v, want a handled escalation", err)
	}
	if n := len(env.rerunCalls(t)); n != 0 {
		t.Fatalf("unknown pre-send evidence produced %d POSTs, want 0", n)
	}
	row := taskOf(t, f, id)
	if row.State != store.NeedsInput || row.ResumeState != store.Reviewing {
		t.Fatalf("unproven pre-send state = %s/%s, want needs_input/reviewing", row.State, row.ResumeState)
	}
	prompt, open := openAttentionPrompt(t, f, id)
	if !open || !strings.Contains(prompt, "仍无法确认") {
		t.Fatalf("pre-send unknown escalation missing: open=%v %q", open, prompt)
	}
}

// TestCIRerunBridgeResolverIdentityMismatchFailsClosed: a repo resolver
// returning a different identity fails closed before any read or write —
// the fake gh records nothing.
func TestCIRerunBridgeResolverIdentityMismatchFailsClosed(t *testing.T) {
	f, _, _, env := startBridgeReview(t, `exit 0`)
	target := &ciRerunTarget{Repo: bridgeRepo, PRNumber: 17, HeadSHA: strings.Repeat("a", 40),
		BaseBranch: "main", Branch: strictIssueBranch, RunID: bridgeRunID,
		OriginalAttempt: 1, FailedJobID: bridgeRootJobID, WorkflowPath: ".github/workflows/ci.yml"}
	client := github.New(nil)
	gw := NewCIRerunGateway(client, func(context.Context, string) (config.Repo, error) {
		return config.Repo{Repo: "other/repo", BaseBranch: "main"}, nil
	})
	if _, err := gw.Observe(f.ctx, target); err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("Observe = %v, want a typed identity mismatch error", err)
	}
	if _, err := gw.RequestRerun(f.ctx, target); err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("RequestRerun = %v, want a typed identity mismatch error", err)
	}
	if calls := env.callsList(t); len(calls) != 0 {
		t.Fatalf("mismatched identity still reached GitHub: %v", calls)
	}
}
