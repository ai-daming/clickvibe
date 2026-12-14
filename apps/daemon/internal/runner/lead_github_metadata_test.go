package runner

// Focused fake-host coverage for the Lead GitHub metadata delivery:
// acceptance persistence, conflict before write, lost write response proven
// by read-back, partial success with recovery skipping the completed field,
// and the latest-attention authorization rules (reconcile bookkeeping never
// overrides the original reply; a newer unresolved reply supersedes; a stale
// reply text is rejected).

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// metadataHost embeds the delivery fake and adds the narrow metadata
// surface. All counts fail closed on unexpected identity.
type metadataHost struct {
	*fakePRHost
	issue  discovery.Issue
	prMeta merge.PullRequest

	issueBodyEdits     int
	issueReads         int
	issueReadFailureAt int
	titleReads         int
	titleReadFailureAt int
	titleAttempts      int
	afterIssueWrite    func()
	titleEdits         int
	loseIssue          bool // response lost: write applied, transport error
	issueBlocked       bool // permanent failure: write not applied
	loseTitle          bool // response lost: write applied, transport error
	titleBlocked       bool // permanent failure: write not applied
}

func (h *metadataHost) GetIssue(_ context.Context, r config.Repo, key string) (discovery.Issue, error) {
	h.issueReads++
	if h.issueReadFailureAt > 0 && h.issueReads >= h.issueReadFailureAt {
		return discovery.Issue{}, errors.New("read timeout")
	}
	issue := h.issue
	issue.Repo = r.Repo
	if key != strconv.Itoa(issue.Number) && !strings.HasSuffix(key, "#"+strconv.Itoa(issue.Number)) {
		return discovery.Issue{}, errors.New("metadata issue read targeted another issue")
	}
	if issue.State == "" {
		issue.State = "open"
	}
	return issue, nil
}

func (h *metadataHost) GetPRMetadata(_ context.Context, _ config.Repo, number int) (merge.PullRequest, error) {
	h.titleReads++
	if h.titleReads == h.titleReadFailureAt {
		return merge.PullRequest{}, errors.New("read timeout")
	}
	pr := h.prMeta
	if pr.Number != number || pr.Number == 0 {
		return merge.PullRequest{}, errors.New("metadata PR read targeted another PR")
	}
	return pr, nil
}

func (h *metadataHost) UpdateIssueBody(_ context.Context, _ config.Repo, number int, body string) error {
	if number != h.issue.Number {
		return errors.New("issue body edit targeted another issue")
	}
	if h.issueBlocked {
		return errors.New("GitHub CLI exited with status 1: http 403")
	}
	h.issue.Body = body
	h.issueBodyEdits++
	if h.loseIssue {
		h.loseIssue = false
		return errors.New("post https://api.github.com: http 502")
	}
	if h.afterIssueWrite != nil {
		h.afterIssueWrite()
	}
	return nil
}

func (h *metadataHost) UpdatePRTitle(_ context.Context, _ config.Repo, number int, title string) error {
	if number != h.prMeta.Number {
		return errors.New("PR title edit targeted another PR")
	}
	h.titleAttempts++
	if h.titleBlocked {
		return errors.New("GitHub CLI exited with status 1: http 403")
	}
	h.prMeta.Title = title
	h.titleEdits++
	if h.loseTitle {
		h.loseTitle = false
		return errors.New("post https://api.github.com: http 502")
	}
	return nil
}

// seedReply persists one resolved needs_input attention with the exact
// human reply and records the same text as the task's ReplyText.
func seedReply(t *testing.T, db *store.Store, task store.Task, reply string) store.Task {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		if err := tx.NewAttention(task, hitl.KindNeedsInput, "需要怎么继续？"); err != nil {
			return err
		}
		open, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		if err := tx.ResolveAttention(open, hitl.ChannelControlAPI, reply); err != nil {
			return err
		}
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.ReplyText = reply
		return tx.SaveTask(&current)
	})
	if err != nil {
		t.Fatal(err)
	}
	latest, err := db.Task(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return latest
}

