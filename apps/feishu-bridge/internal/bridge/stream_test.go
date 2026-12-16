package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestExecutionReplyQueuePersistsAcrossNodeRestart(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	seedBinding(t, st, testIssue, testRequester, stateReadyMerge)
	if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	client := newMockDaemon().roundTripperClient()
	svc.Owners[testRepo] = client
	newNode := func() *nodeState {
		return &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
	}
	node := newNode()
	queued := testTask(stateQueued)
	queued.Revision = 10
	queued.UpdatedAt = time.Date(2026, 12, 7, 6, 32, 37, 0, time.UTC)
	echo := daemonclient.TaskUpdated{Task: queued, HumanReply: &daemonclient.HumanReply{
		Source: "github_comment", Summary: "仅修复导出入口",
	}}
	send := func(id, kind string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.handleEvent(t.Context(), node, daemonclient.Event{ID: id, Type: kind, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	anchor := executionCardKey(testIssue)
	latestCard := func() (store.Outbox, store.OutboundPayload) {
		t.Helper()
		item, err := st.LatestExecutionCardProgress(t.Context(), anchor)
		if err != nil {
			t.Fatal(err)
		}
		return item, decodePayload(t, item)
	}
	send("20", "task.updated", echo)
	queuedItem, queuedCard := latestCard()
	want := []store.ExecutionStep{{Text: "收到回复（GitHub）：仅修复导出入口", At: queued.UpdatedAt}}
	if queuedItem.Key != anchor || queuedCard.IntakeCard.Phase != stateQueued ||
		!slices.Equal(queuedCard.IntakeCard.ExecutionSteps, want) {
		t.Fatalf("first queued card = %+v", queuedCard.IntakeCard)
	}
	node = newNode()
	send("21", "task.updated", echo) // same accepted revision, different SSE id
	queued.Revision++
	send("22", "task.updated", queued) // queued without reply metadata
	if latest, _ := latestCard(); latest.ID != queuedItem.ID {
		t.Fatal("queued replay produced another card snapshot")
	}

	running := queued
	running.State, running.Revision = stateRunning, 12
	send("23", "task.updated", running)
	resumed, resumedCard := latestCard()
	// Issue #417: the queued reply card is the round's anchor — running
	// updates it in place instead of opening yet another card that repeats
	// the reply.
	// Issue #440: the queued→running transition joins the unified timeline
	// beside the reply step.
	wantRunning := append(slices.Clone(want), store.ExecutionStep{Text: "开始开发", At: running.UpdatedAt})
	if resumed.Key != anchor+"/update/state/running/12" || resumedCard.IntakeCard.Anchor != anchor ||
		resumedCard.IntakeCard.Phase != stateRunning || !resumedCard.IntakeCard.ReplyCard ||
		!slices.Equal(resumedCard.IntakeCard.ExecutionSteps, wantRunning) {
		t.Fatalf("resumed card = %s %+v", resumed.Key, resumedCard.IntakeCard)
	}
	send("24", "run.started", daemonclient.RunLifecycle{TaskID: running.ID, Role: "lead", RunID: 42})
	latest, _ := latestCard()
	if latest.Key != anchor+"/update/24" {
		t.Fatalf("run progress left the reply card: %s", latest.Key)
	}

	node = newNode()
	send("25", "task.updated", echo) // stale accepted revision with a fresh SSE id
	if after, _ := latestCard(); after.ID != latest.ID {
		t.Fatal("stale reply created a new card snapshot")
	}
	binding, err := st.BindingByIssue(t.Context(), testIssue)
	if err != nil || binding.LastNotifiedState != stateRunning {
		t.Fatalf("stale reply regressed the bound state: %+v, %v", binding, err)
	}
}

func TestExecutionReplyEventEligibilityAndDiagnostics(t *testing.T) {
	const private = "synthetic-reply-content"
	const unknown = "synthetic-unknown-source"
	for _, tc := range []struct {
		name, mode, id, owner, source, summary, reason string
		revision                                       int64
	}{
		{"unknown source", "compact", "t1", testNode, unknown, private, "unknown_source", 10},
		{"missing source", "compact", "t1", testNode, "", private, "missing_source", 10},
		{"blank summary", "compact", "t1", testNode, "web_console", "\t\n\u200e", "blank_summary", 10},
		{"quiet", "quiet", "t1", testNode, unknown, private, "", 10},
		{"wrong owner", "compact", "t1", "other-node", unknown, private, "", 10},
		{"wrong task", "compact", "other-task", testNode, unknown, private, "", 10},
		{"unverified revision", "compact", "t1", testNode, unknown, private, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t, testRoute(tc.mode))
			seedBinding(t, st, testIssue, testRequester, stateNeedsInput)
			if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, "t1"); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			svc.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			svc.Owners[testRepo] = newMockDaemon().roundTripperClient()
			node := &nodeState{
				client: daemonclient.New(tc.owner, "http://unused.invalid", "", nil),
				revs:   map[string]int64{}, taskIndex: map[string]taskRef{},
			}
			task := testTask(stateQueued)
			task.ID, task.Revision = tc.id, tc.revision
			body, err := json.Marshal(daemonclient.TaskUpdated{Task: task, HumanReply: &daemonclient.HumanReply{
				Source: tc.source, Summary: tc.summary,
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.handleEvent(t.Context(), node, daemonclient.Event{Type: "task.updated", ID: "20", Data: body}); err != nil {
				t.Fatal(err)
			}
			anchor := executionCardKey(testIssue)
			if tc.reason != "" {
				_, payload := latestExecutionCard(t, st, anchor)
				if !slices.Equal(timelineTexts(payload.IntakeCard), []string{executionResumedText}) ||
					!strings.Contains(logs.String(), "reason="+tc.reason) {
					t.Fatalf("fallback card = %+v, diagnostics = %q", payload.IntakeCard, logs.String())
				}
			} else if _, err := st.LatestExecutionCardProgress(t.Context(), anchor); !isNotFound(err) || logs.Len() != 0 {
				t.Fatalf("ineligible reply produced card or diagnostic: %v, %q", err, logs.String())
			}
			if strings.Contains(logs.String(), private) || strings.Contains(logs.String(), unknown) {
				t.Fatal("raw reply metadata reached diagnostic logs")
			}
		})
	}
}

func TestAttentionMentionAudience(t *testing.T) {
	approverRoute := testRoute("compact")
	approverRoute.MergeApprovers = []string{"ou_admin", fixtureApprover, fixtureApprover,
		fixtureApproverB, "not-an-open-id", " " + fixtureApproverB}
	noApprovers := approverRoute
	noApprovers.MergeApprovers = nil
	outside := approverRoute
	outside.Repo = "other/repo"
	blankRepo := approverRoute
	blankRepo.Repo = "   "
	otherBot := approverRoute
	otherBot.Bot = "other-bot"
	otherBot.MergeApprovers = []string{fixtureRequester}
	otherChat := otherBot
	otherChat.Bot, otherChat.ChatID = testBot, "oc_elsewhere"

	// scopedBinding mirrors the bound reply shape; the external root shape is
	// the same minus the requester (the placeholder never carries one).
	scopedBinding := func(requester string) *store.Binding {
		return &store.Binding{Bot: testBot, ChatID: testChat, TaskID: "t1", DaemonNodeID: testNode,
			IssueKey: testIssue, RequesterOpenID: requester}
	}
	staleBinding := scopedBinding(fixtureRequester)
	staleBinding.TaskID = "old_task"
	detail := func(kind string) (daemonclient.TaskDetail, daemonclient.Attention) {
		state := stateNeedsInput
		if kind == kindReadyToMerge {
			state = stateReadyMerge
		} else if kind == kindReconcile {
			state = stateReconcile
		}
		attention := testAttention(kind, 10, 2)
		return daemonclient.TaskDetail{Task: testTask(state), Attention: attention}, *attention
	}

	for _, tc := range []struct {
		name    string
		kind    string
		routes  []config.Route
		nilConf bool
		binding *store.Binding
		want    []string
	}{
		{name: "needs_input mentions the valid requester alone", kind: kindNeedsInput,
			routes: []config.Route{approverRoute}, binding: scopedBinding(fixtureRequester), want: []string{fixtureRequester}},
		{name: "needs_input falls back to scoped deduped approvers", kind: kindNeedsInput,
			routes: []config.Route{otherBot, otherChat, approverRoute}, binding: scopedBinding(""),
			want: []string{fixtureApprover, fixtureApproverB}},
		{name: "needs_input drops a legacy synthetic requester", kind: kindNeedsInput,
			routes: []config.Route{approverRoute}, binding: scopedBinding(testRequester),
			want: []string{fixtureApprover, fixtureApproverB}},
		{name: "needs_input never trims a padded requester", kind: kindNeedsInput,
			routes: []config.Route{approverRoute}, binding: scopedBinding(" " + fixtureRequester + " "),
			want: []string{fixtureApprover, fixtureApproverB}},
		{name: "reconcile mentions the valid requester alone", kind: kindReconcile,
			routes: []config.Route{approverRoute}, binding: scopedBinding(fixtureRequester), want: []string{fixtureRequester}},
		{name: "reconcile falls back to scoped approvers", kind: kindReconcile,
			routes: []config.Route{approverRoute}, binding: scopedBinding(""),
			want: []string{fixtureApprover, fixtureApproverB}},
		{name: "ready_to_merge chooses only the approvers", kind: kindReadyToMerge,
			routes: []config.Route{approverRoute}, binding: scopedBinding(fixtureRequester),
			want: []string{fixtureApprover, fixtureApproverB}},
		{name: "ready_to_merge never mentions a requester, even valid", kind: kindReadyToMerge,
			routes: []config.Route{noApprovers}, binding: scopedBinding(fixtureRequester), want: nil},
		{name: "outside route repo mismatch hides every mention", kind: kindNeedsInput,
			routes: []config.Route{outside}, binding: scopedBinding(""), want: nil},
		{name: "outside route gates off a valid requester too", kind: kindNeedsInput,
			routes: []config.Route{outside}, binding: scopedBinding(fixtureRequester), want: nil},
		{name: "superseded task binding contributes no recipients", kind: kindNeedsInput,
			routes: []config.Route{approverRoute}, binding: staleBinding, want: nil},
		{name: "outside route never mentions approvers on approval", kind: kindReadyToMerge,
			routes: []config.Route{outside}, binding: scopedBinding(fixtureRequester), want: nil},
		{name: "blank repo route is malformed and out of scope", kind: kindReadyToMerge,
			routes: []config.Route{blankRepo}, binding: scopedBinding(""), want: nil},
		{name: "unconfigured bot+chat hides the approvers", kind: kindReconcile,
			routes: []config.Route{approverRoute}, binding: &store.Binding{Bot: "other-bot", ChatID: "oc_elsewhere",
				TaskID: "t1", DaemonNodeID: testNode, IssueKey: testIssue}, want: nil},
		{name: "empty config is out of scope", kind: kindNeedsInput,
			routes: []config.Route{}, binding: scopedBinding(""), want: nil},
		{name: "nil config gates off a valid requester too", kind: kindNeedsInput,
			nilConf: true, binding: scopedBinding(fixtureRequester), want: nil},
		{name: "nil config never mentions approvers on approval", kind: kindReadyToMerge,
			nilConf: true, binding: scopedBinding(fixtureRequester), want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{}
			if !tc.nilConf {
				svc.Config = &config.Config{Routes: tc.routes}
			}
			det, attention := detail(tc.kind)
			got := decodePayload(t, svc.attentionOutbox(tc.binding, det, attention)).MentionOpenIDs
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s mentions = %v, want %v", tc.kind, got, tc.want)
			}
		})
	}
}

// TestAttentionMentionsBoundReply pins the mention audience end to end
// (issue #242) on the real bound stream path: a topic bound to a
// well-formed requester mentions that requester alone on
// needs_input/reconcile and the scoped current merge approvers on
// ready_to_merge. Detached-root coverage for every kind lives in
// TestUnboundUrgentAndMergedRootIsActualNotice.
func TestAttentionMentionsBoundReply(t *testing.T) {
	approverRoute := testRoute("compact")
	approverRoute.MergeApprovers = []string{fixtureApprover, fixtureApproverB}
	wantApprovers := []string{fixtureApprover, fixtureApproverB}

	svc, st := newTestService(t, approverRoute)
	daemon := newMockDaemon()
	// The binding carries the requester, and the reconciling scope guard
	// runs against the live task detail.
	seedBinding(t, st, testIssue, fixtureRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(testTask("needs_input"), testAttention(kindNeedsInput, 11, 2))
	startRunNode(t, svc, daemon)
	if err := daemon.sendEvent("21", "task.updated", testTask("needs_input")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		return countKeys(t, st, "notify:"+testIssue+":needs_input:11") == 1
	}, "bound needs_input notice")
	ready := testTask("ready_to_merge")
	daemon.setTask(ready, testAttention(kindReadyToMerge, 12, 6))
	if err := daemon.sendEvent("22", "task.updated", ready); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		return countKeys(t, st, "notify:"+testIssue+":ready_to_merge:12") == 1
	}, "bound ready_to_merge notice")
	reconciled := testTask("reconcile")
	reconciled.PendingEffect = "push:def456"
	reconcileAttention := testAttention(kindReconcile, 13, 8)
	daemon.setTask(reconciled, reconcileAttention)
	daemon.setRuns(reconciled.ID, []daemonclient.TaskRun{}, true)
	if err := daemon.sendEvent("23", "task.updated", reconciled); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		return countKeys(t, st, "notify:"+testIssue+":reconcile_required:13") == 1
	}, "bound reconcile notice")
	for key, want := range map[string][]string{
		"needs_input:11":        {fixtureRequester},
		"ready_to_merge:12":     wantApprovers,
		"reconcile_required:13": {fixtureRequester},
	} {
		item, err := st.OutboxItem(context.Background(), "notify:"+testIssue+":"+key)
		if err != nil {
			t.Fatalf("%s notice missing: %v (%v)", key, err, pendingKeys(t, st))
		}
		if got := decodePayload(t, item).MentionOpenIDs; !slices.Equal(got, want) {
			t.Fatalf("%s mentions = %v, want %v", key, got, want)
		}
	}
}

func TestReconcileFetchedTaskOutboxRetainsPendingEffect(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pendingEffect string
		wantResume    bool
		wantConfirm   bool
		wantUnmerged  bool
	}{
		{"no pending effect", "", true, false, false},
		{"unknown effect", "future:abc123", false, false, false},
		{"missing identity", "merge:", false, false, false},
		{"blank identity", "push: ", false, false, false},
		{"merge pending effect", "merge:abc123", true, false, true},
		{"push pending effect", "push:def456", true, true, false},
		{"create PR pending effect", "create_pr:abc123", true, true, false},
		{"update PR body pending effect", "update_pr_body:abc123", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t, testRoute("compact"))
			daemon := newMockDaemon()
			t.Cleanup(daemon.close)
			const attentionID int64 = 10
			eventTask := testTask(stateReconcile)
			liveTask := eventTask
			liveTask.PendingEffect = tc.pendingEffect
			liveTask.ReconcileReason = strings.Repeat("操作结果不明。", maxFeishuText)
			daemon.setTask(liveTask, testAttention(kindReconcile, attentionID, 2))
			seedTaskBinding(t, st)
			binding, err := st.BindingByIssue(t.Context(), testIssue)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.notifyAttentionState(t.Context(), testRoute("compact"), binding, eventTask, daemon.roundTripperClient()); err != nil {
				t.Fatalf("notifyAttentionState: %v", err)
			}
			item, ok := notificationItem(t, st, fmt.Sprintf("notify:%s:%s:%d", testIssue, kindReconcile, attentionID))
			if !ok {
				t.Fatalf("reconcile outbox missing: %v", pendingKeys(t, st))
			}
			payload := decodePayload(t, item)
			assertReconcileCommands(t, payload.Text, tc.wantResume, tc.wantConfirm, tc.wantUnmerged)
			if payload.AttentionCard == nil || payload.AttentionCard.Phase != kindReconcile {
				t.Fatal("reconcile card missing from stored notification")
			}
			assertReconcileCommands(t, payload.AttentionCard.Instructions, tc.wantResume, tc.wantConfirm, tc.wantUnmerged)
			// The notification outbox annotates the correct known stage.
			if tc.wantConfirm && !strings.Contains(payload.Text, "（开发执行阶段）") {
				t.Fatalf("reconcile outbox missing the development stage annotation: %q", payload.Text)
			}
			if tc.wantUnmerged && !strings.Contains(payload.Text, "（合并交付阶段）") {
				t.Fatalf("reconcile outbox missing the merge stage annotation: %q", payload.Text)
			}
			if !strings.Contains(payload.Text, "操作结果不明。") || !strings.HasSuffix(payload.Text, "\n"+prLink) {
				t.Fatalf("reconcile prompt lost the cause or PR link: %q", payload.Text)
			}
		})
	}
}

type taskDetailTransport http.HandlerFunc

func (f taskDetailTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f(w, r)
	return w.Result(), nil
}

func assertReconcileCommands(t *testing.T, text string, wantResume, wantConfirm, wantUnmerged bool) {
	t.Helper()
	if strings.Contains(text, "/resume") != wantResume || !strings.Contains(text, "/cancel") {
		t.Fatalf("incorrect reconcile prompt, want resume=%t and cancel: %q", wantResume, text)
	}
	if got := strings.Contains(text, "/retry-merge"); got != wantUnmerged {
		t.Fatalf("/retry-merge present = %t, want %t: %q", got, wantUnmerged, text)
	}
	if strings.Contains(text, "/resume --confirm") != wantConfirm {
		t.Fatalf("incorrect explicit confirmation guidance, want confirm=%t: %q", wantConfirm, text)
	}
	// The read-back guidance only ships with a journaled operation; the
	// no-effect prompt keeps the plain continue/cancel wording.
	if (wantConfirm || wantUnmerged) && !strings.Contains(text, "/resume（核对") {
		t.Fatalf("reconcile prompt missing the read-back guidance: %q", text)
	}
	if wantUnmerged {
		for _, phrase := range []string{"/resume（核对是否已合并）", "/retry-merge（确认未合并并重试合并）"} {
			if !strings.Contains(text, phrase) {
				t.Fatalf("reconcile prompt missing %q: %q", phrase, text)
			}
		}
	}
}

// TestReconcileOutboxFallsBackToAttentionPrompt proves the diagnostic
// fallback: an empty task reconcile reason renders the attention prompt,
// with legacy persisted command suffixes trimmed.
func TestReconcileOutboxFallsBackToAttentionPrompt(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	const attentionID int64 = 10
	task := testTask(stateReconcile)
	task.PendingEffect = "push:def456"
	task.ReconcileReason = ""
	attention := testAttention(kindReconcile, attentionID, 2)
	attention.PromptText = "The daemon stopped during the development stage. A durable operation was still pending. password=q7short If the remote write did not happen, use resume."
	binding := &store.Binding{IssueKey: testIssue, RequesterOpenID: testRequester}
	payload := decodePayload(t, svc.attentionOutbox(binding, daemonclient.TaskDetail{Task: task, Attention: attention}, *attention))
	if !strings.Contains(payload.Text, "A durable operation was still pending.") ||
		strings.Contains(payload.Text, "use resume") || strings.Contains(payload.Text, "If the remote write") ||
		strings.Contains(payload.Text, "q7short") || !strings.Contains(payload.Text, "[REDACTED]") {
		t.Fatalf("the attention fallback lost the diagnostic or leaked a legacy suffix: %q", payload.Text)
	}
}

