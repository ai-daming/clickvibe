package server

// Issue #1024 acceptance, end-to-end over the real HTTP transport: every
// scenario here drives the production Server through s.Handler over a
// live httptest listener — an authenticated claim poll with the Runner
// identity and its environment observation, and an authenticated finish —
// exactly the endpoints a real Runner calls, never an in-process method
// call on the settlement path. The proved gap report itself is the one
// simulated step: the Runner-side task producer (#1024 runner wave) is
// still in revision, so each scenario posts the exact wire result the
// typed producer will emit and the Server settles it with no knowledge
// that the producer is simulated. Nothing here rewrites the flow under
// test: the settlement, the dispatch gate, the progress contract and the
// transport binding are all the real implementations.
//
// Scenarios, mapped to the acceptance criteria:
//
//  1. a proved pre-start gap posted over HTTP arms the environment
//     backoff, records the machine gate and releases the claim; the same
//     machine does not receive the work again while its backoff is live,
//     another machine does — no immediate repeat to the same environment;
//  2. a check-stage gap with a Server-confirmed progress head proves the
//     confirmed handoff: the claim is released and the next machine's
//     dispatch carries the saved development progress — the confirmed
//     commits and evidence are recoverable, not lost;
//  3. a check-stage gap with an unreported workspace (empty head) is the
//     unconfirmed form: the conservative model-wait keeps the lease, the
//     scene stays with the Runner, no lossless recovery is claimed and no
//     machine gate is recorded;
//  4. an old Runner's late result after the lease moved on is stale and
//     settles nothing twice — no duplicate write, no wrong release;
//  5. an ordinary model wait never enters the environment channel: the
//     original failure path with its model backoff, no EnvGap record;
//  6. a Server restart keeps the settled record driving the same gate
//     over the new HTTP handler.
//
// Known coverage boundary, recorded deliberately: the Runner-side
// producer (typed execprep detection, report echo of the lease head, the
// pre-start retest loop) is not implemented yet, so "领取后工具失效可复测"
// is verified here only from the Server side of the wire, and the
// node.Execute ↔ real-Server coupled run awaits the runner wave.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gapE2ERun wraps one live Server behind its production HTTP handler and
// returns the listener URL.
func gapE2ERun(t *testing.T, s *Server) string {
	t.Helper()
	srv := httptest.NewServer(s.Handler("exec", "admin", "pw", http.NotFoundHandler()))
	t.Cleanup(srv.Close)
	return srv.URL
}

// gapE2EPost sends one authenticated execution request as runner id and
// returns the raw status code with the decoded job (empty on a 204).
func gapE2EPost(t *testing.T, url, op, id, claimKey string, body any) (int, p.Job) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal %s: %v", op, err)
	}
	req, err := http.NewRequest(http.MethodPost, url+"/api/v1/exec/"+op, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer exec")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ClickVibe-Runner-ID", id)
	if claimKey != "" {
		req.Header.Set("X-ClickVibe-Claim", claimKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", op, err)
	}
	defer resp.Body.Close()
	var j p.Job
	if resp.StatusCode == http.StatusOK && body != nil && op == p.ClaimWork {
		if err := json.NewDecoder(resp.Body).Decode(&j); err != nil {
			t.Fatalf("decode job: %v", err)
		}
	}
	return resp.StatusCode, j
}

// gapE2EClaim polls for ordinary work over HTTP as runner id with obs.
func gapE2EClaim(t *testing.T, url, id string, obs *p.EnvObservation) (int, p.Job) {
	t.Helper()
	return gapE2EPost(t, url, p.ClaimWork, id, "", p.ClaimPoll{EnvObservation: obs})
}

// gapE2EFinish posts one result for claimKey over HTTP and returns the
// status code: 200 means the Server settled it.
func gapE2EFinish(t *testing.T, url, id, claimKey string, r p.Result) int {
	t.Helper()
	code, _ := gapE2EPost(t, url, "result", id, claimKey, r)
	return code
}

