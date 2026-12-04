package audit

// Tests for the historical half of the outbound privacy envelope: replies
// that hitl.Apply overwrote on the task row stay durable in resolved
// attentions.response_text, and a prior review report can quote them back
// into the next reviewer transcript. The envelope must therefore redact the
// resolved-reply history at every task-bound outlet — review render (through
// the actual dispatcher/SQLite/POST, headline and details), reconcile notes,
// HITL substitute prompts (covered in internal/hitl), and failure warnings —
// while unavailable or excessive history fails closed to the withheld
// constant and static safe metadata survives. No raw reply may reach the
// durable audit_pending queue, and tasks without history keep the legacy
// behavior unchanged.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	historyPRHead   = "abcdef0123456789abcdef0123456789abcdef01"
	historyPriorOne = "earlier private instruction from the human reply thread"
	historyPriorTwo = "second line of the replaced conversation note"
	historyLatest   = "latest answer replaced the earlier note entirely"
)

// resolveReply replays one needs_input cycle the way hitl.Apply does: the
// reply is resolved into the open attention's response_text and written to
// the task row in one transaction. Calling it again overwrites task.ReplyText
// with the newer reply — the older text survives only in response_text.
func resolveReply(t *testing.T, db *store.Store, ctx context.Context, taskID, reply string) store.Task {
	t.Helper()
	if err := db.SetAttention(ctx, taskID, store.Reviewing, store.NeedsInput, "needs_input",
		"What should change?"); err != nil {
		t.Fatalf("open needs_input attention: %v", err)
	}
	var updated store.Task
	err := db.Change(ctx, func(tx *store.Tx) error {
		attention, err := tx.OpenAttention(taskID)
		if err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, "control_api", reply); err != nil {
			return err
		}
		current, err := tx.Task(taskID)
		if err != nil {
			return err
		}
		current.ReplyText = reply
		current.State = store.Reviewing // a later needs_input cycle overwrites this reply
		updated = current
		return tx.SaveTask(&current)
	})
	if err != nil {
		t.Fatalf("resolve needs_input reply: %v", err)
	}
	return updated
}

// seedResolvedReply records one resolved response without touching the task
// row, for history-volume drills.
func seedResolvedReply(t *testing.T, db *store.Store, ctx context.Context, taskID, reply string) {
	t.Helper()
	err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(taskID)
		if err != nil {
			return err
		}
		if err := tx.NewAttention(current, "needs_input", "history drill prompt"); err != nil {
			return err
		}
		attention, err := tx.OpenAttention(taskID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "github_comment", reply)
	})
	if err != nil {
		t.Fatalf("seed resolved reply: %v", err)
	}
}

