package server

// Issue #1027 acceptance, workstream A (ordinary claim, unclaimed and
// queue), over the real entries: the environment-block projection is read
// through the same /api/items route the page uses, and the in-place
// re-verification runs through the real POST /api/actions desk action
// pipeline — the same authentication, status/wait binding, audit and
// refusal paths as every other action. No scenario dispatches through the
// re-verify: the claim scan remains the only dispatcher, and every
// settlement here is judged against the dispatch behavior the scan shows.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// envClaimWeb wires the real connector handler in front of the Server and
// returns the combined handler plus the listener URL.
func envClaimWeb(t *testing.T, s *Server, login bool) (http.Handler, string) {
	t.Helper()
	if login {
		// #995: the in-site login gate is the console's real authorization
		// boundary — only the verified Basic pair carries admin rights.
		s.EnableConsoleLogin()
	}
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("exec", "admin", "pass", ui)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv.URL
}

// envClaimAction posts one env_reverify action with basic auth and returns
// the raw status and decoded body.
func envClaimAction(t *testing.T, h http.Handler, a p.Action, user, pass string) (int, p.EnvReverifyResult) {
	t.Helper()
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/actions", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(user, pass)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	var out p.EnvReverifyResult
	if resp.Code != http.StatusOK {
		t.Logf("env reverify refused: HTTP %d %s", resp.Code, resp.Body)
	}
	if resp.Code == http.StatusOK {
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode env reverify result: %v (%s)", err, resp.Body)
		}
	}
	return resp.Code, out
}

// envClaimItem reads the issue's projected item through the real /api/items.
func envClaimItem(t *testing.T, h http.Handler) p.Item {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/items?project=demo", nil)
	req.SetBasicAuth("admin", "pass")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /api/items: HTTP %d %s", resp.Code, resp.Body)
	}
	var out struct {
		Items []p.Item
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil || len(out.Items) != 1 {
		t.Fatalf("items readback: %s (%v)", resp.Body, err)
	}
	return out.Items[0]
}

// gapWaitSeed drives a proved pre-start git gap onto the issue over the
// real claim/result endpoints and returns the wired handler and job.
func gapWaitSeed(t *testing.T) (*Server, *fixture, p.Project, http.Handler, string, p.Job) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	h, url := envClaimWeb(t, s, false)
	_, j := gapE2EClaim(t, url, "1111111111111111", nil)
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, gapE2EPreStart(j)); code != http.StatusOK {
		t.Fatalf("finish pre-start gap: status %d, want 200", code)
	}
	return s, f, pr, h, url, j
}