func TestNeedsInputOutboxOmitsRecoveryCommands(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	task := daemonclient.TaskDetail{Task: testTask(stateNeedsInput)}
	attention := testAttention(kindNeedsInput, 10, 2)
	binding := &store.Binding{IssueKey: testIssue, RequesterOpenID: testRequester}
	payload := decodePayload(t, svc.attentionOutbox(binding, task, *attention))
	for _, command := range []string{"/resume", "/retry-merge", "/cancel"} {
		if strings.Contains(payload.Text, command) {
			t.Fatalf("needs_input advertised %s: %q", command, payload.Text)
		}
	}
}

// startRunNode launches RunNode in the background and stops it on cleanup.
// Owners are keyed lower-case repo -> client, so both test repositories are
// mapped to the mock daemon's client.
func startRunNode(t *testing.T, svc *Service, daemon *mockDaemon) context.CancelFunc {
	t.Helper()
	client := daemon.client()
	svc.Owners[strings.ToLower(testRepo)] = client
	svc.Owners[strings.ToLower("ai-daming/clickvibe")] = client
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.RunNode(ctx, client) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Errorf("RunNode did not stop after cancel")
		}
		daemon.close()
	})
	return cancel
}

// notificationItem returns the pending outbox item with the given prefix.
func notificationItem(t *testing.T, st *store.Store, prefix string) (store.Outbox, bool) {
	t.Helper()
	for _, key := range pendingKeys(t, st) {
		if strings.HasPrefix(key, prefix) {
			items, err := st.PendingOutbox(context.Background(), 200)
			if err != nil {
				t.Fatalf("pending outbox: %v", err)
			}
			for _, item := range items {
				if item.Key == key {
					return item, true
				}
			}
		}
	}
	return store.Outbox{}, false
}

// TestNotificationMatrix runs one SSE event sequence against quiet, compact
// and verbose routes and verifies the emitted messages against design §4.
func TestNotificationMatrix(t *testing.T) {
	cases := []struct {
		mode        string
		wantStart   bool
		wantRework  bool
		wantAsk     bool
		wantApprove bool
		wantMerged  bool
	}{
		{mode: "quiet", wantAsk: true, wantApprove: true, wantMerged: true},
		{mode: "compact", wantStart: true, wantAsk: true, wantApprove: true, wantMerged: true},
		{mode: "verbose", wantStart: true, wantRework: true, wantAsk: true, wantApprove: true, wantMerged: true},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			// The approval notice must advertise the approval flow through a
			// production-like, well-formed approver audience (F1): the legacy
			// synthetic ou_admin route id is filtered as malformed, so this
			// matrix uses the legal fixture approvers instead.
			route := testRoute(tc.mode)
			route.MergeApprovers = []string{fixtureApprover, fixtureApproverB}
			svc, st := newTestService(t, route)
			daemon := newMockDaemon()
			seedBinding(t, st, testIssue, fixtureRequester, "")
			if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
				t.Fatal(err)
			}
			// Snapshot: task still queued; nothing to notify yet.
			queued := testTask("queued")
			daemon.setTask(queued, nil)
			daemon.setSnapshot([]daemonclient.Task{queued}, "100")

			startRunNode(t, svc, daemon)
			waitFor(t, st, func() bool { return countKeys(t, st, "notify:") == 0 }, "clean bootstrap")

			// 1. running: start ping except quiet.
			daemon.setTask(testTask("running"), nil)
			if err := daemon.sendEvent("101", "task.updated", testTask("running")); err != nil {
				t.Fatal(err)
			}
			waitFor(t, st, func() bool {
				_, ok := notificationItem(t, st, "notify:"+testIssue+":start")
				return ok == tc.wantStart
			}, "start notification")

			// 2. needs_input: asked in every mode (the detail served for the
			// attention read must match the event state).
			daemon.setTask(testTask("needs_input"), testAttention("needs_input", 11, 2))
			askTask := testTask("needs_input")
			if err := daemon.sendEvent("102", "task.updated", askTask); err != nil {
				t.Fatal(err)
			}
			waitFor(t, st, func() bool {
				_, ok := notificationItem(t, st, "notify:"+testIssue+":needs_input:11")
				return ok
			}, "needs_input notification")

			// 3. duplicate attention.changed for the same attention: dedup.
			if err := daemon.sendEvent("103", "attention.changed", testAttention("needs_input", 11, 2)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			if _, ok := notificationItem(t, st, "notify:"+testIssue+":needs_input:11"); !ok {
				t.Fatalf("needs_input notification vanished")
			}
			if n := countKeys(t, st, "notify:"+testIssue+":needs_input"); n != 1 {
				t.Fatalf("needs_input notification duplicated: %d", n)
			}

			// 4. reviewing (baseline), then reviewing->running rework.
			daemon.setTask(testTask("reviewing"), nil)
			if err := daemon.sendEvent("104", "task.updated", testTask("reviewing")); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Millisecond)
			rework := testTask("running")
			rework.ReviewRounds = 2
			daemon.setTask(rework, nil)
			if err := daemon.sendEvent("105", "task.updated", rework); err != nil {
				t.Fatal(err)
			}
			waitFor(t, st, func() bool {
				_, ok := notificationItem(t, st, "notify:"+testIssue+":rework:2")
				return ok == tc.wantRework
			}, "rework notification")

			// 5. ready_to_merge with PR link.
			ready := testTask("ready_to_merge")
			daemon.setTask(ready, testAttention("ready_to_merge", 12, 6))
			if err := daemon.sendEvent("106", "task.updated", ready); err != nil {
				t.Fatal(err)
			}
			waitFor(t, st, func() bool {
				_, ok := notificationItem(t, st, "notify:"+testIssue+":ready_to_merge:12")
				return ok
			}, "ready_to_merge notification")

			// 6. merged delivery confirmation.
			daemon.setTask(testTask("merged"), nil)
			if err := daemon.sendEvent("107", "task.updated", testTask("merged")); err != nil {
				t.Fatal(err)
			}
			waitFor(t, st, func() bool {
				_, ok := notificationItem(t, st, "notify:"+testIssue+":merged")
				return ok
			}, "merged notification")

			// Verify payload content requirements per design §4.
			if tc.wantStart {
				item, _ := notificationItem(t, st, "notify:"+testIssue+":start")
				payload := decodePayload(t, item)
				if !strings.Contains(payload.Text, "https://github.com/1b-coach/mr-1b/issues/7") {
					t.Fatalf("start text must keep the issue link: %q", payload.Text)
				}
			}
			if tc.wantAsk {
				item, _ := notificationItem(t, st, "notify:"+testIssue+":needs_input:11")
				payload := decodePayload(t, item)
				if len(payload.MentionOpenIDs) != 1 || payload.MentionOpenIDs[0] != fixtureRequester {
					t.Fatalf("needs_input must mention the requester: %+v", payload.MentionOpenIDs)
				}
				if !strings.Contains(payload.Text, "蓝色还是绿色") {
					t.Fatalf("needs_input must carry the daemon prompt: %q", payload.Text)
				}
			}
			if tc.wantApprove {
				item, _ := notificationItem(t, st, "notify:"+testIssue+":ready_to_merge:12")
				payload := decodePayload(t, item)
				if !strings.Contains(payload.Text, "https://github.com/1b-coach/mr-1b/pull/12") {
					t.Fatalf("ready_to_merge must keep the PR link: %q", payload.Text)
				}
				if !strings.Contains(payload.Text, "批准") {
					t.Fatalf("ready_to_merge must explain the approval flow: %q", payload.Text)
				}
				if !strings.Contains(payload.Text, "/merge") || !strings.Contains(payload.Text, "/approve") {
					t.Fatalf("ready_to_merge must advertise the approval commands to the configured approvers: %q", payload.Text)
				}
				if want := []string{fixtureApprover, fixtureApproverB}; !slices.Equal(payload.MentionOpenIDs, want) {
					t.Fatalf("ready_to_merge mentions = %v, want %v", payload.MentionOpenIDs, want)
				}
			}
			if tc.wantRework {
				item, _ := notificationItem(t, st, "notify:"+testIssue+":rework:2")
				payload := decodePayload(t, item)
				if !strings.Contains(payload.Text, "第 2 轮") {
					t.Fatalf("rework must name the review round: %q", payload.Text)
				}
			}

			// Total counts per mode (1 root seeded + notifications).
			want := 0
			if tc.wantStart {
				want++
			}
			if tc.wantAsk {
				want++
			}
			if tc.wantApprove {
				want++
			}
			if tc.wantMerged {
				want++
			}
			if tc.wantRework {
				want++
			}
			if got := countKeys(t, st, "notify:"); got != want {
				t.Fatalf("notify items = %d, want %d (%v)", got, want, pendingKeys(t, st))
			}
		})
	}
}

// TestVerboseProgressAggregation: verbose groups run.progress by task with a
// ≥45s window using the injected clock.
func TestVerboseProgressAggregation(t *testing.T) {
	origAfter, origFlush := defaultProgressAfter, defaultProgressFlushEvery
	defaultProgressAfter = 45 * time.Millisecond
	defaultProgressFlushEvery = 5 * time.Millisecond
	t.Cleanup(func() { defaultProgressAfter, defaultProgressFlushEvery = origAfter, origFlush })

	clock := newFakeClock()
	newSvc := func(t *testing.T) (*Service, *store.Store, *mockDaemon) {
		svc, st := newTestService(t, testRoute("verbose"))
		svc.Now = clock.Now
		daemon := newMockDaemon()
		seedBinding(t, st, testIssue, testRequester, "running")
		if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
			t.Fatal(err)
		}
		daemon.setTask(testTask("running"), nil)
		daemon.setSnapshot([]daemonclient.Task{testTask("running")}, "10")
		startRunNode(t, svc, daemon)
		waitFor(t, st, func() bool {
			c, err := st.Cursor(context.Background(), testNode)
			return err == nil && c == "10"
		}, "snapshot cursor")
		return svc, st, daemon
	}

	t.Run("aggregates unique runs and elapsed", func(t *testing.T) {
		svc, st, daemon := newSvc(t)
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		must(daemon.sendEvent("11", "run.progress", daemonclientProgress(1, 1000)))
		must(daemon.sendEvent("12", "run.progress", daemonclientProgress(2, 51200)))
		counters := daemonclientProgress(3, 120000)
		counters["tokens_in"] = 1200
		must(daemon.sendEvent("13", "run.progress", counters))
		// Fold the frames before advancing the injected clock: the window's
		// anchor timestamp comes from that clock.
		waitFor(t, st, func() bool {
			c, err := st.Cursor(context.Background(), testNode)
			return err == nil && c == "13"
		}, "progress frames folded")
		clock.Advance(60 * time.Millisecond)
		waitFor(t, st, func() bool { return countKeys(t, st, "progress:") == 1 }, "progress flush")
		item, ok := notificationItem(t, st, "progress:"+testIssue+":11")
		if !ok {
			t.Fatalf("expected progress item keyed on first event: %v", pendingKeys(t, st))
		}
		payload := decodePayload(t, item)
		if !strings.Contains(payload.Text, "2 个执行单元") || !strings.Contains(payload.Text, "51 秒") {
			t.Fatalf("aggregated text wrong: %q", payload.Text)
		}
		if !strings.Contains(payload.Text, "https://github.com/1b-coach/mr-1b/issues/7") {
			t.Fatalf("progress text must keep issue link: %q", payload.Text)
		}
		_ = svc
	})

	t.Run("second window keys on the next event", func(t *testing.T) {
		_, st, daemon := newSvc(t)
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		must(daemon.sendEvent("21", "run.progress", daemonclientProgress(5, 1000)))
		waitFor(t, st, func() bool {
			c, err := st.Cursor(context.Background(), testNode)
			return err == nil && c == "21"
		}, "first frame folded")
		clock.Advance(60 * time.Millisecond)
		waitFor(t, st, func() bool { return countKeys(t, st, "progress:") == 1 }, "first flush")
		must(daemon.sendEvent("22", "run.progress", daemonclientProgress(6, 3000)))
		waitFor(t, st, func() bool {
			c, err := st.Cursor(context.Background(), testNode)
			return err == nil && c == "22"
		}, "second frame folded")
		clock.Advance(60 * time.Millisecond)
		waitFor(t, st, func() bool { return countKeys(t, st, "progress:") == 2 }, "second flush")
		if _, ok := notificationItem(t, st, "progress:"+testIssue+":22"); !ok {
			t.Fatalf("second window must key on its first event: %v", pendingKeys(t, st))
		}
	})
}

// TestCompactSuppressesProgress: compact and quiet skip the verbose counter.
func TestCompactSuppressesProgress(t *testing.T) {
	for _, mode := range []string{"compact", "quiet"} {
		t.Run(mode, func(t *testing.T) {
			svc, st := newTestService(t, testRoute(mode))
			daemon := newMockDaemon()
			seedBinding(t, st, testIssue, testRequester, "running")
			if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
				t.Fatal(err)
			}
			daemon.setTask(testTask("running"), nil)
			// The snapshot seeds the task index so the notify mode is the gate.
			daemon.setSnapshot([]daemonclient.Task{testTask("running")}, "5")
			startRunNode(t, svc, daemon)
			for i := 0; i < 3; i++ {
				if err := daemon.sendEvent(fmt.Sprintf("%d", 30+i), "run.progress", daemonclientProgress(int64(i+1), 60000)); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(80 * time.Millisecond)
			if got := countKeys(t, st, "progress:"); got != 0 {
				t.Fatalf("%s must not report progress, got %d items", mode, got)
			}
		})
	}
}

func TestExecutionAnalyzingHeartbeatReconcilesLegacyWorker(t *testing.T) {
	svc, st := newTestService(t)
	anchor := executionCardKey(testIssue)
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	legacyStep := store.ExecutionStep{Text: "Worker #8（组件接入） · 正在分析", At: at}
	previous, err := json.Marshal(store.OutboundPayload{IntakeCard: &store.IntakeCard{
		Anchor: anchor, CardOnly: true, LastExecutionEvent: 100,
		ExecutionSteps: []store.ExecutionStep{legacyStep},
		Workers: []store.ExecutionWorker{{RunID: 8, Title: "Worker #8（组件接入）",
			Status: "running", Activity: "正在分析", UpdatedAt: at}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{Key: anchor, IssueKey: testIssue, Payload: previous}); err != nil {
		t.Fatal(err)
	}
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}
	heartbeat := daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1,
		Type: "thinking", TS: at.Add(time.Second),
	}
	sendRunFrame(t, svc, node, "101", "run.progress", heartbeat)
	sendRunFrame(t, svc, node, "102", "run.progress", heartbeat)
	flushDueExecutionProgress(t, svc, node)
	item, payload := latestExecutionCard(t, st, anchor)
	want := store.ExecutionWorker{RunID: 8, ActorID: "w-1", Turn: 1,
		Label: "组件接入", Title: "🛠️ 组件接入", Status: "running", Activity: "正在分析", UpdatedAt: at}
	if item.Key != anchor+"/update/101" || !slices.Equal(payload.IntakeCard.Workers, []store.ExecutionWorker{want}) ||
		!slices.Equal(payload.IntakeCard.ExecutionSteps, []store.ExecutionStep{legacyStep}) {
		t.Fatalf("heartbeat must preserve legacy history and reconcile actor metadata: %s %+v", item.Key, payload.IntakeCard)
	}

	round2 := daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2}
	sendRunFrame(t, svc, node, "103", "run.started", round2)
	round2.Status, round2.Summary, round2.FinishedAt = "completed", "交付完成", at.Add(2*time.Second)
	sendRunFrame(t, svc, node, "104", "run.finished", round2)
	sendRunFrame(t, svc, node, "105", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1,
		Status: "failed", Summary: "迟到的原因", FinishedAt: at.Add(3 * time.Second),
	})
	item, payload = latestExecutionCard(t, st, anchor)
	want.RunID, want.Turn, want.Title = 9, 2, "🛠️ 组件接入（第 2 轮）"
	want.Status, want.Activity, want.UpdatedAt = "completed", round2.Summary, round2.FinishedAt
	if item.Key != anchor+"/update/104" || !slices.Equal(payload.IntakeCard.Workers, []store.ExecutionWorker{want}) {
		t.Fatalf("want one completed row and zero running: %s %+v", item.Key, payload.IntakeCard.Workers)
	}
	// Issue #440: the legacy step stays first while the fresh round's
	// dispatch and completion roll onto the shared chronology.
	if got := timelineTexts(payload.IntakeCard); !slices.Equal(got, []string{
		legacyStep.Text, "🛠️ 组件接入（第 2 轮） · 已派发", "🛠️ 组件接入（第 2 轮） · 已完成 · 交付完成",
	}) {
		t.Fatalf("round 2 chronology = %q", got)
	}
	if len(payload.IntakeCard.Groups) != 0 {
		t.Fatalf("round 2 still wrote group windows: %+v", payload.IntakeCard.Groups)
	}
}