// waitForPosts polls a recording host until n completed bodies arrived, so
// asynchronous dispatcher delivery can be asserted without sleeping on the
// happy path.
func waitForPosts(t *testing.T, host *recordingGitHub, n int, what string) []string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if host.posts() == n {
			return host.bodies // the writes are done: safe to read like the other fixtures
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s: posts=%d", what, host.posts())
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// historyTask seeds one prior needs_input reply (two lines) and a newer reply
// that overwrote it on the task row, returning the fresh task snapshot.
func historyTask(t *testing.T, db *store.Store, ctx context.Context, task store.Task) store.Task {
	t.Helper()
	task = resolveReply(t, db, ctx, task.ID, historyPriorOne+"\n"+historyPriorTwo)
	task = resolveReply(t, db, ctx, task.ID, historyLatest)
	if task.ReplyText != historyLatest {
		t.Fatalf("fixture precondition: task reply = %q, want the overwriting reply", task.ReplyText)
	}
	return task
}

// TestDispatcherReviewRedactsPriorResolvedReplyThroughSQLitePost is the
// historical-scope gap end to end: the reviewer transcript carries a prior
// report that quoted an earlier needs_input reply — a reply the task row no
// longer holds because a later reply overwrote it. The verdict quotes that
// reply in the headline and in the details evidence; the milestone flows
// through the actual dispatcher (durable SQLite row, claim, one POST) and
// neither the posted comment nor the pending row persisted in audit_pending
// may carry it, while the static safe metadata survives.
func TestDispatcherReviewRedactsPriorResolvedReplyThroughSQLitePost(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	task = historyTask(t, db, ctx, task)

	verdict := &review.Verdict{
		Decision:      review.ChangesRequired,
		DecisionBrief: "Prior report quoted: " + historyPriorOne + " as a blocker.",
		Summary:       "Latest transcript repeated: " + historyLatest + "; the rest is sound.",
		Findings:      []string{"evidence quote: " + historyPriorTwo},
	}
	verdict.StructuredFindings = append(verdict.StructuredFindings,
		structuredFinding("CRITICAL", "blocks merge: "+historyPriorOne, true))

	repo := testRepoConfig(false)
	pr := testPR(7, historyPRHead)
	gated := newGatedHost()
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: gated}, 0)
	t.Cleanup(gated.openTheGate)
	t.Cleanup(func() { _ = d.Close() })

	d.Review(ctx, repo, task, 2, 77, pr, verdict)
	waitForDispatchSignal(t, gated.entered, "the review POST entering GitHub")
	// The claim that precedes the held POST retired the pending row: the
	// posted body is byte-for-byte what audit_pending stored, so the
	// equality assertion below covers the durable queue too.
	if pending, err := db.PendingAuditDeliveries(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending rows after the claim = %d (err=%v), want only the retired row", len(pending), err)
	}
	gated.openTheGate()
	posts := waitForDispatchPosts(t, gated, 1, "the review milestone")
	body := posts[0]

	// The posted body must equal the sanitized render exactly: nothing raw
	// was persisted to audit_pending on the way to this POST.
	pub := &Publisher{Store: db}
	wantBody, wantKey := renderReview(repo, task, 2, 77, pr, verdict, pub.taskEnvelope(ctx, task))
	if want := pub.finalBody(task, kindReview, wantKey, wantBody); body != want {
		t.Fatalf("posted body diverged from the sanitized render (raw content was persisted):\n%s", body)
	}
	for _, want := range []string{
		"Decision: REQUEST_CHANGES (round 2)",
		"PR: https://github.com/example/project/pull/7",
		"Reviewed HEAD: " + historyPRHead,
		"Reviewer run: 77",
		"Prior report quoted: [REDACTED] as a blocker.", // headline
		"- [blocking] blocks merge: [REDACTED]",         // structured evidence
		"evidence quote: [REDACTED]",                    // text evidence fold
		"<details>",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("review body missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{
		historyPriorOne, historyPriorTwo, "earlier private", "replaced conversation",
		historyLatest, "latest answer",
	} {
		if strings.Contains(body, banned) {
			t.Fatalf("review body leaked historical private text %q:\n%s", banned, body)
		}
	}
}

// TestReconcileAuditRedactsPriorResolvedReply covers the sibling reconcile
// outlet: the pause cause quotes a prior resolved reply (as persisted causes
// do after a failed merge), and the published audit note must redact it
// through the same historical envelope.
func TestReconcileAuditRedactsPriorResolvedReply(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	task = historyTask(t, db, ctx, task)
	paused := openReconcileAttention(t, db, ctx, task,
		"Merge delivery failed while the human had said "+historyPriorTwo+" earlier")

	host := &recordingGitHub{}
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: host}, 0)
	t.Cleanup(func() { _ = d.Close() })
	d.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "merge",
		errors.New("Merge delivery failed while the human had said "+historyPriorTwo+" earlier"))
	posts := waitForPosts(t, host, 1, "the reconcile milestone")
	body := posts[0]

	if kind, _ := markerKind(body); kind != "reconcile" {
		t.Fatalf("milestone kind = %q, want reconcile", kind)
	}
	for _, want := range []string{
		"Phase: merge delivery",
		"Cause: Merge delivery failed while the human had said [REDACTED] earlier",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("reconcile body missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{historyPriorOne, historyPriorTwo, "replaced conversation", "/resume"} {
		if strings.Contains(body, banned) {
			t.Fatalf("reconcile body leaked %q:\n%s", banned, body)
		}
	}
}

// TestReviewPostFailureWarningRedactsPriorResolvedReply covers the task-bound
// failure warning on the synchronous path: a GitHub POST error echoing a
// prior resolved reply must be redacted by the historical envelope, from a
// single attempt.
func TestReviewPostFailureWarningRedactsPriorResolvedReply(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	task = historyTask(t, db, ctx, task)
	host := &recordingGitHub{err: fmt.Errorf("gh: post rejected; remote echoed %q back", historyPriorTwo)}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: host}
	hookLogger(p)

	p.Review(ctx, testRepoConfig(false), task, 1, 81, testPR(7, historyPRHead),
		&review.Verdict{Decision: review.Wait})
	if host.tries() != 1 || host.posts() != 0 {
		t.Fatalf("tries = %d, posts = %d, want exactly one failed attempt", host.tries(), host.posts())
	}
	lines := warnings()
	if len(lines) != 1 || !strings.Contains(lines[0], "post failed, claim kept") {
		t.Fatalf("failure warnings = %q", lines)
	}
	if strings.Contains(lines[0], historyPriorTwo) || strings.Contains(lines[0], "replaced conversation") {
		t.Fatalf("failure warning leaked a prior resolved reply: %q", lines[0])
	}
	if !strings.Contains(lines[0], "[REDACTED]") {
		t.Fatalf("failure warning lost the redaction marker: %q", lines[0])
	}
}