// persistEdits journals the plan inside one transaction, exactly like the
// outcome-acceptance call site.
func persistEdits(t *testing.T, db *store.Store, task store.Task, edits *leadGitHubEdits) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		return persistLeadGitHubEdits(tx, current, edits)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func metadataFixture(t *testing.T, reply string) (*Engine, *metadataHost, store.Task, config.Repo, string) {
	t.Helper()
	engine, _, w, _, _, _, db, task, repo := concludeFixture(t, 5)
	task = seedReply(t, db, task, reply)
	repo.Repo = task.Repo
	ws, err := w.Prepare(t.Context(), repo, task.IssueNumber, 1)
	if err != nil {
		t.Fatal(err)
	}
	head, err := w.Head(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	prBase := repo.BaseBranch
	host := &metadataHost{fakePRHost: &fakePRHost{issueState: "open"}}
	host.issue = discovery.Issue{Repo: task.Repo, Number: task.IssueNumber, State: "open", Body: "old body"}
	host.prMeta = merge.PullRequest{
		Number: task.PRNumber, URL: "https://example.test/pull/" + strconv.Itoa(task.PRNumber),
		Title: "old title", State: "open", HeadBranch: task.Branch, HeadSHA: head,
		BaseBranch: prBase, SameRepositoryHead: true,
	}
	engine.GitHub = host
	return engine, host, task, repo, head
}

func TestLeadGitHubMetadataPersistRejectsStaleReply(t *testing.T) {
	engine, _, task, _, _ := metadataFixture(t, "改成新的描述")

	// Mutate the current reply text: the stored attention no longer matches.
	if _, err := engine.Store.UpdateTask(context.Background(), task.ID, task.State,
		func(current *store.Task) error { current.ReplyText = "别的回复"; return nil }); err != nil {
		t.Fatal(err)
	}
	err := engine.Store.Change(context.Background(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		return persistLeadGitHubEdits(tx, current, &leadGitHubEdits{
			AttentionID: 1,
			IssueBody:   &githubTextEdit{Expected: "old body", Desired: "new body"},
		})
	})
	if !errors.Is(err, errInvalidLeadGitHubEdits) {
		t.Fatalf("stale reply text persist: got %v", err)
	}
}

// The PR description is not an authorized field. The context handed to the
// Lead must say so instead of reading as leave to propose that edit.
func TestLeadGitHubEditContextRulesOutThePRDescription(t *testing.T) {
	engine, _, task, repo, _ := metadataFixture(t, "把正文里的两项待办改为由后续 issue 跟踪")
	got := engine.leadGitHubEditContext(t.Context(), &task, repo)
	if got == "" {
		t.Fatal("an authorized round handed the Lead no metadata context")
	}
	for _, want := range []string{
		"explicitly confirmed fields (issue_body, pr_title)",
		"The PR description is not one of these fields",
		"the daemon writes it from your pr_body, so propose no edit to it here",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("lead metadata context is missing %q", want)
		}
	}
	const retired = "Preserve the current PR body unless it needs a separate change."
	if strings.Contains(got, retired) {
		t.Fatal("lead metadata context still carries the retired wording that reads as leave to change the PR description")
	}
}