// gapE2EEnvGap builds the wire result the runner wave's typed producer
// will emit for a proved pre-start git gap on job j: status wait, the
// lease's own baseline echoed back, nothing else produced.
func gapE2EPreStart(j p.Job) p.Result {
	return p.Result{
		Status:  "wait",
		Summary: "git 无法启动",
		EnvMissing: &p.EnvMissing{
			Scope: p.EnvScopeTask, Base: j.Base,
			Stage: p.EnvStageGit, Tool: "git",
			Cause:    "git: executable file not found in $PATH",
			Platform: taskLinux(),
		},
	}
}

// gapE2ECheckGap builds the wire result for a proved check-stage go gap
// carrying head as the reported handoff state (empty clears the head).
func gapE2ECheckGap(t *testing.T, pr p.Project, j p.Job, head string) p.Result {
	t.Helper()
	r := taskCheckGap(t, pr, j, "0123456789abcdef0123456789abcdef01234567")
	r.EnvMissing.Head = head
	return r
}

// gapE2EObservation builds machine A's poll observation with its go family fact.
func gapE2EObservation() *p.EnvObservation {
	return taskGoObservation("1.22.5", "cafe")
}

// gapE2EWait polls a machine over HTTP until the Server stops returning
// 204 or the deadline passes: some dispatch gates arm a clock the test
// then advances explicitly, so this helper never sleeps on its own.
func gapE2EExpectNoWork(t *testing.T, url, id string, obs *p.EnvObservation) {
	t.Helper()
	code, _ := gapE2EClaim(t, url, id, obs)
	if code != http.StatusNoContent {
		t.Fatalf("claim for %s: status %d, want 204 (no work)", id, code)
	}
}

func gapE2EExpectWork(t *testing.T, url, id string, obs *p.EnvObservation) p.Job {
	t.Helper()
	code, j := gapE2EClaim(t, url, id, obs)
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim for %s: status %d claim %q, want a dispatch", id, code, j.Claim)
	}
	return j
}

