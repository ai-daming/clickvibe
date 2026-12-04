package bridge

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// desiredReaction reads the durable desired emoji of a confirmed binding
// root (bot, root message), reporting whether a record row exists.
func desiredReaction(t *testing.T, st *store.Store, bot, root string) (string, bool) {
	t.Helper()
	var emoji string
	err := st.Change(context.Background(), func(tx *store.Tx) error {
		return tx.QueryRow(
			"SELECT desired_emoji FROM root_reactions WHERE bot=? AND root_message_id=?", bot, root,
		).Scan(&emoji)
	})
	if err != nil {
		return "", false
	}
	return emoji, true
}

// stagedReaction reads the staged desired emoji of an issue whose binding
// root is not confirmed yet, reporting whether a staging row exists.
func stagedReaction(t *testing.T, st *store.Store, issueKey string) (string, bool) {
	t.Helper()
	var emoji string
	err := st.Change(context.Background(), func(tx *store.Tx) error {
		return tx.QueryRow(
			"SELECT desired_emoji FROM root_reaction_staging WHERE issue_key=?", issueKey,
		).Scan(&emoji)
	})
	if err != nil {
		return "", false
	}
	return emoji, true
}

// rootReactionRecords counts the durable reaction records stored for an
// issue key (zero while the root is unconfirmed).
func rootReactionRecords(t *testing.T, st *store.Store, issueKey string) int {
	t.Helper()
	var n int
	if err := st.Change(context.Background(), func(tx *store.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM root_reactions WHERE issue_key=?", issueKey).Scan(&n)
	}); err != nil {
		t.Fatalf("count root reactions: %v", err)
	}
	return n
}

// waitForCursor waits until the node's persisted cursor reaches id.
func waitForCursor(t *testing.T, st *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	waitFor(t, st, func() bool {
		c, err := st.Cursor(ctx, testNode)
		return err == nil && c == id
	}, "cursor "+id)
}

// revTask mirrors testTask with an explicit revision so stale/protection
// sequences can order observations deterministically.
func revTask(rev int64, state string) daemonclient.Task {
	task := testTask(state)
	task.Revision = rev
	return task
}

// TestDesiredRootReactionMapping pins the exact state -> emoji matrix with
// the literal documented Feishu wire keys (deliberately not the production
// constants): in-flight states carry StatusInFlight, wait states
// (needs_input / ready_to_merge) OneSecond, reconcile ERROR, merged DONE;
// cancelled removes the bot's own reaction (empty desired) and unknown
// states leave the desired reaction alone.
func TestDesiredRootReactionMapping(t *testing.T) {
	cases := []struct {
		state string
		emoji string
		ok    bool
	}{
		{stateWaitingDeps, "StatusInFlight", true},
		{stateQueued, "StatusInFlight", true},
		{stateRunning, "StatusInFlight", true},
		{stateReviewing, "StatusInFlight", true},
		{stateMerging, "StatusInFlight", true},
		{stateNeedsInput, "OneSecond", true},
		{stateReadyMerge, "OneSecond", true},
		{stateReconcile, "ERROR", true},
		{stateMerged, "DONE", true},
		{stateCancelled, "", true},
		{"", "", false},
		{"on_hold", "", false},
		{"Running", "", false}, // wire values are matched case-sensitively
	}
	for _, tc := range cases {
		emoji, ok := desiredRootReaction(tc.state)
		if ok != tc.ok || emoji != tc.emoji {
			t.Fatalf("desiredRootReaction(%q) = (%q,%t), want (%q,%t)",
				tc.state, emoji, ok, tc.emoji, tc.ok)
		}
	}
}

