package runner

// Focused delivery coverage for the Lead GitHub metadata exact-text contract
// (issue #420): credential-like userinfo in an already-published field must
// never authorize a lossy comparison, never corrupt the unchanged source
// text, and never leak credentials or private reply material through a
// write. The text-machinery unit side lives in lead_github_text_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// resolveExtraReply resolves one more attention with an additional private
// reply, so the text lives only in the durable reply history: the task's
// carried ReplyText stays the fixture reply. Resolving BEFORE the authorizing
// seedReply keeps the cited attention the latest resolved human reply.
func resolveExtraReply(t *testing.T, db *store.Store, task store.Task, reply string) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		if err := tx.NewAttention(task, hitl.KindNeedsInput, "更早的阻塞"); err != nil {
			return err
		}
		open, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(open, hitl.ChannelControlAPI, reply)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// metadataFixtureWithHistory is metadataFixture with prior private replies
// resolved before the authorizing reply, so they survive only in the
// durable reply history.
func metadataFixtureWithHistory(t *testing.T, reply string, prior []string) (*Engine, *metadataHost, store.Task, config.Repo, string) {
	t.Helper()
	engine, _, w, _, _, _, db, task, repo := concludeFixture(t, 5)
	for _, older := range prior {
		resolveExtraReply(t, db, task, older)
	}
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
	host := &metadataHost{fakePRHost: &fakePRHost{issueState: "open"}}
	host.issue = discovery.Issue{Repo: task.Repo, Number: task.IssueNumber, State: "open", Body: "old body"}
	host.prMeta = merge.PullRequest{
		Number: task.PRNumber, URL: "https://example.test/pull/" + strconv.Itoa(task.PRNumber),
		Title: "old title", State: "open", HeadBranch: task.Branch, HeadSHA: head,
		BaseBranch: repo.BaseBranch, SameRepositoryHead: true,
	}
	engine.GitHub = host
	return engine, host, task, repo, head
}

// persistEditsCitingLatest journals the plan citing the task's latest
// resolved reply as its authorizing attention.
func persistEditsCitingLatest(t *testing.T, db *store.Store, task store.Task, edits *leadGitHubEdits) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		latest, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		edits.AttentionID = latest.ID
		return persistLeadGitHubEdits(tx, current, edits)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// enqueueLeadMailboxReply retains one delivered Lead-mailbox human reply
// with the exact typed payload the reply route persists.
func enqueueLeadMailboxReply(t *testing.T, db *store.Store, task store.Task, reply string) {
	t.Helper()
	payload, err := json.Marshal(store.LeadReply{Message: reply, Phase: store.NeedsInput})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(context.Background(), func(tx *store.Tx) error {
		actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead"}
		if err := tx.CreateActor(&actor); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
		message, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID:    task.ID,
			ToActorID: store.LeadActorID(task.ID),
			Kind:      store.MailboxHumanReply,
			Payload:   payload,
		})
		if err != nil {
			return err
		}
		return tx.MarkActorMessagesDelivered(task.ID, store.LeadActorID(task.ID), []int64{message.ID})
	}); err != nil {
		t.Fatal(err)
	}
}

// Illustrative values only: the authoritative field text is a documentation
// example URL with credential-like userinfo, exactly like production
// issue #387, and metadataRedactedBody is what the model proposes after
// redacting the userinfo of the unchanged example.
const (
	metadataRawBody       = "## Goal\n\nCover the smoke check at http://user:secret@127.0.0.1:8080/health.\n"
	metadataRedactedBody  = "## Goal\n\nCover the smoke check at http://[REDACTED]@127.0.0.1:8080/health.\n"
	metadataRawTitle      = "Smoke check notes for http://user:secret@127.0.0.1:8080"
	metadataRedactedTitle = "Smoke check notes for http://[REDACTED]@127.0.0.1:8080"
)