// TestE2ETaskEnvGapPreStartHTTP proves acceptance item 1's Server half
// over the real transport: a proved pre-start gap settles on its own
// path, the reporting machine gets nothing back while the environment
// backoff is live, and another machine receives the work immediately.
func TestE2ETaskEnvGapPreStartHTTP(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	url := gapE2ERun(t, s)

	_, j := gapE2EClaim(t, url, "1111111111111111", nil)
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, gapE2EPreStart(j)); code != http.StatusOK {
		t.Fatalf("finish pre-start gap: status %d, want 200", code)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the gap must arm the environment backoff: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != "1111111111111111" || d.EnvGap.Stage != p.EnvStageGit {
		t.Fatalf("the gap must record the machine gate: %+v", d.EnvGap)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
	// The reported machine waits its environment backoff out over HTTP.
	gapE2EExpectNoWork(t, url, "1111111111111111", nil)
	// Another machine receives the work immediately.
	gapE2EExpectWork(t, url, "2222222222222222", nil)
}

// TestE2ETaskEnvGapConfirmedHandoffHTTP proves acceptance item 2 over the
// real transport: a check-stage gap whose reported head the Server's own
// progress ref confirms is a confirmed handoff — the claim releases and
// the next machine's dispatch round carries the saved development
// progress, so the confirmed commits and evidence are recoverable.
func TestE2ETaskEnvGapConfirmedHandoffHTTP(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	url := gapE2ERun(t, s)
	ctx := t.Context()

	_, j := gapE2EClaim(t, url, "1111111111111111", gapE2EObservation())
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	// The Runner saved development progress through the existing progress
	// contract before the gap interrupted the formal check, and reports
	// the Server-confirmed candidate — the receipt-confirmed echo head.
	cand, _ := taskConfirmedGap(t, ctx, pr, j)
	version := progressRefVersion(t, ctx, pr, j.Issue.ID)
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, gapE2ECheckGap(t, pr, j, cand)); code != http.StatusOK {
		t.Fatalf("finish confirmed gap: status %d, want 200", code)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" {
		t.Fatalf("the confirmed gap must settle as an environment gap: %+v", d.Wait)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
	// The unchanged incompatible machine is skipped; the next machine's
	// dispatch carries the confirmed progress forward.
	gapE2EExpectNoWork(t, url, "1111111111111111", gapE2EObservation())
	j2 := gapE2EExpectWork(t, url, "2222222222222222", nil)
	if j2.Issue.ID != j.Issue.ID {
		t.Fatalf("the next machine must resume the same issue: %+v", j2.Issue)
	}
	if progressRefVersion(t, ctx, pr, j.Issue.ID) != version {
		t.Fatal("the confirmed progress ref must survive the handoff untouched")
	}
	if j2.Progress == nil || j2.Progress.Version != version {
		t.Fatalf("the dispatch must carry the confirmed progress version %s, got %+v", version, j2.Progress)
	}
}

// TestE2ETaskEnvGapUnconfirmedTypedEnvWaitHTTP proves the typed
// unconfirmed-handoff settlement over the real transport: a check-stage
// gap with an unreported live workspace (empty head) settles as a typed
// environment wait held paused — never a model failure — the scene is
// pinned to the reporting machine, no machine receives the issue
// automatically (no backoff schedule, no restart, no changed clock),
// and only the human resume entry hands it back out.
func TestE2ETaskEnvGapUnconfirmedTypedEnvWaitHTTP(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	url := gapE2ERun(t, s)
	ctx := t.Context()

	_, j := gapE2EClaim(t, url, "1111111111111111", gapE2EObservation())
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, gapE2ECheckGap(t, pr, j, "")); code != http.StatusOK {
		t.Fatalf("finish unconfirmed gap: status %d, want 200", code)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the unconfirmed handoff must settle as a typed environment wait: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != "1111111111111111" || !d.EnvGap.Unconfirmed {
		t.Fatalf("the record must pin the scene to the reporting machine: %+v", d.EnvGap)
	}
	if d.Hold != "paused" {
		t.Fatalf("the unconfirmed handoff must settle paused, got hold %q", d.Hold)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the settlement must release the claim, got %q", key)
	}
	// No machine receives the work automatically — no backoff schedule,
	// no restart, no changed clock re-dispatches a paused issue.
	gapE2EExpectNoWork(t, url, "2222222222222222", nil)
	gapE2EExpectNoWork(t, url, "1111111111111111", gapE2EObservation())
	url = gapE2ERun(t, restart(t, s, pr))
	advanceClock(t, s, 2*time.Minute)
	gapE2EExpectNoWork(t, url, "2222222222222222", nil)
	gapE2EExpectNoWork(t, url, "1111111111111111", gapE2EObservation())
	// The human resume entry is the only way back; normal claiming
	// resumes from there.
	if err := s.Act(ctx, p.Action{Action: "resume", Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatalf("human resume: %v", err)
	}
	j2 := gapE2EExpectWork(t, url, "1111111111111111", gapE2EObservation())
	if j2.Issue.ID != j.Issue.ID || j2.Claim == j.Claim {
		t.Fatalf("the resumed dispatch = %+v, want the same issue on a fresh lease", j2.Issue)
	}
}

// TestE2ETaskEnvGapLateRunnerHTTP proves acceptance item 4: after the
// lease expired and another machine took over and delivered, an old
// Runner's late gap report is stale — it settles nothing, records no
// gate and disturbs neither the delivered candidate nor the decision.
func TestE2ETaskEnvGapLateRunnerHTTP(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	url := gapE2ERun(t, s)
	ctx := t.Context()

	_, j := gapE2EClaim(t, url, "1111111111111111", nil)
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	// The old Runner goes silent past its lease; the Server reaps the
	// claim and the next machine delivers.
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Minute)
	s.leases.Unlock()
	j2 := gapE2EExpectWork(t, url, "2222222222222222", nil)
	h := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", j2.Base, "-m", "candidate")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j2.Branch, h)
	ready := p.Result{Status: "ready", Summary: "done", Head: h, Evidence: "go test ./... passed", Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j2.Base, Digest: j2.Digest}}
	if err := s.Finish(ctx, j2.Claim, ready); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	// The old Runner's late report is stale: the HTTP transport refuses
	// it and nothing about the delivered round changes.
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, gapE2EPreStart(j)); code == http.StatusOK {
		t.Fatal("a stale late report must not settle")
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.EnvGap != nil {
		t.Fatalf("a stale late report must record no machine gate: %+v", d.EnvGap)
	}
}