func TestLeadGitHubMetadataRemoteConflictWritesNothing(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "改成新的描述")
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "new body"},
	})
	// The remote body moved since the authorization.
	host.issue.Body = "changed by someone else"
	current, err := engine.Store.Task(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(context.Background(), &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataConflict) {
		t.Fatalf("remote conflict: got %v", err)
	}
	if host.issueBodyEdits != 0 || host.issueReads != 1 || host.titleAttempts != 0 || host.titleReads != 0 {
		t.Fatalf("conflict: issue writes=%d reads=%d title attempts=%d reads=%d",
			host.issueBodyEdits, host.issueReads, host.titleAttempts, host.titleReads)
	}
	if err := engine.Store.Change(context.Background(), func(tx *store.Tx) error {
		all, err := tx.LeadGitHubEdits(task.ID)
		if err == nil {
			for _, row := range all {
				if row.Field == store.LeadEditIssueBody && row.State != "pending" {
					t.Fatalf("conflict marked the row %s", row.State)
				}
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLeadGitHubMetadataLostResponseProvenByReadBack(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "标题改成新的")
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		PRTitle:     &githubTextEdit{Expected: "old title", Desired: "new title"},
	})
	host.loseTitle = true
	current, err := engine.Store.Task(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(context.Background(), &current, repo, head, false, false); err != nil {
		t.Fatalf("lost response should be proven by read-back: %v", err)
	}
	if err := engine.deliverLeadGitHubEdits(context.Background(), &current, repo, head, false, false); err != nil {
		t.Fatalf("duplicate delivery failed: %v", err)
	}
	if host.titleEdits != 1 || host.titleAttempts != 1 || host.titleReads != 2 {
		t.Fatalf("lost response: writes=%d attempts=%d reads=%d", host.titleEdits, host.titleAttempts, host.titleReads)
	}
	if current.PendingEffect != "push:"+head {
		t.Fatalf("journal was not handed back: %q", current.PendingEffect)
	}
}

func TestLeadGitHubMetadataPartialSuccessRecoverySkipsCompletedField(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "正文和标题都改")
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "new body"},
		PRTitle:     &githubTextEdit{Expected: "old title", Desired: "new title"},
	})
	host.titleBlocked = true
	current, err := engine.Store.Task(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	deliverErr := engine.deliverLeadGitHubEdits(context.Background(), &current, repo, head, false, false)
	if deliverErr == nil || !strings.Contains(deliverErr.Error(), "403") {
		t.Fatalf("permanent title failure: got %v", deliverErr)
	}
	if host.issueBodyEdits != 1 || host.titleEdits != 0 {
		t.Fatalf("partial delivery counts: issue=%d title=%d", host.issueBodyEdits, host.titleEdits)
	}
	if current.PendingEffect != "update_github_metadata:"+head {
		t.Fatalf("effect record after failure: %q", current.PendingEffect)
	}
	// A reconcile bookkeeping attention resolves with /resume; it must never
	// hide the original authorized reply.
	if err := engine.Store.Change(context.Background(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if err := tx.NewAttention(current, store.AttentionReconcile, "reconcile cause"); err != nil {
			return err
		}
		open, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(open, hitl.ChannelControlAPI, reconcile.Resume)
	}); err != nil {
		t.Fatal(err)
	}
	// Reopen the task database before recovering to prove the partial
	// result and authorization survive a Daemon restart.
	if err := engine.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(filepath.Join(filepath.Dir(engine.LogRoot), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	engine.Store = reopened
	// Resume with the exact explicit recovery authorization: the title row
	// was candidate-bound before its uncertain write, so only the live
	// /resume --confirm binding may replay it. The completed issue body
	// field is skipped from its durable marker without any write or check.
	host.titleBlocked = false
	confirm := (reconcile.Effect{Kind: reconcile.UpdateGitHubMetadata, Identity: head}).ConfirmAction()
	current, err = engine.Store.UpdateTask(context.Background(), task.ID, store.Running, func(current *store.Task) error {
		current.ReconcileAction = confirm
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(context.Background(), &current, repo, head, true, false); err != nil {
		t.Fatalf("recovery delivery: %v", err)
	}
	if host.issueBodyEdits != 1 {
		t.Fatalf("completed issue body write replayed (%d writes)", host.issueBodyEdits)
	}
	if host.titleEdits != 1 || host.titleAttempts != 2 || host.issueReads != 2 || host.titleReads != 5 ||
		host.prMeta.Title != "new title" {
		t.Fatalf("restart counts: issue reads=%d title reads=%d attempts=%d writes=%d",
			host.issueReads, host.titleReads, host.titleAttempts, host.titleEdits)
	}
	if current.PendingEffect != "push:"+head {
		t.Fatalf("journal after recovery: %q", current.PendingEffect)
	}
}

func TestLeadGitHubMetadataNewerUnresolvedReplySupersedes(t *testing.T) {
	engine, _, task, repo, head := metadataFixture(t, "改成新的描述")
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "new body"},
	})
	// A newer unresolved needs_input attention supersedes the authorization.
	if err := engine.Store.Change(context.Background(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		return tx.NewAttention(current, hitl.KindNeedsInput, "再确认一下？")
	}); err != nil {
		t.Fatal(err)
	}
	current, err := engine.Store.Task(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(context.Background(), &current, repo, head, false, false)
	if !errors.Is(err, errInvalidLeadGitHubEdits) {
		t.Fatalf("newer unresolved attention: got %v", err)
	}
}

func TestLeadGitHubMetadataTakeoverAuthorizationStaysCurrent(t *testing.T) {
	const reply = "Please update the title."
	for _, scenario := range []string{"system resolution", "new open takeover", "new identical unbound reply"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			engine, host, task, repo, head := metadataFixture(t, reply)
			raw, err := json.Marshal(map[string]string{"text": reply})
			if err != nil {
				t.Fatal(err)
			}
			detail := store.ReviewTakeover{
				ReviewBinding: store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: head,
					BaseBranch: repo.BaseBranch, IssueDigest: issueReviewDigest(host.issue.Body)},
				Reason: "Reviewing: fixture interruption",
			}
			var edits leadGitHubEdits
			if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
				task.State, task.ResumeState = store.NeedsInput, store.Reviewing
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				if err := tx.NewReviewTakeover(task, detail); err != nil {
					return err
				}
				attention, err := tx.OpenAttention(task.ID)
				if err != nil {
					return err
				}
				edits = leadGitHubEdits{AttentionID: attention.ID,
					PRTitle: &githubTextEdit{Expected: "old title", Desired: "new title"}}
				if scenario == "system resolution" {
					return tx.ResolveAttention(attention, "system", reply)
				}
				task, err = hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, raw)
				if err != nil {
					return err
				}
				// Model an older daemon which resolved natural replies before
				// accepting a journal. The current path binds the delivered turn.
				if err := tx.ResolveAttention(attention, hitl.ChannelControlAPI, reply); err != nil {
					return err
				}
				task.State, task.ResumeState = store.Running, ""
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				if err := persistLeadGitHubEdits(tx, task, &edits); err != nil {
					return err
				}
				if scenario == "new open takeover" {
					task.State, task.ResumeState = store.NeedsInput, store.Reviewing
					if err := tx.SaveTask(&task); err != nil {
						return err
					}
					return tx.NewReviewTakeover(task, detail)
				}
				task, err = hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, raw)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if prompt := engine.leadGitHubEditContext(ctx, &task, repo); prompt != "" {
				t.Fatalf("stale or system resolution appeared in Lead metadata context: %q", prompt)
			}
			err = engine.Store.Change(ctx, func(tx *store.Tx) error {
				return persistLeadGitHubEdits(tx, task, &edits)
			})
			if !errors.Is(err, errInvalidLeadGitHubEdits) {
				t.Fatalf("expected metadata authorization rejection, got %v", err)
			}
			if scenario == "new identical unbound reply" {
				err := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false)
				if !errors.Is(err, errUndeliveredLeadInput) || host.titleEdits != 0 {
					t.Fatalf("metadata delivery did not defer to the unread reply: writes=%d err=%v", host.titleEdits, err)
				}
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					leadID := store.LeadActorID(task.ID)
					pending, err := tx.PendingActorMessages(task.ID, leadID)
					if err != nil {
						return err
					}
					ids := make([]int64, 0, len(pending))
					for _, message := range pending {
						ids = append(ids, message.ID)
					}
					return tx.MarkActorMessagesDelivered(task.ID, leadID, ids)
				}); err != nil {
					t.Fatal(err)
				}
				err = engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false)
				if !errors.Is(err, errInvalidLeadGitHubEdits) || host.titleEdits != 0 || host.prMeta.Title != "old title" {
					t.Fatalf("stale accepted journal reached write: writes=%d title=%q err=%v",
						host.titleEdits, host.prMeta.Title, err)
				}
			}
		})
	}
}