func TestExecutionCardShowsDaemonWorkAndFoldsOnInput(t *testing.T) {
	origFlush := defaultProgressFlushEvery
	defaultProgressFlushEvery = 5 * time.Millisecond
	t.Cleanup(func() { defaultProgressFlushEvery = origFlush })
	svc, st := newTestService(t, testRoute("compact"))
	clock := newFakeClock()
	svc.Now = clock.Now
	daemon := newMockDaemon()
	ctx := context.Background()
	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	running := testTask("running")
	daemon.setTask(running, nil)
	daemon.setSnapshot([]daemonclient.Task{running}, "10")
	startRunNode(t, svc, daemon)

	send := func(id, kind string, payload any) {
		t.Helper()
		if err := daemon.sendEvent(id, kind, payload); err != nil {
			t.Fatal(err)
		}
	}
	waitForCursor := func(want string) {
		t.Helper()
		waitFor(t, st, func() bool {
			cursor, err := st.Cursor(ctx, testNode)
			return err == nil && cursor == want
		}, "SSE cursor "+want)
	}
	anchor := executionCardKey(testIssue)
	latest := func() store.OutboundPayload {
		t.Helper()
		item, err := st.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
		if err != nil {
			t.Fatal(err)
		}
		return decodePayload(t, item)
	}
	waitForCursor("10")
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	send("11", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "lead"})
	send("12", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8, Label: "组件接入"})
	send("13", "run.progress", daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 8, Label: "组件接入", Type: "thinking", TS: at})
	send("14", "run.progress", daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 8, Label: "组件接入", Type: "bash", Action: "bash npm run build -- secret-argument"})
	send("15", "run.finished", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8, Label: "组件接入",
		Status: "failed", Summary: "缺少模型凭据", FinishedAt: at.Add(time.Second)})
	send("16", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 9, Label: "Flow 迁移"})
	send("17", "run.progress", daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 9, Label: "Flow 迁移", Type: "file_read", Action: "file_read web/src/FlowBoardPage.tsx"})
	const search = `查找项目文件 · rg -l 'Dialog|Drawer' src/`
	send("18", "run.progress", daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 9, Label: "Flow 迁移",
		Type: "bash", Action: `bash cd web && rg -l 'Dialog|Drawer' src/ | head -30`})
	waitForCursor("18")
	clock.Advance(store.ExecutionHeartbeatInterval)
	waitFor(t, st, func() bool { return latest().IntakeCard.LastExecutionEvent == 18 }, "coalesced worker activity")
	open := latest()
	if open.ReplyTo == "" || open.IntakeCard == nil || open.IntakeCard.Anchor != anchor || open.IntakeCard.Finished {
		t.Fatalf("open card = %+v", open)
	}
	// Issue #440: every actor's detail rolls onto the single shared
	// chronology; no per-actor side windows are written anymore.
	if len(open.IntakeCard.Groups) != 0 ||
		!slices.Equal(stepTexts(open.IntakeCard.ExecutionSteps), []string{
			"Lead · 已开始",
			"🛠️ 组件接入 · 已派发", "🛠️ 组件接入 · 正在思考", "🛠️ 组件接入 · 运行构建",
			"🛠️ 组件接入 · 未完成 · 缺少模型凭据",
			"🛠️ Flow 迁移 · 已派发", "🛠️ Flow 迁移 · 读取 web/src/FlowBoardPage.tsx",
			"🛠️ Flow 迁移 · 查找项目文件 · rg -l 'Dialog|Drawer' src/",
		}) {
		t.Fatalf("grouped card = %+v", open.IntakeCard)
	}
	// The build argument tail never projects, and neither does any
	// arbitrary command; the chronology is the single detail surface now.
	if slices.ContainsFunc(open.IntakeCard.ExecutionSteps, func(step store.ExecutionStep) bool {
		return strings.Contains(step.Text, "build-arg-tail") || strings.Contains(step.Text, "curl")
	}) {
		t.Fatalf("unprojectable detail reached the chronology: %+v", open.IntakeCard.ExecutionSteps)
	}
	timeline := strings.Join(stepTexts(open.IntakeCard.ExecutionSteps), "\n")
	for _, want := range []string{"Lead · 已开始", "组件接入 · 正在思考",
		"运行构建", "未完成 · 缺少模型凭据",
		"Flow 迁移 · 已派发", "读取 web/src/FlowBoardPage.tsx",
		"查找项目文件 · rg -l 'Dialog|Drawer' src/"} {
		if !strings.Contains(timeline, want) {
			t.Fatalf("grouped timeline missing %q: %s", want, timeline)
		}
	}
	if strings.Contains(timeline, "secret-argument") || strings.Contains(timeline, "运行命令") || strings.Contains(timeline, "cv-worker") {
		t.Fatalf("unexpected raw command in grouped timeline: %s", timeline)
	}
	workers := open.IntakeCard.Workers
	if len(workers) != 2 || workers[0].RunID != 8 || workers[0].Status != "failed" || workers[0].Activity != "缺少模型凭据" ||
		workers[0].Title != "🛠️ 组件接入" ||
		!workers[0].UpdatedAt.Equal(at.Add(time.Second)) ||
		workers[1].RunID != 9 || workers[1].Activity != search {
		t.Fatalf("worker inventory = %+v", workers)
	}

	waiting := testTask("needs_input")
	waiting.Revision++
	daemon.setTask(waiting, testAttention(kindNeedsInput, 22, waiting.Revision))
	send("19", "task.updated", waiting)
	waitForCursor("19")
	closed := latest()
	closedItem, err := st.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	if closed.IntakeCard == nil || !closed.IntakeCard.Finished || closed.Text != "等待补充信息" ||
		len(closed.IntakeCard.Workers) != 2 || !slices.Equal(closed.IntakeCard.ExecutionSteps, open.IntakeCard.ExecutionSteps) ||
		!reflect.DeepEqual(closed.IntakeCard.Groups, open.IntakeCard.Groups) {
		t.Fatalf("folded card = %+v, progress=%+v", closed, closed.IntakeCard)
	}

	send("20", "run.progress", daemonclient.Progress{TaskID: "t1", Role: "worker", RunID: 9, Type: "thinking", TS: at.Add(2 * time.Second),
		AnalysisSummary: "先验证组件接口，再迁移页面。"})
	waitForCursor("20")
	// Issue #417: the closed waiting card is frozen — background worker
	// activity no longer repaints it, and its per-run counters checkpoint
	// locally instead.
	backgroundItem, background := latestExecutionCard(t, st, anchor)
	if backgroundItem.ID != closedItem.ID || background.Text != "等待补充信息" || !background.IntakeCard.Finished ||
		background.IntakeCard.Workers[1].Activity != search {
		t.Fatalf("frozen waiting card changed: %+v vs %+v", background.IntakeCard, closed.IntakeCard)
	}

	running.Revision = waiting.Revision + 1
	queued := testTask("queued")
	queued.Revision = running.Revision
	running.Revision++
	send("21", "task.updated", queued)
	daemon.setTask(running, nil)
	send("22", "task.updated", running)
	waitForCursor("22")
	resumePrefix := anchor + "/resume/"
	resumeItem, ok := notificationItem(t, st, resumePrefix)
	if !ok {
		t.Fatalf("resume must queue a new card before any run event: %v", pendingKeys(t, st))
	}
	resumed := decodePayload(t, resumeItem)
	if resumed.ReplyTo != open.ReplyTo || resumed.IntakeCard.Anchor != resumeItem.Key || resumed.IntakeCard.Finished ||
		!slices.Equal(resumed.IntakeCard.Workers, background.IntakeCard.Workers[1:]) ||
		len(resumed.IntakeCard.ExecutionSteps) != 1 || resumed.IntakeCard.ExecutionSteps[0].Text != "已收到回复，继续执行" ||
		// Issue #440: the resumed round starts a fresh chronology; the
		// finished round's history stays archived on the frozen card.
		len(resumed.IntakeCard.Groups) != 0 {
		t.Fatalf("new card after reply = %+v", resumed.IntakeCard)
	}
	send("23", "task.updated", running) // replay before another run starts
	send("24", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "lead"})
	waitForCursor("24")
	update, err := st.LatestIntakeCardProgress(ctx, resumeItem.Key, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	steps := decodePayload(t, update).IntakeCard.ExecutionSteps
	resumedCard := decodePayload(t, update).IntakeCard
	if got := countKeys(t, st, resumePrefix); got != 2 || update.Key != resumeItem.Key+"/update/24" ||
		!slices.Equal(stepTexts(steps), []string{"已收到回复，继续执行", "Lead · 已开始"}) ||
		len(resumedCard.Groups) != 0 {
		t.Fatalf("resumed progress = %+v, groups = %+v, keys = %v", steps, resumedCard.Groups, pendingKeys(t, st))
	}
	if old := latest(); !old.IntakeCard.WaitingForInput || !slices.Equal(old.IntakeCard.ExecutionSteps, background.IntakeCard.ExecutionSteps) {
		t.Fatalf("original card lost its history: %+v", old.IntakeCard)
	}
}

func TestExecutionCardResumesAfterManualPause(t *testing.T) {
	for _, scenario := range []struct {
		name, pause, resume, role string
		priorCard                 bool
	}{
		{"review recovery", stateReconcile, stateReviewing, "reviewer", true},
		{"development recovery", stateReconcile, stateRunning, "lead", true},
		{"merge recovery", stateReconcile, stateMerging, "", true},
		{"merge feedback", stateReadyMerge, stateRunning, "lead", true},
		{"merge approval", stateReadyMerge, stateMerging, "", true},
		{"first card after merge approval", stateReadyMerge, stateMerging, "", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			svc, st := newTestService(t, testRoute("compact"))
			daemon := newMockDaemon()
			ctx := t.Context()
			binding := seedBinding(t, st, testIssue, testRequester, stateReviewing)
			if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
				t.Fatal(err)
			}
			reviewing := testTask(stateReviewing)
			daemon.setTask(reviewing, nil)
			daemon.setSnapshot([]daemonclient.Task{reviewing}, "100")
			startRunNode(t, svc, daemon)
			send := func(id, kind string, payload any) {
				t.Helper()
				if err := daemon.sendEvent(id, kind, payload); err != nil {
					t.Fatal(err)
				}
				waitFor(t, st, func() bool {
					cursor, err := st.Cursor(ctx, testNode)
					return err == nil && cursor == id
				}, "SSE cursor "+id)
			}
			if scenario.priorCard {
				send("101", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "reviewer", RunID: 96})
			}
			pause := reviewing
			pause.State, pause.Revision = scenario.pause, reviewing.Revision+1
			daemon.setTask(pause, testAttention(attentionKindFor(pause.State), 13, pause.Revision))
			send("102", "task.updated", pause)
			anchor := executionCardKey(testIssue)
			resumedKey := anchor
			paused, err := st.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
			if scenario.priorCard {
				if err != nil {
					t.Fatal(err)
				}
				before := decodePayload(t, paused)
				if !before.IntakeCard.Finished || before.IntakeCard.WaitingForInput {
					t.Fatalf("manual pause snapshot = %+v", before)
				}
				resumedKey = fmt.Sprintf("%s/resume/%d", anchor, paused.ID)
			} else if !isNotFound(err) {
				t.Fatalf("waiting task should have no progress card yet: %v", err)
			}
			queued := pause
			queued.State, queued.Revision = stateQueued, pause.Revision+1
			send("103", "task.updated", queued)
			active := pause
			active.State, active.Revision = scenario.resume, queued.Revision+1
			daemon.setTask(active, nil)
			send("104", "task.updated", active)
			resumed, err := st.OutboxItem(ctx, resumedKey)
			if err != nil {
				t.Fatalf("resume did not post a new card: %v, keys = %v", err, pendingKeys(t, st))
			}
			card := decodePayload(t, resumed)
			if card.ReplyTo != binding.RootMessageID || card.IntakeCard.Anchor != resumed.Key || card.IntakeCard.Finished ||
				len(card.IntakeCard.ExecutionSteps) != 1 || card.IntakeCard.ExecutionSteps[0].Text != executionResumedText {
				t.Fatalf("resumed card = %+v", card)
			}
			send("105", "task.updated", active)
			if scenario.role != "" {
				send("106", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: scenario.role, RunID: 97})
				update, err := st.OutboxItem(ctx, resumedKey+"/update/106")
				if err != nil {
					t.Fatal(err)
				}
				// Issue #440: the started line joins the resumed line on the
				// single shared chronology.
				card := decodePayload(t, update).IntakeCard
				steps := card.ExecutionSteps
				wantStep := "已开始"
				switch scenario.role {
				case "worker":
					wantStep = "已派发"
				case "reviewer":
					wantStep = "Review · 已开始"
				case "lead":
					wantStep = "Lead · 已开始"
				}
				if len(steps) != 2 || steps[0].Text != executionResumedText ||
					!strings.HasSuffix(steps[1].Text, wantStep) {
					t.Fatalf("progress after resume = %+v, groups = %+v", steps, card.Groups)
				}
			} else {
				merged := active
				merged.State, merged.Revision = stateMerged, active.Revision+1
				send("106", "task.updated", merged)
				update, err := st.LatestIntakeCardProgress(ctx, resumedKey, math.MaxInt)
				if err != nil {
					t.Fatal(err)
				}
				final := decodePayload(t, update)
				if !final.IntakeCard.Finished || final.Text != "已合并交付" {
					t.Fatalf("merge completion did not update the new card: %+v", final)
				}
			}
			if scenario.priorCard {
				old, err := st.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
				if err != nil || old.ID != paused.ID || countKeys(t, st, anchor+"/resume/") != 2 {
					t.Fatalf("unexpected progress cards after resume: %v, %v", pendingKeys(t, st), err)
				}
			}
		})
	}
}

// TestExecutionCardPhaseTracksActiveTransitions: state-only active-to-active
// transitions (reached by SSE/resync via notifyIndexedTask) must refresh the
// existing card phase promptly without any intermediate progress frames —
// including entering merging with no reviewer activity — while active-to-
// same-active replays stay suppressed; the waiting snapshot persists its
// phase and then freezes the anchor, so a later merged transition never
// repaints the closed record (issue #417).
func TestExecutionCardPhaseTracksActiveTransitions(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	ctx := context.Background()
	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	running := testTask("running")
	daemon.setTask(running, nil)
	daemon.setSnapshot([]daemonclient.Task{running}, "10")
	startRunNode(t, svc, daemon)
	send := func(id, kind string, payload any) {
		t.Helper()
		if err := daemon.sendEvent(id, kind, payload); err != nil {
			t.Fatal(err)
		}
		waitFor(t, st, func() bool {
			cursor, err := st.Cursor(ctx, testNode)
			return err == nil && cursor == id
		}, "SSE cursor "+id)
	}
	anchor := executionCardKey(testIssue)
	latestCard := func() (store.Outbox, store.IntakeCard) {
		t.Helper()
		item, err := st.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
		if err != nil {
			t.Fatal(err)
		}
		card := decodePayload(t, item).IntakeCard
		if card == nil {
			t.Fatalf("latest card payload has no card: %s", item.Key)
		}
		return item, *card
	}
	send("11", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "lead"})
	send("12", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8, Label: "组件接入"})
	if _, card := latestCard(); card.Finished || card.Phase != stateRunning || len(card.Workers) != 1 ||
		len(stepTexts(card.ExecutionSteps)) != 2 ||
		!slices.Equal(stepTexts(card.ExecutionSteps), []string{"Lead · 已开始", "🛠️ 组件接入 · 已派发"}) ||
		card.OmittedSteps != 0 {
		t.Fatalf("open running card = %+v", card)
	}

	// Direct active transitions with no intermediate run activity: the phase
	// must move promptly on the existing card, retaining its history.
	reviewing := testTask("reviewing")
	reviewing.Revision = running.Revision + 1
	daemon.setTask(reviewing, nil)
	send("13", "task.updated", reviewing)
	_, reviewingCard := latestCard()
	if reviewingCard.Finished || reviewingCard.Phase != stateReviewing || len(reviewingCard.Workers) != 1 ||
		!slices.Equal(stepTexts(reviewingCard.ExecutionSteps), []string{
			"Lead · 已开始", "🛠️ 组件接入 · 已派发", "进入代码审查"}) ||
		reviewingCard.OmittedSteps != 0 || reviewingCard.LastExecutionEvent != 12 {
		t.Fatalf("reviewing card lost its history = %+v", reviewingCard)
	}
	merging := testTask("merging")
	merging.Revision = reviewing.Revision + 1
	daemon.setTask(merging, nil)
	send("14", "task.updated", merging) // no reviewer progress frames in between
	mergeItem, mergeCard := latestCard()
	if mergeCard.Finished || mergeCard.Phase != stateMerging || mergeItem.Key != anchor+"/update/state/merging/"+fmt.Sprint(merging.Revision) ||
		len(mergeCard.Workers) != 1 ||
		!slices.Equal(stepTexts(mergeCard.ExecutionSteps), []string{
			"Lead · 已开始", "🛠️ 组件接入 · 已派发", "进入代码审查", "开始合并 PR"}) ||
		mergeCard.OmittedSteps != 0 {
		t.Fatalf("merging card = %+v, key = %s", mergeCard, mergeItem.Key)
	}

	// Active-to-same-active revision bump stays suppressed: no new updates.
	duplicate := testTask("merging")
	duplicate.Revision = merging.Revision + 1
	daemon.setTask(duplicate, nil)
	send("15", "task.updated", duplicate)
	if item, card := latestCard(); item.ID != mergeItem.ID || card.Phase != stateMerging ||
		countKeys(t, st, anchor+"/update/") != 3 { // worker start + reviewing + merging, no duplicate
		t.Fatalf("same-active replay must not update the card: key = %s, card = %+v, keys = %v",
			item.Key, card, pendingKeys(t, st))
	}

	// Waiting persists needs_input on the folded card and freezes the
	// anchor (issue #417): a later merged transition is a lifecycle change
	// on a closed card, so it never repaints the frozen record — the
	// delivery confirmation still goes out as the ordinary merged text.
	waiting := testTask("needs_input")
	waiting.Revision = duplicate.Revision + 1
	daemon.setTask(waiting, testAttention(kindNeedsInput, 22, waiting.Revision))
	send("16", "task.updated", waiting)
	closedItem, closedCard := latestCard()
	if !closedCard.Finished || !closedCard.WaitingForInput || closedCard.Phase != stateNeedsInput {
		t.Fatalf("waiting card = %+v", closedCard)
	}
	merged := testTask("merged")
	merged.Revision = waiting.Revision + 1
	daemon.setTask(merged, nil)
	send("17", "task.updated", merged)
	if item, card := latestCard(); item.ID != closedItem.ID || card.Phase != stateNeedsInput || card.Finished != closedCard.Finished {
		t.Fatalf("merged transition must not repaint the frozen waiting card: key = %s, card = %+v", item.Key, card)
	}
	send("18", "task.updated", merged) // same-state replay
	if item, card := latestCard(); item.ID != closedItem.ID || card.Phase != stateNeedsInput ||
		countKeys(t, st, anchor+"/update/state/merged/") != 0 {
		t.Fatalf("frozen anchor must ignore merged replays: key = %s, keys = %v", item.Key, pendingKeys(t, st))
	}
}