// TestLiveTaskUpdatedTracksRootReaction drives the normal SSE paths against
// a bound topic with a confirmed root: the existing bound bootstrap entry
// already refreshes the desired reaction (even though nothing notifies) and
// live task.updated frames walk the full state matrix, while an unknown
// state leaves the desired reaction untouched.
func TestLiveTaskUpdatedTracksRootReaction(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	reaction := func(emoji string) bool {
		got, ok := desiredReaction(t, st, testBot, "omroot_7")
		return ok && got == emoji
	}

	// Existing bound snapshot: the queued bootstrap entry alone keeps the
	// reaction fresh while the notify matrix stays silent.
	queued := revTask(2, stateQueued)
	daemon.setTask(queued, nil)
	daemon.setSnapshot([]daemonclient.Task{queued}, "100")
	startRunNode(t, svc, daemon)
	waitForCursor(t, st, "100")
	waitFor(t, st, func() bool { return reaction(reactionInFlight) },
		"queued snapshot sets StatusInFlight")
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("queued snapshot must not notify (%v)", pendingKeys(t, st))
	}

	// Live task.updated: running starts the topic (compact) and keeps the
	// in-flight reaction.
	daemon.setTask(revTask(4, stateRunning), nil)
	if err := daemon.sendEvent("101", "task.updated", revTask(4, stateRunning)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":start")
		return ok
	}, "start notification")
	waitFor(t, st, func() bool { return reaction(reactionInFlight) }, "running reaction")
	// The cursor ack proves the frame was fully handled before the live
	// detail is mutated for the next frame.
	waitForCursor(t, st, "101")

	// needs_input switches to the wait emoji OneSecond.
	daemon.setTask(revTask(5, stateNeedsInput), testAttention("needs_input", 11, 2))
	if err := daemon.sendEvent("102", "task.updated", revTask(5, stateNeedsInput)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionWait) }, "needs_input sets OneSecond")
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":needs_input:11")
		return ok
	}, "needs_input notification")
	waitForCursor(t, st, "102")

	// An unknown state leaves the desired reaction alone.
	daemon.setTask(revTask(6, "transit"), nil)
	if err := daemon.sendEvent("103", "task.updated", revTask(6, "transit")); err != nil {
		t.Fatal(err)
	}
	// The cursor advance acknowledges the fully handled frame; the reaction
	// projection was already applied (or skipped) before it.
	waitForCursor(t, st, "103")
	if !reaction(reactionWait) {
		t.Fatalf("unknown state must leave the desired reaction alone")
	}

	// reconcile switches to ERROR, ready_to_merge back to OneSecond.
	daemon.setTask(revTask(7, stateReconcile), testAttention(kindReconcile, 21, 3))
	if err := daemon.sendEvent("104", "task.updated", revTask(7, stateReconcile)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionError) }, "reconcile sets ERROR")
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":reconcile_required:21")
		return ok
	}, "reconcile notification")
	// The reaction is recorded before the attention state reads the live
	// task detail: only the cursor ack proves the reconcile GET already ran
	// with a matching detail, so the live state may move on only now.
	waitForCursor(t, st, "104")
	ready := revTask(8, stateReadyMerge)
	daemon.setTask(ready, testAttention("ready_to_merge", 12, 4))
	if err := daemon.sendEvent("105", "task.updated", ready); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionWait) }, "ready_to_merge sets OneSecond")
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":ready_to_merge:12")
		return ok
	}, "ready_to_merge notification")
	// Same ordering rule: the cursor acks the ready_to_merge attention
	// handling before the live detail advances to merged, which the stale
	// attention-state guard must never observe mid-frame.
	waitForCursor(t, st, "105")

	// merged lands DONE...
	daemon.setTask(revTask(9, stateMerged), nil)
	if err := daemon.sendEvent("106", "task.updated", revTask(9, stateMerged)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionDone) }, "merged sets DONE")
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":merged")
		return ok
	}, "merged notification")
	waitForCursor(t, st, "106")

	// ...and cancelled empties the desired reaction (remove our own), while
	// the record row itself stays for reconciliation bookkeeping.
	daemon.setTask(revTask(10, stateCancelled), nil)
	if err := daemon.sendEvent("107", "task.updated", revTask(10, stateCancelled)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction("") }, "cancelled clears the desired reaction")
	// Ack the final frame before counting, so every handler (including the
	// cancelled baseline record) has fully completed.
	waitForCursor(t, st, "107")

	// The reaction updates never duplicated the notification matrix.
	if got, want := countKeys(t, st, "notify:"), 5; got != want {
		t.Fatalf("notify items = %d, want %d (%v)", got, want, pendingKeys(t, st))
	}
}

