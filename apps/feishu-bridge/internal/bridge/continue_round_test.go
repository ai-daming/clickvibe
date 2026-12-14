package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// continueMergedTask is the eligible continue target: a merged task whose
// round ended as a partial delivery (issue #478).
func continueMergedTask() daemonclient.Task {
	task := testTask(stateMerged)
	task.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12, Remaining: "- [ ] 真实机构验收"}
	return task
}

// continueHistory is round 1's finished-record wire shape used across the
// continue tests.
func continueHistory(records ...daemonclient.DeliveryRecord) []daemonclient.DeliveryRecord {
	return records
}

// TestContinueCommandStartsNextRound pins the happy path (issue #478): the
// exact /continue literal from any group member posts the continue action
// once under the message's durable idempotency key with an empty JSON body,
// and the acknowledgement quotes the round number and the earlier rounds'
// PRs taken from the response snapshot's delivery history.
func TestContinueCommandStartsNextRound(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	svc.Owners[testRepo] = daemon.roundTripperClient()
	seedTaskBinding(t, st)
	daemon.setTask(continueMergedTask(), nil)
	// The accepted mutation returns the re-queued snapshot with the finished
	// round appended: the new round is len(history)+1 = 2.
	daemon.setMutationResult(map[string]any{
		"id": "t1", "issue_key": testIssue, "repo": testRepo, "issue_number": 7,
		"state": "queued", "revision": 3,
		"delivery_history": []map[string]any{{
			"round": 1, "pr_number": 12, "pr_url": "https://github.com/1b-coach/mr-1b/pull/12",
			"remaining": "- [ ] 真实机构验收", "deferred": []string{"真实机构验收"},
			"merged_at": "2026-12-14T08:00:00Z",
		}},
	})

	deliver(t, svc, testOther, "/continue")

	calls := daemon.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/continue") {
		t.Fatalf("mutations = %+v", calls)
	}
	if calls[0].Key != store.ActionKey(testBot, testMsgID) {
		t.Fatalf("continue idempotency key = %q", calls[0].Key)
	}
	if body := strings.TrimSpace(calls[0].Body); body != "{}" {
		t.Fatalf("continue body = %q, want the empty JSON object", body)
	}
	// The re-queued continue is a sibling of resume/approve: the durable
	// ack is enriched with the best-effort live queue snapshot (the mock's
	// default snapshot is empty).
	text := outboxText(t, st, testActKey)
	if !strings.HasPrefix(text, "已接受继续指令，任务已重新排队，即将开始第 2 轮。此前各轮 PR：#12。") {
		t.Fatalf("continue ack = %q", text)
	}
	if !strings.Contains(text, "节点当前没有排队任务。") {
		t.Fatalf("continue ack lost the queue snapshot: %q", text)
	}
}

// TestContinueAckWithoutHistoryKeepsPlainConfirmation pins the older-daemon
// fallback: a response snapshot without delivery history (older daemon or
// empty body) keeps the round-free confirmation instead of inventing a
// number.
func TestContinueAckWithoutHistoryKeepsPlainConfirmation(t *testing.T) {
	svc, st, daemon := boundRoutingHarness(t, stateMerged, nil)
	daemon.setTask(continueMergedTask(), nil)

	deliver(t, svc, testOther, "/continue")

	if calls := daemon.recorded(); len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/continue") {
		t.Fatalf("mutations = %+v", calls)
	}
	text := outboxText(t, st, testActKey)
	if !strings.HasPrefix(text, "已接受继续指令，任务已重新排队，即将开始下一轮。") ||
		strings.Contains(text, "第") || strings.Contains(text, "PR") {
		t.Fatalf("continue ack = %q, want the plain round-free confirmation", text)
	}
}