// TestEnvClaimGapProjectionAndReverify walks the ordinary gap: the blocked
// item projects the proved missing tool with its bounded facts and a bound
// re-verify offer; the re-verify with the exact binding settles unchanged
// without re-dispatching; a second identical click refuses stale; a moved
// base makes the record stale and the re-verify clears the old reason, so
// the next claim dispatches again.
func TestEnvClaimGapProjectionAndReverify(t *testing.T) {
	t.Parallel()
	_, f, pr, h, url, j := gapWaitSeed(t)
	ctx := t.Context()

	it := envClaimItem(t, h)
	b := it.EnvBlock
	if b == nil || b.Stage != p.EnvBlockStageClaim || b.Kind != p.EnvBlockMissing {
		t.Fatalf("the blocked item must project a claim-stage missing block, got %+v", b)
	}
	if b.Detail == "" || b.Recoverable != true || b.Reverify == nil || b.Reverify.Action != p.ActionEnvReverify {
		t.Fatalf("the block must carry the bounded reason and a bound offer: %+v", b)
	}
	if b.Reverify.ExpectedStatus != it.Status {
		t.Fatalf("the offer must bind the status the page saw: %q vs %q", b.Reverify.ExpectedStatus, it.Status)
	}
	if len(b.Conditions) != 1 || b.Conditions[0].Tool != "git" || b.Conditions[0].Satisfied {
		t.Fatalf("the gap must render as one unsatisfied condition: %+v", b.Conditions)
	}

	// Authorization binding: a wrong expected status refuses without any
	// settlement.
	code, _ := envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: j.Issue.ID, Action: p.ActionEnvReverify,
		ExpectedStatus: "running", RequestID: "env-1",
	}, "admin", "pass")
	if code == http.StatusOK {
		t.Fatalf("a stale expected status must refuse, got HTTP %d", code)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.EnvGap == nil {
		t.Fatal("a refused re-verify must not clear the record")
	}

	// The exact binding settles unchanged: no dispatch, no re-download,
	// the record stays, the same machine still gets no work.
	it = envClaimItem(t, h)
	code, res := envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: j.Issue.ID, Action: p.ActionEnvReverify,
		ExpectedStatus: it.Status, ExpectedWaitID: strPtr(it.EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-3",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyUnchanged {
		t.Fatalf("the bound re-verify must settle unchanged: HTTP %d %+v", code, res)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.EnvGap == nil || d.Wait == nil || d.Wait.Kind != "env" {
		t.Fatalf("an unchanged re-verify must keep the record: %+v %+v", d.EnvGap, d.Wait)
	}
	gapE2EExpectNoWork(t, url, "1111111111111111", nil)

	// The same click again is an idempotent repeat: the same unchanged
	// verdict, no re-dispatch, no second state change.
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: j.Issue.ID, Action: p.ActionEnvReverify,
		ExpectedStatus: it.Status, ExpectedWaitID: strPtr(it.EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-3",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyUnchanged {
		t.Fatalf("a repeated identical click must repeat the unchanged verdict without re-dispatch, got HTTP %d %+v", code, res)
	}
	gapE2EExpectNoWork(t, url, "1111111111111111", nil)

	// A moved base makes the record stale: the re-verify clears the old
	// reason in place and the next claim dispatches again — through the
	// ordinary scan, never through the re-verify itself.
	advance(t, f, pr, "feature.txt", "changed\n")
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: j.Issue.ID, Action: p.ActionEnvReverify,
		ExpectedStatus: it.Status, ExpectedWaitID: strPtr(it.EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-4",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyDispatched {
		t.Fatalf("a stale record must settle dispatched: HTTP %d %+v", code, res)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.EnvGap != nil || d.Wait != nil {
		t.Fatalf("a stale record must be cleared: %+v %+v", d.EnvGap, d.Wait)
	}
	if it := envClaimItem(t, h); it.EnvBlock != nil {
		t.Fatalf("a recovered issue must lose the old reason, got %+v", it.EnvBlock)
	}
	gapE2EExpectWork(t, url, "1111111111111111", nil)
}

// TestEnvClaimLiveLeaseRefusal proves the new-lease guard: while a lease
// is live, an in-place re-verify refuses without touching the lease and
// without a double dispatch.
func TestEnvClaimLiveLeaseRefusal(t *testing.T) {
	t.Parallel()
	s, _, pr, h, url, _ := gapWaitSeed(t)
	ctx := t.Context()
	// Another machine takes the work: a new live lease now owns the round.
	j2 := gapE2EExpectWork(t, url, "2222222222222222", nil)
	code, res := envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: j2.Issue.ID, Action: p.ActionEnvReverify, RequestID: "env-lease",
	}, "admin", "pass")
	if code == http.StatusOK || res.Accepted {
		t.Fatalf("a live lease must refuse the re-verify, got HTTP %d %+v", code, res)
	}
	if key := s.issueLeaseKey(pr.Name, j2.Issue.ID); key == "" {
		t.Fatal("the live lease must stay untouched")
	}
	_ = ctx
}

