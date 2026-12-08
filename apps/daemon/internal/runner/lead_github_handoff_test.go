package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

type leadGitHubHandoffHost struct {
	*strictPRHost
	issueBody      string
	issueEdits     int
	titleEdits     int
	issueReadbacks int
	titleReadbacks int
}

func (h *leadGitHubHandoffHost) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	if repo.Repo != "testorg/project" || (key != "1" && key != repo.Repo+"#1") {
		return discovery.Issue{}, fmt.Errorf("unexpected Issue read: %s#%s", repo.Repo, key)
	}
	issue, err := h.strictPRHost.GetIssue(ctx, repo, key)
	issue.Body = h.issueBody
	if h.issueEdits > h.issueReadbacks {
		h.issueReadbacks++
	}
	return issue, err
}

func (h *leadGitHubHandoffHost) GetPRMetadata(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	if repo.Repo != "testorg/project" || number != h.pr.Number {
		return merge.PullRequest{}, fmt.Errorf("unexpected PR metadata read: %s#%d", repo.Repo, number)
	}
	if h.titleEdits > h.titleReadbacks {
		h.titleReadbacks++
	}
	return h.strictPRHost.GetPR(ctx, repo, number)
}

func (h *leadGitHubHandoffHost) UpdateIssueBody(_ context.Context, repo config.Repo, number int, body string) error {
	if repo.Repo != "testorg/project" || number != 1 {
		return fmt.Errorf("unexpected Issue body edit: %s#%d", repo.Repo, number)
	}
	h.issueEdits++
	h.issueBody = body
	return nil
}

func (h *leadGitHubHandoffHost) UpdatePRTitle(_ context.Context, repo config.Repo, number int, title string) error {
	if repo.Repo != "testorg/project" || number != h.pr.Number {
		return fmt.Errorf("unexpected PR title edit: %s#%d", repo.Repo, number)
	}
	h.titleEdits++
	h.pr.Title = title
	return nil
}

type metadataHandoffWorktrees struct {
	WorktreeManager
	pushes int
}

func (w *metadataHandoffWorktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, head string) error {
	w.pushes++
	return w.WorktreeManager.PushSHA(ctx, repo, ws, head)
}

func TestLeadOwnsMetadataHandoffAfterReviewWait(t *testing.T) {
	for _, mode := range []string{"ordinary", "carried", "takeover", "takeover-carried", "structured"} {
		t.Run(mode, func(t *testing.T) { testLeadMetadataHandoff(t, mode) })
	}
}