// TestContinueCommandFormGating pins the entry guard: only the exact
// literal acts; qualified, question-marked, mention-qualified and
// attachment-qualified forms are consumed with the terminal-state hint and
// never dispatch.
func TestContinueCommandFormGating(t *testing.T) {
	for _, tc := range []struct {
		name  string
		text  string
		shape []func(*Message)
	}{
		{name: "qualified form", text: "/continue 明天再说"},
		{name: "question form", text: "/continue?"},
		{name: "mentioning others", text: "/continue", shape: []func(*Message){mentionOthers}},
		{name: "carrying attachments", text: "/continue", shape: []func(*Message){attach}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, stateMerged, nil)
			daemon.setTask(continueMergedTask(), nil)
			deliver(t, svc, testApprover, tc.text, tc.shape...)
			if calls := daemon.recorded(); len(calls) != 0 {
				t.Fatalf("mutations = %+v", calls)
			}
			if got := outboxText(t, st, outboxKey("hint", testIssue, "state", testMsgID)); got != mergedPartialStateHint {
				t.Fatalf("hint = %q, want the terminal-state hint %q", got, mergedPartialStateHint)
			}
		})
	}
}

// TestContinueCommandOutsideMergedPartialIsRefused pins the phase routing:
// in every non-eligible state /continue is a misplaced command — consumed
// with deterministic guidance that never offers /continue and never
// mutates.
func TestContinueCommandOutsideMergedPartialIsRefused(t *testing.T) {
	for _, state := range []string{
		stateRunning, stateReviewing, stateQueued, stateWaitingDeps,
		stateNeedsInput, stateReadyMerge, stateReconcile, stateMerging, stateCancelled,
	} {
		t.Run(state, func(t *testing.T) {
			svc, st, daemon := boundRoutingHarness(t, state, nil)
			deliver(t, svc, testApprover, "/continue")
			if calls := daemon.recorded(); len(calls) != 0 {
				t.Fatalf("%s: /continue mutated: %+v", state, calls)
			}
			found := false
			for _, key := range pendingKeys(t, st) {
				if !strings.HasPrefix(key, "hint:") {
					continue
				}
				found = true
				if text := outboxText(t, st, key); strings.Contains(text, "/continue") {
					t.Fatalf("%s: guidance offers /continue: %q", state, text)
				}
			}
			if !found {
				t.Fatalf("%s: no guidance hint queued: %v", state, pendingKeys(t, st))
			}
		})
	}
}

// TestContinueCommandReplayPostsOnce pins the authorisation-command replay
// invariant: a redelivered /continue message reuses the saved durable plan
// and its single idempotency key, so exactly one POST ever happens and both
// deliveries collapse onto the same recorded outcome.
func TestContinueCommandReplayPostsOnce(t *testing.T) {
	svc, st, daemon := boundRoutingHarness(t, stateMerged, nil)
	daemon.setTask(continueMergedTask(), nil)

	for range 2 {
		deliver(t, svc, testOther, "/continue")
	}
	calls := daemon.recorded()
	if len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/continue") {
		t.Fatalf("mutations = %+v, want exactly one continue POST", calls)
	}
	if text := outboxText(t, st, testActKey); !strings.Contains(text, "已接受继续指令") {
		t.Fatalf("recorded outcome = %q", text)
	}
}

// TestContinueAttemptReplayDoesNotPostAgain pins the in-flight window: when
// the continue POST's response is lost after the daemon recorded it, the
// committed attempt marker turns every redelivery into the read-only
// reconciliation — no second POST, and the uncertain-outcome notice names
// the continue subject.
func TestContinueAttemptReplayDoesNotPostAgain(t *testing.T) {
	svc, st, daemon := boundRoutingHarness(t, stateMerged, nil)
	daemon.setTask(continueMergedTask(), nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := daemon.transport(nil)(r)
			if r.Method == http.MethodPost {
				_ = resp.Body.Close()
				cancel()
				return nil, errors.New("response lost after POST")
			}
			return resp, err
		}),
	})
	msg := Message{Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
		MessageID: testMsgID, SenderOpenID: testOther, Text: "/continue", CreatedAt: testMsgAt}
	if _, err := svc.HandleMessage(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("first delivery should leave the attempt for replay, got %v", err)
	}
	for range 2 {
		deliver(t, svc, testOther, "/continue")
	}
	if calls := daemon.recorded(); len(calls) != 1 || !strings.Contains(calls[0].Path, "/actions/continue") {
		t.Fatalf("mutations = %+v, want exactly one continue POST", calls)
	}
	hint := outboxText(t, st, testActKey)
	if !strings.HasPrefix(hint, "继续指令的执行结果未能确认") || !strings.Contains(hint, "暂勿重复发送") {
		t.Fatalf("uncertain-outcome notice = %q", hint)
	}
}