func TestLeadGitHubMetadataUnsentConflictReturnsToLead(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "同步新的验收规则")
	ctx := t.Context()
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead"}
		return tx.CreateActor(&actor)
	}); err != nil {
		t.Fatal(err)
	}
	edit := &leadGitHubEdits{AttentionID: 1, IssueBody: &githubTextEdit{Expected: "old body", Desired: "new body"}}
	persistEdits(t, engine.Store, task, edit)
	host.issue.Body = "newly added maintainer note"
	cause := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false)
	if !errors.Is(cause, errLeadMetadataConflict) {
		t.Fatalf("expected untouched remote conflict, got %v", cause)
	}
	routed, err := engine.returnUnsentMetadataToLead(ctx, &task, head, cause)
	if err != nil || !routed || task.PendingEffect != "" || host.issueBodyEdits != 0 {
		t.Fatalf("unsent conflict should return to Lead without a write: routed=%t effect=%s err=%v", routed, task.PendingEffect, err)
	}
	messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 1 {
		t.Fatalf("expected a durable Lead handoff: messages=%d err=%v", len(messages), err)
	}
	edit.IssueBody.Expected = host.issue.Body
	edit.IssueBody.Desired += "\nnewly added maintainer note"
	persistEdits(t, engine.Store, task, edit)
	if err := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false); err != nil || host.issueBodyEdits != 1 {
		t.Fatalf("revised authorized edit did not settle: edits=%d err=%v", host.issueBodyEdits, err)
	}
}