// TestResyncSnapshotReassertsReaction: a daemon-requested resync pulls a
// fresh snapshot; a silent waiting_deps entry (no notification due) still
// re-asserts the in-flight reaction through the normal snapshot path.
func TestResyncSnapshotReassertsReaction(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	queued := revTask(2, stateQueued)
	daemon.setTask(queued, nil)
	daemon.setSnapshot([]daemonclient.Task{queued}, "100")
	startRunNode(t, svc, daemon)
	waitForCursor(t, st, "100")
	waitFor(t, st, func() bool {
		got, ok := desiredReaction(t, st, testBot, "omroot_7")
		return ok && got == reactionInFlight
	}, "bootstrap snapshot sets StatusInFlight")

	// Resync: the fresh snapshot carries a waiting_deps entry that owes no
	// notification, yet must keep the reaction desired state fresh.
	waiting := revTask(3, stateWaitingDeps)
	daemon.setTask(waiting, nil)
	daemon.setSnapshot([]daemonclient.Task{waiting}, "160")
	if err := daemon.sendFrame("event: resync\ndata: {\"reason\":\"cursor_outside_window\"}\n\n"); err != nil {
		t.Fatal(err)
	}
	waitForCursor(t, st, "160")
	binding, err := st.BindingByIssue(context.Background(), testIssue)
	if err != nil {
		t.Fatal(err)
	}
	if binding.LastNotifiedState != stateWaitingDeps {
		t.Fatalf("resync snapshot not processed: last notified %q", binding.LastNotifiedState)
	}
	got, ok := desiredReaction(t, st, testBot, "omroot_7")
	if !ok || got != reactionInFlight {
		t.Fatalf("resync lost the in-flight reaction: got (%q,%t)", got, ok)
	}
	if count := countKeys(t, st, "notify:"); count != 0 {
		t.Fatalf("resync must not replay notifications (%v)", pendingKeys(t, st))
	}
}