// TestContinueRefusalNamesLiveState pins the typed-refusal reply (issue
// #478): a 409 continue_unavailable is answered with the state the
// daemon refused in (bounded live read) and only that state's valid
// recovery commands — never the generic conflict text. A live state that
// accepts the command again is not called unable to start a round, and a
// record the daemon refuses for good offers no command.
func TestContinueRefusalNamesLiveState(t *testing.T) {
	for _, tc := range []struct {
		name         string
		liveState    string
		livePartial  bool
		livePRNumber int
		wantHead     string
		wantCommands []string
	}{
		{
			name: "already re-queued by another member", liveState: stateQueued,
			wantHead: "继续指令未生效：任务当前阶段（queued）不能开始下一轮。",
		},
		{
			name: "plain merged without a record", liveState: stateMerged,
			wantHead: "继续指令未生效：任务当前阶段（已合并交付）不能开始下一轮。",
		},
		{
			name: "continued round already running", liveState: stateRunning,
			wantHead:     "继续指令未生效：任务当前阶段（running）不能开始下一轮。",
			wantCommands: []string{"/steer"},
		},
		{
			name: "eligible again when the command raced the merge", liveState: stateMerged, livePartial: true, livePRNumber: 12,
			wantHead:     "继续指令未生效：发送时任务还不能开始下一轮；任务当前已合并（部分交付），可以重新发送。",
			wantCommands: []string{"/continue"},
		},
		{
			name: "merged partial delivery without a pull request identity", liveState: stateMerged, livePartial: true,
			wantHead: continueRefusalBrokenRecord,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t, testRoute("compact"))
			daemon := newMockDaemon()
			defer daemon.close()
			seedTaskBinding(t, st)
			daemon.setTask(continueMergedTask(), nil)
			reads := 0
			svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						if !strings.Contains(r.URL.Path, "/actions/continue") {
							t.Fatalf("unexpected mutation %s %s", r.Method, r.URL.Path)
						}
						rec := httptest.NewRecorder()
						writeJSON(rec, http.StatusConflict, errBody("continue_unavailable",
							"Only a merged partial delivery can start another round; this task is queued."))
						return rec.Result(), nil
					}
					reads++
					if reads == 2 {
						deadline, ok := r.Context().Deadline()
						if !ok || time.Until(deadline) > recoveryReadTimeout {
							t.Fatalf("refusal re-read must be bounded, deadline=%v", deadline)
						}
						live := testTask(tc.liveState)
						live.PRNumber = tc.livePRNumber
						if tc.livePartial {
							live.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 12}
						}
						daemon.setTask(live, nil)
					}
					rec := httptest.NewRecorder()
					daemon.mux.ServeHTTP(rec, r)
					return rec.Result(), nil
				}),
			})

			deliver(t, svc, testOther, "/continue")

			if calls := daemon.recorded(); len(calls) != 0 {
				t.Fatalf("refused continue must leave no recorded writes: %+v", calls)
			}
			if reads != 2 {
				t.Fatalf("task detail reads = %d, want 2", reads)
			}
			hint := outboxText(t, st, testActKey)
			if !strings.HasPrefix(hint, tc.wantHead) {
				t.Fatalf("refusal = %q, want head %q", hint, tc.wantHead)
			}
			if got := guidanceCommandPattern.FindAllString(hint, -1); !slices.Equal(got, tc.wantCommands) {
				t.Fatalf("commands = %q, want %q in %q", got, tc.wantCommands, hint)
			}
		})
	}
}