// persistEditsWithBaselines journals the plan with explicit per-field
// snapshot proofs, the way an accepted decision is journaled at claim time.
func persistEditsWithBaselines(t *testing.T, db *store.Store, task store.Task, edits *leadGitHubEdits, baselines map[string]string) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		return checkLeadGitHubEdits(tx, current, edits, 0, true, baselines)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func metadataBodyRows(t *testing.T, db *store.Store, taskID string) []store.LeadGitHubEditRow {
	t.Helper()
	var rows []store.LeadGitHubEditRow
	if err := db.Change(context.Background(), func(tx *store.Tx) error {
		var err error
		rows, err = tx.LeadGitHubEdits(taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestLeadGitHubMetadataCredentialOnlyDriftStaysConflict(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "更新冒烟检查说明")
	ctx := t.Context()
	host.issue.Body = metadataRawBody
	proof := leadBaselineProof(repo.Repo, task.IssueNumber, store.LeadEditIssueBody, metadataRawBody)
	persistEditsWithBaselines(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: metadataRedactedBody, Desired: metadataRedactedBody + "\n\nRecorded by the authorized update.", Baseline: proof},
	}, map[string]string{store.LeadEditIssueBody: proof})
	// A concurrent edit replaced ONLY the credential value after the
	// snapshot was captured: a lossy comparison would bless it, the exact
	// proof must not.
	host.issue.Body = strings.Replace(metadataRawBody, "user:secret", "user:rotated", 1)
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataConflict) {
		t.Fatalf("credential-only drift must stay a conflict: %v", err)
	}
	if host.issueBodyEdits != 0 || host.issueReads != 1 {
		t.Fatalf("conflict wrote or reread: writes=%d reads=%d", host.issueBodyEdits, host.issueReads)
	}
	cause := err.Error()
	if strings.ContainsAny(cause, "\r\n") || strings.Contains(cause, "user:rotated") || strings.Contains(cause, "user:secret") {
		t.Fatalf("conflict diagnostic leaked credentials or newlines: %q", cause)
	}
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody && row.State != "pending" {
			t.Fatalf("conflict changed the row state to %s", row.State)
		}
	}
}

func TestLeadGitHubMetadataLegacyRedactedPlanReturnsToLead(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "更新冒烟检查说明")
	ctx := t.Context()
	host.issue.Body = metadataRawBody
	// A legacy row journaled before exact proofs existed: it matches the
	// untouched remote only after redaction, so the credential-only drift
	// question is undecidable and the plan must return to the Lead.
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: metadataRedactedBody, Desired: metadataRedactedBody + "\n\nRecorded by the authorized update."},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataConflict) || !errors.Is(err, errLeadMetadataAmbiguous) {
		t.Fatalf("legacy redacted plan must fail closed as ambiguous: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("ambiguous legacy plan wrote %d times", host.issueBodyEdits)
	}
	routed, err := engine.returnUnsentMetadataToLead(ctx, &current, head, err)
	if err != nil || !routed || current.PendingEffect != "" {
		t.Fatalf("ambiguous plan did not return to the Lead: routed=%t effect=%q err=%v", routed, current.PendingEffect, err)
	}
	messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(messages) != 1 || messages[0].Kind != "github_metadata_result" {
		t.Fatalf("expected a durable Lead handoff: %v %+v", err, messages)
	}
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody && row.State != "superseded" {
			t.Fatalf("ambiguous plan row was not retired: %+v", row)
		}
	}
}