func testLeadMetadataHandoff(t *testing.T, mode string) {
	carried := mode == "carried" || mode == "takeover-carried"
	const oldBody = "## Goal\n\nHighlight non-default targets."
	const newBody = "## Goal\n\nHighlight explicit targets, even if they equal the default."
	const oldTitle = "Update docs"
	const newTitle = "Highlight explicit targets"
	const claimUpdated = "I think the issue text and pull request title are already updated."
	const authorizeUpdate = "Please update the issue text and pull request title to match the explicit-target rule."
	const prBody = "Document the verified explicit-target behavior"
	const titleOnlyReply = "Please shorten the PR title and keep the acceptance rules."
	const shortTitle = "Display explicit targets"

	f := newStrictFixture(t, "manual")
	host := &leadGitHubHandoffHost{strictPRHost: f.host, issueBody: oldBody}
	f.engine.GitHub = host
	f.engine.Guard = merge.New(host)
	worktrees := &metadataHandoffWorktrees{WorktreeManager: f.engine.Worktrees}
	f.engine.Worktrees = worktrees

	var authorizationID, authorizationTurn, priorAttentionID int64
	var candidate, commitCount string
	var calls []string
	firstReply := claimUpdated
	if mode == "structured" {
		firstReply = authorizeUpdate
	}
	f.engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
		switch req.Role.Backend {
		case "codex":
			f.leadCalls++
			calls = append(calls, "lead")
			if mode == "structured" && f.leadCalls >= 3 {
				if strings.Contains(req.Prompt, "Task attention for this human reply:") {
					return Result{}, errors.New("structured review exposed metadata authorization")
				}
				// Try citing both the structured verdict and the older natural
				// attention whose response matches the independent summary.
				cited := authorizationID
				if f.leadCalls == 4 {
					cited = priorAttentionID
				}
				return jsonLeadVerdict(map[string]any{
					"status": "done", "summary": "Propose an unauthorized metadata edit",
					"github_edits": map[string]any{
						"attention_id": cited,
						"issue_body":   map[string]string{"expected": oldBody, "desired": newBody},
						"pr_title":     map[string]string{"expected": oldTitle, "desired": newTitle},
					},
				})
			}
			turn := f.leadCalls
			if carried && turn == 4 {
				if !strings.Contains(req.Prompt, "之后用短句汇报。") {
					return Result{}, fmt.Errorf("Lead did not receive the communication preference")
				}
				return jsonLeadVerdict(map[string]any{"status": "answer", "summary": "I’ll use short updates."})
			}
			if carried && turn > 4 {
				turn -= 2
			}
			switch turn {
			case 1:
				if err := os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("explicit targets\n"), 0600); err != nil {
					return Result{}, err
				}
				return jsonLeadVerdict(map[string]any{"status": "done", "summary": "Integrated working candidate", "pr_body": prBody})
			case 2:
				if !strings.Contains(req.Prompt, firstReply) || !strings.Contains(req.Prompt, oldBody) {
					return Result{}, fmt.Errorf("Lead did not receive the human reply and current Issue text")
				}
				return jsonLeadVerdict(map[string]any{
					"status":  "answer",
					"summary": "The Issue and PR still show the prior text. The recorded blocker remains open.",
				})
			case 3:
				if (!carried || f.leadCalls == 3) && (!strings.Contains(req.Prompt, authorizeUpdate) || authorizationID == 0 ||
					!strings.Contains(req.Prompt, fmt.Sprintf("Task attention for this human reply: %d.", authorizationID)) ||
					!strings.Contains(req.Prompt, fmt.Sprintf("Current GitHub PR title (read back): %q.", oldTitle))) {
					return Result{}, fmt.Errorf("Lead did not receive the authorized change")
				}
				if carried && f.leadCalls == 3 {
					return jsonLeadVerdict(map[string]any{
						"status": "answer", "summary": "I understand the two requested edits.",
						"github_authorization": []string{"issue_body", "pr_title"},
					})
				}
				reference := map[string]any{"attention_id": authorizationID}
				if carried {
					if !strings.Contains(req.Prompt, "继续吧。") ||
						!strings.Contains(req.Prompt, fmt.Sprintf("Accepted GitHub authorization turn %d", authorizationTurn)) {
						return Result{}, fmt.Errorf("Lead did not receive the continuation and the earlier authorization")
					}
					reference = map[string]any{"authorization_turn_id": authorizationTurn}
				}
				reference["issue_body"] = map[string]string{"expected": oldBody, "desired": newBody}
				reference["pr_title"] = map[string]string{"expected": oldTitle, "desired": newTitle}
				return jsonLeadVerdict(map[string]any{
					"status": "done", "summary": "Synchronize the confirmed acceptance and title", "pr_body": prBody,
					"github_edits": reference,
				})
			case 4:
				if !strings.Contains(req.Prompt, titleOnlyReply) {
					return Result{}, fmt.Errorf("Lead did not receive title-only feedback")
				}
				return jsonLeadVerdict(map[string]any{
					"status": "done", "summary": "Shorten the title",
					"github_edits": map[string]any{
						"attention_id": authorizationID,
						"pr_title":     map[string]string{"expected": newTitle, "desired": shortTitle},
					},
				})
			}
		case "claude":
			f.reviews++
			calls = append(calls, "reviewer")
			head := f.git(req.WorkDir, "rev-parse", "HEAD")
			if f.reviews == 1 {
				candidate = head
				commitCount = f.git(req.WorkDir, "rev-list", "--count", head)
				return jsonLeadVerdict(map[string]any{
					"decision": "WAIT", "baseline": head, "summary": "Old acceptance rule",
					"decisionBrief": "Synchronize the Issue contract and PR title.",
				})
			}
			if head != candidate || !strings.Contains(req.Prompt, newBody) ||
				!strings.Contains(req.Prompt, "PR Title: "+newTitle) ||
				host.issueEdits != 1 || host.titleEdits != 1 || host.issueReadbacks != 1 || host.titleReadbacks != 1 ||
				worktrees.pushes != 1 || f.git(req.WorkDir, "rev-list", "--count", head) != commitCount {
				return Result{}, fmt.Errorf("Reviewer was called without the confirmed metadata on the original candidate")
			}
			return jsonLeadVerdict(map[string]any{
				"decision": "APPROVE", "baseline": head, "breakerState": "NORMAL",
				"scopeAudit": "COMPLETE", "summary": "Current contract matches the reviewed candidate",
			})
		}
		return Result{}, fmt.Errorf("unexpected role or turn: %s", req.Role.Backend)
	})

	if task := f.dispatch(); task.State != store.NeedsInput {
		t.Fatalf("first review did not pause: %s", task.State)
	}
	initialPRBody := host.pr.Body
	prior, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	priorAttentionID = prior.ID
	f.hitl("reply", firstReply)
	if task := f.dispatch(); task.State != store.NeedsInput || f.leadCalls != 2 || f.reviews != 1 ||
		host.issueEdits != 0 || host.titleEdits != 0 {
		t.Fatalf("unconfirmed claim restarted review or wrote metadata: state=%s calls=%v writes=%d/%d",
			task.State, calls, host.issueEdits, host.titleEdits)
	}
	attention, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "ordinary" && mode != "carried" {
		attention = fixtureReviewTakeover(t, f, attention, candidate, oldBody)
	}
	authorizationID = attention.ID
	switch mode {
	case "ordinary", "carried":
		f.hitl("reply", authorizeUpdate)
	case "takeover", "takeover-carried":
		submit := func(id, revision int64) error {
			raw := []byte(fmt.Sprintf(`{"text":%q,"attention_id":%d,"revision":%d}`, authorizeUpdate, id, revision))
			return f.db.Change(f.ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(f.ctx, tx, f.taskID, "reply", hitl.ChannelControlAPI, raw)
				return err
			})
		}
		for _, stale := range [][2]int64{{attention.ID, attention.Revision - 1}, {priorAttentionID, attention.Revision}} {
			if err := submit(stale[0], stale[1]); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale takeover reply returned %v", err)
			}
		}
		open, err := f.db.OpenAttention(f.ctx, f.taskID)
		if err != nil || open.ID != attention.ID || open.Revision != attention.Revision || host.issueEdits != 0 || host.titleEdits != 0 {
			t.Fatalf("stale replies changed the live pause or metadata: attention=%+v err=%v writes=%d/%d",
				open, err, host.issueEdits, host.titleEdits)
		}
		t.Log("stale revision and wrong attention rejected, zero writes")
		if err := submit(attention.ID, attention.Revision); err != nil {
			t.Fatal(err)
		}
	case "structured":
		submitFixtureIndependentReview(t, f, attention, authorizeUpdate)
		if task := f.dispatch(); task.State != store.Reconcile || !strings.Contains(task.ReconcileReason, "latest resolved human reply") ||
			task.PendingEffect != "" || f.leadCalls < 4 || f.reviews != 1 || host.issueEdits != 0 || host.titleEdits != 0 ||
			host.issueBody != oldBody || host.pr.Title != oldTitle || host.pr.Body != initialPRBody || host.published != 1 || host.merged != 0 {
			t.Fatalf("structured review minted authorization: state=%s effect=%q cause=%q calls=%v writes=%d/%d",
				task.State, task.PendingEffect, task.ReconcileReason, calls, host.issueEdits, host.titleEdits)
		}
		t.Log("structured changes_requested and older identical natural reply rejected, zero writes")
		return
	}
	leadCalls := 3
	if carried {
		task := f.dispatch()
		if task.State != store.NeedsInput || f.reviews != 1 || host.issueEdits != 0 || host.titleEdits != 0 {
			t.Fatalf("authorization reply changed delivery before continuation: %s", task.State)
		}
		if mode == "takeover-carried" {
			open, err := f.db.OpenAttention(f.ctx, f.taskID)
			if err != nil || open.ID != attention.ID || open.Revision != task.Revision || open.Revision <= attention.Revision ||
				!maps.Equal(open.ExternalRefs, attention.ExternalRefs) || task.ResumeState != store.Reviewing {
				t.Fatalf("Lead answer lost the takeover binding: task=%+v attention=%+v err=%v", task, open, err)
			}
			submission := store.ReviewSubmission{ReviewBinding: attention.ReviewTakeover().ReviewBinding,
				AttentionID: attention.ID, Revision: attention.Revision}
			if submission.Matches(task, open) {
				t.Fatal("takeover accepted the revision from before Lead dialogue")
			}
			submission.Revision = open.Revision
			if !submission.Matches(task, open) {
				t.Fatal("fresh takeover binding is no longer eligible after Lead dialogue")
			}
		}
		if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
			turns, err := tx.RecentActorTurns(f.taskID, store.LeadActorID(f.taskID))
			if err == nil {
				authorizationTurn = turns[0].ID
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f.hitl("reply", "之后用短句汇报。")
		if task := f.dispatch(); task.State != store.NeedsInput || f.reviews != 1 || host.issueEdits != 0 || host.titleEdits != 0 {
			t.Fatalf("preference reply changed delivery: %s", task.State)
		}
		f.hitl("reply", "继续吧。")
		leadCalls += 2
	}
	if task := f.dispatch(); task.State != store.ReadyToMerge ||
		f.leadCalls != leadCalls || f.reviews != 2 || host.published != 1 ||
		host.issueBody != newBody || host.pr.Title != newTitle || host.pr.Body != initialPRBody || host.bodyEdits != 0 ||
		host.issueEdits != 1 || host.titleEdits != 1 || host.merged != 0 ||
		task.PendingEffect != "" || task.ReviewedSHA != candidate || host.branchHead(task.Branch) != candidate {
		t.Fatalf("authorized handoff did not reach independent approval: state=%s effect=%q cause=%q calls=%v published=%d writes=%d/%d",
			task.State, task.PendingEffect, task.ReconcileReason, calls, host.published, host.issueEdits, host.titleEdits)
	}
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		rows, err := tx.LeadGitHubEdits(f.taskID)
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("expected two read-back completion records, got %d", len(rows))
		}
		for _, row := range rows {
			if row.State != "done" || row.Candidate != candidate ||
				(!carried && row.AttentionID != authorizationID) || (carried && row.AuthorizationTurnID != authorizationTurn) ||
				row.PRNumber != host.pr.Number || row.IssueNumber != 1 {
				t.Fatalf("edit lacks the expected delivery proof: %+v", row)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, _, _, err := f.db.Events(f.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	openAttentions := 0
	for _, event := range events {
		if event.Type != "attention.changed" {
			continue
		}
		var attention store.Attention
		if err := json.Unmarshal(event.Payload, &attention); err != nil {
			t.Fatal(err)
		}
		if attention.Status == "open" {
			openAttentions++
		}
	}
	wantAttentions := 2
	if mode == "takeover" || mode == "takeover-carried" {
		wantAttentions++ // The fixture replaces the WAIT with a takeover.
	}
	if openAttentions != wantAttentions {
		t.Fatalf("opened %d attentions, want %d", openAttentions, wantAttentions)
	}
	t.Logf("candidate %s: issue writes/read-backs %d/%d, title writes/read-backs %d/%d, reviews %d, total pushes %d, new candidate commits 0, opened attentions %d",
		candidate, host.issueEdits, host.issueReadbacks, host.titleEdits, host.titleReadbacks, f.reviews, worktrees.pushes, openAttentions)
	if carried {
		return
	}
	attention, err = f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	authorizationID = attention.ID
	f.hitl("reply", titleOnlyReply)
	if task := f.dispatch(); task.State != store.ReadyToMerge || f.leadCalls != 4 || f.reviews != 2 ||
		host.pr.Title != shortTitle || host.pr.Body != initialPRBody || host.titleEdits != 2 || host.issueEdits != 1 ||
		host.bodyEdits != 0 || host.merged != 0 {
		t.Fatalf("title-only feedback did not retain the verified candidate: state=%s cause=%q calls=%v edits=%d/%d",
			task.State, task.ReconcileReason, calls, host.titleEdits, host.bodyEdits)
	}
}

func fixtureReviewTakeover(t *testing.T, f *strictFixture, attention store.Attention, candidate, body string) store.Attention {
	t.Helper()
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		current, err := tx.Task(f.taskID)
		if err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, "system", "fixture replaces ordinary pause"); err != nil {
			return err
		}
		return tx.NewReviewTakeover(current, store.ReviewTakeover{
			ReviewBinding: store.ReviewBinding{PRNumber: current.PRNumber, CandidateSHA: candidate,
				BaseSHA: current.ReviewedBaseSHA, BaseBranch: f.repo.BaseBranch, IssueDigest: issueReviewDigest(body)},
			Reason: "Reviewing: fixture termination",
		})
	}); err != nil {
		t.Fatal(err)
	}
	takeover, err := f.db.OpenAttention(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	return takeover
}

func submitFixtureIndependentReview(t *testing.T, f *strictFixture, attention store.Attention, summary string) {
	t.Helper()
	binding := attention.ReviewTakeover().ReviewBinding
	admin, err := f.db.SetupWebAuth(f.ctx, "admin", "fixture hash", [32]byte{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx := webauth.WithVerifiedAdmin(f.ctx, admin.User.ID)
	ctx = store.WithReviewObservation(ctx, store.ReviewObservation{TaskID: f.taskID, Binding: binding, Head: binding.CandidateSHA})
	raw, err := json.Marshal(store.ReviewSubmission{
		ReviewBinding: binding, AttentionID: attention.ID, Revision: attention.Revision,
		Verdict: "changes_requested", Summary: summary,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, f.taskID, store.ActionReviewTakeover, hitl.ChannelControlAPI, raw)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func jsonLeadVerdict(verdict map[string]any) (Result, error) {
	encoded, err := json.Marshal(verdict)
	return Result{Text: string(encoded)}, err
}