// TestContinueRefusalUnreadableStateKeepsCause pins the failure path of the
// refusal reply itself: when the bounded live read fails, the notice keeps
// the bounded redacted cause instead of inventing a state.
func TestContinueRefusalUnreadableStateKeepsCause(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	daemon := newMockDaemon()
	defer daemon.close()
	seedTaskBinding(t, st)
	daemon.setTask(continueMergedTask(), nil)
	reads := 0
	svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				rec := httptest.NewRecorder()
				writeJSON(rec, http.StatusConflict, errBody("continue_unavailable",
					"Only a merged partial delivery can start another round; this task is queued."))
				return rec.Result(), nil
			}
			reads++
			if reads == 2 {
				rec := httptest.NewRecorder()
				writeJSON(rec, http.StatusServiceUnavailable, errBody("unavailable", "read exploded"))
				return rec.Result(), nil
			}
			rec := httptest.NewRecorder()
			daemon.mux.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	})

	deliver(t, svc, testOther, "/continue")

	if reads != 2 {
		t.Fatalf("task detail reads = %d, want 2", reads)
	}
	hint := outboxText(t, st, testActKey)
	if !strings.HasPrefix(hint, "这条指令没能生效（继续指令只对已合并的部分交付可用，任务核对失败：") ||
		!strings.Contains(hint, "503") || !strings.HasSuffix(hint, "请查看话题内最新进展。") {
		t.Fatalf("refusal with failed read = %q", hint)
	}
}