func TestLeadGitHubMetadataRedactedTitleRestoresExactText(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "改标题")
	ctx := t.Context()
	host.prMeta.Title = metadataRawTitle
	proof := leadBaselineProof(repo.Repo, task.PRNumber, store.LeadEditPRTitle, metadataRawTitle)
	persistEditsWithBaselines(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		PRTitle:     &githubTextEdit{Expected: metadataRedactedTitle, Desired: metadataRedactedTitle + " (local runs only)", Baseline: proof},
	}, map[string]string{store.LeadEditPRTitle: proof})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false); err != nil {
		t.Fatalf("redacted title delivery failed: %v", err)
	}
	if host.titleEdits != 1 || host.prMeta.Title != metadataRawTitle+" (local runs only)" {
		t.Fatalf("restored title: writes=%d title=%q", host.titleEdits, host.prMeta.Title)
	}
	if host.titleReads != 2 {
		t.Fatalf("redacted title delivery read the PR %d times, want write + read-back", host.titleReads)
	}
}

func TestLeadGitHubMetadataRecoveredUncertainWriteProvesResolvedContent(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "Change the title")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1, PRTitle: &githubTextEdit{Expected: "old title", Desired: "new title"},
	})
	// The write response AND its read-back are lost: the result stays
	// unproven and the journal must retain the bound intent.
	host.loseTitle = true
	host.titleReadFailureAt = 2
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false); err == nil || current.PendingEffect == "" {
		t.Fatalf("unproven write must retain the pending effect: err=%v effect=%q", err, current.PendingEffect)
	}
	// The bound write durably records the digest of its exact resolved
	// target, never a cleartext copy of the payload.
	var bound store.LeadGitHubEditRow
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditPRTitle {
			bound = row
		}
	}
	if bound.Candidate == "" || bound.ResolvedTargetDigest != leadResolvedTargetDigest(leadDeliveryNormalize("new title")) {
		t.Fatalf("uncertain write lost its resolved-target digest: %+v", bound)
	}
	// Reopen the database: a later process recovers the uncertain write.
	if err := engine.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(filepath.Join(filepath.Dir(engine.LogRoot), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	engine.Store = reopened
	// The recovery read proves the write had landed despite the lost
	// responses: recovery proves the exact reconstructed content and
	// records completion without a replay.
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, true, false); err != nil {
		t.Fatalf("recovery could not prove the resolved content: %v", err)
	}
	if host.titleAttempts != 1 || host.titleEdits != 1 {
		t.Fatalf("recovery replayed a landed write: attempts=%d writes=%d", host.titleAttempts, host.titleEdits)
	}
}

func TestLeadGitHubMetadataRejectsPrivateReplyPayload(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "请在正文中原样加上这句话")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\n请在正文中原样加上这句话"},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataAmbiguous) || !errors.Is(err, errLeadMetadataConflict) {
		t.Fatalf("private reply payload must be refused: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("private reply payload wrote %d times", host.issueBodyEdits)
	}
	cause := err.Error()
	if strings.Contains(cause, "请在正文中原样加上这句话") || strings.ContainsAny(cause, "\r\n") {
		t.Fatalf("rejection diagnostic echoed the private reply: %q", cause)
	}
}

func TestLeadGitHubMetadataRejectsNewCredentialMaterial(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "改成新的描述")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\nproxy = http://user:fresh-pass@127.0.0.1:8080"},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataAmbiguous) {
		t.Fatalf("newly introduced credential material must be refused: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("new credential material wrote %d times", host.issueBodyEdits)
	}
	if cause := err.Error(); strings.Contains(cause, "fresh-pass") || strings.ContainsAny(cause, "\r\n") {
		t.Fatalf("rejection diagnostic leaked the new credential: %q", cause)
	}
}