// TestEnvClaimUnclaimedNote proves the unclaimed case: a dispatch the
// platform gate refused projects as an environment block — never a run
// failure — and the in-place re-verify only resets the display, without
// dispatching or fabricating a success.
func TestEnvClaimUnclaimedNote(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	h, _ := envClaimWeb(t, s, false)
	s.setWait(pr.Name, "opaque",
		p.Diagnostic("本次派发被环境条件阻止（机器平台 linux/amd64 不满足 os=windows）；候选保留原位，下次领取请求将重新判断。"))
	it, err := s.Items(t.Context(), pr.Name)
	if err != nil || len(it) != 1 {
		t.Fatalf("items: %v", err)
	}
	b := it[0].EnvBlock
	if b == nil || b.Stage != p.EnvBlockStageClaim || b.Kind != p.EnvBlockPlatform || !b.Recoverable {
		t.Fatalf("the unclaimed platform refusal must project recoverable, got %+v", b)
	}
	// An undeclared machine is an unknown condition, not a judged mismatch.
	s.setWait(pr.Name, "opaque",
		p.Diagnostic("本次派发被环境条件阻止（机器未声明平台，无法确认满足 os=windows）；候选保留原位，下次领取请求将重新判断。"))
	it, _ = s.Items(t.Context(), pr.Name)
	if it[0].EnvBlock == nil || it[0].EnvBlock.Kind != p.EnvBlockUnknown {
		t.Fatalf("an undeclared machine must read as unknown, got %+v", it[0].EnvBlock)
	}
	// Dependency notes are never projected as environment blocks.
	s.setWait(pr.Name, "opaque", "等待依赖任务 finish-first 完成")
	it, _ = s.Items(t.Context(), pr.Name)
	if it[0].EnvBlock != nil {
		t.Fatalf("a dependency note is not an environment block, got %+v", it[0].EnvBlock)
	}
	// The re-verify of the unknown note binds the exact reason the page saw.
	note1 := "本次派发被环境条件阻止（机器未声明平台，无法确认满足 os=windows）；候选保留原位，下次领取请求将重新判断。"
	s.setWait(pr.Name, "opaque", p.Diagnostic(note1))
	note1Token := s.envNoteToken(pr.Name, "opaque")
	// A stale Condition — the page saw a different reason — refuses.
	// A stale page without the current generation token refuses.
	code, res := envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify,
		ExpectedWaitID: strPtr("stale-token-from-an-older-round"), RequestID: "env-aba",
	}, "admin", "pass")
	if code == http.StatusOK || res.Accepted {
		t.Fatalf("a mismatched generation must refuse stale, got HTTP %d %+v", code, res)
	}
	// No live machine has polled: the refusing machine is gone and the
	// fleet is empty — the honest verdict is unchanged with the offline
	// fact, never a fabricated recovery.
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify,
		ExpectedWaitID: strPtr(note1Token), RequestID: "env-note",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyUnchanged {
		t.Fatalf("the offline note re-verify must settle unchanged: HTTP %d %+v", code, res)
	}
	if note := s.waitNote(pr.Name, "opaque"); !envConditionNote(note.text) {
		t.Fatalf("an unchanged re-verify must keep the recorded refusal, got %q", note.text)
	}
	// A live poll from a machine that can proceed re-judges the refusal:
	// the projection drops the stale note and the re-verify clears it.
	// (The facts are recorded through the production poll recorder with
	// the same request-local context the claim entry attaches.)
	s.observeClaimEnv(claimContext(context.Background(), "linux/amd64"), "1111111111111111")
	if it := envClaimItem(t, h); it.EnvBlock != nil {
		t.Fatalf("a live capable machine must drop the stale refusal, got %+v", it.EnvBlock)
	}
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify,
		ExpectedWaitID: strPtr(note1Token), RequestID: "env-note-live",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyDispatched {
		t.Fatalf("the live-facts re-verify must settle dispatched: HTTP %d %+v", code, res)
	}
	if note := s.waitNote(pr.Name, "opaque"); note.text != "" {
		t.Fatalf("the stale note must be cleared, got %q", note.text)
	}
	// Nothing more to re-verify: a further click refuses stale.
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify, RequestID: "env-note",
	}, "admin", "pass")
	if code == http.StatusOK || res.Accepted {
		t.Fatalf("a re-verify with nothing left must refuse stale, got HTTP %d %+v", code, res)
	}
}