func TestMetadataStopBetweenFieldsReadsBackTheIssuedWrite(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "Change the body and title")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "new body"},
		PRTitle:     &githubTextEdit{Expected: "old title", Desired: "new title"},
	})
	host.afterIssueWrite = func() {
		if err := dialogueReply(ctx, engine.Store, task.ID, "Stop before changing the title."); err != nil {
			t.Fatal(err)
		}
	}
	err := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false)
	if !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("newer input did not stop the unsent field: %v", err)
	}
	if routed, routeErr := engine.returnUnsentMetadataToLead(ctx, &task, head, err); routeErr != nil || !routed {
		t.Fatalf("route to Lead = %v, %v", routed, routeErr)
	}
	if task.PendingEffect != "" || host.issueBodyEdits != 1 || host.issueReads != 2 || host.titleAttempts != 0 ||
		host.titleReads != 2 || host.prMeta.Title != "old title" || task.ReviewedSHA != "" || task.ApprovedSHA != "" {
		t.Fatalf("unexpected counts or state after stop: issue writes=%d reads=%d title attempts=%d reads=%d effect=%q",
			host.issueBodyEdits, host.issueReads, host.titleAttempts, host.titleReads, task.PendingEffect)
	}
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		rows, err := tx.LeadGitHubEdits(task.ID)
		if err == nil && (len(rows) != 2 || rows[0].State != "done" || rows[1].State != "superseded") {
			t.Fatalf("incorrect field completion records: %+v", rows)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLeadGitHubMetadataReadBackFailureReconcilesWithoutReplay(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "Change the title")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1, PRTitle: &githubTextEdit{Expected: "old title", Desired: "new title"},
	})
	host.loseTitle = true
	host.titleReadFailureAt = 2
	err := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false)
	if err == nil || !strings.Contains(err.Error(), "read timeout") || task.PendingEffect != "update_github_metadata:"+head {
		t.Fatalf("unproven result lost its journal: err=%v effect=%q", err, task.PendingEffect)
	}
	if err := dialogueReply(ctx, engine.Store, task.ID, "Please stop here."); err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, true, false); err != nil {
		t.Fatal(err)
	}
	if host.titleAttempts != 1 || host.titleEdits != 1 || host.titleReads != 3 || host.issueBodyEdits != 0 {
		t.Fatalf("reconciliation: title attempts=%d writes=%d reads=%d issue writes=%d",
			host.titleAttempts, host.titleEdits, host.titleReads, host.issueBodyEdits)
	}
}

// laggingProjectionHost models a GitHub projection whose narrow PR metadata
// read may trail the authoritative branch tip right after a push, while
// counting the branch proofs, narrow reads and delivery reads separately.
type laggingProjectionHost struct {
	*metadataHost
	staleReads    int    // the first reads report this stale head instead
	stale         string // 40-hex stale head the lagging projection reports
	branchReads   int
	deliveryReads int
	cancelAtRead  int                // cancel the delivery context during this narrow read
	cancelFunc    context.CancelFunc // installed by the cancellation scenario
}

func (h *laggingProjectionHost) GetBranchSHA(_ context.Context, _ config.Repo, _ string) (string, bool, error) {
	h.branchReads++
	return h.prMeta.HeadSHA, true, nil
}