// An external edit that rebases the field onto the submitted redacted
// expected text must conflict with zero writes: the supplied snapshot proof
// no longer matches, so the moved field can never authorize the plan — not
// even as an "exact" match, and not during recovery.
func TestLeadGitHubMetadataRebasedExpectedConflictsWithoutWrites(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "更新冒烟检查说明")
	ctx := t.Context()
	host.issue.Body = metadataRawBody
	proof := leadBaselineProof(repo.Repo, task.IssueNumber, store.LeadEditIssueBody, metadataRawBody)
	persistEditsWithBaselines(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: metadataRedactedBody, Desired: metadataRedactedBody + "\n\nRecorded by the authorized update.", Baseline: proof},
	}, map[string]string{store.LeadEditIssueBody: proof})
	// Someone replaced the raw example with the literal redacted text the
	// model submitted as expected.
	host.issue.Body = metadataRedactedBody
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataConflict) || errors.Is(err, errLeadMetadataAmbiguous) {
		t.Fatalf("rebased expected text must stay a plain conflict: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("rebased expected text wrote %d times", host.issueBodyEdits)
	}
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody && row.State != "pending" {
			t.Fatalf("rebase conflict changed the row state to %s", row.State)
		}
	}
}

// The same rule during recovery: an uncertain bound write whose field moved
// (here: onto the submitted redacted desired text) must conflict with zero
// writes instead of reconciling or replaying.
func TestLeadGitHubMetadataRecoveryRejectsRebasedDesired(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "更新冒烟检查说明")
	ctx := t.Context()
	host.issue.Body = metadataRawBody
	proof := leadBaselineProof(repo.Repo, task.IssueNumber, store.LeadEditIssueBody, metadataRawBody)
	desired := metadataRedactedBody + "\n\nRecorded by the authorized update."
	persistEditsWithBaselines(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: metadataRedactedBody, Desired: desired, Baseline: proof},
	}, map[string]string{store.LeadEditIssueBody: proof})
	// Bind the write and lose both the response and its read-back.
	host.loseIssue = true
	host.issueReadFailureAt = 2
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false); err == nil || current.PendingEffect == "" {
		t.Fatalf("unproven write must retain the pending effect: err=%v effect=%q", err, current.PendingEffect)
	}
	if host.issueBodyEdits != 1 {
		t.Fatalf("the uncertain write never happened: %d", host.issueBodyEdits)
	}
	// An external edit then replaced the field with the submitted redacted
	// desired text. Recovery must conflict with zero writes: the snapshot
	// proof no longer matches, so the moved field cannot reconcile — even
	// though it now equals the recorded target content.
	host.issueReadFailureAt = 0
	host.issue.Body = desired
	current, err = engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, true, false)
	if !errors.Is(err, errLeadMetadataConflict) || errors.Is(err, errLeadMetadataAmbiguous) {
		t.Fatalf("recovery over a moved field must stay a plain conflict: %v", err)
	}
	if host.issueBodyEdits != 1 {
		t.Fatalf("recovery replayed a write over a moved field: %d writes", host.issueBodyEdits)
	}
}

// Credential-only drift between the model prompt and the claim must surface
// at delivery as a genuine conflict with zero writes and a bounded redacted
// cause — the exact snapshot proof no longer matches the rotated value.
func TestLeadGitHubMetadataCredentialOnlyDriftBeforeClaimConflicts(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "更新冒烟检查说明")
	ctx := t.Context()
	host.issue.Body = metadataRawBody
	proof := leadBaselineProof(repo.Repo, task.IssueNumber, store.LeadEditIssueBody, metadataRawBody)
	persistEditsWithBaselines(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: metadataRedactedBody, Desired: metadataRedactedBody + "\n\nRecorded by the authorized update.", Baseline: proof},
	}, map[string]string{store.LeadEditIssueBody: proof})
	// The claim-to-delivery window: rotate only the credential value after
	// the snapshot was captured, before the journaled plan is delivered.
	host.issue.Body = strings.Replace(metadataRawBody, "user:secret", "user:rotated", 1)
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataConflict) {
		t.Fatalf("credential-only drift before the claim must conflict: %v", err)
	}
	if host.issueBodyEdits != 0 || host.issueReads != 1 {
		t.Fatalf("drift conflict wrote or reread: writes=%d reads=%d", host.issueBodyEdits, host.issueReads)
	}
	cause := err.Error()
	if strings.ContainsAny(cause, "\r\n") || strings.Contains(cause, "user:rotated") || strings.Contains(cause, "user:secret") {
		t.Fatalf("drift diagnostic leaked credentials or newlines: %q", cause)
	}
}