// TestEnvClaimQueueProjection proves the queue stage: per-machine gap
// records bound to the exact candidate scope project with their facts and
// a bound offer; records whose scope moved on are judged stale by the
// re-verify and cleared, while a record still in scope stays unchanged.
func TestEnvClaimQueueProjection(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	h, _ := envClaimWeb(t, s, false)
	ctx := t.Context()

	d, err := readDecision(ctx, pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	d.Hold = "queue"
	d.Lane = &laneSlot{Stage: laneWait, Issue: "opaque", Head: "aaa", Base: "bbb",
		EnvGaps: map[string]*laneEnvGap{
			"1111111111111111": {
				RunnerID: "1111111111111111", CheckIndex: 0,
				ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[0]),
				Base:       "bbb", Head: "aaa", Stage: p.EnvStageHostEntry,
				Tool: "go", Version: "1.22.5", Platform: "linux/amd64",
				Cause: "go: missing required sibling",
			},
		}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	items, err := s.Items(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	b := items[0].EnvBlock
	if b == nil || b.Stage != p.EnvBlockStageQueue || b.Kind != p.EnvBlockMissing || !b.Recoverable || b.Reverify == nil {
		t.Fatalf("the queue gap must project a recoverable queue block, got %+v", b)
	}
	if len(b.Conditions) != 1 || !b.Conditions[0].AutoProvisionable {
		t.Fatalf("the managed family must render auto-provisionable: %+v", b.Conditions)
	}
	// The re-verify with the record still in scope settles unchanged and
	// keeps the record; the head keeps its position.
	code, res := envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify,
		ExpectedStatus: items[0].Status, ExpectedWaitID: strPtr(items[0].EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-q1",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyUnchanged {
		t.Fatalf("an in-scope queue record must settle unchanged: HTTP %d %+v", code, res)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); len(d.Lane.EnvGaps) != 1 {
		t.Fatalf("an unchanged queue re-verify must keep the record: %+v", d.Lane.EnvGaps)
	}
	// A moved candidate is a new queue generation: the old page's token no
	// longer matches and must refuse — it can never prune the new round.
	d = readDecisionOr(t, ctx, pr, "opaque")
	d.Lane.Head = "ccc"
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify,
		ExpectedStatus: "queue", ExpectedWaitID: strPtr(items[0].EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-q2",
	}, "admin", "pass")
	if code == http.StatusOK || res.Accepted {
		t.Fatalf("a moved queue generation must refuse the stale page, got HTTP %d %+v", code, res)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); len(d.Lane.EnvGaps) != 1 {
		t.Fatalf("a refused stale click must not touch the new round: %+v", d.Lane.EnvGaps)
	}
	// A fresh page on the new generation: the moved record no longer
	// describes this round, so nothing projects; the out-of-scope record
	// is pruned by the settlement when a mixed scope still offers.
	d = readDecisionOr(t, ctx, pr, "opaque")
	d.Lane.EnvGaps["2222222222222222"] = &laneEnvGap{RunnerID: "2222222222222222",
		CheckIndex: 0, ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[0]),
		Base: "bbb", Head: "ccc", Stage: p.EnvStageHostEntry,
		Tool: "go", Version: "1.22.5", Platform: "linux/amd64",
		Cause: "go: missing required sibling"}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	items, err = s.Items(ctx, pr.Name)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].EnvBlock == nil || items[0].EnvBlock.Reverify == nil {
		t.Fatalf("the in-scope record must still project an offer: %+v", items[0].EnvBlock)
	}
	if len(items[0].EnvBlock.Conditions) != 1 {
		t.Fatalf("only the in-scope record must render: %+v", items[0].EnvBlock.Conditions)
	}
	code, res = envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: "opaque", Action: p.ActionEnvReverify,
		ExpectedStatus: "queue", ExpectedWaitID: strPtr(items[0].EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-q3",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyDispatched {
		t.Fatalf("the mixed-scope re-verify must prune and settle dispatched: HTTP %d %+v", code, res)
	}
	if d := readDecisionOr(t, ctx, pr, "opaque"); len(d.Lane.EnvGaps) != 1 || d.Lane.EnvGaps["2222222222222222"] == nil {
		t.Fatalf("the settlement must prune the out-of-scope record and keep the in-scope one: %+v", d.Lane.EnvGaps)
	}
}

func strPtr(s string) *string { return &s }