// TestContinuedRoundNotices pins the notice texts and key spaces per round
// (issue #478): a task with delivery history announces its continued round
// with the round number and the earlier PRs, and its per-round notices get
// fresh round-scoped outbox keys so they are never silently swallowed by
// round one's delivered rows.
func TestContinuedRoundNotices(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	binding := &store.Binding{IssueKey: testIssue, Bot: testBot, ChatID: testChat}
	const issueLink = "https://github.com/1b-coach/mr-1b/issues/7"
	const prLink = "https://github.com/1b-coach/mr-1b/pull/12"

	continued := testTask(stateRunning)
	continued.DeliveryHistory = continueHistory(daemonclient.DeliveryRecord{
		Round: 1, PRNumber: 12, PRURL: prLink, Remaining: "- [ ] 真实机构验收",
		Deferred: []string{"真实机构验收"},
		MergedAt: time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC),
	})
	start := svc.startOutbox(binding, continued)
	if start.Key != notifyKey(testIssue, "start", "r2") {
		t.Fatalf("continued start key = %q", start.Key)
	}
	if got, want := decodePayload(t, start).Text,
		"🚀 已开始处理 #7（第 2 轮）：优化首页加载\n此前各轮 PR：#12。\n"+issueLink; got != want {
		t.Fatalf("continued start notice = %q, want %q", got, want)
	}

	twoRounds := continued
	twoRounds.DeliveryHistory = continueHistory(
		daemonclient.DeliveryRecord{Round: 1, PRNumber: 12, PRURL: prLink, MergedAt: twoRounds.UpdatedAt},
		daemonclient.DeliveryRecord{Round: 2, PRNumber: 34, PRURL: prLink, MergedAt: twoRounds.UpdatedAt},
	)
	third := svc.startOutbox(binding, twoRounds)
	if third.Key != notifyKey(testIssue, "start", "r3") {
		t.Fatalf("third-round start key = %q", third.Key)
	}
	thirdText := decodePayload(t, third).Text
	if !strings.HasPrefix(thirdText, "🚀 已开始处理 #7（第 3 轮）：优化首页加载\n此前各轮 PR：#12、#34。\n") {
		t.Fatalf("third-round start notice = %q", thirdText)
	}

	// Round 2 merges as an ordinary delivery: the completed-delivery line
	// comes back, under the round-scoped key.
	ordinaryDone := testTask(stateMerged)
	merged := svc.mergedOutbox(binding, ordinaryDone)
	if merged.Key != notifyKey(testIssue, "merged", "") {
		t.Fatalf("first merged key = %q", merged.Key)
	}

	done := ordinaryDone
	done.DeliveryHistory = continueHistory(daemonclient.DeliveryRecord{Round: 1, PRNumber: 12, PRURL: prLink, MergedAt: done.UpdatedAt})
	secondMerged := svc.mergedOutbox(binding, done)
	if secondMerged.Key != notifyKey(testIssue, "merged", "r2") {
		t.Fatalf("second merged key = %q", secondMerged.Key)
	}
	if got, want := decodePayload(t, secondMerged).Text, "🎉 已合并交付，本次需求完成。\n"+prLink; got != want {
		t.Fatalf("second merged notice = %q, want %q", got, want)
	}

	// Round 2 merges as another partial delivery: the partial wording with
	// the /continue affordance, still under the round-scoped key.
	partialAgain := done
	partialAgain.PartialDelivery = &daemonclient.PartialDelivery{TurnID: 15, Remaining: "- [ ] 礼玥回归"}
	partialMerged := svc.mergedOutbox(binding, partialAgain)
	if partialMerged.Key != notifyKey(testIssue, "merged", "r2") {
		t.Fatalf("second partial merged key = %q", partialMerged.Key)
	}
	if got, want := decodePayload(t, partialMerged).Text,
		"✅ PR 已合并，本轮为部分交付：源 Issue 保持打开，剩余事项见 PR 描述；如需开始下一轮，请回复 /continue。\n"+prLink; got != want {
		t.Fatalf("second partial merged notice = %q, want %q", got, want)
	}

	// A continued round's rework notice also escapes round one's key space.
	reworked := testTask(stateRunning)
	reworked.ReviewRounds = 2
	reworked.DeliveryHistory = continueHistory(daemonclient.DeliveryRecord{Round: 1, PRNumber: 12, PRURL: prLink, MergedAt: reworked.UpdatedAt})
	rework := svc.reworkOutbox(binding, reworked)
	if rework.Key != notifyKey(testIssue, "rework", "r2:2") {
		t.Fatalf("continued rework key = %q", rework.Key)
	}
}

// TestFirstRoundNoticesByteIdenticalWithoutHistory pins the default
// behaviour: a task without delivery history produces exactly today's
// notice texts and key shapes (older daemons that omit delivery_history
// decode the same nil slice).
func TestFirstRoundNoticesByteIdenticalWithoutHistory(t *testing.T) {
	svc, _ := newTestService(t, testRoute("compact"))
	binding := &store.Binding{IssueKey: testIssue, Bot: testBot, ChatID: testChat}
	const issueLink = "https://github.com/1b-coach/mr-1b/issues/7"
	const prLink = "https://github.com/1b-coach/mr-1b/pull/12"

	start := svc.startOutbox(binding, testTask(stateRunning))
	if start.Key != notifyKey(testIssue, "start", "") {
		t.Fatalf("start key = %q", start.Key)
	}
	if got, want := decodePayload(t, start).Text, "🚀 已开始处理 #7：优化首页加载\n"+issueLink; got != want {
		t.Fatalf("start notice = %q, want %q", got, want)
	}

	merged := svc.mergedOutbox(binding, testTask(stateMerged))
	if merged.Key != notifyKey(testIssue, "merged", "") {
		t.Fatalf("merged key = %q", merged.Key)
	}
	if got, want := decodePayload(t, merged).Text, "🎉 已合并交付，本次需求完成。\n"+prLink; got != want {
		t.Fatalf("merged notice = %q, want %q", got, want)
	}

	reworkTask := testTask(stateRunning)
	reworkTask.ReviewRounds = 2
	rework := svc.reworkOutbox(binding, reworkTask)
	if rework.Key != notifyKey(testIssue, "rework", "2") {
		t.Fatalf("rework key = %q", rework.Key)
	}
	if got, want := decodePayload(t, rework).Text, "🔄 独立审查第 2 轮未通过，已自动打回继续修复。\n"+issueLink; got != want {
		t.Fatalf("rework notice = %q, want %q", got, want)
	}
}