// The private-context write screen is independent of any history read: a
// payload that does not quote the task's carried reply or steering context
// delivers normally, while an echoing payload is refused by the dedicated
// rejection tests above.
func TestLeadGitHubMetadataPrivacyScreenLetsOrdinaryPayloadDeliver(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "改成新的描述")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\nMaintainer note added by the authorized update."},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false); err != nil {
		t.Fatalf("healthy payload must deliver: %v", err)
	}
	if host.issueBodyEdits != 1 {
		t.Fatalf("healthy payload wrote %d times", host.issueBodyEdits)
	}
}

// Only an identity-valid read is an authoritative snapshot: the reply
// refresh publishes its proof (and records it for corroboration) solely
// when validateReviewIssue passes. An invalid read keeps the context display
// but publishes no proof, so no plan can bind to an unverified snapshot.
func TestLeadReplyContextPublishesProofOnlyForValidIdentity(t *testing.T) {
	engine, host, task, repo, _ := metadataFixture(t, "改成新的描述")
	ctx := t.Context()
	prompt, _ := engine.refreshLeadGitHubReplyContext(ctx, task.ID, repo)
	proof := latestLeadSnapshotProof(task.ID, store.LeadEditIssueBody)
	if proof == "" || !strings.Contains(prompt, proof) {
		t.Fatalf("valid identity read must publish its snapshot proof: %q", prompt)
	}
	clearLeadSnapshotProofs(task.ID)
	// The same read that fails the identity check publishes no issue
	// snapshot proof (the identity-valid PR title proof is unaffected).
	host.issue.IsPullRequest = true
	prompt, _ = engine.refreshLeadGitHubReplyContext(ctx, task.ID, repo)
	if strings.Contains(prompt, "snapshot proof for this issue_body text") {
		t.Fatalf("identity-invalid read published an issue snapshot proof: %q", prompt)
	}
	if latest := latestLeadSnapshotProof(task.ID, store.LeadEditIssueBody); latest != "" {
		t.Fatalf("identity-invalid read recorded an issue snapshot proof: %s", latest)
	}
}

// Exact-path recovery goes through the same baseline-to-target resolver as
// the fresh path: a proof-backed plan whose expected quoted the raw snapshot
// (no placeholders) and whose desired keeps the credential occurrences in
// place must recover after an uncertain write instead of failing a
// marker-based reconstruction.
func TestLeadGitHubMetadataExactPathRecoveryReplaysResolvedTarget(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "更新冒烟检查说明")
	ctx := t.Context()
	host.issue.Body = metadataRawBody
	proof := leadBaselineProof(repo.Repo, task.IssueNumber, store.LeadEditIssueBody, metadataRawBody)
	desired := metadataRawBody + "\n\nRecorded by the authorized update."
	persistEditsWithBaselines(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: metadataRawBody, Desired: desired, Baseline: proof},
	}, map[string]string{store.LeadEditIssueBody: proof})
	// The write is refused without applying and its read-back fails: the
	// result stays unproven and the journal retains the bound intent.
	host.issueBlocked = true
	host.issueReadFailureAt = 2
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false); err == nil || current.PendingEffect == "" {
		t.Fatalf("unproven exact-path write must retain the pending effect: err=%v effect=%q", err, current.PendingEffect)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("a blocked write applied %d times", host.issueBodyEdits)
	}
	var bound store.LeadGitHubEditRow
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody {
			bound = row
		}
	}
	if bound.Candidate == "" || bound.ResolvedTargetDigest != leadResolvedTargetDigest(leadDeliveryNormalize(desired)) {
		t.Fatalf("uncertain exact-path write lost its resolved-target digest: %+v", bound)
	}
	// Recovery reconstructs the target from the proven baseline through the
	// shared resolver and replays exactly once under the live explicit
	// recovery confirmation.
	host.issueBlocked = false
	host.issueReadFailureAt = 0
	confirm := (reconcile.Effect{Kind: reconcile.UpdateGitHubMetadata, Identity: head}).ConfirmAction()
	current, err = engine.Store.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
		current.ReconcileAction = confirm
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, true, false); err != nil {
		t.Fatalf("exact-path recovery: %v", err)
	}
	if host.issueBodyEdits != 1 || host.issue.Body != desired {
		t.Fatalf("exact-path recovery: writes=%d body=%q", host.issueBodyEdits, host.issue.Body)
	}
	if current.PendingEffect != "push:"+head {
		t.Fatalf("journal was not handed back: %q", current.PendingEffect)
	}
}