// TestDeferredExternalPromotionAndResync: ErrPromotionPending defers the
// task without blocking the cursor; the periodic retry promotes it through
// the atomic reservation (reusing an existing topic on race, never queuing
// a second root); a resync snapshot does not replay notifications.
func TestDeferredExternalPromotionAndResync(t *testing.T) {
	origRetry := defaultDeferredRetryEvery
	defaultDeferredRetryEvery = 10 * time.Millisecond
	t.Cleanup(func() { defaultDeferredRetryEvery = origRetry })

	svc, st := newTestService(t, testRoute("compact"), externalRoute())
	daemon := newMockDaemon()

	// A promoting intake blocks external reservation for this repo.
	ctx := context.Background()
	extRoute := externalRoute()
	intake, err := st.CreateIntake(ctx, store.Intake{
		ID: "intake-1", Bot: extRoute.Bot, ChatID: extRoute.ChatID, Repo: extRoute.Repo,
		RootMessageID: "om_intake", ThreadID: "ot_intake",
		RequesterOpenID: testRequester,
	})
	if err != nil {
		t.Fatal(err)
	}
	// CreateIntake always inserts in collecting; move it to promoting so the
	// external reservation is refused with ErrPromotionPending.
	if err := st.TransitionIntake(ctx, intake.ID, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatal(err)
	}

	// The snapshot entry is urgent (needs_input with an actual open
	// attention): reservation would notify immediately, so the pending
	// intake promotion defers it instead of silently skipping.
	ext := daemonclient.Task{
		ID: "t_ext", IssueKey: "ai-daming/clickvibe#9", Repo: "ai-daming/clickvibe",
		Title: "外部任务", State: "needs_input", IssueNumber: 9, Revision: 4,
	}
	extAttention := testAttention("needs_input", 21, 3)
	extAttention.TaskID = "t_ext"
	daemon.setTask(ext, extAttention)
	daemon.setSnapshot([]daemonclient.Task{ext}, "200")
	startRunNode(t, svc, daemon)

	// Bootstrap writes the deferred marker and outbox before committing the
	// cursor, so wait on the cursor first to close the race.
	waitFor(t, st, func() bool {
		c, err := st.Cursor(ctx, testNode)
		return err == nil && c == "200"
	}, "bootstrap cursor advance to 200")
	tasks, err := st.DeferredTasks(ctx, testNode)
	if err != nil || len(tasks) != 1 || tasks[0] != "t_ext" {
		t.Fatalf("deferred marker must exist exactly once for t_ext: %v %v", tasks, err)
	}
	if _, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9"); err == nil {
		t.Fatalf("binding must not exist while promotion is pending")
	}

	// While promotion is still pending, extra retries keep the marker.
	time.Sleep(30 * time.Millisecond)
	tasks, err = st.DeferredTasks(ctx, testNode)
	if err != nil || len(tasks) != 1 || tasks[0] != "t_ext" {
		t.Fatalf("deferred marker must survive retries while pending: %v %v", tasks, err)
	}

	// The intake completes: binding appears (as the intake flow would write
	// it) and the promotion state clears.
	if err := st.CompletePromotion(ctx, intake.ID, store.Binding{
		IssueKey: "ai-daming/clickvibe#9", Bot: extRoute.Bot, ChatID: extRoute.ChatID,
		RootMessageID: "om_intake", ThreadID: "ot_intake", RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatal(err)
	}

	// The periodic retry promotes: links the task, notifies, clears.
	waitFor(t, st, func() bool {
		binding, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9")
		return err == nil && binding.TaskID == "t_ext"
	}, "deferred promotion link")
	waitFor(t, st, func() bool {
		tasks, _ := st.DeferredTasks(ctx, testNode)
		return len(tasks) == 0
	}, "deferred cleared after real work")
	// The retry delivers the urgent notice into the promoted intake topic
	// (never a start ping), exactly once despite reservation + retry racing.
	waitFor(t, st, func() bool {
		return countKeys(t, st, "notify:ai-daming/clickvibe#9:needs_input:21") == 1
	}, "external needs_input notice")
	if got := countKeys(t, st, "notify:ai-daming/clickvibe#9:start"); got != 0 {
		t.Fatalf("deferred urgent topic must notify the notice, not a start ping")
	}
	if got := countKeys(t, st, "notify:ai-daming/clickvibe#9"); got != 1 {
		t.Fatalf("exactly one notice expected, got %d (%v)", got, pendingKeys(t, st))
	}

	// Resync: the daemon asks for a fresh snapshot; the same running state
	// must not replay any notification.
	daemon.setSnapshot([]daemonclient.Task{ext}, "500")
	if err := daemon.sendFrame("event: resync\ndata: {\"reason\":\"cursor_outside_window\",\"stream_cursor\":\"500\"}\n\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		c, err := st.Cursor(ctx, testNode)
		return err == nil && c == "500"
	}, "resync snapshot cursor")
	if got := countKeys(t, st, "notify:ai-daming/clickvibe#9"); got != 1 {
		t.Fatalf("resync replayed notifications: %d notify items for external issue", got)
	}
}

// TestUnboundExternalStartBootstrap: snapshot history of unbound tasks never
// opens topics (no old unbound prior starts, even terminal ones); a live
// task.updated event for a detached running task gets a topic whose root is
// the short start ping, and the follow-up notification is deduped onto the
// same semantic key (exactly one record). A repo this node does not own is
// rejected outright.
func TestUnboundExternalStartBootstrap(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"), externalRoute())
	daemon := newMockDaemon()
	ext := daemonclient.Task{
		ID: "t_ext", IssueKey: "ai-daming/clickvibe#9", Repo: "ai-daming/clickvibe",
		Title: "外部任务", State: "running", IssueNumber: 9,
	}
	oldMerged := daemonclient.Task{
		ID: "t_old", IssueKey: "ai-daming/clickvibe#3", Repo: "ai-daming/clickvibe",
		Title: "历史任务", State: "merged", IssueNumber: 3,
	}
	foreign := daemonclient.Task{
		ID: "t_foreign", IssueKey: "other/repo#5", Repo: "other/repo",
		Title: "无主任务", State: "running", IssueNumber: 5,
	}
	daemon.setTask(ext, nil)
	// Snapshot carries old unbound running + merged history: all silent.
	daemon.setSnapshot([]daemonclient.Task{ext, oldMerged, foreign}, "7")
	startRunNode(t, svc, daemon)

	ctx := context.Background()
	waitFor(t, st, func() bool {
		c, err := st.Cursor(ctx, testNode)
		return err == nil && c == "7"
	}, "snapshot cursor advanced without external side effects")
	if _, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9"); !isNotFound(err) {
		t.Fatalf("unbound snapshot history must not create a binding (err=%v)", err)
	}
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("unbound snapshot history must not notify (%v)", pendingKeys(t, st))
	}

	// Live event: the detached task starts work on a routed repo -> topic.
	if err := daemon.sendEvent("8", "task.updated", ext); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		binding, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9")
		return err == nil && binding.TaskID == "t_ext" && binding.DaemonNodeID == testNode
	}, "external binding with task link")
	item, ok := notificationItem(t, st, "notify:ai-daming/clickvibe#9:start")
	if !ok {
		t.Fatalf("external start notification missing: %v", pendingKeys(t, st))
	}
	if !strings.Contains(decodePayload(t, item).Text, "issues/9") {
		t.Fatalf("external start must link the issue: %q", item.Payload)
	}
	if !item.Root || countKeys(t, st, "notify:ai-daming/clickvibe#9") != 1 {
		t.Fatalf("root and reply must collapse onto one deduped record: %v", pendingKeys(t, st))
	}
}

// TestUnboundUrgentAndMergedRootIsActualNotice: with no binding, an urgent
// (needs_input / ready_to_merge / reconcile) or merged task roots the topic
// on the corresponding actual notice — never a start ping plus an extra
// reply (especially quiet). The detached root placeholder never carries a
// requester, so every attention kind mentions only the scoped current merge
// approver (issue #242).
func TestUnboundUrgentAndMergedRootIsActualNotice(t *testing.T) {
	for _, tc := range []struct {
		name, mode, state, key string
		attention              *daemonclient.Attention
	}{
		{name: "quiet needs_input", mode: "quiet", state: stateNeedsInput, key: ":needs_input:31", attention: extAttention(kindNeedsInput, 31, 3)},
		{name: "compact needs_input", mode: "compact", state: stateNeedsInput, key: ":needs_input:32", attention: extAttention(kindNeedsInput, 32, 3)},
		{name: "quiet ready_to_merge", mode: "quiet", state: stateReadyMerge, key: ":ready_to_merge:33", attention: extAttention(kindReadyToMerge, 33, 3)},
		{name: "compact ready_to_merge", mode: "compact", state: stateReadyMerge, key: ":ready_to_merge:34", attention: extAttention(kindReadyToMerge, 34, 3)},
		{name: "quiet reconcile", mode: "quiet", state: stateReconcile, key: ":reconcile_required:35", attention: extAttention(kindReconcile, 35, 3)},
		{name: "compact reconcile", mode: "compact", state: stateReconcile, key: ":reconcile_required:36", attention: extAttention(kindReconcile, 36, 3)},
		{name: "quiet merged", mode: "quiet", state: "merged", key: ":merged"},
		{name: "compact merged", mode: "compact", state: "merged", key: ":merged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extRoute := externalRoute()
			extRoute.NotifyMode = tc.mode
			extRoute.MergeApprovers = []string{fixtureApprover}
			svc, st := newTestService(t, extRoute)
			daemon := newMockDaemon()
			ext := daemonclient.Task{
				ID: "t_ext", IssueKey: "ai-daming/clickvibe#9", Repo: "ai-daming/clickvibe",
				Title: "外部任务", State: tc.state, IssueNumber: 9,
				PRURL: "https://github.com/ai-daming/clickvibe/pull/4",
			}
			daemon.setTask(ext, tc.attention)
			startRunNode(t, svc, daemon)
			if err := daemon.sendEvent("9", "task.updated", ext); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			waitFor(t, st, func() bool {
				_, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9")
				return err == nil
			}, "external binding")
			item, ok := notificationItem(t, st, "notify:ai-daming/clickvibe#9"+tc.key)
			if !ok {
				t.Fatalf("notice root missing: %v", pendingKeys(t, st))
			}
			if !item.Root {
				t.Fatalf("the notice itself must be the root, not a follow-up reply")
			}
			if countKeys(t, st, "notify:ai-daming/clickvibe#9") != 1 {
				t.Fatalf("no duplicate reply expected: %v", pendingKeys(t, st))
			}
			if countKeys(t, st, "notify:ai-daming/clickvibe#9:start") != 0 {
				t.Fatalf("urgent/merged root must not be a start ping: %v", pendingKeys(t, st))
			}
			payload := decodePayload(t, item)
			if tc.attention != nil {
				// The placeholder binding has no requester and the detached root
				// is fully scoped, so the single-attention audience is exactly
				// the current merge approver for every attention kind.
				if got := payload.MentionOpenIDs; !slices.Equal(got, []string{fixtureApprover}) {
					t.Fatalf("%s root mentions = %v, want [%s]", tc.state, got, fixtureApprover)
				}
			}
			switch tc.state {
			case stateNeedsInput:
				if !strings.Contains(payload.Text, "蓝色还是绿色") {
					t.Fatalf("needs_input root must carry the daemon prompt: %q", payload.Text)
				}
			case "merged":
				if !strings.Contains(payload.Text, "已合并交付") {
					t.Fatalf("merged root must be the delivery confirmation: %q", payload.Text)
				}
			}
		})
	}
}

// TestQuietUnboundRunningStaysSilent: a quiet route never opens a topic for
// a detached running task.
func TestQuietUnboundRunningStaysSilent(t *testing.T) {
	extRoute := externalRoute()
	extRoute.NotifyMode = "quiet"
	svc, st := newTestService(t, extRoute)
	daemon := newMockDaemon()
	ext := daemonclient.Task{
		ID: "t_ext", IssueKey: "ai-daming/clickvibe#9", Repo: "ai-daming/clickvibe",
		Title: "外部任务", State: "running", IssueNumber: 9,
	}
	daemon.setTask(ext, nil)
	startRunNode(t, svc, daemon)
	if err := daemon.sendEvent("10", "task.updated", ext); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	ctx := context.Background()
	if _, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9"); !isNotFound(err) {
		t.Fatalf("quiet must not open a topic for a detached running task")
	}
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("quiet running must stay silent (%v)", pendingKeys(t, st))
	}
}

// TestStaleAttentionEventIgnored: an attention.changed frame whose attention
// is no longer current must not attach a prompt to the task.
func TestStaleAttentionEventIgnored(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "running")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	// Live attention is id 20; the event replays the stale id 9.
	daemon.setTask(testTask("needs_input"), testAttention("needs_input", 20, 4))
	daemon.setSnapshot(nil, "1")
	startRunNode(t, svc, daemon)
	if err := daemon.sendEvent("2", "attention.changed", testAttention("needs_input", 9, 2)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("stale attention must not notify (%v)", pendingKeys(t, st))
	}
	// The current attention still notifies.
	if err := daemon.sendEvent("3", "attention.changed", testAttention("needs_input", 20, 4)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool { return countKeys(t, st, "notify:"+testIssue+":needs_input:20") == 1 },
		"current attention notification")
}

// extAttention mirrors testAttention but bound to the detached external task.
func extAttention(kind string, id, revision int64) *daemonclient.Attention {
	a := testAttention(kind, id, revision)
	a.TaskID = "t_ext"
	return a
}

func daemonclientProgress(runID int64, elapsedMS int64) map[string]any {
	return map[string]any{
		"run_id": runID, "task_id": "t1", "role": "worker",
		"type": "turn", "action": "edit", "elapsed_ms": elapsedMS,
	}
}

// TestStaleStateEventSkipsInsteadOfBaselineMark: a stale task.updated frame
// whose live detail already carries a different state must neither notify
// nor record the fresh state as delivered — the fresh state is applied by
// its own event afterwards.
func TestStaleStateEventSkipsInsteadOfBaselineMark(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	// Live detail is already fresh: ready_to_merge with attention 12, while
	// the event replays the older needs_input state.
	fresh := testTask("ready_to_merge")
	daemon.setTask(fresh, testAttention("ready_to_merge", 12, 6))
	daemon.setSnapshot(nil, "1")
	startRunNode(t, svc, daemon)

	if err := daemon.sendEvent("2", "task.updated", testTask("needs_input")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		c, err := st.Cursor(context.Background(), testNode)
		return err == nil && c == "2"
	}, "stale event consumed")
	if got := countKeys(t, st, "notify:"); got != 0 {
		t.Fatalf("stale state must not notify (%v)", pendingKeys(t, st))
	}
	binding, err := st.BindingByIssue(context.Background(), testIssue)
	if err != nil {
		t.Fatal(err)
	}
	if binding.LastNotifiedState == "needs_input" {
		t.Fatalf("stale event must not mark the fresh state as delivered without enqueueing")
	}

	// The fresh state arrives and notifies normally.
	if err := daemon.sendEvent("3", "task.updated", fresh); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		return countKeys(t, st, "notify:"+testIssue+":ready_to_merge:12") == 1
	}, "fresh ready_to_merge notification")
}

// TestReconnectAfterStreamError: a failing event stream backs off and
// reconnects without losing notifications; the persisted cursor drives the
// resume.
func TestReconnectAfterStreamError(t *testing.T) {
	origBackoff := defaultReconnectBackoff
	defaultReconnectBackoff = 5 * time.Millisecond
	t.Cleanup(func() { defaultReconnectBackoff = origBackoff })

	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(testTask("running"), nil)
	daemon.setSnapshot(nil, "1")
	daemon.setFailure("/events/stream", http.StatusServiceUnavailable)
	startRunNode(t, svc, daemon)
	time.Sleep(40 * time.Millisecond) // let a few reconnect attempts fail
	daemon.clearFailure("/events/stream")
	if err := daemon.sendEvent("3", "task.updated", testTask("running")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		return countKeys(t, st, "notify:"+testIssue+":start") == 1
	}, "start notification after reconnect")
}