// TestDeliverPendingWarningRedactsPriorResolvedReply covers the durable
// delivery path: the privacy envelope snapshotted before the claim includes
// the resolved-reply history, so a failed POST warning quoting historical
// text stays redacted and the claim is kept for the once-only contract.
func TestDeliverPendingWarningRedactsPriorResolvedReply(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	task = historyTask(t, db, ctx, task)
	const key = "review/run=44"
	_, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: task.Repo, IssueNumber: task.IssueNumber, Kind: kindReview,
		MarkerKey: key, Body: "sanitized body"})
	if err != nil || !inserted {
		t.Fatalf("seed: inserted=%v err=%v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("seed scan: %d rows, %v", len(pending), err)
	}
	host := &recordingGitHub{err: fmt.Errorf("gh: post failed on issue 6; remote echoed %q", historyPriorTwo)}
	publisher := &Publisher{Store: db, GitHub: host}
	warnings, setWarnings := captureWarnings(t)
	setWarnings(publisher)

	if err := publisher.DeliverPending(ctx, pending[0]); err != nil {
		t.Fatalf("post failure must not surface as an error: %v", err)
	}
	logged := warnings()
	if len(logged) != 1 || !strings.Contains(logged[0], "post failed, claim kept") {
		t.Fatalf("durable failure warnings = %q", logged)
	}
	if strings.Contains(logged[0], historyPriorTwo) || strings.Contains(logged[0], "replaced conversation") {
		t.Fatalf("durable failure warning leaked a prior resolved reply: %q", logged[0])
	}
	if !strings.Contains(logged[0], "[REDACTED]") {
		t.Fatalf("durable failure warning lost the redaction marker: %q", logged[0])
	}
	if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || !claimed {
		t.Fatalf("the uncertain outcome must keep the claim: claimed=%v err=%v", claimed, err)
	}
	if host.tries() != 1 {
		t.Fatalf("post attempts = %d, want the single failed attempt", host.tries())
	}
}

// TestExcessiveHistoryFailsClosedButKeepsStaticMetadata pins the excess
// bound: more resolved replies than the bounded read loads cannot be proven
// covered, so every dynamic field fails closed to the withheld constant while
// the allowlisted static metadata still reaches the issue — and the milestone
// still posts exactly once.
func TestExcessiveHistoryFailsClosedButKeepsStaticMetadata(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	for i := 0; i <= maxHistoryReplies; i++ { // one past the bounded read
		seedResolvedReply(t, db, ctx, task.ID,
			fmt.Sprintf("historical private reply number %d for the leak drill", i))
	}
	verdict := &review.Verdict{
		Decision:      review.ChangesRequired,
		DecisionBrief: "Report quoted historical private reply number 1 for the leak drill again.",
		Findings:      []string{"context quote: historical private reply number 2 for the leak drill"},
	}
	repo := testRepoConfig(false)
	pr := testPR(7, historyPRHead)
	gated := newGatedHost()
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: gated}, 0)
	t.Cleanup(gated.openTheGate)
	t.Cleanup(func() { _ = d.Close() })

	d.Review(ctx, repo, task, 3, 78, pr, verdict)
	waitForDispatchSignal(t, gated.entered, "the review POST entering GitHub")
	gated.openTheGate()
	posts := waitForDispatchPosts(t, gated, 1, "the excessive-history review milestone")
	body := posts[0]

	for _, want := range []string{
		"Decision: REQUEST_CHANGES (round 3)",
		"PR: https://github.com/example/project/pull/7",
		"Reviewed HEAD: " + historyPRHead,
		"Reviewer run: 78",
		withheldText,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("excessive-history body missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{"historical private reply", "leak drill"} {
		if strings.Contains(body, banned) {
			t.Fatalf("excessive-history body leaked %q:\n%s", banned, body)
		}
	}
}