func (h *laggingProjectionHost) GetPRMetadata(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	pr, err := h.metadataHost.GetPRMetadata(ctx, repo, number)
	if err != nil {
		return pr, err
	}
	if h.staleReads > 0 {
		h.staleReads--
		pr.HeadSHA = h.stale
	}
	if h.cancelAtRead != 0 && h.titleReads == h.cancelAtRead {
		h.cancelAtRead = 0
		if h.cancelFunc != nil {
			h.cancelFunc()
		}
	}
	return pr, nil
}

func (h *laggingProjectionHost) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	h.deliveryReads++
	return h.prMeta, nil
}

// laggingProjectionFixture journals one authorized title edit on the proven
// push:<head> record, exactly like the afterPush delivery entry point, and
// swaps in the lagging projection host.
func laggingProjectionFixture(t *testing.T, reply string) (*Engine, *laggingProjectionHost, store.Task, config.Repo, string) {
	t.Helper()
	engine, host, task, repo, head := metadataFixture(t, reply)
	_, err := engine.Store.UpdateTask(t.Context(), task.ID, store.Running, func(current *store.Task) error {
		current.PendingEffect = "push:" + head
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1, PRTitle: &githubTextEdit{Expected: "old title", Desired: "new title"},
	})
	current, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	lag := &laggingProjectionHost{metadataHost: host, stale: strings.Repeat("a", 40)}
	engine.GitHub = lag
	return engine, lag, current, repo, head
}