// TestColdSnapshotClaimsPromotedPlaceholder: a cold/resync snapshot must
// claim an existing promoted intake binding (empty node/task) via the shared
// normal path, linking the task and reusing the intake topic's existing root
// message instead of opening a fresh topic.
func TestColdSnapshotClaimsPromotedPlaceholder(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"), externalRoute())
	daemon := newMockDaemon()

	ctx := context.Background()
	extRoute := externalRoute()
	intake, err := st.CreateIntake(ctx, store.Intake{
		ID: "intake-1", Bot: extRoute.Bot, ChatID: extRoute.ChatID, Repo: extRoute.Repo,
		RootMessageID: "om_intake", ThreadID: "ot_intake",
		RequesterOpenID: testRequester,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The intake flow completes promotion before the daemon snapshot is
	// ever seen: the binding exists but carries no node/task yet.
	if err := st.TransitionIntake(ctx, intake.ID, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := st.CompletePromotion(ctx, intake.ID, store.Binding{
		IssueKey: "ai-daming/clickvibe#9", Bot: extRoute.Bot, ChatID: extRoute.ChatID,
		RootMessageID: "om_intake", ThreadID: "ot_intake", RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatal(err)
	}
	binding, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9")
	if err != nil {
		t.Fatal(err)
	}
	if binding.DaemonNodeID != "" || binding.TaskID != "" {
		t.Fatalf("promoted placeholder must have empty node/task: %+v", binding)
	}

	// Cold bootstrap: the very first snapshot carries the running task.
	ext := daemonclient.Task{
		ID: "t_ext", IssueKey: "ai-daming/clickvibe#9", Repo: "ai-daming/clickvibe",
		Title: "外部任务", State: "running", IssueNumber: 9,
	}
	daemon.setSnapshot([]daemonclient.Task{ext}, "7")
	startRunNode(t, svc, daemon)

	// Bootstrap persists the binding and the outbox before the cursor, so
	// wait on the cursor first to close the race, then check the binding.
	waitFor(t, st, func() bool {
		c, err := st.Cursor(ctx, testNode)
		return err == nil && c == "7"
	}, "bootstrap cursor advance to 7")
	b, err := st.BindingByIssue(ctx, "ai-daming/clickvibe#9")
	if err != nil || b.TaskID != "t_ext" || b.DaemonNodeID != testNode {
		t.Fatalf("snapshot must claim placeholder: %+v err=%v", b, err)
	}
	// The start notification reuses the existing intake root: one deduped
	// record replying in the promoted thread, never a fresh topic root.
	item, ok := notificationItem(t, st, "notify:ai-daming/clickvibe#9:start")
	if !ok {
		t.Fatalf("cold snapshot start notification missing: %v", pendingKeys(t, st))
	}
	if item.RootMessageID != "om_intake" || item.ThreadID != "ot_intake" {
		t.Fatalf("existing root must be reused: %+v", item)
	}
	if item.Root {
		t.Fatalf("snapshot claim must not open a fresh root topic: %+v", item)
	}
	if got := countKeys(t, st, "notify:ai-daming/clickvibe#9"); got != 1 {
		t.Fatalf("exactly one notification expected, got %d (%v)", got, pendingKeys(t, st))
	}
}

func TestRecoveryBroadcastScope(t *testing.T) {
	for _, tc := range []struct {
		name, source, mismatch string
		runs                   []daemonclient.TaskRun
		wantNotice, wantRole   bool
	}{
		{"task event", "task", "", []daemonclient.TaskRun{}, true, true},
		{"resync snapshot", "snapshot", "", []daemonclient.TaskRun{}, true, true},
		{"detached resync root", "root", "", []daemonclient.TaskRun{}, true, true},
		{"attention event", "attention", "", []daemonclient.TaskRun{}, true, true},
		{"attention already replaced", "attention", "attention", []daemonclient.TaskRun{}, false, false},
		{"attention revision changed", "attention", "revision", []daemonclient.TaskRun{}, false, false},
		{"snapshot detail wrong repo", "snapshot", "repo", []daemonclient.TaskRun{}, false, false},
		{"detached detail wrong issue", "root", "issue", []daemonclient.TaskRun{}, false, false},
		{"bound node mismatch", "task", "node", []daemonclient.TaskRun{}, false, false},
		{"broadcast without configured role", "task", "role", []daemonclient.TaskRun{}, true, false},
		{"task event with future-unknown run status", "task", "",
			[]daemonclient.TaskRun{{Status: "future-unknown-status"}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := testRoute("compact")
			if tc.mismatch == "role" {
				route.MergeApprovers = nil
			}
			svc, st := newTestService(t, route)
			const daemonSecret, botSecret = "synthetic-configured-daemon", "synthetic-configured-bot"
			svc.Config.Daemons = []config.Daemon{{NodeID: testNode, Token: daemonSecret}}
			svc.Config.Bots = map[string]config.Bot{testBot: {AppSecret: botSecret}}
			daemon := newMockDaemon()
			client := daemon.roundTripperClient()
			svc.Owners[testRepo] = client
			node := &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
			if tc.source != "root" {
				binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
				if tc.mismatch == "node" {
					// The placeholder already names testNode, so use a
					// different stream owner to simulate the mismatch.
					node.client = daemonclient.New("another-node", "http://in-memory", "unused", &http.Client{Transport: daemon.transport(nil)})
					svc.Owners[testRepo] = node.client
				}
				if err := st.UpdateBindingTask(t.Context(), binding.IssueKey, testNode, "t1"); err != nil {
					t.Fatal(err)
				}
			}
			eventTask := testTask(stateReconcile)
			eventTask.PRURL = ""
			eventAttention := testAttention(kindReconcile, 10, 2)
			liveTask, liveAttention := eventTask, *eventAttention
			liveTask.PendingEffect = "merge:pr/12"
			liveTask.ReconcileReason = "review request failed\npassword=\"synthetic pass phrase\" token=secret-token\r\n" +
				"Authorization: Bearer synthetic-bearer " + daemonSecret + " " + botSecret + " " + strings.Repeat("长", 3200) + " BUDGET-END"
			switch tc.mismatch {
			case "attention":
				liveAttention.ID++
			case "revision":
				liveAttention.Revision++
			case "repo":
				liveTask.Repo = "another/repo"
			case "issue":
				liveTask.IssueKey, liveTask.IssueNumber = "1b-coach/mr-1b#8", 8
			}
			daemon.setTask(liveTask, &liveAttention)
			daemon.setRuns(liveTask.ID, tc.runs, true)
			var err error
			switch tc.source {
			case "root", "snapshot":
				err = svc.processSnapshotTask(t.Context(), node, &eventTask)
			case "attention":
				err = svc.handleAttentionEvent(t.Context(), node, eventAttention)
			default:
				err = svc.processTask(t.Context(), node, &eventTask)
			}
			if err != nil {
				t.Fatal(err)
			}
			key := notifyKey(testIssue, kindReconcile, "10")
			item, ok := notificationItem(t, st, key)
			if ok != tc.wantNotice {
				t.Fatalf("notification presence = %t, want %t (%v)", ok, tc.wantNotice, pendingKeys(t, st))
			}
			if !ok {
				if countKeys(t, st, "notify:") != 0 {
					t.Fatalf("wrong-scope notification: %v", pendingKeys(t, st))
				}
				return
			}
			if tc.source == "root" && !item.Root {
				t.Fatal("detached reconcile notice did not become the root")
			}
			payload := decodePayload(t, item)
			if payload.AttentionCard == nil || payload.AttentionCard.Link != issueLink {
				t.Fatal("reconcile card lost its issue link")
			}
			body := payload.Text
			cause, _, _ := strings.Cut(body, "\n")
			if !strings.Contains(cause, "人工核对") || !strings.Contains(cause, "review request failed") ||
				strings.ContainsRune(cause, '\r') || !strings.HasSuffix(body, "\n"+issueLink) {
				t.Fatalf("unexpected diagnostic or issue link: %.200q", body)
			}
			for _, secret := range []string{"synthetic pass phrase", "secret-token", "synthetic-bearer", daemonSecret, botSecret, "BUDGET-END"} {
				if strings.Contains(body, secret) || strings.Contains(payload.AttentionCard.Core, secret) {
					t.Fatalf("notification retained %q", secret)
				}
			}
			if strings.Contains(body, "项目管理员可回复") != tc.wantRole ||
				strings.Contains(body, "/resume") != tc.wantRole ||
				strings.Contains(body, "/retry-merge") != tc.wantRole ||
				strings.Contains(body, "/cancel") != tc.wantRole {
				_, guidance, _ := strings.Cut(body, "\n")
				t.Fatalf("unexpected recovery guidance: %q", guidance)
			}
		})
	}
}

func TestRecoveryRunDiagnosticUsesFeishuBoundary(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "synthetic-run-config")
	svc, st, _ := boundRoutingHarness(t, stateRunning, nil)
	binding, err := st.BindingByIssue(t.Context(), testIssue)
	if err != nil {
		t.Fatal(err)
	}
	task := testTask(stateRunning)
	node := &nodeState{taskIndex: map[string]taskRef{
		task.ID: boundTaskRef(testRoute("compact"), binding, &task),
	}}
	data, err := json.Marshal(daemonclient.RunLifecycle{
		TaskID: task.ID, RunID: 7, Role: "worker", Status: "failed",
		Summary: "worker disconnected\npassword='synthetic run secret'\rtoken=synthetic-run-token\npassword=q7short provider synthetic-run-config",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.handleEvent(t.Context(), node, daemonclient.Event{ID: "40", Type: "run.finished", Data: data}); err != nil {
		t.Fatal(err)
	}
	item, err := st.LatestExecutionCardProgress(t.Context(), executionCardKey(testIssue))
	if err != nil {
		t.Fatal(err)
	}
	card := decodePayload(t, item).IntakeCard
	if card == nil || len(card.Workers) != 1 || len(card.ExecutionSteps) != 1 {
		t.Fatalf("unexpected execution card: %+v", card)
	}
	for _, text := range []string{card.ExecutionSteps[0].Text, card.Workers[0].Activity} {
		if !strings.Contains(text, "worker disconnected") || strings.ContainsAny(text, "\r\n") ||
			strings.Contains(text, "synthetic") || strings.Contains(text, "q7short") {
			t.Fatalf("unsafe diagnostic: %q", text)
		}
	}
}

func TestTransportNoticeStreamToCardOutbox(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	clock := newFakeClock()
	svc.Now = clock.Now
	daemon := newMockDaemon()
	ctx := t.Context()
	seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	running := testTask(stateRunning)
	daemon.setTask(running, nil)
	daemon.setSnapshot([]daemonclient.Task{running}, "10")
	startRunNode(t, svc, daemon)

	waitCursor := func(want string) {
		t.Helper()
		waitFor(t, st, func() bool {
			cursor, err := st.Cursor(ctx, testNode)
			return err == nil && cursor == want
		}, "SSE cursor "+want)
	}
	waitCursor("10")
	send := func(id, kind, action string) {
		t.Helper()
		err := daemon.sendEvent(id, "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Label: "组件接入",
			Type: kind, Action: action, TS: clock.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		waitCursor(id)
	}

	anchor := executionCardKey(testIssue)
	send("11", "bash", "bash go test ./...")
	_, before := latestExecutionCard(t, st, anchor)
	send("12", "transport_notice", "reconnect 2/5")
	send("13", "transport_notice", "reconnect 3/5")
	send("14", "transport_notice", "reconnect 2/5")
	send("15", "transport_notice", "fallback https")
	send("16", "transport_notice", "fallback https")
	send("17", "transport_notice", "reconnect 4/5")
	send("18", "transport_notice", "fallback https://example.invalid/private")
	send("19", "future_notice", "fallback https")
	send("20", "transport_notice", "fallback Bearer private")

	item, after := latestExecutionCard(t, st, anchor)
	// Issue #440: transport notices roll onto the single chronology with
	// their fixed safe labels, prefixed by the actor.
	got := stepTexts(after.IntakeCard.ExecutionSteps)
	if len(got) < 3 || !slices.Equal(got[len(got)-3:], []string{
		"🛠️ 组件接入 · 连接重试中（2/5）", "🛠️ 组件接入 · 已切换至 HTTPS 传输", "🛠️ 组件接入 · 传输方式降级",
	}) || len(after.IntakeCard.Groups) != 0 {
		t.Fatalf("notice window = %+v, steps = %+v", after.IntakeCard.Groups, after.IntakeCard.ExecutionSteps)
	}
	if !slices.Equal(before.IntakeCard.Workers, after.IntakeCard.Workers) ||
		after.IntakeCard.Anchor != anchor || after.IntakeCard.Finished {
		t.Fatalf("transport notices changed worker rows or card lifecycle: %+v", after.IntakeCard)
	}
	if item.Key != anchor+"/update/18" || countKeys(t, st, anchor) != 4 {
		t.Fatalf("unexpected outbox snapshots: %v", pendingKeys(t, st))
	}
}

// TestTransportNoticeCrossWindowGroupsIdenticalNotices drives the real SSE
// dispatch end to end: with the existing five-second throttle intact, an
// accepted notice after the window must share the durable outbox timeline
// group of the identical preceding notice from the same task and actor
// (first time, latest time, accepted count), while a same-label actor of a
// distinct identity keeps its own group.
func TestTransportNoticeCrossWindowGroupsIdenticalNotices(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	clock := newFakeClock()
	svc.Now = clock.Now
	daemon := newMockDaemon()
	ctx := t.Context()
	seedBinding(t, st, testIssue, testRequester, stateRunning)
	if err := st.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	running := testTask(stateRunning)
	daemon.setTask(running, nil)
	daemon.setSnapshot([]daemonclient.Task{running}, "10")
	startRunNode(t, svc, daemon)

	waitCursor := func(want string) {
		t.Helper()
		waitFor(t, st, func() bool {
			cursor, err := st.Cursor(ctx, testNode)
			return err == nil && cursor == want
		}, "SSE cursor "+want)
	}
	waitCursor("10")
	anchor := executionCardKey(testIssue)
	t0 := clock.Now()
	notice := func(id, actor string, run int64, advance time.Duration) {
		t.Helper()
		clock.Advance(advance)
		err := daemon.sendEvent(id, "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: run, ActorID: actor, Label: "组件接入",
			Type: "transport_notice", Action: "reconnect 2/5", TS: clock.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		waitCursor(id)
	}
	if err := daemon.sendEvent("11", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Label: "组件接入",
		Type: "thinking", AnalysisSummary: "正在核对执行结果", TS: t0,
	}); err != nil {
		t.Fatal(err)
	}
	waitCursor("11")
	notice("12", "w-1", 8, 0)             // t0: accepted, opens the group
	notice("13", "w-1", 8, 4*time.Second) // t4: inside the throttle window, no snapshot
	notice("14", "w-1", 8, 1*time.Second) // t5: window expired, joins the group
	notice("15", "w-2", 9, 0)             // same label, distinct actor: separate group

	if countKeys(t, st, anchor+"/update/13") != 0 {
		t.Fatalf("throttled notice persisted a snapshot: %v", pendingKeys(t, st))
	}
	item, card := latestExecutionCard(t, st, anchor)
	if item.Key != anchor+"/update/15" || countKeys(t, st, anchor+"/update/") != 3 {
		t.Fatalf("unexpected snapshots: %s (%v)", item.Key, pendingKeys(t, st))
	}
	// Issue #440: notice counts and time ranges survive on the single
	// chronology; the same-label distinct actor keeps its own entry and the
	// actor's own adjacent notice repeats still fold.
	steps := card.IntakeCard.ExecutionSteps
	var fold *store.ExecutionStep
	for i := range steps {
		if steps[i].Text == "🛠️ 组件接入 · 连接重试中（2/5）" && steps[i].Count == 2 && steps[i].Notice.ActorID == "w-1" {
			fold = &steps[i]
		}
	}
	if len(card.IntakeCard.Groups) != 0 || fold == nil ||
		!fold.Since.Equal(t0) || !fold.At.Equal(t0.Add(5*time.Second)) ||
		!slices.ContainsFunc(steps, func(step store.ExecutionStep) bool {
			return step.Notice.ActorID == "w-2" && step.Text == "🛠️ 组件接入 · 连接重试中（2/5）" && step.Count == 0 &&
				step.Since.IsZero() && step.At.Equal(t0.Add(5*time.Second))
		}) {
		t.Fatalf("consecutive notice lost its time range and count: %+v", steps)
	}
}

func TestTransportNoticeSuppressionScopeExpiryAndReplay(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	clock := newFakeClock()
	svc.Now = clock.Now
	otherIssue := "1b-coach/mr-1b#8"
	tasks := map[string]taskRef{
		"t1":    {issueKey: testIssue, state: stateRunning, mode: "compact"},
		"t2":    {issueKey: otherIssue, state: stateRunning, mode: "compact"},
		"quiet": {issueKey: "1b-coach/mr-1b#9", state: stateRunning, mode: "quiet"},
	}
	node := &nodeState{taskIndex: tasks}
	send := func(id, task, actor string, run int64, action string) {
		t.Helper()
		sendRunFrame(t, svc, node, id, "run.progress", daemonclient.Progress{
			TaskID: task, Role: "worker", ActorID: actor, RunID: run,
			Label: "同名", Type: "transport_notice", Action: action, TS: clock.Now(),
		})
	}
	send("21", "t1", "a", 8, "reconnect 1/5")
	send("22", "t1", "b", 9, "reconnect 1/5")
	send("23", "t2", "a", 8, "reconnect 1/5")
	send("24", "t1", "", 8, "reconnect 2/5")
	send("25", "t1", "", 9, "reconnect 2/5")
	send("26", "t1", "", 9, "reconnect 3/5")
	send("27", "quiet", "a", 8, "reconnect 1/5")
	if got := countKeys(t, st, executionCardKey(tasks["quiet"].issueKey)); got != 0 {
		t.Fatalf("quiet route emitted %d snapshots", got)
	}
	anchor := executionCardKey(testIssue)
	item, card := latestExecutionCard(t, st, anchor)
	// Issue #440: notices roll onto the per-identity chronology entries;
	// actor a and legacy run 9 stay apart by identity.
	a, b := false, false
	for _, step := range card.IntakeCard.ExecutionSteps {
		if step.Notice.ActorID == "a" && step.Notice.RunID == 8 {
			a = true
		}
		if step.Notice.ActorID == "" && step.Notice.Role == "worker" && step.Notice.RunID == 9 {
			b = true
		}
	}
	if !a || !b || item.Key != anchor+"/update/25" || len(card.IntakeCard.Workers) != 0 {
		t.Fatalf("suppression crossed actor or legacy run identities: %s %+v", item.Key, card.IntakeCard.ExecutionSteps)
	}
	// The other task's card keeps its own notice — as a chronology step now.
	if _, other := latestExecutionCard(t, st, executionCardKey(otherIssue)); len(other.IntakeCard.ExecutionSteps) != 1 ||
		!strings.HasSuffix(other.IntakeCard.ExecutionSteps[0].Text, "连接重试中（1/5）") {
		t.Fatalf("suppression crossed tasks: %+v", other.IntakeCard.ExecutionSteps)
	}

	// A cache reset still leaves the durable event-ID guard in place.
	node = &nodeState{taskIndex: tasks}
	send("25", "t1", "", 9, "reconnect 2/5")
	if replay, _ := latestExecutionCard(t, st, anchor); replay.ID != item.ID {
		t.Fatalf("replayed event added snapshot %s", replay.Key)
	}
	send("28", "t1", "a", 8, "reconnect 2/5")
	clock.Advance(transportNoticeWindow)
	send("29", "t1", "a", 8, "reconnect 3/5")
	if latest, _ := latestExecutionCard(t, st, anchor); latest.Key != anchor+"/update/29" {
		t.Fatalf("expired window suppressed notice: %s", latest.Key)
	}
	_, card = latestExecutionCard(t, st, anchor)
	// 29 joins the actor's still-young sequence; 28's actorless replay keeps
	// its own identity entry — folding stays within one executor and a
	// legacy actorless frame is never misattributed into an actor's fold.
	actorTexts := make([]string, 0, 4)
	actorless28 := false
	for i := range card.IntakeCard.ExecutionSteps {
		step := &card.IntakeCard.ExecutionSteps[i]
		if step.Notice.ActorID == "a" && step.Notice.RunID == 8 {
			actorTexts = append(actorTexts, step.Text)
		}
		if step.Notice.ActorID == "" && step.Notice.RunID == 8 &&
			strings.HasSuffix(step.Text, "连接重试中（2/5）") {
			actorless28 = true
		}
	}
	if !slices.Equal(actorTexts, []string{
		"🛠️ 同名 · 连接重试中（1/5）", "🛠️ 同名 · 连接重试中（2/5）", "🛠️ 同名 · 连接重试中（3/5）",
	}) || !actorless28 {
		t.Fatalf("fold and rolling chronology = %+v", card.IntakeCard.ExecutionSteps)
	}
}

func TestTransportNoticeStoreFailureStaysReplayable(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	node := &nodeState{taskIndex: map[string]taskRef{
		"t1": {issueKey: testIssue, state: stateRunning, mode: "compact"},
	}}
	data, err := json.Marshal(daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1",
		Type: "transport_notice", Action: "reconnect 1/5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER reject_transport_snapshot BEFORE INSERT ON outbox " +
			"BEGIN SELECT RAISE(ABORT, 'test transport snapshot failure'); END")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	event := daemonclient.Event{ID: "201", Type: "run.progress", Data: data}
	for range 2 {
		if err := svc.handleEvent(t.Context(), node, event); err == nil || !strings.Contains(err.Error(), "test transport snapshot failure") {
			t.Fatalf("store failure should propagate on each delivery, got %v", err)
		}
	}
	if err := st.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("DROP TRIGGER reject_transport_snapshot")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.handleEvent(t.Context(), node, event); err != nil {
		t.Fatal(err)
	}
	_, payload := latestExecutionCard(t, st, executionCardKey(testIssue))
	if payload.IntakeCard.LastExecutionEvent != 201 {
		t.Fatalf("failed write prevented replay: %+v", payload.IntakeCard)
	}
}

func TestTransportNoticeTimelineOnlyAndLifecycleAdmission(t *testing.T) {
	at := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	anchor := executionCardKey(testIssue)
	seed := func(t *testing.T, st *store.Store, state string, finished bool, workers []store.ExecutionWorker) *nodeState {
		t.Helper()
		payload, err := json.Marshal(store.OutboundPayload{IntakeCard: &store.IntakeCard{
			Anchor: anchor, CardOnly: true, Phase: state, Finished: finished, WaitingForInput: state == stateNeedsInput,
			LastExecutionEvent: 100, Workers: workers,
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{Key: anchor, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		return &nodeState{taskIndex: map[string]taskRef{
			"t1": {issueKey: testIssue, state: state, mode: "compact", rootMessage: "om_root"},
		}}
	}
	frame := func(t *testing.T, svc *Service, n *nodeState, id, role string, run int64, actor string, attempt int64, action string) {
		t.Helper()
		sendRunFrame(t, svc, n, id, "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: role, RunID: run, ActorID: actor, Attempt: attempt, Label: "组件接入",
			Type: "transport_notice", Action: action, TS: at,
		})
	}

	t.Run("lead notice renders while active", func(t *testing.T) {
		svc, st := newTestService(t, testRoute("compact"))
		running := store.ExecutionWorker{RunID: 8, ActorID: "w-1", Label: "组件接入",
			Title: "🛠️ 组件接入", Status: "running", Activity: "正在分析", UpdatedAt: at}
		node := seed(t, st, stateRunning, false, []store.ExecutionWorker{running})
		frame(t, svc, node, "101", "lead", 8, "", 0, "reconnect 1/5")
		item, card := latestExecutionCard(t, st, anchor)
		if item.Key != anchor+"/update/101" || card.IntakeCard.LastExecutionEvent != 101 {
			t.Fatalf("snapshot = %s event %d", item.Key, card.IntakeCard.LastExecutionEvent)
		}
		if !slices.Equal(card.IntakeCard.Workers, []store.ExecutionWorker{running}) {
			t.Fatalf("transport changed worker rows: %+v", card.IntakeCard.Workers)
		}
		if !slices.Equal(stepTexts(card.IntakeCard.ExecutionSteps), []string{"Lead · 连接重试中（1/5）"}) {
			t.Fatalf("lead notice steps = %+v", card.IntakeCard.ExecutionSteps)
		}
	})

	t.Run("lead and late workers stay out during wait", func(t *testing.T) {
		svc, st := newTestService(t, testRoute("compact"))
		actorRow := store.ExecutionWorker{RunID: 8, ActorID: "w-1", Turn: 2, Label: "组件接入",
			Title: "🛠️ 组件接入（第 2 轮）", Status: "completed", Activity: "交付完成", UpdatedAt: at}
		legacyRow := store.ExecutionWorker{RunID: 7, Label: "组件接入", Title: "🛠️ 组件接入",
			Status: "completed", Activity: "交付完成", UpdatedAt: at}
		live := store.ExecutionWorker{RunID: 9, ActorID: "w-2", Turn: 1, Title: "🛠️ 组件接入",
			Status: "running", Activity: "正在分析", UpdatedAt: at}
		workers := []store.ExecutionWorker{actorRow, legacyRow, live}
		node := seed(t, st, stateNeedsInput, true, workers)
		// Issue #417: the closed waiting card is frozen — no transport
		// notice, live or late, patches it, and the seeded snapshot stays
		// byte-identical across every frame.
		frame(t, svc, node, "101", "lead", 8, "", 0, "reconnect 1/5")
		frame(t, svc, node, "100", "worker", 9, "w-2", 1, "fallback https") // already persisted event
		// Older actor turn.
		frame(t, svc, node, "102", "worker", 8, "w-1", 1, "reconnect 1/5")
		// Terminal same-run.
		frame(t, svc, node, "103", "worker", 8, "w-1", 2, "reconnect 2/5")
		// Superseded run.
		frame(t, svc, node, "104", "worker", 7, "w-1", 2, "reconnect 3/5")
		// A legacy run-only row proves the terminal outcome for a new actor id.
		frame(t, svc, node, "105", "worker", 7, "w-9", 0, "reconnect 4/5")
		// A live worker's notice: frozen like the rest while the Lead
		// awaits input.
		frame(t, svc, node, "106", "worker", 9, "w-2", 1, "reconnect 1/5")
		if n := countKeys(t, st, anchor); n != 1 {
			t.Fatalf("late frames created snapshots: %v", pendingKeys(t, st))
		}
		item, card := latestExecutionCard(t, st, anchor)
		if item.Key != anchor || card.IntakeCard.LastExecutionEvent != 100 {
			t.Fatalf("frozen waiting card moved: %s event %d", item.Key, card.IntakeCard.LastExecutionEvent)
		}
		if !slices.Equal(card.IntakeCard.Workers, workers) {
			t.Fatalf("transport changed or refolded worker rows: %+v", card.IntakeCard.Workers)
		}
		if len(card.IntakeCard.ExecutionSteps) != 0 {
			t.Fatalf("notice steps = %+v", card.IntakeCard.ExecutionSteps)
		}
		if !card.IntakeCard.Finished || !card.IntakeCard.WaitingForInput ||
			card.IntakeCard.Phase != stateNeedsInput {
			t.Fatalf("transport changed the waiting card: %+v", card)
		}
	})

	t.Run("admission precedes the resume filter", func(t *testing.T) {
		svc, st := newTestService(t, testRoute("compact"))
		finished := store.ExecutionWorker{RunID: 8, ActorID: "w-1", Turn: 1, Label: "组件接入",
			Title: "🛠️ 组件接入", Status: "completed", Activity: "交付完成", UpdatedAt: at}
		live := store.ExecutionWorker{RunID: 9, ActorID: "w-2", Turn: 1, Label: "组件接入",
			Title: "🛠️ 组件接入", Status: "running", Activity: "正在分析", UpdatedAt: at}
		node := seed(t, st, stateNeedsInput, true, []store.ExecutionWorker{finished, live})
		// The task resumed before this card was updated.
		ref := node.taskIndex["t1"]
		ref.state = stateRunning
		node.taskIndex["t1"] = ref
		frame(t, svc, node, "107", "worker", 8, "w-1", 1, "reconnect 1/5")
		if n := countKeys(t, st, anchor); n != 1 {
			t.Fatalf("late frame after resume created a snapshot: %v", pendingKeys(t, st))
		}
		frame(t, svc, node, "108", "worker", 10, "w-3", 1, "fallback https")
		if n := countKeys(t, st, anchor+"/resume/"); n != 1 {
			t.Fatalf("resume snapshots = %d (%v)", n, pendingKeys(t, st))
		}
		item, err := st.LatestExecutionCardProgress(t.Context(), anchor)
		if err != nil {
			t.Fatal(err)
		}
		card := decodePayload(t, item).IntakeCard
		if item.Key != card.Anchor || !strings.HasPrefix(item.Key, anchor+"/resume/") || card.Finished {
			t.Fatalf("resume snapshot = %s finished=%v", item.Key, card.Finished)
		}
		if !slices.Equal(card.Workers, []store.ExecutionWorker{live}) {
			t.Fatalf("resume rows = %+v, want the running row only", card.Workers)
		}
		if got := timelineTexts(card); !slices.Equal(got, []string{
			executionResumedText, "🛠️ 组件接入 · 已切换至 HTTPS 传输",
		}) {
			t.Fatalf("resume timeline = %q", got)
		}
	})
}

// dashboardSignal returns nil when a dashboard signal arrives within the
// window and a sentinel error when the window expires quietly.
func dashboardSignal(t *testing.T, svc *Service, window time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()
	err := svc.DashboardRefresh(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return errQuietWindow
	}
	if err != nil {
		t.Fatalf("dashboard wait: %v", err)
	}
	return nil
}

// errQuietWindow marks a signal window that expired without a wake-up.
var errQuietWindow = errors.New("no dashboard signal within the window")

// TestDashboardSignalCoalescing pins the nonblocking capacity-one contract:
// bursts collapse into one pending signal, the signal is preserved across
// consumes (nothing is lost during an in-flight refresh), notification
// never blocks even when the channel is full, and a quiet wait surfaces
// only through context cancellation.
func TestDashboardSignalCoalescing(t *testing.T) {
	svc := &Service{}
	// A burst of notifications must coalesce and never block.
	for i := 0; i < 100; i++ {
		svc.NotifyDashboardRefresh()
	}
	if err := dashboardSignal(t, svc, 2*time.Second); err != nil {
		t.Fatalf("first signal after burst: %v", err)
	}
	// Exactly one pending signal: the next wait is quiet.
	if err := dashboardSignal(t, svc, 150*time.Millisecond); !errors.Is(err, errQuietWindow) {
		t.Fatalf("burst must coalesce to one signal: %v", err)
	}
	// A signal arriving "during a refresh" stays pending for the next pass.
	svc.NotifyDashboardRefresh()
	svc.NotifyDashboardRefresh()
	if err := dashboardSignal(t, svc, 2*time.Second); err != nil {
		t.Fatalf("preserved signal: %v", err)
	}
	if err := dashboardSignal(t, svc, 150*time.Millisecond); !errors.Is(err, errQuietWindow) {
		t.Fatalf("two notifications must stay one pending signal: %v", err)
	}
	// Shutdown surfaces through the context.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := svc.DashboardRefresh(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
}

// TestDashboardSignalTriggers pins the event-source contract on the live
// node loop: the startup snapshot and every task.updated /
// attention.changed frame (open or resolved) wake the dashboard, while
// run.progress frames — including transport notices — never do.
func TestDashboardSignalTriggers(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	seedBinding(t, st, testIssue, testRequester, "")
	if err := st.UpdateBindingTask(context.Background(), testIssue, testNode, "t1"); err != nil {
		t.Fatal(err)
	}
	daemon.setTask(testTask("needs_input"), testAttention("needs_input", 10, 2))
	daemon.setSnapshot(nil, "1")
	startRunNode(t, svc, daemon)

	// Startup bootstrap wakes the dashboard exactly once.
	if err := dashboardSignal(t, svc, 3*time.Second); err != nil {
		t.Fatalf("startup signal: %v", err)
	}
	if err := dashboardSignal(t, svc, 200*time.Millisecond); !errors.Is(err, errQuietWindow) {
		t.Fatalf("startup must not loop signals: %v", err)
	}

	// task.updated wakes the dashboard.
	if err := daemon.sendEvent("2", "task.updated", testTask("needs_input")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		c, err := st.Cursor(context.Background(), testNode)
		return err == nil && c == "2"
	}, "task frame consumed")
	if err := dashboardSignal(t, svc, 3*time.Second); err != nil {
		t.Fatalf("task.updated signal: %v", err)
	}

	// Progress frames never wake the dashboard: drain nothing, then prove
	// the quiet window.
	for i := 0; i < 3; i++ {
		if err := daemon.sendEvent(fmt.Sprintf("%d", 10+i), "run.progress", daemonclientProgress(1, int64(1000*(i+1)))); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, st, func() bool {
		c, err := st.Cursor(context.Background(), testNode)
		return err == nil && c == "12"
	}, "progress frames consumed")
	if err := dashboardSignal(t, svc, 400*time.Millisecond); !errors.Is(err, errQuietWindow) {
		t.Fatalf("run.progress must not signal the dashboard: %v", err)
	}

	// SSE resync reception wakes the dashboard (the following snapshot may
	// change what the card should show).
	if err := daemon.sendFrame("id: 30\nevent: resync\ndata: {}\n\n"); err != nil {
		t.Fatal(err)
	}
	if err := dashboardSignal(t, svc, 3*time.Second); err != nil {
		t.Fatalf("resync signal: %v", err)
	}
	// The resync bootstrap rewinds to the snapshot cursor; wait for it so
	// the next frame cannot race the retired stream connection.
	waitFor(t, st, func() bool {
		c, err := st.Cursor(context.Background(), testNode)
		return err == nil && c == "1"
	}, "resync snapshot consumed")

	// attention.changed — including the resolved frame — wakes the
	// dashboard: resolution is what moves the card to its green empty view.
	resolved := testAttention("needs_input", 10, 2)
	resolved.Status = "resolved"
	// The retired stream connection tears down asynchronously; give it the
	// window before feeding the next frame so the mock cannot drop it.
	time.Sleep(300 * time.Millisecond)
	if err := daemon.sendEvent("20", "attention.changed", resolved); err != nil {
		t.Fatal(err)
	}
	waitFor(t, st, func() bool {
		c, err := st.Cursor(context.Background(), testNode)
		return err == nil && c == "20"
	}, "attention frame consumed")
	if err := dashboardSignal(t, svc, 3*time.Second); err != nil {
		t.Fatalf("attention.changed signal: %v", err)
	}
}

func TestMergedCardLifecycleStatsGuards(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		existing   bool
		wantGETs   int
	}{
		{"eligible", "compact", true, 1},
		{"quiet with an existing card", "quiet", true, 0},
		{"absent card", "compact", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			route := testRoute(tc.mode)
			svc, db := newTestService(t, route)
			binding := seedBinding(t, db, testIssue, testRequester, stateRunning)
			running := testTask(stateRunning)
			if err := db.UpdateBindingTask(ctx, testIssue, testNode, running.ID); err != nil {
				t.Fatal(err)
			}
			merged := testTask(stateMerged)
			merged.Revision = running.Revision + 1
			gets := 0
			client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
				Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
					gets++
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+merged.ID {
						t.Errorf("unexpected task request %s %s", r.Method, r.URL.Path)
					}
					writeJSON(w, http.StatusOK, daemonclient.TaskDetail{
						Task: merged, Runs: []daemonclient.TaskRun{{Role: "lead", DurationMS: 60_000}},
					})
				}),
			})
			svc.Owners[testRepo] = client
			node := &nodeState{
				client: client, taskIndex: make(map[string]taskRef),
				revs: make(map[string]int64), progress: make(map[string]*progressWindow),
			}
			send := func(id, kind string, payload any) {
				t.Helper()
				data, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.handleEvent(ctx, node, daemonclient.Event{ID: id, Type: kind, Data: data}); err != nil {
					t.Fatal(err)
				}
			}

			if tc.existing {
				// A quiet route can inherit a card created before its mode changed.
				ref := boundTaskRef(testRoute("compact"), binding, &running)
				if err := svc.recordExecutionLine(ctx, ref, "1", "started", "", time.Time{}, nil, nil); err != nil {
					t.Fatal(err)
				}
				send("2", "task.updated", running)
				progress := daemonclient.Progress{TaskID: running.ID, Role: "worker", RunID: 1, Type: "thinking"}
				lifecycle := daemonclient.RunLifecycle{TaskID: running.ID, Role: "worker", RunID: 1}
				send("3", "run.started", lifecycle)
				send("4", "run.progress", progress)
				lifecycle.Status = "done"
				send("5", "run.finished", lifecycle)
				if gets != 0 {
					t.Fatalf("active state and run frames triggered %d GETs", gets)
				}
			}
			send("6", "task.updated", merged)
			send("7", "task.updated", merged)
			if tc.wantGETs != 0 {
				// Leave the merged receipt behind a newer card snapshot. Model
				// a replay after restarting the revision index.
				cancelled := testTask(stateCancelled)
				cancelled.Revision = merged.Revision + 1
				send("8", "task.updated", cancelled)
				clear(node.revs)
				send("9", "task.updated", merged)
			}
			if gets != tc.wantGETs {
				t.Fatalf("task detail GETs = %d, want %d", gets, tc.wantGETs)
			}
			if _, err := db.OutboxItem(ctx, notifyKey(testIssue, "merged", "")); err != nil {
				t.Fatalf("merged delivery notice: %v", err)
			}
		})
	}
}

// TestMergedPartialDeliveryNoticeAndCard pins the partial-delivery wording
// end to end (issue #478): a merged task carrying a partial_delivery record
// announces the partial delivery — the PR merged, the source Issue stays
// open — and its execution card closes with the partial-delivery final text
// plus the partial flag on the persisted snapshot, while an ordinary merged
// task keeps the completed-delivery wording and leaves the flag unset.
func TestMergedPartialDeliveryNoticeAndCard(t *testing.T) {
	for _, tc := range []struct {
		name          string
		partial       bool
		wantFinal     string
		wantNotice    string
		wantNoticeNot string
	}{
		{
			name: "ordinary merged", wantFinal: "已合并交付",
			wantNotice: "🎉 已合并交付，本次需求完成。", wantNoticeNot: "部分交付",
		},
		{
			name: "partial delivery", partial: true, wantFinal: "已合并（部分交付）",
			wantNotice: "✅ PR 已合并，本轮为部分交付：源 Issue 保持打开，剩余事项见 PR 描述；如需开始下一轮，请回复 /continue。", wantNoticeNot: "本次需求完成",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, st := newTestService(t, testRoute("compact"))
			binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
			running := testTask(stateRunning)
			if err := st.UpdateBindingTask(ctx, testIssue, testNode, running.ID); err != nil {
				t.Fatal(err)
			}
			// A merged final only renders onto an existing progress card; a
			// merged task with no card history stays notice-only (issue #417).
			ref := boundTaskRef(testRoute("compact"), binding, &running)
			if err := svc.recordExecutionLine(ctx, ref, "1", "started", "", time.Time{}, nil, nil); err != nil {
				t.Fatal(err)
			}
			merged := testTask(stateMerged)
			merged.Revision = running.Revision + 1
			if tc.partial {
				merged.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12, Remaining: "- [ ] 真实机构验收"}
			}
			client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
				Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, http.StatusOK, daemonclient.TaskDetail{
						Task: merged, Runs: []daemonclient.TaskRun{{Role: "lead", DurationMS: 60_000}},
					})
				}),
			})
			svc.Owners[testRepo] = client
			node := &nodeState{
				client: client, taskIndex: make(map[string]taskRef),
				revs: make(map[string]int64), progress: make(map[string]*progressWindow),
			}
			send := func(id, kind string, payload any) {
				t.Helper()
				data, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.handleEvent(ctx, node, daemonclient.Event{ID: id, Type: kind, Data: data}); err != nil {
					t.Fatal(err)
				}
			}
			send("2", "task.updated", running)
			send("3", "task.updated", merged)

			notice, err := st.OutboxItem(ctx, notifyKey(testIssue, "merged", ""))
			if err != nil {
				t.Fatalf("merged delivery notice: %v", err)
			}
			text := decodePayload(t, notice).Text
			if !strings.Contains(text, tc.wantNotice) || strings.Contains(text, tc.wantNoticeNot) {
				t.Fatalf("merged notice = %q, want %q without %q", text, tc.wantNotice, tc.wantNoticeNot)
			}

			_, card := latestExecutionCard(t, st, executionCardKey(testIssue))
			if card.Text != tc.wantFinal {
				t.Fatalf("merged final text = %q, want %q", card.Text, tc.wantFinal)
			}
			if card.IntakeCard == nil || card.IntakeCard.Phase != stateMerged || !card.IntakeCard.Finished ||
				card.IntakeCard.PartialDelivery != tc.partial {
				t.Fatalf("merged snapshot = %+v, want a finished merged card with partial=%t", card.IntakeCard, tc.partial)
			}
		})
	}
}