// A superseded reply that survives only in the resolved-attention history is
// still private: a payload quoting it must be refused with zero writes and a
// bounded cause that never echoes the quoted text.
func TestLeadGitHubMetadataScreenRefusesSupersededHistoryReply(t *testing.T) {
	superseded := "旧的私密回复不要写进正文"
	engine, host, task, repo, head := metadataFixtureWithHistory(t, "改成新的描述", []string{superseded})
	ctx := t.Context()
	persistEditsCitingLatest(t, engine.Store, task, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Expected: "old body", Desired: "old body\n\n" + superseded},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataAmbiguous) || !errors.Is(err, errLeadMetadataConflict) {
		t.Fatalf("superseded history reply must be refused: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("history reply quote wrote %d times", host.issueBodyEdits)
	}
	if cause := err.Error(); strings.Contains(cause, superseded) || strings.ContainsAny(cause, "\r\n") {
		t.Fatalf("rejection diagnostic echoed the private history: %q", cause)
	}
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody && row.State != "pending" {
			t.Fatalf("history quote changed the row state to %s", row.State)
		}
	}
}

// A retained Lead-mailbox human reply is private even after its attention
// (and the task's carried ReplyText) moved on.
func TestLeadGitHubMetadataScreenRefusesRetainedMailboxReply(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "改成新的描述")
	ctx := t.Context()
	retained := "邮箱里留过的话也保密"
	enqueueLeadMailboxReply(t, engine.Store, task, retained)
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\n" + retained},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataAmbiguous) || !errors.Is(err, errLeadMetadataConflict) {
		t.Fatalf("retained mailbox reply must be refused: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("mailbox reply quote wrote %d times", host.issueBodyEdits)
	}
	if cause := err.Error(); strings.Contains(cause, retained) || strings.ContainsAny(cause, "\r\n") {
		t.Fatalf("rejection diagnostic echoed the mailbox reply: %q", cause)
	}
}

// Multiline private text is screened line by line, and a quote reflowed
// across whitespace (a line break folded into spaces) still matches.
func TestLeadGitHubMetadataScreenRefusesMultilineQuotes(t *testing.T) {
	for name, payload := range map[string]string{
		"single line": "old body\n\n第二行也有凭据内容",
		"reflowed":    "old body\n\n第一行私密说明 第二行也有凭据内容 第三行收尾",
	} {
		t.Run(name, func(t *testing.T) {
			engine, host, task, repo, head := metadataFixture(t, "第一行私密说明\n第二行也有凭据内容\n第三行收尾")
			ctx := t.Context()
			persistEdits(t, engine.Store, task, &leadGitHubEdits{
				AttentionID: 1,
				IssueBody:   &githubTextEdit{Expected: "old body", Desired: payload},
			})
			current, err := engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
			if !errors.Is(err, errLeadMetadataAmbiguous) || !errors.Is(err, errLeadMetadataConflict) {
				t.Fatalf("multiline private quote must be refused: %v", err)
			}
			if host.issueBodyEdits != 0 {
				t.Fatalf("multiline quote wrote %d times", host.issueBodyEdits)
			}
			if cause := err.Error(); strings.Contains(cause, "凭据") || strings.Contains(cause, "私密") || strings.ContainsAny(cause, "\r\n") {
				t.Fatalf("rejection diagnostic echoed the private lines: %q", cause)
			}
		})
	}
}