// TestEnvClaimAuthGate proves authorization through the console's real
// login gate (#995): only the verified Basic pair settles a re-verify; a
// wrong password answers 401 and changes nothing.
func TestEnvClaimAuthGate(t *testing.T) {
	t.Parallel()
	s, _, pr, _, url, j := gapWaitSeed(t)
	s.EnableConsoleLogin()
	raw, _ := json.Marshal(p.Action{
		Project: pr.Name, Issue: j.Issue.ID, Action: p.ActionEnvReverify, RequestID: "env-auth",
	})
	post := func(user, pass string) int {
		r, _ := http.NewRequest(http.MethodPost, url+"/api/actions", strings.NewReader(string(raw)))
		r.Header.Set("Content-Type", "application/json")
		r.SetBasicAuth(user, pass)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("admin", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("a wrong password must answer 401, got %d", code)
	}
	if d := readDecisionOr(t, t.Context(), pr, j.Issue.ID); d.EnvGap == nil {
		t.Fatal("an unauthorized re-verify must not clear the record")
	}
	// The verified pair settles; the gate never turns an authorized user
	// away from the same action.
	h, _ := envClaimWeb(t, s, false)
	code, res := envClaimAction(t, h, p.Action{
		Project: pr.Name, Issue: j.Issue.ID, Action: p.ActionEnvReverify,
		ExpectedStatus: envClaimItem(t, h).Status,
		ExpectedWaitID: strPtr(envClaimItem(t, h).EnvBlock.Reverify.ExpectedWaitID), RequestID: "env-auth",
	}, "admin", "pass")
	if code != http.StatusOK || !res.Accepted {
		t.Fatalf("the authorized re-verify must settle, got HTTP %d %+v", code, res)
	}
}

// TestEnvClaimImprovedMachine proves the same-candidate recovery: the
// gap machine's latest authenticated poll observation positively judging
// a changed managed family ends the record's hold in place — the record
// is cleared and the ordinary scan re-dispatches on its next poll, never
// through the re-verify itself.
func TestEnvClaimImprovedMachine(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	_, url := envClaimWeb(t, s, false)
	ctx := t.Context()
	_, j := gapE2EClaim(t, url, "1111111111111111", gapE2EObservation())
	if j.Claim == "" {
		t.Fatal("the first claim must dispatch work")
	}
	cand, r := taskConfirmedGap(t, ctx, pr, j)
	if code := gapE2EFinish(t, url, "1111111111111111", j.Claim, r); code != http.StatusOK {
		t.Fatalf("finish confirmed gap: status %d, want 200", code)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.EnvGap == nil || d.EnvGap.Observation == nil {
		t.Fatalf("the settled gap must carry the admitted observation: %+v", d.EnvGap)
	}
	// A poll-time observation change frees the machine at the gate
	// already (#1024); the stored fact also lets the in-place re-verify
	// end the hold for a machine that stopped polling.
	s.observeClaimEnv(claimContext(context.WithValue(ctx, claimObservationKey{}, taskGoObservation("1.23.0", "beef")), "linux/amd64"), "1111111111111111")
	d2 := readDecisionOr(t, ctx, pr, j.Issue.ID)
	res, err := s.envReverify(ctx, p.EnvReverifyRequest{
		Project: pr.Name, Issue: j.Issue.ID, ExpectedWaitID: s.envGapToken(&d2), RequestID: "env-fixed",
	})
	if err != nil || !res.Accepted || res.State != p.EnvReverifyDispatched {
		t.Fatalf("an improved machine must settle dispatched: %+v %v", res, err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.EnvGap != nil || d.Wait != nil {
		t.Fatalf("the recovered record must be cleared: %+v %+v", d.EnvGap, d.Wait)
	}
	// After the clearance a further click finds no block: with no live
	// inventory the honest verdict is the unchanged offline fact.
	s.observeClaimEnv(claimContext(context.WithValue(ctx, claimObservationKey{}, gapE2EObservation()), "linux/amd64"), "1111111111111111")
	res2, err := s.envReverify(ctx, p.EnvReverifyRequest{
		Project: pr.Name, Issue: j.Issue.ID, RequestID: "env-gone",
	})
	if err != nil || !res2.Accepted || res2.State != p.EnvReverifyUnchanged {
		t.Fatalf("a re-verify with nothing left must settle unchanged offline: %+v %v", res2, err)
	}
	_ = cand
}
