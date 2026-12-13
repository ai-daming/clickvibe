package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func dialogueReply(ctx context.Context, db *store.Store, taskID, text string) error {
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	return db.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, taskID, "reply", hitl.ChannelControlAPI, body)
		return err
	})
}

func TestLeadDecisionDefersToUnseenReply(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := dialogueReply(ctx, db, task.ID, "what progress have you made?"); err != nil {
		t.Fatal(err)
	}
	cfg := detachedConfig(db, task, repo, root, nil)
	cfg.Answer = func(*store.Tx, leadResult) error { return nil }
	session, exit, _ := runReplyLead(t, ctx, cfg)
	nextValue(t, ctx, session.initial)
	first, err := db.ActiveActorTurn(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil {
		t.Fatal(err)
	}
	session.mu.Lock()
	session.blockSteer = true
	session.mu.Unlock()
	const newer = "Please stop and keep this transcript private."
	if err := dialogueReply(ctx, db, task.ID, newer); err != nil {
		t.Fatal(err)
	}
	nextValue(t, ctx, session.rejected)
	session.finish(t, `{"status":"needs_input","question":"This stale question must not be published."}`)
	if prompt := nextValue(t, ctx, session.initial); !strings.Contains(prompt, newer) {
		t.Fatalf("newer reply was not delivered: %q", prompt)
	}
	session.finish(t, `{"status":"done","summary":"Please stop and keep this transcript private. Bearer opaqueFixtureSecret","pr_body":"private plan body"}`)
	closed := nextValue(t, ctx, exit)
	if closed.err != nil || closed.outcome.Verdict.Status != "done" {
		t.Fatalf("next decision: %+v", closed)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if _, err := tx.LeadDecision(task.ID, first.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("stale needs_input decision accepted: %v", err)
		}
		decision, err := tx.LeadDecision(task.ID, closed.outcome.LeadTurnID)
		if err != nil {
			return err
		}
		earlier, err := tx.LeadTurnInputs(task.ID, first.ID)
		if err != nil {
			return err
		}
		later, err := tx.LeadTurnInputs(task.ID, decision.TurnID)
		if err != nil {
			return err
		}
		if len(earlier) != 1 || len(later) != 1 || earlier[0].ID >= later[0].ID ||
			decision.Status != store.LeadDecisionPending || !strings.Contains(string(decision.Decision), "private plan body") {
			t.Fatalf("unexpected boundary: earlier=%v later=%v decision=%+v", earlier, later, decision)
		}
		t.Logf("mailbox IDs %d then %d, accepted turn %d", earlier[0].ID, later[0].ID, decision.TurnID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	replies := 0
	var publicText string
	for _, event := range events {
		switch event.Type {
		case "attention.changed":
			t.Fatal("stale decision created an attention")
		case "task.lead_reply":
			replies++
			var reply store.LeadReplyEvent
			if err := json.Unmarshal(event.Payload, &reply); err != nil {
				t.Fatal(err)
			}
			if reply.TaskID != task.ID || reply.DecisionID != closed.outcome.LeadTurnID || reply.TurnID != reply.DecisionID ||
				reply.Status != "done" || reply.Text == "" {
				t.Fatalf("invalid reply event: %+v", reply)
			}
			publicText = reply.Text
		}
		if event.Type != "task.updated" && (strings.Contains(string(event.Payload), "opaqueFixtureSecret") ||
			strings.Contains(string(event.Payload), "private plan body")) {
			t.Fatalf("private data in %s: %s", event.Type, event.Payload)
		}
	}
	if replies != 1 {
		t.Fatalf("got %d reply events, want 1", replies)
	}
	// Issue #406: the published Lead reply renders the quoted human reply
	// instead of withholding wholesale, while the credential inside it stays
	// redacted (by the sweep or the summarizer's marker).
	if !strings.Contains(publicText, newer) || strings.Contains(publicText, "opaqueFixtureSecret") ||
		(!strings.Contains(publicText, "[REDACTED]") && !strings.Contains(publicText, "[凭据已省略]")) {
		t.Fatalf("Lead public reply lost the quoted human reply or its credential redaction: %q", publicText)
	}
}

func TestLeadActionClaimFromReopenedDatabase(t *testing.T) {
	for _, newer := range []bool{false, true} {
		name := "one_claim_and_uncertain_outcome"
		if newer {
			name = "unread_reply_supersedes_unsent_action"
		}
		t.Run(name, func(t *testing.T) {
			db, task, repo, root := newDetachedStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cfg := detachedConfig(db, task, repo, root, nil)
			cfg.LeadBefore = "fixture-head-before"
			session, exit, _ := runReplyLead(t, ctx, cfg)
			nextValue(t, ctx, session.initial)
			session.finish(t, `{"status":"done","summary":"ready","pr_body":"private agreed PR body"}`)
			first := nextValue(t, ctx, exit)
			if first.err != nil || first.outcome.Verdict.Status != "done" {
				t.Fatalf("first result: %+v", first)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			cfg.Store = reopened
			resumed, secondExit, _ := runReplyLead(t, ctx, cfg)
			second := nextValue(t, ctx, secondExit)
			select {
			case prompt := <-resumed.initial:
				t.Fatalf("restart reran Lead: %q", prompt)
			default:
			}
			if second.err != nil || second.outcome.LeadTurnID != first.outcome.LeadTurnID {
				t.Fatalf("result after restart: %+v", second)
			}
			decision, err := reopened.UnsettledLeadDecision(ctx, task.ID)
			if err != nil || decision.Status != store.LeadDecisionPending {
				t.Fatalf("unsettled decision: %+v %v", decision, err)
			}
			if newer {
				if err := dialogueReply(ctx, reopened, task.ID, "stop"); err != nil {
					t.Fatal(err)
				}
			}
			engine := Engine{Store: reopened}
			admit := func() error {
				current := task
				return engine.claimLeadDecision(ctx, &current, decision, func(t *store.Task) {
					t.PendingEffect = "push:fixture-head"
				})
			}
			results := make(chan error, 2)
			for range 2 {
				go func() { results <- admit() }()
			}
			claims := 0
			for range 2 {
				err := nextValue(t, ctx, results)
				if err == nil {
					claims++
				} else if !errors.Is(err, errLeadDecisionNotClaimed) {
					t.Fatal(err)
				}
			}
			current, err := reopened.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if newer {
				if claims != 0 || current.PendingEffect != "" || current.PRBody != "" {
					t.Fatalf("superseded action made progress: claims=%d task=%+v", claims, current)
				}
				return
			}
			if claims != 1 || current.PendingEffect != "push:fixture-head" {
				t.Fatalf("expected one push admission: claims=%d pending=%q", claims, current.PendingEffect)
			}
			if err := dialogueReply(ctx, reopened, task.ID, "stop after admission"); err != nil {
				t.Fatal(err)
			}
			if err := engine.settleLeadAction(ctx, &current, decision.TurnID, errors.New("connection reset")); err != nil {
				t.Fatal(err)
			}
			uncertain, err := reopened.UnsettledLeadDecision(ctx, task.ID)
			if err != nil || uncertain.Status != store.LeadDecisionUncertain || uncertain.Effect != "push:fixture-head" || current.PendingEffect != "push:fixture-head" {
				t.Fatalf("admitted operation lost its reconciliation record: %+v %v", uncertain, err)
			}
			t.Logf("claim count=%d status=%s pending=%s", claims, uncertain.Status, current.PendingEffect)
		})
	}
}

func TestLeadDialoguePreservesExplicitApprovalIdentity(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ReviewedSHA, current.PRNumber = store.ReadyToMerge, "approved-head", 42
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		return tx.NewProtectedPathsAttention(current, "Approval required", []string{"deploy/production.yml"})
	}); err != nil {
		t.Fatal(err)
	}
	original, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := dialogueReply(ctx, db, task.ID, "Can you merge?"); err != nil {
		t.Fatal(err)
	}
	current, claimed, err := db.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	cfg := detachedConfig(db, current, repo, root, nil)
	cfg.Answer = func(tx *store.Tx, verdict leadResult) error {
		return (&Engine{}).routeLeadAnswer(tx, current, verdict)
	}
	session, exit, _ := runReplyLead(t, ctx, cfg)
	nextValue(t, ctx, session.initial)
	session.finish(t, `{"status":"answer","summary":"Approval is still required."}`)
	if got := nextValue(t, ctx, exit); got.err != nil || got.outcome.Verdict.Status != "answer" {
		t.Fatalf("answer: %+v", got)
	}

	approve := func(id, revision int64) error {
		body, err := json.Marshal(map[string]int64{"attention_id": id, "revision": revision})
		if err != nil {
			return err
		}
		return db.Change(ctx, func(tx *store.Tx) error {
			_, err := hitl.Apply(ctx, tx, task.ID, "approve_merge", hitl.ChannelControlAPI, body)
			return err
		})
	}
	if err := approve(original.ID+1, original.Revision); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("different attention accepted: %v", err)
	}
	if err := approve(original.ID, original.Revision+1); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("different revision accepted: %v", err)
	}
	if err := approve(original.ID, original.Revision); err != nil {
		t.Fatal(err)
	}
	approved, err := db.Task(ctx, task.ID)
	if err != nil || approved.State != store.Queued || approved.ResumeState != store.Merging ||
		approved.ReviewedSHA != "approved-head" || approved.ApprovedSHA != approved.ReviewedSHA {
		t.Fatalf("approval lost the original candidate: %+v (%v)", approved, err)
	}
	evidence, err := db.ApprovalAttention(ctx, task.ID, original.Revision)
	if err != nil || evidence.ID != original.ID || evidence.Status != "resolved" || len(evidence.ProtectedPaths()) != 1 {
		t.Fatalf("approval lost exact evidence: %+v (%v)", evidence, err)
	}
}

