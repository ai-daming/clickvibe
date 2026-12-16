package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type takeoverWorktrees struct {
	*fakeReviewWorktrees
	dir string
}

func (w takeoverWorktrees) Prepare(context.Context, config.Repo, int, int) (Workspace, error) {
	return Workspace{Dir: w.dir, BaseSHA: reviewFrozenBase}, nil
}
func (w takeoverWorktrees) ContainsBase(context.Context, Workspace, string) (bool, error) {
	return true, nil
}
func (w takeoverWorktrees) Diff(context.Context, Workspace) (string, error) {
	return "fixture diff", nil
}

type takeoverGitHub struct {
	*fakeReviewGitHub
	issue     issue.Issue
	branchErr error
}

func (g *takeoverGitHub) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	return g.issue, nil
}

func (g *takeoverGitHub) GetBranchSHA(_ context.Context, _ config.Repo, branch string) (string, bool, error) {
	if branch != g.pr.HeadBranch {
		return "", false, fmt.Errorf("fixture: unexpected branch read %s", branch)
	}
	if g.branchErr != nil {
		return "", false, g.branchErr
	}
	return g.pr.HeadSHA, true, nil
}

func TestTerminalProviderErrorLeavesTakeover(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	body := "## Verification\n- CI: build\n- Manual: latency | ./measure"
	host := &takeoverGitHub{
		fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue:            issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: body},
	}
	host.pr.SameRepositoryHead = true
	engine.GitHub = host
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	session := &fakeDetachable{events: make(chan SessionEvent, 1)}
	session.events <- SessionEvent{Kind: SessionExited, Err: errors.New("cyberPolicy: review stopped\nAuthorization: Bearer fixture-secret-value")}
	close(session.events)
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return session }}
	ctx := t.Context()
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}

	readAttention := func() (store.Task, store.Attention) {
		t.Helper()
		current, runs, attention, err := engine.Store.TaskDetails(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.State != store.NeedsInput || attention == nil || attention.Kind != store.AttentionReviewTakeover {
			t.Fatalf("state = %s, attention = %+v", current.State, attention)
		}
		if !strings.Contains(attention.Prompt, "cyberPolicy") || strings.Contains(attention.Prompt, "fixture-secret-value") {
			t.Fatalf("unsafe or incomplete failure reason: %q", attention.Prompt)
		}
		if len(runs) != 1 || runs[0].Status != "failed" || len(session.sent) != 1 || session.closes != 1 {
			t.Fatalf("runs = %+v, sends = %d, closes = %d", runs, len(session.sent), session.closes)
		}
		if _, err := os.Stat(runs[0].LogPath); err != nil {
			t.Fatal(err)
		}
		return current, *attention
	}
	_, attention := readAttention()
	prior, err := engine.Store.PreviousReviewTakeover(ctx, task.ID, attention.ReviewTakeover().ReviewBinding)
	if err != nil || prior == nil || prior.RunID != attention.ReviewTakeover().RunID {
		t.Fatalf("same-candidate takeover recovery = %+v (%v)", prior, err)
	}
	if active, err := engine.Store.ActiveCount(ctx); err != nil || active != 0 {
		t.Fatalf("active slots = %d (%v)", active, err)
	}

	handler := api.New(api.Options{
		Store: engine.Store, Token: "test-control-token", CheckReviewTakeover: engine.CheckReviewTakeover,
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, raw []byte) (store.Task, error) {
			return hitl.Apply(ctx, tx, id, action, hitl.ChannelControlAPI, raw)
		},
	})
	var cookie *http.Cookie
	request := func(method, path, raw, key string, bearer bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(raw)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://example.com")
		if bearer {
			req.Header.Set("Authorization", "Bearer test-control-token")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	setup := request("POST", "/api/v1/auth/setup", `{"username":"admin","password":"fixture password 123"}`, "", false)
	if setup.Code != 201 || len(setup.Result().Cookies()) != 1 {
		t.Fatalf("auth setup = %d %s", setup.Code, setup.Body)
	}
	cookie = setup.Result().Cookies()[0]
	path := "/api/v1/tasks/" + task.ID
	submitPath := path + "/actions/review_takeover"
	submit := func(attention store.Attention, manual []review.ManualEvidence, key string, bearer bool) *httptest.ResponseRecorder {
		t.Helper()
		binding := attention.ReviewTakeover().ReviewBinding
		raw, err := json.Marshal(store.ReviewSubmission{ReviewBinding: binding, AttentionID: attention.ID,
			Revision: attention.Revision, Verdict: "pass", Evidence: manual})
		if err != nil {
			t.Fatal(err)
		}
		return request("POST", submitPath, string(raw), key, bearer)
	}
	if rec := submit(attention, nil, "", true); rec.Code != 403 {
		t.Fatalf("bearer submission = %d %s", rec.Code, rec.Body)
	}
	evidence := []review.ManualEvidence{{Name: "latency", CandidateSHA: reviewCandidateHEAD,
		Command: "./measure", Result: "pass", EvidenceURL: "https://example.org/run/1"}}
	original := host.pr
	const branchSecret = "ghp_branchFixtureSecret"
	for _, drift := range []string{"head", "base", "issue", "branch query failed"} {
		want, code := http.StatusConflict, "review_stale"
		switch drift {
		case "head":
			host.pr.HeadSHA = strings.Repeat("b", 40)
		case "base":
			// PR base remains frozen to show that the authoritative base is read.
			worktrees.fetchSHA = strings.Repeat("c", 40)
		case "issue":
			host.issue.Body += "\n- CI: integration"
		case "branch query failed":
			host.pr.HeadSHA = strings.Repeat("b", 40)
			host.branchErr = fmt.Errorf("branch query reset\nAuthorization: Bearer %s", branchSecret)
			want, code = http.StatusServiceUnavailable, "review_unavailable"
		}
		rec := submit(attention, evidence, "", false)
		if rec.Code != want || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("%s drift = %d %s", drift, rec.Code, rec.Body)
		}
		if host.branchErr != nil && (!strings.Contains(rec.Body.String(), "branch query reset") ||
			strings.Contains(rec.Body.String(), branchSecret)) {
			t.Fatalf("read failure response lost its bounded diagnostic: %s", rec.Body)
		}
		_, current := readAttention()
		if current.ID != attention.ID || current.Revision != attention.Revision {
			t.Fatalf("%s drift changed attention: %+v", drift, current)
		}
		host.pr, worktrees.fetchSHA, host.issue.Body = original, "", body
		host.branchErr = nil
	}
	if rec := submit(attention, evidence, "missing", false); rec.Code != 200 {
		t.Fatalf("missing named check = %d %s", rec.Code, rec.Body)
	}
	_, outstanding := readAttention()
	items := outstanding.ReviewTakeover().Requirements
	if outstanding.ID == attention.ID || items[0].Complete || !items[1].Complete {
		t.Fatalf("missing named job or completed manual proof lost: %+v", outstanding)
	}
	if rec := request("GET", path, "", "", false); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"human_review"`) || !strings.Contains(rec.Body.String(), items[0].Deficit) {
		t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
	}
	if rec := submit(attention, evidence, "missing", false); rec.Code != 200 || rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("exact replay = %d %s", rec.Code, rec.Body)
	}
	if rec := submit(attention, evidence, "different", false); rec.Code != 409 {
		t.Fatalf("stale attention replay = %d %s", rec.Code, rec.Body)
	}
	host.pr.Checks = []merge.CheckEvidence{{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS"}}
	if rec := submit(outstanding, nil, "missing-manual", false); rec.Code != 200 {
		t.Fatalf("incomplete manual evidence = %d %s", rec.Code, rec.Body)
	}
	_, outstanding = readAttention()
	if items := outstanding.ReviewTakeover().Requirements; !items[0].Complete || items[1].Complete {
		t.Fatalf("manual deficit = %+v", items)
	}
	if rec := submit(outstanding, evidence, "pass", false); rec.Code != 200 {
		t.Fatalf("complete pass = %d %s", rec.Code, rec.Body)
	}
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil || current.State != store.Queued || current.ResumeState != store.Merging || current.ApprovedSHA != "" ||
		current.ReviewedSHA != reviewCandidateHEAD || current.ReviewReport != "" {
		t.Fatalf("independent pass disposition = %+v (%v)", current, err)
	}
	audit, err := engine.Store.LatestHumanReview(ctx, task.ID)
	if err != nil || audit == nil || !audit.Accepted || audit.SubmitterID != 1 || len(audit.Evidence) != 1 {
		t.Fatalf("audit verdict = %+v (%v)", audit, err)
	}
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Merging {
		t.Fatalf("claim approved review = %+v/%t/%v", claimed, ok, err)
	}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	if current, err = engine.Store.Task(ctx, task.ID); err != nil || current.State != store.ReadyToMerge || current.ApprovedSHA != "" {
		t.Fatalf("manual merge approval was not preserved: %+v (%v)", current, err)
	}
	if rec := request("POST", path+"/actions/approve_merge", "", "", true); rec.Code != 200 {
		t.Fatalf("normal merge approval = %d %s", rec.Code, rec.Body)
	}
	entry := store.MergeQueueEntry{TaskID: task.ID, Head: reviewCandidateHEAD, Base: reviewFrozenBase,
		State: store.MergePublishing}
	if err := engine.CheckQueuedReviewIssue(ctx, entry); err != nil {
		t.Fatalf("current recorded queue candidate rejected: %v", err)
	}
	host.issue.Body += "\n- CI: integration"
	if err := engine.CheckQueuedReviewIssue(ctx, entry); err == nil {
		t.Fatal("queue replay accepted a stale Issue contract")
	}
	host.issue.Body = body
	entry.Base = strings.Repeat("f", 40)
	if err := engine.CheckQueuedReviewIssue(ctx, entry); err == nil {
		t.Fatal("queue replay accepted a different target base")
	}
	entry.Base = reviewFrozenBase
	host.pr.HeadSHA = strings.Repeat("e", 40)
	if err := engine.CheckQueuedReviewIssue(ctx, entry); err == nil {
		t.Fatal("queue replay accepted a moved PR head")
	}
	host.pr.HeadSHA = reviewCandidateHEAD
	if current, err = engine.Store.Task(ctx, task.ID); err != nil || current.State != store.Queued || current.ApprovedSHA != reviewCandidateHEAD {
		t.Fatalf("uncertain queue replay modified the authorization: %+v (%v)", current, err)
	}
	host.pr.Checks = nil
	entry.State = store.MergeQueued
	if err := engine.CheckQueuedReviewIssue(ctx, entry); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("fresh queue publication with missing named job = %v", err)
	}
	if attention, err := engine.Store.OpenAttention(ctx, task.ID); err != nil || attention.ReviewVerification() == nil {
		t.Fatalf("merge evidence deficit is not visible: %+v (%v)", attention, err)
	}

	reopenedHandler := api.New(api.Options{Store: engine.Store, Token: "test-control-token"})
	handler = reopenedHandler
	if rec := submit(outstanding, evidence, "pass", false); rec.Code != 200 || rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("replay after handler restart = %d %s", rec.Code, rec.Body)
	}
}

type takeoverSnapshotProbe struct {
	snapshotTestHost
	issueReads int
}

func (p *takeoverSnapshotProbe) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	p.issueReads++
	return issue.Issue{}, errors.New("fixture: takeover verification must not read the Issue contract")
}

// A takeover review asks for the evidence the Issue declares, minus the
// names the human agreed to defer under a recorded partial delivery.
func TestCheckReviewTakeoverDefersAgreedEvidence(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	body := "## Verification\n- CI: build\n- Manual: latency | ./measure"
	host := &takeoverGitHub{
		fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue:            issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: body},
	}
	host.pr.SameRepositoryHead = true
	engine.GitHub = host
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	names := func(requirements []review.Requirement) string {
		list := make([]string, len(requirements))
		for i, requirement := range requirements {
			list[i] = requirement.Kind + ":" + requirement.Name
		}
		return strings.Join(list, ", ")
	}
	for _, tc := range []struct {
		name   string
		record *store.TaskPartialDelivery
		want   string
	}{
		{"ordinary task", nil, "ci:build, manual:latency"},
		{"agreement without deferrals", &store.TaskPartialDelivery{TurnID: 3}, "ci:build, manual:latency"},
		{"deferred manual evidence", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"latency"}}, "ci:build"},
		{"deferred named job", &store.TaskPartialDelivery{TurnID: 3, Deferred: []string{"build", "latency"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := task
			candidate.PartialDelivery = tc.record
			binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: reviewCandidateHEAD,
				BaseSHA: reviewFrozenBase, BaseBranch: repo.BaseBranch, IssueDigest: issueReviewDigest(body)}
			observation, err := engine.CheckReviewTakeover(t.Context(), candidate, binding)
			if err != nil {
				t.Fatalf("takeover observation: %v", err)
			}
			if got := names(observation.Requirements); got != tc.want {
				t.Fatalf("takeover requirements = %q, want %q", got, tc.want)
			}
		})
	}
}

// A legacy approval carries no frozen Issue contract, so the landing gate
// evaluates the declarations it reads live. A recorded partial delivery
// defers the agreed names there as well: with every declared requirement
// deferred the legacy verdict lands, and with one still required it pauses
// for verification exactly as before.
func TestLandingLegacyApprovalDefersAgreedEvidence(t *testing.T) {
	const body = "## Verification\n- CI: build\n- Manual: latency | ./measure"
	for _, tc := range []struct {
		name     string
		deferred []string
		proceed  bool
	}{
		{name: "every declared requirement is deferred", deferred: []string{"build", "latency"}, proceed: true},
		{name: "a declared requirement is still required", deferred: []string{"latency"}, proceed: false},
		{name: "nothing is deferred", proceed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, _ := newReviewerFixture(t)
			bindContractGate(t, engine, body)
			ctx := t.Context()
			current, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(t *store.Task) error {
				t.State = store.Merging
				t.ReviewedSHA, t.ApprovedSHA = reviewCandidateHEAD, reviewCandidateHEAD
				t.ReviewedBaseSHA = reviewFrozenBase
				// The legacy verdict: approved before the contract was bound.
				t.ReviewedIssueDigest = ""
				t.ReviewReport = approveVerdictText()
				if tc.deferred != nil {
					t.PartialDelivery = &store.TaskPartialDelivery{TurnID: 3, Deferred: tc.deferred}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			snapshot := engine.GitHub.(*contractGateGitHub).pr
			proceed, err := engine.validateLandingReview(ctx, &current, repo, &snapshot, "", false)
			if err != nil || proceed != tc.proceed {
				t.Fatalf("legacy landing under a partial delivery: proceed=%v err=%v, want %v", proceed, err, tc.proceed)
			}
		})
	}
}

func TestCheckReviewTakeoverConvergenceClassification(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	const stale = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const moved = "dddddddddddddddddddddddddddddddddddddddd"
	const secret = "ghp_fixtureSecretToken"
	readCause := errors.New("network reset reading GitHub")
	diagnostic := fmt.Errorf("%w\ntoken=%s %s", readCause, secret, strings.Repeat("padding ", 400))
	binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: reviewCandidateHEAD,
		BaseSHA: reviewFrozenBase, BaseBranch: repo.BaseBranch, IssueDigest: issueReviewDigest("fixture")}
	basePR := merge.PullRequest{Number: task.PRNumber, URL: task.PRURL, State: "open", HeadSHA: stale,
		HeadBranch: task.Branch, BaseBranch: repo.BaseBranch, SameRepositoryHead: true}
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}

	for _, tc := range []struct {
		name           string
		alter          func(*merge.PullRequest)
		movedBranch    bool
		branchErr      error
		cancelAtBranch bool
		readErr        error
		wantConflict   bool
		wantCause      error
		want           string
		wantBranch     int
		wantReview     int
	}{
		{name: "branch moved", movedBranch: true, wantConflict: true,
			want:       "did not confirm the pushed branch at the journaled HEAD (expected " + shortSHA(reviewCandidateHEAD) + ", got " + shortSHA(moved) + ")",
			wantBranch: 1, wantReview: 1},
		{name: "branch query error", branchErr: diagnostic, wantCause: readCause,
			want: "network reset reading GitHub", wantBranch: 1, wantReview: 1},
		{name: "second PR read error", readErr: diagnostic, wantCause: readCause,
			want: "refresh PR snapshot: network reset reading GitHub", wantBranch: 1, wantReview: 2},
		{name: "genuine retarget", alter: func(pr *merge.PullRequest) { pr.BaseBranch = "release/2.0" },
			wantConflict: true, want: "PR identity does not match (base branch): PR #21 head expected " +
				shortSHA(reviewCandidateHEAD) + ", got " + shortSHA(stale), wantBranch: 0, wantReview: 1},
		{name: "cancel at branch proof", cancelAtBranch: true, movedBranch: true, wantCause: context.Canceled,
			want: "context canceled", wantBranch: 1, wantReview: 1},
		{name: "missing identity evidence", alter: func(pr *merge.PullRequest) { pr.Number, pr.BaseBranch, pr.State = 0, "", "" },
			want: "number expected #21, got #0", wantReview: 1},
		{name: "nonconvergence", want: "after 3 reads", wantBranch: 1, wantReview: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pr := basePR
			if tc.alter != nil {
				tc.alter(&pr)
			}
			probe := &takeoverSnapshotProbe{}
			branchReads := 0
			probe.branch = func(_ context.Context, r config.Repo, branch string) (string, bool, error) {
				branchReads++
				if r.Repo != repo.Repo || branch != task.Branch {
					t.Fatalf("branch proof used %s:%s", r.Repo, branch)
				}
				if tc.cancelAtBranch {
					cancel()
				}
				if tc.branchErr != nil {
					return "", false, tc.branchErr
				}
				if tc.movedBranch {
					return moved, true, nil
				}
				return reviewCandidateHEAD, true, nil
			}
			reviewReads := 0
			probe.review = func(_ context.Context, r config.Repo, number int) (merge.PullRequest, error) {
				reviewReads++
				if r.Repo != repo.Repo || number != task.PRNumber {
					t.Fatalf("PR read used %s#%d", r.Repo, number)
				}
				if tc.readErr != nil && reviewReads > 1 {
					return merge.PullRequest{}, tc.readErr
				}
				return pr, nil
			}
			engine.GitHub = probe
			_, err := engine.CheckReviewTakeover(ctx, task, binding)
			if err == nil || !strings.Contains(err.Error(), tc.want) ||
				strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), secret) ||
				len(err.Error()) > 300 {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
			if errors.Is(err, store.ErrConflict) != tc.wantConflict {
				t.Fatalf("conflict classification = %t, want %t: %v", errors.Is(err, store.ErrConflict), tc.wantConflict, err)
			}
			if tc.wantCause != nil && !errors.Is(err, tc.wantCause) {
				t.Fatalf("lost the read cause: %v", err)
			}
			if branchReads != tc.wantBranch || reviewReads != tc.wantReview || probe.issueReads != 0 {
				t.Fatalf("reads branch=%d review=%d issue=%d; want %d, %d, 0",
					branchReads, reviewReads, probe.issueReads, tc.wantBranch, tc.wantReview)
			}
		})
	}
}

func TestIndependentApproveHoldsForExplicitVerification(t *testing.T) {
	engine, task, repo, _, dir := newReviewerFixture(t)
	host := &takeoverGitHub{
		fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open",
			Body: "## Verification\n- CI: build\n- Manual: latency | ./measure"},
	}
	engine.GitHub = host
	host.pr.MergeStatus = "CLEAN"
	verdict := &review.Verdict{Decision: review.Approve, Baseline: reviewCandidateHEAD, Summary: "fixture approval"}
	if err := engine.completeReviewBound(t.Context(), &task, repo, Workspace{Dir: dir}, reviewCandidateHEAD, reviewFrozenBase,
		prDigest(host.pr.Title, host.pr.Body), issueReviewDigest(host.issue.Body), verdict, "fixture verdict"); err != nil {
		t.Fatal(err)
	}
	a, err := engine.Store.OpenAttention(t.Context(), task.ID)
	if err != nil || task.State != store.NeedsInput || task.ReviewedSHA != "" || a.ReviewVerification() == nil ||
		review.RequirementsComplete(a.ReviewVerification().Requirements) {
		t.Fatalf("ordinary independent APPROVE passed with missing explicit evidence: %+v, %+v (%v)", task, a, err)
	}
}

func TestOfflineTerminalReviewerLeavesTakeover(t *testing.T) {
	engine, task, repo, _, dir := newReviewerFixture(t)
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, dir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	binding.IssueDigest = issueReviewDigest("fixture")
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	metaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(metaDir, "exit.json"),
		[]byte(`{"exit_code":1,"finished_at":"2026-01-01T00:00:00Z","last_seq":9}`), 0600); err != nil {
		t.Fatal(err)
	}
	offline := &fakeDetachable{events: make(chan SessionEvent, 1)}
	offline.events <- SessionEvent{Kind: SessionTurnFinished, Text: "I have started reviewing the diff.", Err: errors.New("cyberPolicy")}
	close(offline.events)
	engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
		return offline, nil
	}
	probe := resumeProbe{}
	meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
		RunID: strconv.FormatInt(run.ID, 10), ChildPID: 42, ChildStartTime: "start-42", Dir: metaDir}
	if err := engine.ResumeReviewer(t.Context(), task, meta, probe.ready); err != nil {
		t.Fatal(err)
	}
	attention, err := engine.Store.OpenAttention(t.Context(), task.ID)
	if err != nil || attention.ReviewTakeover() == nil || attention.ReviewTakeover().RunID != run.ID ||
		probe.calls != 1 || probe.err != nil || offline.closes != 1 || len(offline.sent) != 0 {
		t.Fatalf("offline handoff = %+v (%v), readiness = %+v, close=%d sends=%d",
			attention, err, probe, offline.closes, len(offline.sent))
	}
}

// fixtureRetryHint carries the structural trusted provider schedule of the
// terminal Reviewer turn (issue #516), read through errors.As past the
// typed terminalTurnError wrapper the driver loop produces.
type fixtureRetryHint struct{ at time.Time }

func (e fixtureRetryHint) Error() string {
	return "Request rejected (429) · [1302] 您的账户已达到速率限制，请您控制请求频率"
}

func (e fixtureRetryHint) ReviewerRetryNotBefore() time.Time { return e.at }

// rateLimitedSession closes its single terminal event with the typed 429
// hint, exactly like the detached driver loop wraps it.
func rateLimitedSession(hint time.Time) *fakeDetachable {
	session := &fakeDetachable{events: make(chan SessionEvent, 1)}
	session.events <- SessionEvent{Kind: SessionExited, Err: fixtureRetryHint{at: hint}}
	close(session.events)
	return session
}

// TestReviewerRateLimitWaitsThenReviews drives the #516 lifecycle through
// the real review entry: the first terminal 429 parks the task on the
// external-wait substrate without a takeover, the due admission re-enters
// the ordinary review, and the fresh verdict lands exactly once.
func TestReviewerRateLimitWaitsThenReviews(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	host := &takeoverGitHub{
		fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue:            issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"},
	}
	host.pr.SameRepositoryHead = true
	engine.GitHub = host
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return typedLimitSession()
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.ResumeState != store.Reviewing ||
		parked.ExternalWait == nil || parked.ExternalWait.Class != store.WaitClassWaitable ||
		parked.WaitEpisode == nil || parked.WaitEpisode.CauseKey != "reviewer_rate_limit" ||
		parked.WaitEpisode.Attempts != 1 || parked.WaitDue.IsZero() {
		t.Fatalf("first 429 did not park: %+v (%v)", parked, err)
	}
	if parked.ReviewRounds != 0 || parked.CIRepairRounds != 0 || parked.BaseDriftRounds != 0 {
		t.Fatalf("park consumed a round budget: %+v", parked)
	}
	if attention, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("temporary wait created an attention: %+v (%v)", attention, err)
	}
	if active, err := engine.Store.ActiveCount(ctx); err != nil || active != 0 {
		t.Fatalf("parked wait holds a slot: %d (%v)", active, err)
	}
	runs, err := engine.Store.Runs(ctx, task.ID, false)
	if err != nil || len(runs) != 1 || runs[0].Status != "failed" ||
		!strings.Contains(runs[0].Summary, "429") {
		t.Fatalf("old run not durably finished: %+v (%v)", runs, err)
	}
	// A fresh claim before the parked instant is refused; retry-now admits.
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || ok {
		t.Fatalf("not-yet-due wait was claimed: ok=%t (%v)", ok, err)
	}
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Reviewing || claimed.ExternalWait != nil {
		t.Fatalf("due wait was not admitted back into reviewing: %+v/%t (%v)", claimed, ok, err)
	}
	// The second attempt succeeds through the same entry.
	events := make(chan SessionEvent, 1)
	events <- SessionEvent{Kind: SessionTurnFinished, Text: approveVerdictText(),
		SessionID: "sess-ok", Usage: Usage{In: 2, Out: 1}}
	var sent int
	okSession := &fakeDetachable{events: events, sessionID: "sess-ok"}
	okSession.onSend = func() { sent++; okSession.submitReview(t, approveVerdictText()) }
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return okSession }}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	done, err := engine.Store.Task(ctx, task.ID)
	if err != nil || done.State != store.ReadyToMerge || done.ReviewedSHA != reviewCandidateHEAD ||
		done.ReviewRounds != 1 || done.ReviewReport != approveVerdictText() {
		t.Fatalf("retry verdict not applied exactly once: %+v (%v)", done, err)
	}
	if done.WaitEpisode != nil || done.ExternalWait != nil || !done.WaitDue.IsZero() {
		t.Fatalf("success did not clear the wait episode: %+v", done)
	}
	_ = sent // a fresh review round legitimately sends its own prompt
	runs, err = engine.Store.Runs(ctx, task.ID, false)
	if err != nil || len(runs) != 2 || runs[1].Status != "done" {
		t.Fatalf("runs after retry: %+v (%v)", runs, err)
	}
}

// TestReviewerRateLimitExhaustionUpgradesOnce pins the bounded budget: the
// episode carries three spent attempts past the total deadline, the next
// terminal hint upgrades once to a takeover naming the attempts, the wait
// episode completes and no further retry park can start.
func TestReviewerRateLimitExhaustionUpgradesOnce(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	body := "## Verification\n- CI: build"
	host := &takeoverGitHub{
		fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue:            issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: body},
	}
	host.pr.SameRepositoryHead = true
	engine.GitHub = host
	engine.Worktrees = takeoverWorktrees{worktrees, wsDir}
	// The durable budget already spent its three reattempts and the total
	// deadline long ago; this terminal hint must upgrade, not park.
	spent := time.Now().UTC().Add(-20 * time.Minute)
	if _, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
		current.WaitEpisode = &store.WaitEpisode{Class: store.WaitClassWaitable,
			CauseKey: "reviewer_rate_limit", Reason: "429", Phase: store.Reviewing,
			Attempts: 3, FirstFailedAt: spent,
			ModelRetryAttempts: 3, ModelFirstFailedAt: spent}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return rateLimitedSession(spent.Add(5 * time.Minute))
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, runs, attention, err := engine.Store.TaskDetails(ctx, task.ID)
	if err != nil || current.State != store.NeedsInput || current.ResumeState != store.Reviewing ||
		attention == nil || attention.Kind != store.AttentionReviewTakeover {
		t.Fatalf("exhaustion did not park for takeover: %+v, %+v (%v)", current, attention, err)
	}
	// The upgrade reuses the ordinary review_takeover_v1 shape, so the
	// existing HITL submission and API handling accept it unchanged.
	detail := attention.ReviewTakeover()
	if detail == nil || detail.Reason != attention.ReviewTakeover().Reason ||
		!strings.Contains(detail.Reason, "3") || !strings.Contains(attention.Prompt, "3") ||
		!strings.Contains(attention.Prompt, "Submit an independent verdict in the Web Console or reply to the Lead.") ||
		strings.Contains(attention.Prompt, "fixture-secret") {
		t.Fatalf("upgrade attention lost the attempted-retry evidence: %+v %q", detail, attention.Prompt)
	}
	binding := detail.ReviewBinding
	submission := store.ReviewSubmission{ReviewBinding: binding, AttentionID: attention.ID,
		Revision: attention.Revision, Verdict: "pass"}
	if _, err := store.ParseReviewSubmission(mustJSON(t, submission)); err != nil {
		t.Fatalf("ordinary takeover submission refused the upgrade attention: %v", err)
	}
	if !submission.Matches(current, *attention) {
		d := attention.ReviewTakeover()
		t.Fatalf("ordinary HITL matching refused the upgrade attention: task(rev=%d gen=%d state=%s resume=%s base=%s eff=%s revsha=%q) att(id=%d rev=%d) sub(rev=%d att=%d bind=%+v detail=%+v)",
			current.Revision, current.ExecutionGeneration, current.State, current.ResumeState,
			current.ReviewedBaseSHA, current.EffectiveBaseBranch, current.ReviewedSHA,
			attention.ID, attention.Revision, submission.Revision, submission.AttentionID,
			submission.ReviewBinding, d.ReviewBinding)
	}
	if current.WaitEpisode != nil {
		t.Fatalf("upgrade left the episode alive, the budget could restart: %+v", current.WaitEpisode)
	}
	if len(runs) != 1 || runs[0].Status != "failed" {
		t.Fatalf("upgrade run = %+v (%v)", runs, err)
	}
	if worktrees.cleanups != 1 {
		t.Fatalf("upgrade cleaned the scratch %d times, want once", worktrees.cleanups)
	}
	if active, err := engine.Store.ActiveCount(ctx); err != nil || active != 0 {
		t.Fatalf("upgrade slot = %d (%v)", active, err)
	}
}

// A terminal turn that delivered a valid verdict is never reinterpreted as
// a rate limit, even when the report text happens to quote 429.
func TestReviewerVerdictWithRateLimitTextApplies(t *testing.T) {
	engine, task, _, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: "testorg/project", Number: task.IssueNumber, State: "open", Body: "fixture"}}
	text := strings.Replace(approveVerdictText(), `"summary":"ok"`,
		`"summary":"checked the 429 backoff report; candidate clean"`, 1)
	if _, err := review.Parse(text); err != nil {
		t.Fatal(err)
	}
	events := make(chan SessionEvent, 1)
	events <- SessionEvent{Kind: SessionTurnFinished, Text: text, SessionID: "sess-quote"}
	session := &fakeDetachable{events: events, sessionID: "sess-quote"}
	session.onSend = func() { session.submitReview(t, text) }
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return session }}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil || current.State != store.ReadyToMerge || current.ReviewReport != text ||
		current.ReviewRounds != 1 || current.WaitEpisode != nil {
		t.Fatalf("valid verdict quoting 429 was not applied: %+v (%v)", current, err)
	}
}

// A non-retryable terminal turn (no structural hint) keeps the existing
// human takeover, and the settle path never parks on it.
func TestReviewerUnknownTerminalKeepsTakeover(t *testing.T) {
	engine, task, _, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: "testorg/project", Number: task.IssueNumber, State: "open", Body: "fixture"}}
	session := &fakeDetachable{events: make(chan SessionEvent, 1)}
	session.events <- SessionEvent{Kind: SessionExited, Err: errors.New("cyberPolicy: review stopped\nAuthorization: Bearer fixture-secret-value")}
	close(session.events)
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession { return session }}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, _, attention, err := engine.Store.TaskDetails(ctx, task.ID)
	if err != nil || current.State != store.NeedsInput || attention == nil ||
		attention.Kind != store.AttentionReviewTakeover || current.WaitEpisode != nil {
		t.Fatalf("unknown terminal error changed the takeover path: %+v, %+v (%v)", current, attention, err)
	}
}

// An explicit provider hint beyond the finite total deadline is a handoff,
// never a shortened or lengthened wait.
func TestReviewerHintBeyondDeadlineUpgrades(t *testing.T) {
	engine, task, _, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: "testorg/project", Number: task.IssueNumber, State: "open", Body: "fixture"}}
	far := time.Now().UTC().Add(6 * time.Hour)
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return rateLimitedSession(far)
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	current, _, attention, err := engine.Store.TaskDetails(ctx, task.ID)
	if err != nil || current.State != store.NeedsInput || attention == nil ||
		attention.ReviewTakeover() == nil || current.WaitEpisode != nil {
		t.Fatalf("long explicit hint did not hand off: %+v, %+v (%v)", current, attention, err)
	}
}

// A reattached failure continues the same episode: the second park keeps
// the original first-failure instant, counts attempt two at the escalated
// delay, and still consumes no review round.
func TestReviewerRetryBudgetSurvivesRestart(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"}}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return typedLimitSession()
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.WaitEpisode == nil {
		t.Fatalf("first park: %+v (%v)", parked, err)
	}
	firstFailedAt := parked.WaitEpisode.FirstFailedAt
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Reviewing {
		t.Fatalf("reattach admission: %+v/%t (%v)", claimed, ok, err)
	}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	parked, err = engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.WaitEpisode == nil {
		t.Fatalf("second park: %+v (%v)", parked, err)
	}
	if parked.WaitEpisode.Attempts != 2 || !parked.WaitEpisode.FirstFailedAt.Equal(firstFailedAt) {
		t.Fatalf("episode budget did not survive admission: %+v", parked.WaitEpisode)
	}
	wait := parked.WaitDue.Sub(time.Now().UTC())
	if wait < time.Minute || wait > 3*time.Minute {
		t.Fatalf("second wait = %s, want the escalated ~2m delay", wait)
	}
	if parked.ReviewRounds != 0 {
		t.Fatalf("model wait consumed a review round: %+v", parked)
	}
}

// A parked model wait stays cancellable through the ordinary guarded
// cancel, and the terminal save clears the episode.
func TestReviewerRateLimitParkedCancellable(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"}}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return rateLimitedSession(time.Now().UTC().Add(30 * time.Second))
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued {
		t.Fatal(err)
	}
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, "cancel", hitl.ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil || current.State != store.Cancelled || current.WaitEpisode != nil ||
		current.ExternalWait != nil || !current.WaitDue.IsZero() {
		t.Fatalf("parked wait was not cancellable: %+v (%v)", current, err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// fixtureTypedLimit carries the typed temporary-model-failure
// classification with NO provider schedule — the zero not-before is "no
// hint", not "no typed limit" — so the bounded backoff alone applies.
type fixtureTypedLimit struct{}

func (fixtureTypedLimit) Error() string {
	return "Request rejected (429) · [1302] 您的账户已达到速率限制"
}

func (fixtureTypedLimit) ReviewerRetryNotBefore() time.Time { return time.Time{} }

// A zero provider hint still parks: the typed classification is what
// routes the terminal turn into the model-wait settle path, the hint only
// floors the wait.
func TestReviewerZeroHintTypedLimitParks(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{engine.Worktrees.(*fakeReviewWorktrees), wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"}}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		session := &fakeDetachable{events: make(chan SessionEvent, 1)}
		session.events <- SessionEvent{Kind: SessionExited, Err: fixtureTypedLimit{}}
		close(session.events)
		return session
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.ResumeState != store.Reviewing ||
		parked.WaitEpisode == nil || parked.WaitEpisode.ModelRetryAttempts != 1 {
		t.Fatalf("zero-hint typed limit did not park: %+v (%v)", parked, err)
	}
	if attention, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("zero-hint park created an attention: %+v (%v)", attention, err)
	}
}

// typedLimitSession closes its single terminal event with the typed
// 429 classification and NO provider schedule.
func typedLimitSession() *fakeDetachable {
	session := &fakeDetachable{events: make(chan SessionEvent, 1)}
	session.events <- SessionEvent{Kind: SessionExited, Err: fixtureTypedLimit{}}
	close(session.events)
	return session
}

// cleanupProbeWorktrees runs a hook inside the park's scratch cleanup, so a
// test can observe admission during the hold window.
type cleanupProbeWorktrees struct {
	takeoverWorktrees
	hook func()
}

func (w cleanupProbeWorktrees) CleanupReview(ctx context.Context, task, review Workspace) error {
	if w.hook != nil {
		w.hook()
	}
	return w.fakeReviewWorktrees.CleanupReview(ctx, task, review)
}

// The admission hold covers the old scratch/sidecar cleanup window: a wait
// that is already due (manually advanced to now) cannot be claimed while
// the cleanup runs, and becomes claimable once the settle path finished.
func TestReviewerRetryCleanupHoldsAdmission(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"}}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return typedLimitSession()
	}}
	claimDuring := func() {
		// The park just committed; advance the wait to now, like a manual
		// retry-now, and attempt an immediate claim.
		if _, err := engine.Store.RetryExternalWait(ctx, task.ID, time.Now().UTC()); err != nil {
			t.Errorf("retry-now during cleanup: %v", err)
		}
		if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || ok {
			t.Errorf("admission was not held during cleanup: ok=%t (%v)", ok, err)
		}
	}
	engine.Worktrees = cleanupProbeWorktrees{takeoverWorktrees: takeoverWorktrees{fakeReviewWorktrees: worktrees, dir: wsDir}, hook: claimDuring}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	// After the settle path finished the cleanup, the due wait admits.
	if _, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo}); err != nil || !ok {
		t.Fatalf("due wait not admitted after cleanup: ok=%t (%v)", ok, err)
	}
}

// An unrelated GitHub wait between two model failures preserves the model
// budget: the generic park keeps the dedicated model bookkeeping, and the
// next model failure continues the same deadline at the escalated delay.
func TestReviewerRetryBudgetSurvivesGitHubWait(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{fakeReviewWorktrees: worktrees, dir: wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"}}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return typedLimitSession()
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.WaitEpisode == nil || parked.WaitEpisode.ModelRetryAttempts != 1 {
		t.Fatalf("first model park: %+v (%v)", parked, err)
	}
	modelFirstFailedAt := parked.WaitEpisode.ModelFirstFailedAt
	// An unrelated waitable GitHub failure during the next active review
	// attempt escapes the runner gate and the scheduler parks it generically
	// on the active task.
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	active, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || active.State != store.Reviewing {
		t.Fatalf("admission after the first model wait: %+v/%t (%v)", active, ok, err)
	}
	if _, err := engine.Store.ParkExternalWait(ctx, active, store.ExternalWaitPark{
		Class: store.WaitClassWaitable, CauseKey: "waitable", Reason: "connection reset reading GitHub",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(5 * time.Minute),
		ResumePhase: store.Reviewing,
	}); err != nil {
		t.Fatal(err)
	}
	interrupted, err := engine.Store.Task(ctx, task.ID)
	if err != nil || interrupted.WaitEpisode == nil || interrupted.WaitEpisode.CauseKey != "waitable" ||
		interrupted.WaitEpisode.ModelRetryAttempts != 1 ||
		!interrupted.WaitEpisode.ModelFirstFailedAt.Equal(modelFirstFailedAt) {
		t.Fatalf("generic park lost the model budget: %+v (%v)", interrupted, err)
	}
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Reviewing {
		t.Fatalf("admission after the GitHub wait: %+v/%t (%v)", claimed, ok, err)
	}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	parked, err = engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.WaitEpisode == nil {
		t.Fatalf("second model park: %+v (%v)", parked, err)
	}
	if parked.WaitEpisode.ModelRetryAttempts != 2 ||
		!parked.WaitEpisode.ModelFirstFailedAt.Equal(modelFirstFailedAt) {
		t.Fatalf("model budget did not survive the intervening GitHub wait: %+v", parked.WaitEpisode)
	}
	wait := parked.WaitDue.Sub(time.Now().UTC())
	if wait < time.Minute || wait > 3*time.Minute {
		t.Fatalf("second wait = %s, want the escalated ~2m delay", wait)
	}
}

// The explicit provider hint persists into the wait episode and bounds
// retry-now: an early manual advance is refused with the typed conflict
// naming the phase and the remaining valid options, an unrelated generic
// park keeps the deadline, and retry-now at the provider instant admits.
// The daemon restart path re-reads the same persisted episode.
func TestReviewerExplicitHintGuardsRetryNow(t *testing.T) {
	engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	engine.Worktrees = takeoverWorktrees{fakeReviewWorktrees: worktrees, dir: wsDir}
	engine.GitHub = &takeoverGitHub{fakeReviewGitHub: engine.GitHub.(*fakeReviewGitHub),
		issue: issue.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open", Body: "fixture"}}
	// The hint sits well inside the bounded review wait total (15m) but far
	// beyond real time, so the HITL Apply surface (which reads the real
	// clock) deterministically observes the guard, and no wall-clock sleep
	// is needed anywhere: the store clock injection seam advances the due
	// admission instead. The schedule floor (30s) stays below the hint, so
	// the due gate is the provider instant itself; the persisted instant is
	// what the assertions pin.
	hint := time.Now().UTC().Add(10 * time.Minute)
	clockNow := time.Now().UTC()
	engine.Store.SetClock(func() time.Time { return clockNow })
	t.Cleanup(func() { engine.Store.SetClock(nil) })
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return rateLimitedSession(hint)
	}}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	parked, err := engine.Store.Task(ctx, task.ID)
	if err != nil || parked.State != store.Queued || parked.WaitEpisode == nil {
		t.Fatalf("hint park: %+v (%v)", parked, err)
	}
	// The provider hint (10m) exceeds the 30s schedule floor, so the due
	// gate is the provider instant; the persisted instant is what pins.
	if !parked.WaitEpisode.ModelNotBefore.Equal(hint) || parked.WaitDue.Before(hint) {
		t.Fatalf("provider hint not persisted: due=%v notbefore=%v want=%v",
			parked.WaitDue, parked.WaitEpisode.ModelNotBefore, hint)
	}
	dueBefore := parked.WaitDue
	// Early retry-now is refused with the typed, bounded conflict: an
	// explicitly early instant keeps the refusal deterministic regardless
	// of how long the preceding fixture steps took.
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, clockNow); err == nil {
		t.Fatal("early retry-now was allowed past the explicit provider hint")
	} else {
		var guard *store.ReviewRetryNotBeforeError
		if !errors.As(err, &guard) || !errors.Is(err, store.ErrConflict) ||
			!strings.Contains(err.Error(), "review") ||
			!strings.Contains(err.Error(), hint.UTC().Format(time.RFC3339)) ||
			!strings.Contains(err.Error(), "cancel") ||
			strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 400 {
			t.Fatalf("retry-now guard = %v", err)
		}
	}
	if parked, err = engine.Store.Task(ctx, task.ID); err != nil || !parked.WaitDue.Equal(dueBefore) {
		t.Fatalf("refused retry-now moved the due gate: %+v (%v)", parked, err)
	}
	// The HITL retry-now surface reports the same typed conflict.
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, hitl.ActionRetryNow, hitl.ChannelControlAPI, nil)
		return err
	}); err == nil || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("HITL retry-now = %v", err)
	}
	// At the provider instant retry-now is allowed again, and the
	// intervening generic park cannot precede it: advance the injected
	// store clock to the provider instant instead of sleeping.
	clockNow = hint
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, clockNow); err != nil {
		t.Fatal(err)
	}
	active, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || active.State != store.Reviewing {
		t.Fatalf("admission at the provider instant: %+v/%t (%v)", active, ok, err)
	}
	if _, err := engine.Store.ParkExternalWait(ctx, active, store.ExternalWaitPark{
		Class: store.WaitClassWaitable, CauseKey: "waitable", Reason: "connection reset reading GitHub",
		FailedAt: clockNow, NextAttempt: clockNow.Add(5 * time.Minute),
		ResumePhase: store.Reviewing,
	}); err != nil {
		t.Fatal(err)
	}
	interrupted, err := engine.Store.Task(ctx, task.ID)
	if err != nil || interrupted.WaitEpisode == nil ||
		!interrupted.WaitEpisode.ModelNotBefore.Equal(hint) {
		t.Fatalf("generic park lost the provider deadline: %+v (%v)", interrupted, err)
	}
	// The provider instant is reached on the injected clock, so retry-now
	// works again even with the persisted (now historical) deadline: the
	// guard binds only while the deadline is in the future.
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, clockNow); err != nil {
		t.Fatalf("retry-now after the provider instant = %v", err)
	}
	// Restart: the next admission re-reads the persisted episode from the
	// same durable row and the model budget continues at the escalated
	// delay (fresh failure with a new zero hint).
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, clockNow); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := engine.Store.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok || claimed.State != store.Reviewing {
		t.Fatalf("admission after the hint passed: %+v/%t (%v)", claimed, ok, err)
	}
	engine.Detached = &DetachedSessions{New: func(ShimIdentity) DetachableSession {
		return typedLimitSession()
	}}
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	parked, err = engine.Store.Task(ctx, task.ID)
	if err != nil || parked.WaitEpisode == nil || parked.WaitEpisode.ModelRetryAttempts != 2 {
		t.Fatalf("budget after the guarded interlude: %+v (%v)", parked, err)
	}
	// The new failure carried no provider schedule: retry-now works again.
	if _, err := engine.Store.RetryExternalWait(ctx, task.ID, clockNow); err != nil {
		t.Fatalf("retry-now without a hint = %v", err)
	}
}