// TestContinuedRoundStartNoticeDeliversAfterRoundOne pins the delivery
// path: round one's start row is already delivered under the unscoped key,
// and the continued round's start notice is enqueued fresh under its
// round-scoped key instead of being swallowed by the key collision.
func TestContinuedRoundStartNoticeDeliversAfterRoundOne(t *testing.T) {
	ctx := context.Background()
	svc, st := newTestService(t, testRoute("compact"))
	binding := seedBinding(t, st, testIssue, testRequester, stateQueued)
	payload, err := encodePayload(store.OutboundPayload{Text: "round one start"})
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := st.EnqueueOutbox(ctx, store.Outbox{
		Key: notifyKey(testIssue, "start", ""), Bot: testBot, ChatID: testChat, IssueKey: testIssue, Payload: payload,
	}); err != nil || !queued {
		t.Fatalf("seed round-one start row: queued=%v err=%v", queued, err)
	}

	running := testTask(stateRunning)
	running.DeliveryHistory = continueHistory(daemonclient.DeliveryRecord{
		Round: 1, PRNumber: 12, PRURL: running.PRURL, MergedAt: running.UpdatedAt,
	})
	if err := svc.notifyTaskEvent(ctx, testRoute("compact"), binding, running, nil, false); err != nil {
		t.Fatal(err)
	}
	item, ok := notificationItem(t, st, notifyKey(testIssue, "start", "r2"))
	if !ok {
		t.Fatalf("continued start notice missing under %q (pending: %v)", notifyKey(testIssue, "start", "r2"), pendingKeys(t, st))
	}
	if text := decodePayload(t, item).Text; !strings.Contains(text, "第 2 轮") || !strings.Contains(text, "#12") {
		t.Fatalf("continued start notice = %q", text)
	}
}

// TestContinuedRoundStartNoticeSurvivesAMissedQueuedFrame pins the delivery
// path after a restart or resync between the accepted continue and the
// queued frame: the next observation is merged -> running, which must still
// produce the continued round's start notice.
func TestContinuedRoundStartNoticeSurvivesAMissedQueuedFrame(t *testing.T) {
	ctx := context.Background()
	svc, st := newTestService(t, testRoute("compact"))
	binding := seedBinding(t, st, testIssue, testRequester, stateMerged)
	// The stream compares against the binding's last notified state, which
	// the store seeding above does not set on the returned binding.
	binding.LastNotifiedState = stateMerged

	running := testTask(stateRunning)
	running.DeliveryHistory = continueHistory(daemonclient.DeliveryRecord{
		Round: 1, PRNumber: 12, PRURL: running.PRURL, MergedAt: running.UpdatedAt,
	})
	if err := svc.notifyTaskEvent(ctx, testRoute("compact"), binding, running, nil, false); err != nil {
		t.Fatal(err)
	}
	item, ok := notificationItem(t, st, notifyKey(testIssue, "start", "r2"))
	if !ok {
		t.Fatalf("continued start notice missing after the missed queued frame (pending: %v)", pendingKeys(t, st))
	}
	if text := decodePayload(t, item).Text; !strings.Contains(text, "第 2 轮") || !strings.Contains(text, "#12") {
		t.Fatalf("continued start notice = %q", text)
	}
}