// A lagging first metadata snapshot must converge on the just-confirmed
// pushed candidate instead of rejecting the authorized title edit: exactly
// one branch proof (reused from afterPush), one title write proven by the
// post-write read-back, the journal handed back and the delivery settled.
func TestAfterPushConvergesStaleFirstMetadataSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name           string
		staleReads     int
		wantTitleReads int
	}{
		{name: "current snapshot", staleReads: 0, wantTitleReads: 2},
		{name: "first snapshot lags", staleReads: 1, wantTitleReads: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, lag, task, repo, head := laggingProjectionFixture(t, "标题改成新的")
			lag.staleReads = tc.staleReads
			if err := engine.afterPush(ctx, &task, repo, head); err != nil {
				t.Fatalf("confirmed candidate did not deliver: %v", err)
			}
			if lag.branchReads != 1 || lag.deliveryReads != 1 || lag.titleAttempts != 1 || lag.titleReads != tc.wantTitleReads {
				t.Fatalf("convergence counts: branch proof=%d delivery reads=%d title writes=%d reads=%d (want 1/1/1/%d)",
					lag.branchReads, lag.deliveryReads, lag.titleAttempts, lag.titleReads, tc.wantTitleReads)
			}
			if lag.prMeta.Title != "new title" {
				t.Fatalf("title not delivered: %q", lag.prMeta.Title)
			}
			persisted, err := engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if persisted.State != store.Reviewing || persisted.PendingEffect != "" {
				t.Fatalf("settled delivery state: state=%s pending=%q", persisted.State, persisted.PendingEffect)
			}
			if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
				rows, err := tx.LeadGitHubEdits(task.ID)
				if err == nil && (len(rows) != 1 || rows[0].State != "done" || rows[0].Candidate != head) {
					t.Fatalf("journal not settled: %+v", rows)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A definitive identity mismatch on the narrow read stops after one read
// with zero writes; exhaustion, transient failure and cancellation carry a
// bounded single-line redacted phase error with the concrete SHA or field
// and leave the journal untouched for recovery.
func TestAfterPushStaleMetadataBoundaryFailurePaths(t *testing.T) {
	const secret = "ghp_laggingProjectionSecret"
	for _, tc := range []struct {
		name            string
		mutate          func(*laggingProjectionHost)
		cancel          bool
		wantIn          []string
		wantTitleReads  int
		wantTitleWrites int
	}{
		{
			name:           "definitive head branch mismatch",
			mutate:         func(h *laggingProjectionHost) { h.metadataHost.prMeta.HeadBranch = "retargeted-branch" },
			wantIn:         []string{"does not match the recorded task identity", "retargeted-branch"},
			wantTitleReads: 1,
		},
		{
			name:   "stale projection never converges",
			mutate: func(h *laggingProjectionHost) { h.staleReads = 1 << 30 },
			wantIn: []string{"did not converge after 3 reads", "head expected", "got aaaaaaa"},
			// one initial read plus two convergence re-reads
			wantTitleReads: 3,
		},
		{
			name:           "transient narrow read failure",
			mutate:         func(h *laggingProjectionHost) { h.titleReadFailureAt = 1 },
			wantIn:         []string{"GitHub metadata delivery (pr_title): read timeout"},
			wantTitleReads: 1,
		},
		{
			name:           "cancellation across the metadata reads",
			mutate:         func(h *laggingProjectionHost) { h.staleReads = 1 },
			cancel:         true,
			wantIn:         []string{"context canceled"},
			wantTitleReads: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, lag, task, repo, head := laggingProjectionFixture(t, "标题改成新的")
			tc.mutate(lag)
			ctx, cancelCtx := context.WithCancel(t.Context())
			defer cancelCtx()
			if tc.cancel {
				// Fire the cancellation while the first stale narrow read is
				// being served, before the convergence loop starts.
				lag.cancelFunc, lag.cancelAtRead = cancelCtx, 1
			}
			err := engine.afterPush(ctx, &task, repo, head)
			if err == nil {
				t.Fatalf("%s: delivery unexpectedly succeeded", tc.name)
			}
			text := err.Error()
			if strings.ContainsAny(text, "\r\n") || strings.Contains(text, secret) || len(text) > 400 {
				t.Fatalf("error not bounded and single-line: %q", text)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(text, want) {
					t.Fatalf("error lacks %q: %q", want, text)
				}
			}
			if lag.branchReads != 1 {
				t.Fatalf("branch proof read %d times, want exactly once", lag.branchReads)
			}
			if lag.titleReads != tc.wantTitleReads || lag.titleAttempts != tc.wantTitleWrites {
				t.Fatalf("boundary counts: reads=%d writes=%d (want %d/%d)",
					lag.titleReads, lag.titleAttempts, tc.wantTitleReads, tc.wantTitleWrites)
			}
			current, readErr := engine.Store.Task(t.Context(), task.ID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if current.PendingEffect != "push:"+head || current.State != store.Running ||
				current.PRNumber != task.PRNumber || current.Branch != task.Branch {
				t.Fatalf("journal disturbed: state=%s pending=%q", current.State, current.PendingEffect)
			}
			if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
				rows, err := tx.LeadGitHubEdits(task.ID)
				if err == nil && (len(rows) != 1 || rows[0].State != "pending" || rows[0].Candidate != "") {
					t.Fatalf("edit journal changed: %+v", rows)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLeadGitHubMetadataRejectsEffectRoundTrip(t *testing.T) {
	for _, actualTitle := range []string{"old title", "new title"} {
		t.Run(actualTitle, func(t *testing.T) {
			engine, host, task, repo, head := metadataFixture(t, "Change the title")
			ctx := t.Context()
			persistEdits(t, engine.Store, task, &leadGitHubEdits{
				AttentionID: 1, PRTitle: &githubTextEdit{Expected: "old title", Desired: "new title"},
			})
			host.prMeta.Title = actualTitle
			originalEffect := task.PendingEffect
			var successor store.Task
			for _, effect := range []string{"push:different-candidate", originalEffect} {
				var err error
				successor, err = engine.Store.UpdateTask(ctx, task.ID, store.Running, func(t *store.Task) error {
					t.PendingEffect = effect
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.updateDelivery(ctx, &task, func(t *store.Task) {
				t.PendingEffect = "update_pr_body:" + head
			}); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("PR delivery accepted an old generation: %v", err)
			}
			if err := engine.deliverLeadGitHubEdits(ctx, &task, repo, head, false, false); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("metadata delivery accepted an old generation: %v", err)
			}
			current, err := engine.Store.Task(ctx, task.ID)
			if err != nil || current.Revision != successor.Revision || current.PendingEffect != originalEffect ||
				task.ExecutionGeneration == successor.ExecutionGeneration || host.titleAttempts != 0 {
				t.Fatalf("stale delivery changed the journal, snapshot, or title: %v", err)
			}
			rows, err := engine.pendingLeadGitHubEdits(ctx, task.ID)
			if err != nil || len(rows) != 1 || rows[0].Candidate != "" {
				t.Fatalf("stale delivery changed the metadata record: %v", err)
			}
		})
	}
}