func TestExecutionUsageOnlyProgressSnapshot(t *testing.T) {
	svc, db := newTestService(t, testRoute("compact"))
	anchor := executionCardKey(testIssue)
	node := &nodeState{taskIndex: map[string]taskRef{
		"t1": {taskID: "t1", issueKey: testIssue, state: stateRunning, mode: "compact"},
	}}
	send := func(id, event string, payload any) {
		t.Helper()
		sendRunFrame(t, svc, node, id, event, payload)
	}
	send("11", "run.started", daemonclient.RunLifecycle{
		TaskID: "t1", RunID: 8, Role: "worker", ActorID: "w-1", Label: "组件接入",
	})
	_, before := latestExecutionCard(t, db, anchor)
	send("12", "run.progress", map[string]any{
		"task_id": "t1", "run_id": 8, "role": "worker", "tokens_in": 1200,
	})
	item, after := latestExecutionCard(t, db, anchor)
	if item.Key != anchor+"/update/12" {
		t.Fatalf("counter-only frame should checkpoint usage, latest snapshot is %s", item.Key)
	}
	if !slices.Equal(before.IntakeCard.Workers, after.IntakeCard.Workers) {
		t.Fatalf("counter-only frame changed workers: %+v", after.IntakeCard.Workers)
	}
}