// Short ordinary replies still match only at whole-token boundaries: an
// embedded run inside a longer word must not withhold an unrelated payload,
// while a genuine whole-token quote must be refused.
func TestLeadGitHubMetadataScreenShortWordBoundary(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "go")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\nThe golang toolchain cycles in the documented example."},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false); err != nil {
		t.Fatalf("embedded short word must not withhold the payload: %v", err)
	}
	if host.issueBodyEdits != 1 {
		t.Fatalf("embedded short word blocked the write: %d", host.issueBodyEdits)
	}

	engine, host, task, repo, head = metadataFixture(t, "go")
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\nPlease go ahead with the authorized update."},
	})
	current, err = engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if !errors.Is(err, errLeadMetadataAmbiguous) {
		t.Fatalf("whole-token short reply quote must be refused: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("whole-token short quote wrote %d times", host.issueBodyEdits)
	}
}

// When the reply history cannot be read the screen fails closed: the write
// defers with a bounded static diagnostic, the journal stays pending at the
// metadata effect, and nothing claims a confirmed quote.
func TestLeadGitHubMetadataScreenDefersWhenHistoryUnreadable(t *testing.T) {
	engine, host, task, repo, head := metadataFixture(t, "改成新的描述")
	ctx := t.Context()
	persistEdits(t, engine.Store, task, &leadGitHubEdits{
		AttentionID: 1,
		IssueBody:   &githubTextEdit{Expected: "old body", Desired: "old body\n\nMaintainer note added by the authorized update."},
	})
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("DROP TABLE attentions")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if err == nil || !strings.Contains(err.Error(), "could not be screened") {
		t.Fatalf("unreadable history must defer the write: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("deferred write applied %d times", host.issueBodyEdits)
	}
	// The journal stays pending and the task effect is untouched: the
	// ordinary push-phase delivery can retry the screen when the store is
	// healthy again.
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody && row.State != "pending" {
			t.Fatalf("deferred write changed the row state to %s", row.State)
		}
	}
	if current.PendingEffect != "" {
		t.Fatalf("deferred write moved the task effect: %q", current.PendingEffect)
	}
}

// History over the screening budget also defers the write: the probe reads
// one entry past the bound so a task sitting exactly at the bound stays
// deliverable.
func TestLeadGitHubMetadataScreenDefersWhenHistoryOverCap(t *testing.T) {
	prior := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		prior = append(prior, fmt.Sprintf("历史回复-%02d-不同内容", i))
	}
	engine, host, task, repo, head := metadataFixtureWithHistory(t, "改成新的描述", prior)
	ctx := t.Context()
	persistEditsCitingLatest(t, engine.Store, task, &leadGitHubEdits{
		IssueBody: &githubTextEdit{Expected: "old body", Desired: "old body\n\nMaintainer note added by the authorized update."},
	})
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = engine.deliverLeadGitHubEdits(ctx, &current, repo, head, false, false)
	if err == nil || !strings.Contains(err.Error(), "could not be screened") {
		t.Fatalf("over-budget history must defer the write: %v", err)
	}
	if host.issueBodyEdits != 0 {
		t.Fatalf("deferred write applied %d times", host.issueBodyEdits)
	}
	for _, row := range metadataBodyRows(t, engine.Store, task.ID) {
		if row.Field == store.LeadEditIssueBody && row.State != "pending" {
			t.Fatalf("deferred write changed the row state to %s", row.State)
		}
	}
	if current.PendingEffect != "" {
		t.Fatalf("deferred write moved the task effect: %q", current.PendingEffect)
	}
}