// A reply submitted during the pre-write PR read can still supersede the
// claimed same-head decision while it owns no attempted effect.
func TestLateReplyStopsUnjournaledLeadDelivery(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	task, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.Branch, task.PRNumber = "fixture-branch", 7
		task.PRBody = "old body"
		task.ReviewedSHA, task.ApprovedSHA, task.ReviewedIssueDigest = "fixture-head", "fixture-head", "fixture-digest"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	repo.BaseBranch = "main"
	cfg := detachedConfig(db, task, repo, root, nil)
	cfg.LeadBefore = "fixture-head"
	session, exit, _ := runReplyLead(t, ctx, cfg)
	nextValue(t, ctx, session.initial)
	session.finish(t, `{"status":"done","summary":"ready","pr_body":"proposed body"}`)
	if result := nextValue(t, ctx, exit); result.err != nil {
		t.Fatal(result.err)
	}
	decision, err := db.UnsettledLeadDecision(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	pr := merge.PullRequest{Number: 7, URL: "https://example.test/pr/7", State: "open",
		HeadBranch: task.Branch, BaseBranch: repo.BaseBranch, HeadSHA: "fixture-head", Body: "old body"}
	host := &strictPRHost{pr: pr}
	engine := Engine{Store: db, GitHub: host}
	actionCtx := context.WithValue(ctx, leadEffectTurnKey{}, decision.TurnID)
	actionCtx = context.WithValue(actionCtx, sameHeadDeliveryKey{}, sameHeadDelivery{body: "proposed body"})
	if err := engine.claimLeadDecision(actionCtx, &task, decision, nil); err != nil {
		t.Fatal(err)
	}
	if err := dialogueReply(ctx, db, task.ID, "Keep the current PR body."); err != nil {
		t.Fatal(err)
	}
	err = engine.syncPRBody(actionCtx, &task, repo, pr, pr.HeadSHA, true)
	if !errors.Is(err, errUndeliveredLeadInput) || host.bodyEdits != 0 {
		t.Fatalf("late reply crossed the first write boundary: writes=%d err=%v", host.bodyEdits, err)
	}
	if err := engine.settleLeadAction(ctx, &task, decision.TurnID, err); err != nil {
		t.Fatal(err)
	}
	if task.State != store.Running || task.PendingEffect != "" || host.pr.Body != "old body" ||
		task.PRBody != "old body" || task.ReviewedSHA != "fixture-head" || task.ApprovedSHA != "fixture-head" ||
		task.ReviewedIssueDigest != "fixture-digest" {
		t.Fatalf("unsent action modified the remote body or advanced Review: %+v", task)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		decision, err := tx.LeadDecision(task.ID, decision.TurnID)
		if err == nil && (decision.Status != store.LeadDecisionSuperseded || decision.Effect != "") {
			t.Fatalf("unexpected disposition: %+v", decision)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type leadBodyReadbackHost struct {
	*reconHost
	read func(context.Context) (merge.PullRequest, error)
	edit func(context.Context, config.Repo, int, string) error
}

func (h leadBodyReadbackHost) GetPRDelivery(ctx context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
	return h.read(ctx)
}

func (h leadBodyReadbackHost) UpdatePRBody(ctx context.Context, repo config.Repo, number int, body string) error {
	return h.edit(ctx, repo, number, body)
}

func TestRunnerReturnsBodyReadbackStopToLead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		landed  bool
		outcome string
	}{
		{name: "body unchanged", outcome: store.LeadDecisionSuperseded},
		{name: "write landed", landed: true, outcome: store.LeadDecisionCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const originalBody = "Original PR body"
			const proposedBody = "Proposed PR body"
			const stop = "Stop further delivery and show me the result."
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			db, task, repo, root := newDetachedStore(t)
			w := newWorktrees(t, newOriginRepo(t))
			repo.BaseBranch = "main"
			ws, err := w.Prepare(ctx, repo, task.IssueNumber, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws.Dir, "candidate.txt"), []byte("candidate"), 0600); err != nil {
				t.Fatal(err)
			}
			head, err := w.Commit(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			report := `{"baseline":"` + head + `","decision":"APPROVE"}`
			task, err = db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
				task.Branch, task.PRNumber, task.PRBody = ws.Branch, 61, originalBody
				task.ReviewedBaseSHA, task.ReviewReport = ws.BaseSHA, report
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			pr := merge.PullRequest{Number: task.PRNumber, URL: "https://example.test/pr/61", State: "open",
				HeadBranch: ws.Branch, BaseBranch: repo.BaseBranch, HeadSHA: head, Body: originalBody}
			ghDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte("#!/bin/sh\necho 'HTTP 503' >&2\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			client := github.New(nil)
			intent := "update_pr_body:" + head
			var writes, reads int
			host := leadBodyReadbackHost{
				reconHost: &reconHost{t: t, pr: pr, branchSHA: func(string) (string, bool, error) { return head, true, nil }},
				read: func(ctx context.Context) (merge.PullRequest, error) {
					reads++
					if reads == 2 && !tc.landed {
						if err := dialogueReply(ctx, db, task.ID, stop); err != nil {
							return merge.PullRequest{}, err
						}
					}
					return pr, nil
				},
				edit: func(ctx context.Context, repo config.Repo, number int, body string) error {
					writes++
					current, err := db.Task(ctx, task.ID)
					if err != nil || current.PendingEffect != intent || number != task.PRNumber {
						t.Errorf("write did not use the journaled PR: %+v (%v)", current, err)
					}
					if tc.landed {
						pr.Body = body
						if err := dialogueReply(ctx, db, task.ID, stop); err != nil {
							return err
						}
					}
					return client.UpdatePRBody(ctx, repo, number, body)
				},
			}
			sessions := make(chan *mockSession, 2)
			engine := Engine{Store: db, GitHub: host, Worktrees: w, LogRoot: root,
				ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
				NewDriver: func(config.Role) (SessionDriver, error) {
					session := newMockSession()
					sessions <- session
					return session, nil
				},
			}
			done := make(chan error, 1)
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				done <- engine.Run(ctx, task)
			}()
			defer func() {
				cancel()
				<-exited
			}()
			first := nextValue(t, ctx, sessions)
			nextValue(t, ctx, first.initial)
			turn, err := db.ActiveActorTurn(ctx, task.ID, store.LeadActorID(task.ID))
			if err != nil {
				t.Fatal(err)
			}
			first.finish(t, `{"status":"done","summary":"Ready","pr_body":"Proposed PR body"}`)
			var second *mockSession
			select {
			case second = <-sessions:
			case err := <-done:
				current, readErr := db.Task(ctx, task.ID)
				t.Fatalf("runner exited before returning to Lead: %v, state=%s, reason=%q, writes=%d reads=%d (task read: %v)",
					err, current.State, current.ReconcileReason, writes, reads, readErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if prompt := nextValue(t, ctx, second.initial); !strings.Contains(prompt, stop) {
				t.Fatalf("next Lead turn did not receive the reply: %q", prompt)
			}
			current, err := db.Task(ctx, task.ID)
			if err != nil || current.State != store.Running || current.PendingEffect != "" ||
				current.ReconcileAction != "" || current.ReconcileReason != "" || current.ReviewReport != report ||
				current.ReviewedBaseSHA != ws.BaseSHA || current.PRNumber != pr.Number || current.PRURL != pr.URL {
				t.Fatalf("unexpected task after delivery handoff: %+v (%v)", current, err)
			}
			wantBody := originalBody
			if tc.landed {
				expected := current
				expected.PRBody = proposedBody
				wantBody = buildPRBody(&expected)
			}
			if writes != 1 || reads != 2 || pr.Body != wantBody {
				t.Fatalf("writes=%d reads=%d body=%q, want 1 write, 2 reads, body=%q", writes, reads, pr.Body, wantBody)
			}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				decision, err := tx.LeadDecision(task.ID, turn.ID)
				if err == nil && (decision.Status != tc.outcome || decision.Effect != intent ||
					!strings.Contains(string(decision.Decision), proposedBody)) {
					t.Fatalf("unexpected settled delivery decision: %+v", decision)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := hitl.Apply(ctx, tx, task.ID, "cancel", hitl.ChannelControlAPI, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := nextValue(t, ctx, done); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type recordedPRFailureHost struct {
	fakePRHost
	lifecycleErr error
}

func (h *recordedPRFailureHost) GetPRLifecycle(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return merge.PullRequest{}, h.lifecycleErr
}

func TestReadRecordedPRFailureRedactsDiagnostic(t *testing.T) {
	cause := errors.New("HTTP 503\npassword=fixture-password-secret\ntoken fixture-bearer-secret\n" + strings.Repeat("x", 500))
	engine := &Engine{GitHub: &recordedPRFailureHost{lifecycleErr: cause}}
	task := &store.Task{Repo: "octo/demo", Branch: "clickvibe/issue-375", PRNumber: 375}
	_, err := engine.readRecordedPR(t.Context(), task, config.Repo{Repo: "octo/demo", BaseBranch: "main"})
	if err == nil {
		t.Fatal("failed recorded-PR recheck returned no error")
	}
	detail := err.Error()
	for _, leaked := range []string{"fixture-password-secret", "fixture-bearer-secret", "\n"} {
		if strings.Contains(detail, leaked) {
			t.Fatalf("recorded-PR failure leaked synthetic multiline credential material %q: %s", leaked, detail)
		}
	}
	if len([]rune(detail)) > 361 {
		t.Fatalf("recorded-PR failure exceeded the execution diagnostic bound: %d runes", len([]rune(detail)))
	}
	for _, want := range []string{"recheck recorded PR #375", "HTTP 503"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("recorded-PR failure misses %q: %s", want, detail)
		}
	}
	if !errors.Is(err, cause) {
		t.Fatalf("recorded-PR failure lost the original cause identity: %v", err)
	}
}