// TestQuietRouteStillTracksReaction: the desired reaction is recorded
// independently of the text/progress baselines — a quiet route suppresses
// the start ping entirely, and a same-state replay (already-notified
// baseline) still refreshes the reaction without enqueueing anything.
func TestQuietRouteStillTracksReaction(t *testing.T) {
	svc, st := newTestService(t, testRoute("quiet"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	running := revTask(3, stateRunning)
	daemon.setTask(running, nil)
	daemon.setSnapshot([]daemonclient.Task{running}, "10")
	startRunNode(t, svc, daemon)
	waitForCursor(t, st, "10")
	waitFor(t, st, func() bool {
		got, ok := desiredReaction(t, st, testBot, "omroot_7")
		return ok && got == reactionInFlight
	}, "quiet running snapshot sets StatusInFlight")
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("quiet must suppress the start ping (%v)", pendingKeys(t, st))
	}
	if got := countKeys(t, st, "execution-card:"); got != 0 {
		t.Fatalf("quiet must not build execution cards (%v)", pendingKeys(t, st))
	}

	// Same-state replay: baseline already running, nothing notifies, but the
	// desired reaction is still refreshed (store no-op write).
	if err := daemon.sendEvent("11", "task.updated", running); err != nil {
		t.Fatal(err)
	}
	waitForCursor(t, st, "11")
	got, ok := desiredReaction(t, st, testBot, "omroot_7")
	if !ok || got != reactionInFlight {
		t.Fatalf("same-state replay lost the reaction: got (%q,%t)", got, ok)
	}
	if count := countKeys(t, st, "notify:"); count != 0 {
		t.Fatalf("same-state replay must stay silent (%v)", pendingKeys(t, st))
	}
}

// TestUnconfirmedExternalRootStagesReaction: a just-reserved external topic
// has no confirmed root yet (empty root message id), so the desired reaction
// is staged by issue key until the root outbox item confirms it; no
// root_reactions record may exist before that.
func TestUnconfirmedExternalRootStagesReaction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		emoji string
	}{
		{"needs_input stages OneSecond", stateNeedsInput, reactionWait},
		{"merged stages DONE", stateMerged, reactionDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t, externalRoute())
			daemon := newMockDaemon()
			ext := daemonclient.Task{
				ID: "t_ext", IssueKey: "ai-daming/clickvibe#9", Repo: "ai-daming/clickvibe",
				Title: "外部任务", State: tc.state, IssueNumber: 9, Revision: 5,
				PRURL: "https://github.com/ai-daming/clickvibe/pull/4",
			}
			var attention *daemonclient.Attention
			if tc.state == stateNeedsInput {
				attention = extAttention("needs_input", 31, 3)
			}
			daemon.setTask(ext, attention)
			// A detached external task reaches the reservation path through a
			// live task.updated frame (snapshot history never opens topics for
			// merged entries and needs the attention to justify one).
			startRunNode(t, svc, daemon)
			if err := daemon.sendEvent("2", "task.updated", ext); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			// The reservation and the staged reaction commit as two independent
			// transactions, so the staging row (not binding visibility) is the
			// sync point for every assertion below.
			waitFor(t, st, func() bool {
				staged, ok := stagedReaction(t, st, "ai-daming/clickvibe#9")
				return ok && staged == tc.emoji
			}, "staged reaction")
			binding, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9")
			if err != nil {
				t.Fatalf("external binding: %v", err)
			}
			if binding.RootMessageID != "" {
				t.Fatalf("freshly reserved external root must be unconfirmed, got %q", binding.RootMessageID)
			}
			staged, ok := stagedReaction(t, st, "ai-daming/clickvibe#9")
			if !ok || staged != tc.emoji {
				t.Fatalf("staged reaction = (%q,%t), want (%q,true)", staged, ok, tc.emoji)
			}
			if n := rootReactionRecords(t, st, "ai-daming/clickvibe#9"); n != 0 {
				t.Fatalf("unconfirmed root must not create reaction records (%d)", n)
			}
		})
	}
}

// TestStaleObservationsCannotRevertReaction: a stale task.updated frame
// (revision strictly older than the applied one) and a stale attention.changed
// frame (attention id superseded on the live task) must both leave the fresh
// desired reaction untouched; the next fresh observation still updates it.
func TestStaleObservationsCannotRevertReaction(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	reaction := func(emoji string) bool {
		got, ok := desiredReaction(t, st, testBot, "omroot_7")
		return ok && got == emoji
	}
	daemon.setTask(revTask(5, stateRunning), nil)
	daemon.setSnapshot(nil, "1")
	startRunNode(t, svc, daemon)
	waitForCursor(t, st, "1")

	// Fresh running observation: StatusInFlight.
	if err := daemon.sendEvent("2", "task.updated", revTask(5, stateRunning)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionInFlight) }, "running sets StatusInFlight")

	// Stale task.updated (revision 4 < 5) claims needs_input: rejected by
	// the revision guard before any reaction write.
	if err := daemon.sendEvent("3", "task.updated", revTask(4, stateNeedsInput)); err != nil {
		t.Fatal(err)
	}
	waitForCursor(t, st, "3")
	if !reaction(reactionInFlight) {
		t.Fatalf("stale revision must not revert the desired reaction")
	}
	if got := countKeys(t, st, "notify:"+testIssue+":needs_input"); got != 0 {
		t.Fatalf("stale revision must not notify (%v)", pendingKeys(t, st))
	}

	// Stale attention.changed: the live detail carries a *different* current
	// attention, so the dispatch is skipped before the reaction seam.
	daemon.setTask(revTask(6, stateNeedsInput), testAttention("needs_input", 30, 4))
	if err := daemon.sendEvent("4", "attention.changed", testAttention("needs_input", 9, 2)); err != nil {
		t.Fatal(err)
	}
	waitForCursor(t, st, "4")
	if !reaction(reactionInFlight) {
		t.Fatalf("stale attention dispatch must not revert the desired reaction")
	}

	// The genuinely fresh needs_input observation does update to OneSecond.
	if err := daemon.sendEvent("5", "task.updated", revTask(6, stateNeedsInput)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionWait) }, "fresh needs_input sets OneSecond")
}