// TestUnavailableHistoryFailsClosedWhileStaticMetadataSurvives covers the
// unavailable-history edge: when the local history read fails (a store
// hiccup or a torn-down handle), the envelope fails closed — dynamic text
// renders as the withheld constant — while the static metadata still renders.
func TestUnavailableHistoryFailsClosedWhileStaticMetadataSurvives(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	task = resolveReply(t, db, ctx, task.ID, "private note the store can no longer prove covered")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if env := historyEnvelope(ctx, nil, task.ID, "live reply text", nil); env.coversAll() {
		t.Fatal("a nil store cannot prove history coverage: envelope must fail closed")
	}
	env := (&Publisher{Store: db}).taskEnvelope(ctx, task)
	if env.coversAll() {
		t.Fatal("unavailable history must mark the envelope uncovered")
	}
	verdict := &review.Verdict{Decision: review.ChangesRequired,
		DecisionBrief: "Report quoted: private note the store can no longer prove covered."}
	body, _ := renderReview(testRepoConfig(false), task, 1, 79, testPR(7, historyPRHead), verdict, env)
	for _, want := range []string{
		"Decision: REQUEST_CHANGES (round 1)",
		"PR: https://github.com/example/project/pull/7",
		"Reviewer run: 79",
		withheldText,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("unavailable-history body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "private note") {
		t.Fatalf("unavailable-history body leaked private text:\n%s", body)
	}
}

// TestResolvedRepliesOrderAndBounds pins the store read the envelope relies
// on: newest first, bounded by the limit, and limited to resolved non-empty
// responses — open attention prompts and empty responses never enter the
// history.
func TestResolvedRepliesOrderAndBounds(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	const (
		first  = "first reply text that history must retain"
		second = "second reply text that history must retain"
		third  = "third reply text that history must retain"
	)
	task = resolveReply(t, db, ctx, task.ID, first)
	task = resolveReply(t, db, ctx, task.ID, second)
	seedResolvedReply(t, db, ctx, task.ID, third)
	// An open attention (never resolved) and an empty response stay out.
	if err := db.SetAttention(ctx, task.ID, store.Reviewing, store.NeedsInput, "needs_input",
		"empty drill"); err != nil {
		t.Fatal(err)
	}
	err := db.Change(ctx, func(tx *store.Tx) error {
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		if err := tx.ResolveAttention(attention, "control_api", ""); err != nil {
			return err
		}
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State = store.Reviewing
		return tx.SaveTask(&current)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetAttention(ctx, task.ID, store.Reviewing, store.NeedsInput, "needs_input",
		"unanswered prompt"); err != nil {
		t.Fatal(err)
	}

	replies, err := db.ResolvedReplies(ctx, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 3 || replies[0] != third || replies[1] != second || replies[2] != first {
		t.Fatalf("resolved replies = %q, want the three replies newest first", replies)
	}
	if replies, err = db.ResolvedReplies(ctx, task.ID, 2); err != nil || len(replies) != 2 || replies[0] != third {
		t.Fatalf("bounded read = %q (err=%v), want the two newest replies", replies, err)
	}
	if replies, err = db.ResolvedReplies(ctx, task.ID, 0); err != nil || replies != nil {
		t.Fatalf("non-positive limit = %q (err=%v), want no rows and no error", replies, err)
	}
}

// TestLegacyTaskWithoutHistoryKeepsCurrentEnvelopeBehavior pins the other
// side of the scope fix: a task with no resolved attention history keeps the
// exact legacy behavior — the current reply and steering redact, ordinary
// findings stay readable, and nothing fails closed.
func TestLegacyTaskWithoutHistoryKeepsCurrentEnvelopeBehavior(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "current private reply that must stay redacted now"
		task.Steering = []string{"current steering entry kept out of GitHub too"}
		return nil
	})
	verdict := &review.Verdict{
		Decision: review.Wait,
		Summary:  "Notes current private reply that must stay redacted now and current steering entry kept out of GitHub too.",
		Findings: []string{"normal repo-relative finding: apps/daemon/internal/audit/text.go needs a follow-up"},
	}
	repo := testRepoConfig(false)
	pr := testPR(7, historyPRHead)
	host := &recordingGitHub{}
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: host}, 0)
	t.Cleanup(func() { _ = d.Close() })

	d.Review(ctx, repo, task, 1, 80, pr, verdict)
	posts := waitForPosts(t, host, 1, "the legacy review milestone")
	body := posts[0]

	if strings.Contains(body, withheldText) {
		t.Fatalf("a legacy task without history must not fail closed:\n%s", body)
	}
	for _, banned := range []string{"current private reply", "current steering entry"} {
		if strings.Contains(body, banned) {
			t.Fatalf("legacy body leaked private text %q:\n%s", banned, body)
		}
	}
	for _, want := range []string{
		"Decision: WAIT (round 1)",
		"normal repo-relative finding",
		"apps/daemon/internal/audit/text.go",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("legacy body missing %q:\n%s", want, body)
		}
	}
}