func TestExecutionUsageLifecycleSSE(t *testing.T) {
	svc, db := newTestService(t, testRoute("compact"))
	clock := newFakeClock()
	svc.Now = clock.Now
	originalTick := defaultProgressFlushEvery
	defaultProgressFlushEvery = 5 * time.Millisecond
	t.Cleanup(func() { defaultProgressFlushEvery = originalTick })
	ctx := t.Context()
	running := testTask(stateRunning)
	seedBinding(t, db, testIssue, testRequester, stateRunning)
	if err := db.UpdateBindingTask(ctx, testIssue, testNode, running.ID); err != nil {
		t.Fatal(err)
	}
	daemon := newMockDaemon()
	daemon.setTask(running, nil)
	daemon.setSnapshot([]daemonclient.Task{running}, "10")
	startRunNode(t, svc, daemon)

	waitCursor := func(id string) {
		t.Helper()
		waitFor(t, db, func() bool {
			cursor, err := db.Cursor(ctx, testNode)
			return err == nil && cursor == id
		}, "SSE cursor "+id)
	}
	waitCursor("10")
	send := func(id, event string, payload map[string]any) {
		t.Helper()
		payload["task_id"] = running.ID
		if err := daemon.sendEvent(id, event, payload); err != nil {
			t.Fatal(err)
		}
		waitCursor(id)
	}
	anchor := executionCardKey(testIssue)
	flush := func(eventID string) {
		t.Helper()
		clock.Advance(store.ExecutionHeartbeatInterval)
		waitFor(t, db, func() bool {
			_, err := db.OutboxItem(ctx, anchor+"/update/"+eventID)
			return err == nil
		}, "coalesced heartbeat "+eventID)
	}
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	send("11", "run.model_resolved", map[string]any{
		"run_id": 8, "role": "worker", "model": "old-model",
	})
	send("12", "run.progress", map[string]any{
		"run_id": 8, "role": "worker", "tokens_in": 1600, "tokens_out": 60,
	})
	if _, err := db.LatestExecutionCardProgress(ctx, anchor); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("metadata/counters created an execution card: %v", err)
	}
	send("13", "run.started", map[string]any{
		"run_id": 8, "role": "worker", "actor_id": "w-a", "label": "同名", "attempt": 1,
		"model": "default", "started_at": at,
	})
	send("14", "run.progress", map[string]any{
		"run_id": 8, "role": "worker", "actor_id": "w-a", "type": "thinking", "ts": at.Add(time.Second),
	})
	flush("14")
	_, beforeFold := latestExecutionCard(t, db, anchor)
	send("15", "run.progress", map[string]any{
		"run_id": 8, "role": "worker", "actor_id": "w-a", "type": "thinking", "ts": at.Add(2 * time.Second),
		"tokens_in": 1200, "tokens_out": 70,
	})
	flush("15")
	item, afterFold := latestExecutionCard(t, db, anchor)
	if item.Key != anchor+"/update/15" || len(afterFold.IntakeCard.Workers) != len(beforeFold.IntakeCard.Workers) ||
		afterFold.IntakeCard.Workers[0].Activity != beforeFold.IntakeCard.Workers[0].Activity ||
		!afterFold.IntakeCard.ActiveRuns[0].LastObservedAt.Equal(at.Add(2*time.Second)) ||
		!reflect.DeepEqual(beforeFold.IntakeCard.Groups, afterFold.IntakeCard.Groups) {
		t.Fatalf("folded activity should checkpoint counters only: %s %+v", item.Key, afterFold.IntakeCard)
	}
	send("16", "run.progress", map[string]any{
		"run_id": 8, "role": "worker", "tokens_in": 1200, "tokens_out": 70,
	})
	item, _ = latestExecutionCard(t, db, anchor)
	if item.Key != anchor+"/update/15" {
		t.Fatalf("lower usage replay wrote another snapshot: %s", item.Key)
	}
	send("17", "run.started", map[string]any{
		"run_id": 9, "role": "worker", "actor_id": "w-b", "label": "同名", "attempt": 1, "model": "b-model",
	})
	send("18", "run.finished", map[string]any{
		"run_id": 8, "role": "worker", "actor_id": "w-a", "attempt": 1, "status": "failed",
		"tokens_in": 1500, "finished_at": at.Add(3 * time.Second),
	})
	send("19", "run.started", map[string]any{
		"run_id": 10, "role": "worker", "actor_id": "w-a", "label": "同名", "attempt": 2,
		"model": "new-model", "started_at": at.Add(4 * time.Second),
	})
	_, current := latestExecutionCard(t, db, anchor)
	send("20", "run.progress", map[string]any{
		"run_id": 8, "role": "worker", "type": "thinking", "ts": at.Add(5 * time.Second),
		"tokens_in": 1900, "tokens_out": 80,
	})
	flush("20")
	item, late := latestExecutionCard(t, db, anchor)
	if item.Key != anchor+"/update/20" || !slices.Equal(current.IntakeCard.Workers, late.IntakeCard.Workers) ||
		!reflect.DeepEqual(current.IntakeCard.Groups, late.IntakeCard.Groups) {
		t.Fatalf("older Worker usage should checkpoint without changing current-round presentation: %s %+v", item.Key, late.IntakeCard)
	}
	send("21", "run.finished", map[string]any{
		"run_id": 8, "role": "worker", "actor_id": "w-a", "label": "过时", "attempt": 1,
		"status": "failed", "finished_at": at.Add(6 * time.Second), "tokens_out": 75,
	})
	item, calibrated := latestExecutionCard(t, db, anchor)
	if item.Key != anchor+"/update/21" || !slices.Equal(current.IntakeCard.Workers, calibrated.IntakeCard.Workers) ||
		!reflect.DeepEqual(current.IntakeCard.Groups, calibrated.IntakeCard.Groups) {
		t.Fatalf("older terminal calibration changed current presentation: %s %+v", item.Key, calibrated.IntakeCard)
	}
	send("22", "run.finished", map[string]any{
		"run_id": 21, "role": "lead", "model": "shared", "status": "done", "tokens_in": 2000,
	})
	send("23", "run.finished", map[string]any{
		"run_id": 22, "role": "reviewer", "model": "shared", "status": "done", "tokens_in": 4000,
	})
	send("24", "run.finished", map[string]any{
		"run_id": 23, "role": "lead", "model": "shared", "status": "done", "tokens_in": 1000,
	})
	send("25", "run.finished", map[string]any{
		"run_id": 9, "role": "worker", "actor_id": "w-b", "attempt": 1, "status": "interrupted", "tokens_out": 600,
	})
	_, final := latestExecutionCard(t, db, anchor)
	card := final.IntakeCard
	if len(card.Workers) != 2 || card.Workers[0].Turn != 2 || card.Workers[0].Status != "running" ||
		card.Workers[1].Status != "interrupted" {
		t.Fatalf("Worker status or membership changed: %+v", card.Workers)
	}
	for _, check := range []struct {
		role, actor string
		run         int64
		want        string
	}{
		{"worker", "w-a", 10, "（new-model；old-model，入 1.5K / 出 75）"},
		{"worker", "w-b", 9, "（b-model，出 600）"},
		{"lead", "", 0, "（shared，入 3K）"},
		{"reviewer", "", 0, "（shared，入 4K）"},
	} {
		if got := ExecutionUsageSuffix(card, check.role, check.actor, check.run); got != check.want {
			t.Errorf("%s %s usage = %q, want %q", check.role, check.actor, got, check.want)
		}
	}
}

func TestExecutionUsageResumeReopenAndTaskScope(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	route := testRoute("compact")
	svc := &Service{Store: db, Config: &config.Config{Routes: []config.Route{route}}}
	anchor := executionCardKey(testIssue)
	legacy := store.OutboundPayload{ExecutionTaskID: "t1", IntakeCard: &store.IntakeCard{
		Anchor: anchor, Phase: stateRunning, CardOnly: true,
		Workers: []store.ExecutionWorker{{RunID: 1, ActorID: "a", Title: "Worker #1 同名", Status: "running"}},
	}}
	payload, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, store.Outbox{Key: anchor, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), "run_usage") || ExecutionUsageSuffix(legacy.IntakeCard, "worker", "a", 1) != "" {
		t.Fatalf("legacy card invented usage: %s", payload)
	}
	ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, mode: route.NotifyMode}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref}}
	send := func(id, kind string, payload any) {
		t.Helper()
		sendRunFrame(t, svc, node, id, kind, payload)
	}
	send("11", "run.model_resolved", map[string]any{
		"task_id": "t1", "run_id": 1, "role": "worker", "model": "known",
	})
	_, withModel := latestExecutionCard(t, db, anchor)
	if !slices.Equal(withModel.IntakeCard.Workers, legacy.IntakeCard.Workers) ||
		ExecutionUsageSuffix(withModel.IntakeCard, "worker", "a", 1) != "（known）" {
		t.Fatalf("metadata changed legacy Worker activity or invented counters: %+v", withModel.IntakeCard)
	}
	send("12", "run.progress", map[string]any{
		"task_id": "t1", "run_id": 1, "role": "worker", "tokens_in": 900,
	})
	send("13", "run.finished", map[string]any{
		"task_id": "t1", "run_id": 1, "role": "worker", "status": "failed",
	})
	ref.state = stateNeedsInput
	node.taskIndex["t1"] = ref
	if err := svc.recordExecutionLine(ctx, ref, "state/wait", "", executionWaitingText, time.Time{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	send("14", "run.model_resolved", map[string]any{
		"task_id": "t1", "run_id": 2, "role": "lead", "model": "lead-known",
	})
	waitItem, waitPayload := latestExecutionCard(t, db, anchor)
	if !waitPayload.IntakeCard.WaitingForInput || waitPayload.Text != executionWaitingText ||
		ExecutionUsageSuffix(waitPayload.IntakeCard, "worker", "a", 1) != "（known，入 900）" ||
		ExecutionUsageSuffix(waitPayload.IntakeCard, "lead", "", 0) != "" {
		t.Fatalf("waiting snapshot changed its boundary: %s %+v", waitItem.Key, waitPayload.IntakeCard)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	svc = &Service{Store: db, Config: &config.Config{Routes: []config.Route{route}}}
	ref.state = stateRunning
	node = &nodeState{taskIndex: map[string]taskRef{"t1": ref}}
	// Replay an older counter before the resume. It cannot reopen the
	// waiting card or replace its remembered total.
	send("12", "run.progress", map[string]any{
		"task_id": "t1", "run_id": 1, "role": "worker", "tokens_in": 9000,
	})
	if err := svc.recordExecutionLine(ctx, ref, "state/resume", "", "", time.Time{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	resumedAnchor := fmt.Sprintf("%s/resume/%d", anchor, waitItem.ID)
	_, resumed := latestExecutionCard(t, db, resumedAnchor)
	if len(resumed.IntakeCard.Workers) != 0 || len(resumed.IntakeCard.Groups) != 0 ||
		!slices.Equal(timelineTexts(resumed.IntakeCard), []string{executionResumedText}) ||
		ExecutionUsageSuffix(resumed.IntakeCard, "lead", "", 0) != "（lead-known）" ||
		ExecutionUsageSuffix(resumed.IntakeCard, "worker", "a", 1) != "（known，入 900）" {
		t.Fatalf("resumed snapshot lost ledger or kept terminal Workers: %+v", resumed.IntakeCard)
	}

	send("15", "run.started", map[string]any{
		"task_id": "t1", "run_id": 3, "role": "worker", "actor_id": "a", "attempt": 2,
		"label": "同名", "model": "known",
	})
	send("16", "run.progress", map[string]any{
		"task_id": "t1", "run_id": 3, "role": "worker", "tokens_in": 200,
	})
	// The first run's lower event ID and the second run's duplicate are
	// replayed directly through event dispatch with a freshly built index.
	send("16", "run.progress", map[string]any{
		"task_id": "t1", "run_id": 3, "role": "worker", "tokens_in": 9000,
	})
	send("15", "run.progress", map[string]any{
		"task_id": "t1", "run_id": 1, "role": "worker", "tokens_in": 9000,
	})
	lastItem, card := latestExecutionCard(t, db, resumedAnchor)
	if ExecutionUsageSuffix(card.IntakeCard, "worker", "a", 3) != "（known，入 1.1K）" ||
		len(card.IntakeCard.Workers) != 1 || card.IntakeCard.Workers[0].Turn != 2 {
		t.Fatalf("resumed task regressed or double-counted: %+v", card.IntakeCard)
	}

	// A later binding to the same topic can reuse the actor, run id and
	// SSE number. Its new task identity is independent of all that state.
	ref.taskID = "t2"
	node = &nodeState{taskIndex: map[string]taskRef{"t2": ref}}
	send("15", "run.started", map[string]any{
		"task_id": "t2", "run_id": 3, "role": "worker", "actor_id": "a", "label": "同名", "model": "new",
	})
	_, secondTask := latestExecutionCard(t, db, fmt.Sprintf("%s/resume/%d", anchor, lastItem.ID))
	if secondTask.ExecutionTaskID != "t2" || len(secondTask.IntakeCard.RunUsage) != 1 ||
		ExecutionUsageSuffix(secondTask.IntakeCard, "worker", "a", 3) != "（new）" {
		t.Fatalf("different task inherited usage: %+v", secondTask)
	}
}

func TestExecutionUsageReconnectMetadataRefresh(t *testing.T) {
	testExecutionUsageReconnect(t, false)
}

func TestExecutionUsageReconnectCounters(t *testing.T) {
	testExecutionUsageReconnect(t, true)
}

func testExecutionUsageReconnect(t *testing.T, counterOnly bool) {
	t.Helper()
	type scenario struct {
		name, phase, baseline, cardTask, role string
		checkpoint                            string
		differentTopic, wantPatch, draft      bool
	}
	scenarios := []scenario{
		{"active", stateReviewing, stateReviewing, "t1", "worker", store.OutboxSent, false, true, false},
		// Issue #417: a closed waiting card is frozen, so usage refreshes
		// checkpoint locally instead of patching it.
		{"waiting Worker", stateNeedsInput, stateNeedsInput, "t1", "worker", "", false, false, false},
		{"waiting Lead", stateNeedsInput, stateNeedsInput, "t1", "lead", "", false, false, false},
		{"phase has moved on", stateRunning, stateMerged, "t1", "worker", "", false, false, false},
		{"topic changed", stateRunning, stateRunning, "t1", "worker", "", true, false, false},
		{"unconfirmed prior write", stateRunning, stateRunning, "t1", "worker", store.OutboxPending, false, false, false},
		{"legacy card without task proof", stateRunning, stateRunning, "", "worker", "", false, false, false},
		{"missing card", "", stateRunning, "", "worker", "", false, false, false},
	}
	if counterOnly {
		scenarios = append(scenarios,
			scenario{name: "undispatched topic and card", phase: stateRunning,
				baseline: stateRunning, cardTask: "t1", role: "worker", wantPatch: true, draft: true},
			scenario{name: "draft with different topic", phase: stateRunning, baseline: stateRunning,
				cardTask: "t1", role: "worker", differentTopic: true, draft: true},
		)
	}
	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			route := testRoute("compact")
			svc, db := newTestService(t, route)
			var binding *store.Binding
			if tc.draft {
				var err error
				binding, err = db.ReserveExternalBinding(ctx, store.Binding{
					IssueKey: testIssue, DaemonNodeID: testNode, TaskID: "t1", Bot: route.Bot, ChatID: route.ChatID,
				}, store.Outbox{Key: "test-pending-topic", Bot: route.Bot, ChatID: route.ChatID})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.RecordNotification(ctx, testIssue, tc.baseline, 0, store.Outbox{}); err != nil {
					t.Fatal(err)
				}
			} else {
				binding = seedBinding(t, db, testIssue, testRequester, tc.baseline)
				if err := db.UpdateBindingTask(ctx, testIssue, testNode, "t1"); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.SetCursor(ctx, testNode, "20"); err != nil {
				t.Fatal(err)
			}
			anchor := executionCardKey(testIssue)
			card := &store.IntakeCard{
				Anchor: anchor, Phase: tc.phase, CardOnly: true, LastExecutionEvent: 20,
				Finished: tc.phase == stateNeedsInput, WaitingForInput: tc.phase == stateNeedsInput,
				Workers:        []store.ExecutionWorker{{RunID: 8, ActorID: "a", Title: "🛠️ 同名", Status: "running", Activity: "正在思考"}},
				ExecutionSteps: []store.ExecutionStep{{Text: "分支内容"}},
			}
			old := executionSnapshot{TaskRevision: 17, ReplyRevision: 5, BranchHighlight: "分支内容",
				OutboundPayload: store.OutboundPayload{IntakeCard: card, ExecutionTaskID: tc.cardTask, ReplyTo: binding.RootMessageID}}
			if card.WaitingForInput {
				old.Text = executionWaitingText
			}
			eventType, fields, wantSuffix, checkpointValue := "run.model_resolved", `"model":"resolved"`, "（resolved）", "resolved"
			if counterOnly {
				eventType, fields = "run.progress", `"type":"turn","tokens_in":1200,"tokens_out":20`
				wantSuffix, checkpointValue = "（existing-model，入 1.2K / 出 20）", `"tokens_in":1200`
				card.RunUsage = map[int64]store.RunUsage{8: {Role: tc.role, ActorID: "a", Model: "existing-model"}}
			}
			runID := int64(8)
			if tc.role == "lead" {
				// The paused Lead and the visible Worker are distinct runs.
				runID = 9
			}
			root := binding.RootMessageID
			if tc.differentTopic {
				root = "om_previous_topic"
				old.ReplyTo = root
			}
			seedKey := anchor
			if tc.phase != "" {
				enqueue := func(key string) {
					t.Helper()
					payload, err := json.Marshal(old)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.EnqueueOutbox(ctx, store.Outbox{Key: key, IssueKey: testIssue, Bot: binding.Bot,
						ChatID: binding.ChatID, RootMessageID: root, ThreadID: binding.ThreadID, Payload: payload}); err != nil {
						t.Fatal(err)
					}
				}
				enqueue(anchor)
				if tc.checkpoint != "" {
					if err := db.CompleteOutbox(ctx, anchor, "om_card"); err != nil {
						t.Fatal(err)
					}
					seedKey = anchor + "/update/20"
					enqueue(seedKey)
					if claimed, err := db.BeginExecutionCardPatch(ctx, seedKey, "om_card"); err != nil || !claimed {
						t.Fatalf("seed patch claim: claimed=%v err=%v", claimed, err)
					}
					if tc.checkpoint == store.OutboxSent {
						if err := db.CompleteOutbox(ctx, seedKey, "om_card"); err != nil {
							t.Fatal(err)
						}
					}
				}
			}

			// A new coordinator resumes from the saved cursor with an empty
			// task index. The stream gives it only usage metadata.
			var detailReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") {
					detailReads.Add(1)
				}
				if r.URL.Path != "/api/v1/events/stream" {
					t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if got := r.Header.Get("Last-Event-ID"); got != "20" {
					t.Errorf("reconnect cursor = %q, want 20", got)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "id: 21\nevent: %s\ndata: {\"task_id\":\"t1\",\"run_id\":%d,\"role\":%q,\"actor_id\":\"a\",%s}\n\n", eventType, runID, tc.role, fields)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer srv.Close()
			client := daemonclient.New(testNode, srv.URL, "test-token", srv.Client())
			svc.Owners[testRepo] = client
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- svc.RunNode(runCtx, client) }()
			defer func() {
				stop()
				<-done
			}()
			waitFor(t, db, func() bool {
				id, err := db.Cursor(ctx, testNode)
				return err == nil && id == "21"
			}, "metadata-only SSE cursor")
			if got := detailReads.Load(); got != 0 {
				t.Fatalf("%s issued %d task detail GETs", eventType, got)
			}
			t.Logf("%s resumed at cursor 20 and saved 21 with zero task detail GETs", eventType)

			if !tc.wantPatch {
				if tc.phase == "" {
					if _, err := db.LatestExecutionCardProgress(ctx, anchor); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("metadata unexpectedly opened a card: %v", err)
					}
				} else if latest, _ := latestExecutionCard(t, db, anchor); latest.Key != seedKey {
					t.Fatalf("metadata unexpectedly updated or resumed the card: %s", latest.Key)
				}
				key := executionUsageKey(taskRef{issueKey: testIssue, taskID: "t1"})
				if checkpoint, err := db.LatestExecutionUsageCheckpoint(ctx, key); err != nil || !strings.Contains(string(checkpoint.Payload), checkpointValue) {
					t.Fatalf("local-only metadata was lost: %s %v", checkpoint.Payload, err)
				}
				return
			}
			latest, err := db.LatestExecutionCardProgress(ctx, anchor)
			if err != nil || latest.Key != anchor+"/update/21" {
				t.Fatalf("metadata alone did not refresh the existing card: %s %v", latest.Key, err)
			}
			var refreshed executionSnapshot
			if err := json.Unmarshal(latest.Payload, &refreshed); err != nil {
				t.Fatal(err)
			}
			if refreshed.IntakeCard.Phase != tc.phase || refreshed.IntakeCard.Anchor != anchor ||
				refreshed.IntakeCard.Finished != card.Finished || refreshed.IntakeCard.WaitingForInput != card.WaitingForInput ||
				refreshed.TaskRevision != 17 || refreshed.ReplyRevision != 5 || refreshed.BranchHighlight != "分支内容" ||
				!slices.Equal(refreshed.IntakeCard.Workers, card.Workers) || !slices.Equal(refreshed.IntakeCard.ExecutionSteps, card.ExecutionSteps) ||
				refreshed.Text != old.Text || refreshed.ExecutionCardPatchMessageID != "" ||
				refreshed.ReplyTo != binding.RootMessageID || latest.ThreadID != binding.ThreadID ||
				ExecutionUsageSuffix(refreshed.IntakeCard, "worker", "a", 8) != wantSuffix {
				t.Fatalf("reconnect changed card state instead of refreshing its usage: %s", latest.Payload)
			}
		})
	}
}