// TestAttentionAheadOfTaskUpdatedDoesNotAdvanceReaction: an attention.changed
// dispatch whose live detail (revision 8) is ahead of the stream cursor must
// notify normally but must NOT advance the reaction projection; the older
// queued task.updated frame (revision 6) then cannot overwrite a fresher
// reaction, and the genuinely fresh task.updated frame (revision 8) moves it.
func TestAttentionAheadOfTaskUpdatedDoesNotAdvanceReaction(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	reaction := func(emoji string) bool {
		got, ok := desiredReaction(t, st, testBot, "omroot_7")
		return ok && got == emoji
	}
	daemon.setTask(revTask(5, stateRunning), nil)
	daemon.setSnapshot(nil, "1")
	startRunNode(t, svc, daemon)
	waitForCursor(t, st, "1")

	// Fresh running observation: StatusInFlight, revision guard at 5.
	if err := daemon.sendEvent("2", "task.updated", revTask(5, stateRunning)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionInFlight) }, "running sets StatusInFlight")

	// The live daemon already moved to needs_input revision 8 with a current
	// attention; the attention.changed dispatch notifies but must not touch
	// the reaction projection.
	daemon.setTask(revTask(8, stateNeedsInput), testAttention("needs_input", 30, 4))
	if err := daemon.sendEvent("3", "attention.changed", testAttention("needs_input", 30, 4)); err != nil {
		t.Fatal(err)
	}
	waitForCursor(t, st, "3")
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":needs_input:30")
		return ok
	}, "current attention still notifies")
	if !reaction(reactionInFlight) {
		t.Fatalf("attention-only dispatch must not advance the reaction projection")
	}

	// The older queued task.updated (revision 6, still running) is newer than
	// the revision guard, so it is applied — and cannot overwrite a fresher
	// reaction because attention dispatch never wrote one.
	daemon.setTask(revTask(6, stateRunning), nil)
	if err := daemon.sendEvent("4", "task.updated", revTask(6, stateRunning)); err != nil {
		t.Fatal(err)
	}
	waitForCursor(t, st, "4")
	if !reaction(reactionInFlight) {
		t.Fatalf("older queued task.updated must not produce a divergent reaction")
	}

	// The genuinely fresh needs_input frame (revision 8) moves the reaction.
	daemon.setTask(revTask(8, stateNeedsInput), testAttention("needs_input", 30, 4))
	if err := daemon.sendEvent("5", "task.updated", revTask(8, stateNeedsInput)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return reaction(reactionWait) }, "fresh task.updated sets OneSecond")
}