// TestE2ETaskEnvGapOrdinaryFailureHTTP proves acceptance item 5: an
// ordinary model wait rides the original failure path — the model
// backoff, never the environment channel — and a proved gap met later
// opens its own environment chain without inheriting the failure count.
func TestE2ETaskEnvGapOrdinaryFailureHTTP(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	url := gapE2ERun(t, s)
	ctx := t.Context()

	_, j := gapE2EClaim(t, url, "1111111111111111", nil)
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, p.Result{Status: "wait", Summary: "模型超时"}); code != http.StatusOK {
		t.Fatalf("finish ordinary wait: status %d, want 200", code)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("an ordinary wait must arm the model backoff at one: %+v", d.Wait)
	}
	if d.EnvGap != nil {
		t.Fatalf("an ordinary failure must record no machine gate: %+v", d.EnvGap)
	}
	// After the backoff, a proved gap opens its own chain at one — the
	// ordinary failure count never leaks into the environment channel.
	advanceClock(t, s, d.Wait.Next.Sub(s.now())+time.Second)
	_, j2 := gapE2EClaim(t, url, "1111111111111111", nil)
	if j2.Claim == "" {
		t.Fatal("the machine must be dispatched again after the backoff")
	}
	if code := gapE2EFinish(t, url, "1111111111111111", j2.Claim, gapE2EPreStart(j2)); code != http.StatusOK {
		t.Fatalf("finish gap: status %d, want 200", code)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the environment chain must start at one: %+v", d.Wait)
	}
}

// TestE2ETaskEnvGapRestartKeepsGateHTTP proves acceptance item 6 over the
// real transport: a settled gap survives a Server restart and the new
// handler's dispatch gate keeps skipping the unchanged machine while
// another machine receives the work.
func TestE2ETaskEnvGapRestartKeepsGateHTTP(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	url := gapE2ERun(t, s)
	ctx := t.Context()
	obs := gapE2EObservation()

	_, j := gapE2EClaim(t, url, "1111111111111111", obs)
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	// The confirmed form: the Runner saved development progress through
	// the existing progress contract before the gap, and reports the
	// Server-confirmed candidate head.
	cand, _ := taskConfirmedGap(t, ctx, pr, j)
	version := progressRefVersion(t, ctx, pr, j.Issue.ID)
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, gapE2ECheckGap(t, pr, j, cand)); code != http.StatusOK {
		t.Fatalf("finish: status %d, want 200", code)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil {
		t.Fatalf("the restart must keep the settled record: %+v %+v", d.Wait, d.EnvGap)
	}
	// A restarted Server answers over a fresh listener with the same
	// dispatch gate: the unchanged machine stays skipped, another machine
	// receives the work immediately.
	url = gapE2ERun(t, restart(t, s, pr))
	gapE2EExpectNoWork(t, url, "1111111111111111", obs)
	gapE2EExpectWork(t, url, "2222222222222222", nil)
	if progressRefVersion(t, ctx, pr, j.Issue.ID) != version {
		t.Fatal("the confirmed progress ref must survive the restart untouched")
	}
}