func TestExecutionUsageReconnectActivity(t *testing.T) {
	for _, tc := range []struct {
		name            string
		draft           bool
		waiting         bool
		differentTopic  bool
		attemptedCreate bool
		uncertainAnchor bool
		claimedPatch    bool
		finishedRun     bool
	}{
		{name: "established topic with undispatched card"},
		{name: "undispatched topic and card", draft: true},
		{name: "confirmed card waiting for input", waiting: true},
		{name: "different thread", differentTopic: true},
		{name: "uncertain card creation", attemptedCreate: true},
		{name: "untouched update of uncertain anchor", uncertainAnchor: true},
		{name: "journaled PATCH", claimedPatch: true},
		{name: "late frame on finished run", finishedRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			route := testRoute("compact")
			svc, db := newTestService(t, route)
			task := testTask(stateRunning)
			phase := stateRunning
			if tc.waiting {
				phase = stateNeedsInput
			}
			var binding *store.Binding
			if tc.draft {
				var err error
				binding, err = db.ReserveExternalBinding(ctx, store.Binding{
					IssueKey: testIssue, DaemonNodeID: testNode, TaskID: task.ID, Bot: route.Bot, ChatID: route.ChatID,
				}, store.Outbox{Key: "pending-execution-topic", Bot: route.Bot, ChatID: route.ChatID})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.RecordNotification(ctx, testIssue, phase, 0, store.Outbox{}); err != nil {
					t.Fatal(err)
				}
			} else {
				binding = seedBinding(t, db, testIssue, testRequester, phase)
				if err := db.UpdateBindingTask(ctx, testIssue, testNode, task.ID); err != nil {
					t.Fatal(err)
				}
			}
			ref := svc.executionTaskRef(route, binding, &task)
			if tc.differentTopic {
				ref.threadID = "ot_previous_thread"
			}
			warm := &nodeState{taskIndex: map[string]taskRef{task.ID: ref}}
			runStart := daemonclient.RunLifecycle{
				TaskID: task.ID, RunID: 8, Role: "worker", ActorID: "actor-a", Label: "交付验证", Model: "existing-model",
			}
			sendRunFrame(t, svc, warm, "19", "run.started", runStart)
			anchor := executionCardKey(testIssue)
			if tc.claimedPatch || tc.finishedRun {
				if err := db.CompleteOutbox(ctx, anchor, "om_card"); err != nil {
					t.Fatal(err)
				}
				runFinish := runStart
				runFinish.Status = "done"
				sendRunFrame(t, svc, warm, "20", "run.finished", runFinish)
				key := anchor + "/update/20"
				if claimed, err := db.BeginExecutionCardPatch(ctx, key, "om_card"); !claimed || err != nil {
					t.Fatalf("claim execution card update: claimed=%v err=%v", claimed, err)
				}
				if tc.finishedRun {
					if err := db.CompleteOutbox(ctx, key, "om_card"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.attemptedCreate || tc.uncertainAnchor {
				if eligible, err := db.BeginOutbox(ctx, anchor); !eligible || err != nil {
					t.Fatalf("begin card create: eligible=%v err=%v", eligible, err)
				}
				if tc.uncertainAnchor {
					runFinish := runStart
					runFinish.Status = "done"
					sendRunFrame(t, svc, warm, "20", "run.finished", runFinish)
				}
			}
			if tc.waiting {
				if err := db.CompleteOutbox(ctx, anchor, "om_card"); err != nil {
					t.Fatal(err)
				}
				ref.state = phase
				if err := svc.recordExecutionLine(ctx, ref, "state/needs_input/2", "", executionWaitingText, time.Time{}, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			before, prior := latestExecutionCard(t, db, anchor)
			if err := db.SetCursor(ctx, testNode, "20"); err != nil {
				t.Fatal(err)
			}
			var detailReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/events/stream":
					if got := r.Header.Get("Last-Event-ID"); got != "20" {
						t.Errorf("reconnect cursor = %q, want 20", got)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "id: 21\nevent: run.progress\ndata: "+
						`{"task_id":"t1","run_id":8,"role":"worker","actor_id":"actor-a","type":"thinking","tokens_in":1200,"tokens_out":20}`+"\n\n")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "/api/v1/tasks/" + task.ID:
					detailReads.Add(1)
					http.Error(w, "fixture detail service unavailable", http.StatusServiceUnavailable)
				default:
					t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			client := daemonclient.New(testNode, srv.URL, "test-token", srv.Client())
			svc.Owners[testRepo] = client
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- svc.RunNode(runCtx, client) }()
			defer func() { cancel(); <-done }()
			waitFor(t, db, func() bool {
				cursor, err := db.Cursor(ctx, testNode)
				return err == nil && cursor == "21"
			}, "activity progress SSE cursor")
			if got := detailReads.Load(); got != 0 {
				t.Fatalf("activity progress made %d task detail GETs", got)
			}

			latest, payload := latestExecutionCard(t, db, anchor)
			if tc.waiting {
				// Issue #417: the closed waiting card is frozen — reconnect
				// activity checkpoints its counters without repainting it.
				if latest.Key != before.Key || !bytes.Equal(latest.Payload, before.Payload) {
					t.Fatalf("frozen waiting card changed: %s", latest.Key)
				}
				checkpoint, err := db.LatestExecutionUsageCheckpoint(ctx, executionUsageKey(ref))
				if err != nil || !strings.Contains(string(checkpoint.Payload), `"tokens_in":1200`) ||
					!strings.Contains(string(checkpoint.Payload), `"tokens_out":20`) {
					t.Fatalf("waiting checkpoint lost counters: %s %v", checkpoint.Payload, err)
				}
				return
			}
			if tc.attemptedCreate || tc.uncertainAnchor || tc.differentTopic || tc.claimedPatch {
				if latest.Key != before.Key || !bytes.Equal(latest.Payload, before.Payload) {
					t.Fatalf("unverified card changed: %s", latest.Key)
				}
				checkpoint, err := db.LatestExecutionUsageCheckpoint(ctx, executionUsageKey(ref))
				if err != nil || !strings.Contains(string(checkpoint.Payload), `"tokens_in":1200`) ||
					!strings.Contains(string(checkpoint.Payload), `"tokens_out":20`) {
					t.Fatalf("checkpoint lost counters: %s %v", checkpoint.Payload, err)
				}
				return
			}
			card := payload.IntakeCard
			if latest.Key != anchor+"/update/21" || card == nil || card.Phase != phase ||
				card.Finished != tc.waiting || card.WaitingForInput != tc.waiting ||
				payload.ReplyTo != binding.RootMessageID || latest.ThreadID != binding.ThreadID {
				t.Fatalf("progress changed card lifecycle or topic: %s %s", latest.Key, latest.Payload)
			}
			run := card.RunUsage[8]
			if run.Model != "existing-model" || run.TokensIn == nil || *run.TokensIn != 1200 ||
				run.TokensOut == nil || *run.TokensOut != 20 {
				t.Fatalf("progress lost counters: %s", latest.Payload)
			}
			if tc.finishedRun {
				if !run.Finished || !slices.Equal(card.Workers, prior.IntakeCard.Workers) ||
					!reflect.DeepEqual(card.Groups, prior.IntakeCard.Groups) {
					t.Fatalf("late progress revived a finished run: %s", latest.Payload)
				}
				return
			}
			if len(card.Workers) != 1 ||
				card.Workers[0].Status != "running" || card.Workers[0].Activity != "正在思考" ||
				!slices.ContainsFunc(card.ExecutionSteps, func(step store.ExecutionStep) bool {
					return step.Notice.ActorID == "actor-a" && strings.HasSuffix(step.Text, "正在思考")
				}) {
				t.Fatalf("progress lost activity, status or counters: %s", latest.Payload)
			}
		})
	}
}

func TestExecutionUsageActivityKeepsColdDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound bool
	}{
		{name: "unbound"},
		{name: "bound without card", bound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			svc, db := newTestService(t, testRoute("compact"))
			task := testTask(stateRunning)
			if tc.bound {
				seedBinding(t, db, testIssue, testRequester, stateRunning)
				if err := db.UpdateBindingTask(ctx, testIssue, testNode, task.ID); err != nil {
					t.Fatal(err)
				}
			}
			const secret = "fixture-cold-detail-token"
			gets := 0
			client := daemonclient.New(testNode, "http://daemon", secret, &http.Client{
				Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+task.ID {
						t.Errorf("unexpected cold lookup %s %s", r.Method, r.URL.Path)
					}
					gets++
					http.Error(w, "fixture detail service unavailable\nBearer "+secret, http.StatusServiceUnavailable)
				}),
			})
			svc.Owners[testRepo] = client
			cold := &nodeState{client: client, taskIndex: make(map[string]taskRef)}
			err := svc.handleEvent(ctx, cold, daemonclient.Event{
				ID: "21", Type: "run.progress",
				Data: []byte(`{"task_id":"t1","run_id":8,"role":"worker","actor_id":"actor-a","type":"thinking","tokens_in":1200}`),
			})
			var serviceErr *daemonclient.Error
			if gets != 1 || !errors.As(err, &serviceErr) || serviceErr.Status != http.StatusServiceUnavailable {
				t.Fatalf("cold lookup: GETs=%d error=%v", gets, err)
			}
			message := client.ErrorSummary(err)
			if !strings.Contains(message, "fixture detail service unavailable") ||
				strings.Contains(message, secret) || strings.ContainsAny(message, "\r\n") {
				t.Fatalf("unexpected detail diagnostic: %q", message)
			}
			if len(cold.taskIndex) != 0 {
				t.Fatalf("failed lookup populated the task index: %+v", cold.taskIndex)
			}
		})
	}
}

func TestExecutionUsageReconnectProgressModes(t *testing.T) {
	for _, tc := range []struct {
		name, mode, progressType, action string
		unconfirmed, finished            bool
	}{
		{name: "verbose", mode: "verbose", progressType: "thinking"},
		{name: "verbose unconfirmed", mode: "verbose", progressType: "thinking", unconfirmed: true},
		{name: "verbose without detail", mode: "verbose", progressType: "turn"},
		{name: "transport", mode: "compact", progressType: "transport_notice", action: "reconnect 2/5"},
		{name: "verbose transport", mode: "verbose", progressType: "transport_notice", action: "reconnect 2/5"},
		{name: "transport unconfirmed", mode: "compact", progressType: "transport_notice", action: "reconnect 2/5", unconfirmed: true},
		{name: "transport after finish", mode: "compact", progressType: "transport_notice", action: "reconnect 2/5", finished: true},
		{name: "quiet transport", mode: "quiet", progressType: "transport_notice", action: "reconnect 2/5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			route := testRoute(tc.mode)
			svc, db := newTestService(t, route)
			clock := newFakeClock()
			svc.Now = clock.Now
			task := testTask(stateRunning)
			binding := seedBinding(t, db, testIssue, testRequester, task.State)
			if err := db.UpdateBindingTask(ctx, testIssue, testNode, task.ID); err != nil {
				t.Fatal(err)
			}
			ref := svc.executionTaskRef(route, binding, &task)
			// A quiet route can inherit a card from the previous route mode.
			ref.mode = "compact"
			warm := &nodeState{taskIndex: map[string]taskRef{task.ID: ref}}
			run := daemonclient.RunLifecycle{TaskID: task.ID, RunID: 8, Role: "worker", ActorID: "actor-a", Model: "m"}
			sendRunFrame(t, svc, warm, "19", "run.started", run)
			anchor := executionCardKey(testIssue)
			if tc.unconfirmed {
				if eligible, err := db.BeginOutbox(ctx, anchor); err != nil || !eligible {
					t.Fatalf("begin unconfirmed create: eligible=%v err=%v", eligible, err)
				}
			} else if err := db.CompleteOutbox(ctx, anchor, "om_card"); err != nil {
				t.Fatal(err)
			}
			if tc.finished {
				run.Status = "done"
				sendRunFrame(t, svc, warm, "20", "run.finished", run)
			}
			before, previous := latestExecutionCard(t, db, anchor)
			gets := 0
			client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{
				Transport: taskDetailTransport(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+task.ID {
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					}
					gets++
					http.Error(w, "fixture detail service unavailable", http.StatusServiceUnavailable)
				}),
			})
			svc.Owners[testRepo] = client
			cold := &nodeState{
				client: client, taskIndex: make(map[string]taskRef),
				progress: make(map[string]*progressWindow), revs: make(map[string]int64),
			}
			send := func(id string, spent int64, elapsed int64) {
				t.Helper()
				data, err := json.Marshal(map[string]any{
					"task_id": task.ID, "run_id": 8, "role": "worker", "actor_id": "actor-a",
					"type": tc.progressType, "action": tc.action, "tokens_in": spent, "elapsed_ms": elapsed,
				})
				if err != nil {
					t.Fatal(err)
				}
				err = svc.handleEvent(ctx, cold, daemonclient.Event{ID: id, Type: "run.progress", Data: data})
				if gets != 0 || err != nil {
					t.Fatalf("progress %s detail GETs=%d error=%v", id, gets, err)
				}
			}
			send("21", 1200, 1200)
			send("22", 1500, 51200)
			if len(cold.taskIndex) != 0 {
				t.Fatalf("local progress populated the live index: %+v", cold.taskIndex)
			}
			latest, after := latestExecutionCard(t, db, anchor)
			if tc.unconfirmed || tc.mode == "quiet" {
				clock.Advance(defaultProgressAfter)
				if err := svc.flushProgressWindows(ctx, cold); err != nil {
					t.Fatal(err)
				}
				if latest.Key != before.Key || len(cold.progress) != 0 || cold.transportNext != 0 {
					t.Fatalf("unconfirmed or quiet progress queued a notification: %s", latest.Key)
				}
				if got := countKeys(t, db, "progress:"); got != 0 {
					t.Fatalf("unconfirmed or quiet progress queued %d summaries", got)
				}
				if tc.unconfirmed {
					checkpoint, err := db.LatestExecutionUsageCheckpoint(ctx, executionUsageKey(ref))
					if err != nil || !strings.Contains(string(checkpoint.Payload), `"tokens_in":1500`) {
						t.Fatalf("counter checkpoint=%s error=%v", checkpoint.Payload, err)
					}
				}
				return
			}
			total := after.IntakeCard.RunUsage[8].TokensIn
			if latest.Key != anchor+"/update/22" || total == nil || *total != 1500 {
				t.Fatalf("second frame did not persist counters: %s", latest.Payload)
			}
			steps := after.IntakeCard.ExecutionSteps
			if tc.finished {
				if cold.transportNext != 0 || !slices.Equal(after.IntakeCard.Workers, previous.IntakeCard.Workers) ||
					!slices.Equal(steps, previous.IntakeCard.ExecutionSteps) {
					t.Fatalf("transport revived finished run: %s", latest.Payload)
				}
			} else if tc.action != "" {
				if cold.transportNext != 1 || len(steps) != 2 ||
					!slices.Equal(stepTexts(steps), []string{"🛠️ Worker · 已派发", "🛠️ Worker · 连接重试中（2/5）"}) ||
					steps[1].Count > 1 || !slices.Equal(after.IntakeCard.Workers, previous.IntakeCard.Workers) {
					t.Fatalf("transport repeat escaped the throttle or changed worker status: %s", latest.Payload)
				}
			} else if tc.progressType == "thinking" {
				workers := after.IntakeCard.Workers
				if len(workers) != 1 || workers[0].Status != "running" || workers[0].Activity != "正在思考" ||
					!slices.ContainsFunc(steps, func(step store.ExecutionStep) bool {
						return step.Notice.ActorID == "actor-a" && strings.HasSuffix(step.Text, "正在思考")
					}) {
					t.Fatalf("verbose card lost worker status or activity: %s", latest.Payload)
				}
			}
			if tc.mode != "verbose" || tc.action != "" {
				if len(cold.progress) != 0 {
					t.Fatal("unexpected periodic aggregate")
				}
				return
			}
			clock.Advance(defaultProgressAfter)
			if err := svc.flushProgressWindows(ctx, cold); err != nil {
				t.Fatal(err)
			}
			if got := countKeys(t, db, "progress:"); got != 0 {
				t.Fatalf("bound card progress also generated %d standalone summaries", got)
			}
			if latest.RootMessageID != binding.RootMessageID || latest.ThreadID != binding.ThreadID {
				t.Fatalf("local progress crossed topic scope: %+v", latest)
			}
			if tc.progressType == "turn" && after.IntakeCard.LastExecutionEvent != previous.IntakeCard.LastExecutionEvent {
				t.Fatalf("counter-only frames advanced activity: %s", latest.Payload)
			}

		})
	}
}