// TestReactionStoreFailureContinuesNotificationFlow: a failing local
// reaction write on the normal authoritative bridge path is logged as a
// bounded single-line warning and never blocks the SSE flow — the frame is
// acknowledged (cursor advances) and the notification is still enqueued,
// leaving no claimable reaction garbage behind.
func TestReactionStoreFailureContinuesNotificationFlow(t *testing.T) {
	var logs bytes.Buffer
	svc, st := newTestService(t, testRoute("compact"))
	svc.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	// Force a deterministic store-side failure on the reaction write while
	// the binding stays valid: a trigger aborts every root_reactions INSERT
	// with a diagnostic embedding representative synthetic secrets (a token
	// and a URL/path), newlines and oversized padding. None of that raw
	// content — not even in bounded truncated form — may reach the warning
	// log, which must carry a typed SQLite cause instead.
	triggerMessage := "reaction write blocked token=sk-synthetic-000000 " +
		"path=file:///tmp/private/clickvibe.db\n" +
		strings.Repeat("oversized row padding ", 60) + "\nsecond trigger line"
	if err := st.Change(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER fail_root_reaction BEFORE INSERT ON root_reactions" +
			" BEGIN SELECT RAISE(ABORT, '" + triggerMessage + "'); END")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(revTask(3, stateRunning), nil)
	daemon.setSnapshot(nil, "1")
	startRunNode(t, svc, daemon)
	waitForCursor(t, st, "1")

	if err := daemon.sendEvent("2", "task.updated", revTask(3, stateRunning)); err != nil {
		t.Fatal(err)
	}
	// The cursor advance proves the handler completed despite the reaction
	// failure — the event is not stuck in a replay loop.
	waitForCursor(t, st, "2")
	waitFor(t, st, func() bool {
		_, ok := notificationItem(t, st, "notify:"+testIssue+":start")
		return ok
	}, "start notification still enqueued after reaction failure")

	if !strings.Contains(logs.String(), "root reaction desired update failed") {
		t.Fatalf("bounded warning not logged: %q", logs.String())
	}
	// The typed SQLite category (RAISE(ABORT) surfaces as a constraint
	// violation) keeps the warning diagnosable without echoing any of the
	// raw trigger content.
	if !strings.Contains(logs.String(), "constraint violation") {
		t.Fatalf("warning must keep a useful typed cause: %q", logs.String())
	}
	for _, leak := range []string{
		"reaction write blocked", // raw trigger text
		"sk-synthetic-000000",    // synthetic token
		"file:///tmp/private",    // synthetic URL/path
		"oversized row padding",  // oversized padding
		"second trigger line",    // truncated-away trigger line
	} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("warning log leaks raw trigger content %q: %q", leak, logs.String())
		}
	}
	if strings.Count(logs.String(), "\n") != 1 {
		t.Fatalf("warning must stay a single bounded line: %q", logs.String())
	}
	if len(logs.String()) > 512 {
		t.Fatalf("warning must stay length-bounded, got %d bytes: %q", len(logs.String()), logs.String())
	}
	if n := rootReactionRecords(t, st, testIssue); n != 0 {
		t.Fatalf("failed update must not create reaction records (%d)", n)
	}
	if _, err := st.ClaimRootReaction(context.Background()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed update must leave nothing claimable, got err=%v", err)
	}
}

// TestDeferredRetryTracksReaction: a task parked behind a pending promotion
// is reconciled by the deferred retry through the same bound path — the
// reaction desired state is applied and the marker cleared.
func TestDeferredRetryTracksReaction(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	// Placeholder binding (task link empty) with a confirmed root, plus a
	// deferred marker: exactly what the promotion-pending path leaves behind.
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.MarkDeferredTask(context.Background(), testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(revTask(2, stateNeedsInput), testAttention("needs_input", 11, 2))
	client := daemon.client()
	svc.Owners[strings.ToLower(testRepo)] = client
	nst := &nodeState{
		client:    client,
		taskIndex: make(map[string]taskRef),
		progress:  make(map[string]*progressWindow),
		revs:      make(map[string]int64),
	}
	if err := svc.retryDeferredTasks(context.Background(), nst); err != nil {
		t.Fatalf("retryDeferredTasks: %v", err)
	}
	got, ok := desiredReaction(t, st, testBot, "omroot_7")
	if !ok || got != reactionWait {
		t.Fatalf("deferred retry reaction = (%q,%t), want (%q,true)", got, ok, reactionWait)
	}
	remaining, err := st.DeferredTasks(context.Background(), testNode)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("deferred marker not cleared: %v", remaining)
	}
	if _, ok := notificationItem(t, st, "notify:"+testIssue+":needs_input:11"); !ok {
		t.Fatalf("deferred retry must notify through the normal path (%v)", pendingKeys(t, st))
	}
}
