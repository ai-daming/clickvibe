package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestTransportNoticeRendersOnlyFixedText(t *testing.T) {
	for _, tc := range []struct {
		action string
		kind   transportNoticeKind
		want   string
	}{
		{"reconnect 2/5", transportReconnect, "连接重试中（2/5）"},
		{"reconnect 1/1", transportReconnect, "连接重试中（1/1）"},
		{"reconnect 999/999", transportReconnect, "连接重试中（999/999）"},
		{"reconnect", transportReconnect, "连接重试中"},
		{"reconnect 02/5", transportReconnect, "连接重试中"},
		{"reconnect 1/05", transportReconnect, "连接重试中"},
		{"reconnect 0/5", transportReconnect, "连接重试中"},
		{"reconnect 7/5", transportReconnect, "连接重试中"},
		{"reconnect 1234/5", transportReconnect, "连接重试中"},
		{"reconnect 1/1234", transportReconnect, "连接重试中"},
		{"reconnect +2/5", transportReconnect, "连接重试中"},
		{"reconnect ２/5", transportReconnect, "连接重试中"},
		{"reconnect  2/5", transportReconnect, "连接重试中"},
		{"reconnect\n2/5", transportReconnect, "连接重试中"},
		{"reconnect 2/5 ", transportReconnect, "连接重试中"},
		{"Reconnect 2/5", transportReconnect, "连接重试中"},
		{"reconnect 2/5 Bearer private", transportReconnect, "连接重试中"},
		{"fallback https", transportFallbackHTTPS, "已切换至 HTTPS 传输"},
		{"fallback", transportFallback, "传输方式降级"},
		{"fallback HTTPS", transportFallback, "传输方式降级"},
		{"fallback https\n", transportFallback, "传输方式降级"},
		{"fallback https://example.invalid/private", transportFallback, "传输方式降级"},
		{"handoff unsafe", transportUnknown, ""},
		{"", transportUnknown, ""},
	} {
		if kind, got := transportNotice(tc.action); kind != tc.kind || got != tc.want {
			t.Errorf("transportNotice(%q) = (%v, %q), want (%v, %q)", tc.action, kind, got, tc.kind, tc.want)
		}
	}
}

// TestExecutionActivityTransportNotice: the activity switch shares the
// transportNotice classifier, so exactly the fixed texts surface and
// everything unrecognized — including near-miss types — stays empty.
func TestExecutionActivityTransportNotice(t *testing.T) {
	for _, tc := range []struct {
		progress daemonclient.Progress
		want     string
	}{
		{daemonclient.Progress{Type: "transport_notice", Action: "reconnect 2/5"}, "连接重试中（2/5）"},
		{daemonclient.Progress{Type: "transport_notice", Action: "reconnect"}, "连接重试中"},
		{daemonclient.Progress{Type: "transport_notice", Action: "reconnect 02/5"}, "连接重试中"},
		{daemonclient.Progress{Type: "transport_notice", Action: "fallback https"}, "已切换至 HTTPS 传输"},
		{daemonclient.Progress{Type: "transport_notice", Action: "fallback"}, "传输方式降级"},
		{daemonclient.Progress{Type: "transport_notice", Action: "fallback https://example.invalid/private"}, "传输方式降级"},
		{daemonclient.Progress{Type: "transport_notice", Action: "handoff unsafe"}, ""},
		{daemonclient.Progress{Type: "Transport_Notice", Action: "reconnect 2/5"}, ""},
		{daemonclient.Progress{Type: "transport_notice"}, ""},
	} {
		if got := executionActivity(tc.progress); got != tc.want {
			t.Errorf("executionActivity(%+v) = %q, want %q", tc.progress, got, tc.want)
		}
	}
}

func TestExecutionSearchShowsTheCommandArguments(t *testing.T) {
	for _, tc := range []struct{ action, want string }{
		{`bash cd web && rg -n 'onOpenAutoFocus|Drawer' src/ -A 3 | head -30`, `查找项目文件 · rg -n 'onOpenAutoFocus|Drawer' src/ -A 3`},
		{`bash ls -la "src/components/ui" 2>/dev/null; echo private; grep -in "A  B" src/theme.ts`, `查找项目文件 · ls -la "src/components/ui"；grep -in "A  B" src/theme.ts`},
		{`bash find src -name '*.tsx' -exec echo private '{}' \;`, `查找项目文件 · find src -name '*.tsx' …`},
		{`bash rg "$(echo private)" src`, `查找项目文件 · rg … src`},
		{`bash /bin/bash -lc 'rg -n "AppShell" src'`, `查找项目文件 · rg -n "AppShell" src`},
		{`bash echo 'rg -n fake src'`, ""},
	} {
		if got := executionActivity(daemonclient.Progress{Type: "bash", Action: tc.action}); got != tc.want {
			t.Errorf("activity for %q = %q, want %q", tc.action, got, tc.want)
		}
	}
}

func TestExecutionCardResumesFromLegacyWaitingSnapshot(t *testing.T) {
	svc, st := newTestService(t)
	ctx := t.Context()
	anchor := executionCardKey(testIssue)
	previous, err := json.Marshal(store.OutboundPayload{Text: executionWaitingText, IntakeCard: &store.IntakeCard{
		Anchor: anchor, Finished: true, Timeline: []string{"Lead 已开始"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor + "/update/state/needs_input/44", Payload: previous}); err != nil {
		t.Fatal(err)
	}
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	for _, event := range []string{"state/running/46", "state/running/46"} {
		if err := svc.recordExecutionLine(ctx, ref, event, "", "", time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	card := decodePayload(t, item).IntakeCard
	if card.Anchor != item.Key || card.Finished || countKeys(t, st, anchor+"/resume/") != 1 ||
		len(card.ExecutionSteps) != 1 || card.ExecutionSteps[0].Text != executionResumedText {
		t.Fatalf("legacy waiting snapshot produced unexpected cards: %+v, %v", card, pendingKeys(t, st))
	}
}

// TestExecutionCardPhasePersistsFinalStates: the open running card carries
// the running phase; a cancelled final snapshot persists the cancelled phase
// and stays idempotent on replay.
func TestExecutionCardPhasePersistsFinalStates(t *testing.T) {
	svc, st := newTestService(t)
	ctx := t.Context()
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	if err := svc.recordExecutionLine(ctx, ref, "7", "Lead 已开始", "", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	anchor := executionCardKey(testIssue)
	open, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	if card := decodePayload(t, open).IntakeCard; card == nil || card.Finished || card.Phase != stateRunning {
		t.Fatalf("open running card = %+v", card)
	}
	cancelled := ref
	cancelled.state = stateCancelled
	event := "state/cancelled/3"
	for i := range 2 {
		if err := svc.recordExecutionLine(ctx, cancelled, event, "", "任务已取消", time.Now(), nil); err != nil {
			t.Fatal(err)
		}
		final, err := st.LatestExecutionCardProgress(ctx, anchor)
		if err != nil {
			t.Fatal(err)
		}
		card := decodePayload(t, final).IntakeCard
		if !card.Finished || card.Phase != stateCancelled || final.Key != anchor+"/update/"+event {
			t.Fatalf("cancelled card (round %d) = %+v, key = %s", i, card, final.Key)
		}
		if n := countKeys(t, st, anchor+"/update/"); n != 1 {
			t.Fatalf("cancelled replay must stay idempotent, update items = %d (%v)", n, pendingKeys(t, st))
		}
	}
}

func TestExecutionTimelineRetainsMoreStepsAndGroupsRepeats(t *testing.T) {
	var card store.IntakeCard
	at := time.Date(2026, 12, 2, 15, 49, 55, 0, time.UTC)
	for i := range 65 {
		appendExecutionStep(&card, store.ExecutionStep{Text: fmt.Sprintf("step %02d", i), At: at.Add(time.Duration(i) * time.Second)})
	}
	lastAt := at.Add(64 * time.Second)
	appendExecutionStep(&card, store.ExecutionStep{Text: "step 64", At: lastAt.Add(time.Second)})
	appendExecutionStep(&card, store.ExecutionStep{Text: "step 64", At: lastAt.Add(2 * time.Second)})
	if card.OmittedSteps != 49 || len(card.ExecutionSteps) != 16 || card.ExecutionSteps[0].Text != "step 49" {
		t.Fatalf("unexpected retained window: %d, %d, %+v", card.OmittedSteps, len(card.ExecutionSteps), card.ExecutionSteps[0])
	}
	last := card.ExecutionSteps[len(card.ExecutionSteps)-1]
	if last.Count != 3 || !last.Since.Equal(lastAt) || !last.At.Equal(lastAt.Add(2*time.Second)) {
		t.Fatalf("repeat grouping lost its time range: %+v", last)
	}
}

// noticeEdgeHarness builds a compact-route service with a fake clock and a
// pre-indexed running task so transport frames flow through the real
// handleEvent dispatch (suppression ring included).
func noticeEdgeHarness(t *testing.T) (*Service, *store.Store, *fakeClock, *nodeState) {
	t.Helper()
	svc, st := newTestService(t, testRoute("compact"))
	clock := newFakeClock()
	svc.Now = clock.Now
	node := &nodeState{taskIndex: map[string]taskRef{
		"t1": {issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"},
	}}
	return svc, st, clock, node
}

// sendNotice delivers one transport-notice frame at fake time at.
func sendNotice(t *testing.T, svc *Service, clock *fakeClock, n *nodeState,
	id, role, actor string, run int64, action string, at time.Time) {
	t.Helper()
	clock.Advance(at.Sub(clock.Now()))
	sendRunFrame(t, svc, n, id, "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: role, RunID: run, ActorID: actor, Label: "组件接入",
		Type: "transport_notice", Action: action, TS: at,
	})
}

// TestExecutionAppendKeepsNoticeAndOrdinaryGroupsApart: identical text
// never lets an ordinary step absorb a notice group or join one, while each
// kind still groups its own consecutive repeats.
func TestExecutionAppendKeepsNoticeAndOrdinaryGroupsApart(t *testing.T) {
	at := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	text := "🛠️ 组件接入 · 连接重试中（2/5）"
	notice := store.ExecutionNotice{TaskID: "t1", ActorID: "w-1"}
	var card store.IntakeCard
	appendExecutionStep(&card, store.ExecutionStep{Text: text, At: at, Notice: notice})
	appendExecutionStep(&card, store.ExecutionStep{Text: text, At: at.Add(time.Second), Notice: notice})
	// Identical ordinary text after the notice starts its own group.
	appendExecutionStep(&card, store.ExecutionStep{Text: text, At: at.Add(2 * time.Second)})
	appendExecutionStep(&card, store.ExecutionStep{Text: text, At: at.Add(3 * time.Second)})
	steps := card.ExecutionSteps
	if len(steps) != 2 || steps[0].Count != 2 || !steps[0].Since.Equal(at) ||
		steps[0].Notice != notice || steps[1].Count != 2 ||
		steps[1].Notice != (store.ExecutionNotice{}) || !steps[1].Since.Equal(at.Add(2*time.Second)) {
		t.Fatalf("notice and ordinary groups mixed: %+v", steps)
	}
}

// TestTransportNoticeGroupingEdges covers the durable notice-group edges
// beyond the cross-window dispatch regression: distinct intervening entries
// break consecutiveness, legacy role/run identities stay apart from actors
// and each other, and older rows without notice metadata never merge.
func TestTransportNoticeGroupingEdges(t *testing.T) {
	at := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	anchor := executionCardKey(testIssue)
	workerNotice := store.ExecutionNotice{TaskID: "t1", Role: "worker", RunID: 8}

	t.Run("a distinct intervening entry breaks the group", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		sendNotice(t, svc, clock, node, "21", "worker", "w-1", 8, "reconnect 1/5", at)
		sendNotice(t, svc, clock, node, "22", "worker", "w-1", 8, "fallback", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "23", "worker", "w-1", 8, "reconnect 1/5", at.Add(12*time.Second))
		_, payload := latestExecutionCard(t, st, anchor)
		steps := payload.IntakeCard.ExecutionSteps
		if len(steps) != 3 || steps[0].Count != 0 || steps[2].Count != 0 ||
			steps[0].Text != steps[2].Text || steps[1].Text != "🛠️ 组件接入 · 传输方式降级" {
			t.Fatalf("intervening notice failed to split the groups: %+v", steps)
		}
	})

	t.Run("legacy run identity and actor identity stay apart", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		sendNotice(t, svc, clock, node, "31", "worker", "", 8, "reconnect 1/5", at)
		sendNotice(t, svc, clock, node, "32", "worker", "", 8, "reconnect 1/5", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "33", "worker", "", 9, "reconnect 1/5", at.Add(12*time.Second))
		sendNotice(t, svc, clock, node, "34", "worker", "w-1", 8, "reconnect 1/5", at.Add(18*time.Second))
		// Same display text as the actor's step, but the legacy identity differs.
		sendNotice(t, svc, clock, node, "35", "worker", "", 8, "reconnect 1/5", at.Add(24*time.Second))
		_, payload := latestExecutionCard(t, st, anchor)
		steps := payload.IntakeCard.ExecutionSteps
		wantNotices := []store.ExecutionNotice{workerNotice,
			{TaskID: "t1", Role: "worker", RunID: 9}, {TaskID: "t1", ActorID: "w-1"}, workerNotice}
		if len(steps) != len(wantNotices) || steps[0].Count != 2 {
			t.Fatalf("identity rows = %+v", steps)
		}
		for i, step := range steps {
			if step.Notice != wantNotices[i] {
				t.Fatalf("step %d notice = %+v, want %+v", i, step.Notice, wantNotices[i])
			}
			if i > 0 && step.Count != 0 {
				t.Fatalf("step %d merged across identities: %+v", i, step)
			}
		}
	})

	t.Run("lead notices group by their own identity", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		sendNotice(t, svc, clock, node, "41", "lead", "", 2, "reconnect 1/5", at)
		sendNotice(t, svc, clock, node, "42", "lead", "", 2, "reconnect 1/5", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "43", "worker", "", 2, "reconnect 1/5", at.Add(12*time.Second))
		_, payload := latestExecutionCard(t, st, anchor)
		steps := payload.IntakeCard.ExecutionSteps
		if len(steps) != 2 || steps[0].Count != 2 || steps[0].Text != "Lead · 连接重试中（1/5）" ||
			steps[1].Text != "🛠️ 组件接入 · 连接重试中（1/5）" ||
			steps[0].Notice != (store.ExecutionNotice{TaskID: "t1", Role: "lead", RunID: 2}) ||
			steps[1].Notice != (store.ExecutionNotice{TaskID: "t1", Role: "worker", RunID: 2}) {
			t.Fatalf("lead grouping = %+v", steps)
		}
	})

	t.Run("older rows without notice metadata never merge", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		legacy := store.ExecutionStep{Text: "🛠️ 组件接入 · 连接重试中（1/5）", At: at, Count: 5}
		payload, err := json.Marshal(store.OutboundPayload{IntakeCard: &store.IntakeCard{
			Anchor: anchor, CardOnly: true, Phase: stateRunning, LastExecutionEvent: 100,
			ExecutionSteps: []store.ExecutionStep{legacy},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{Key: anchor, Payload: payload}); err != nil {
			t.Fatal(err)
		}
		sendNotice(t, svc, clock, node, "101", "worker", "w-1", 8, "reconnect 1/5", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "102", "worker", "w-1", 8, "reconnect 1/5", at.Add(12*time.Second))
		_, card := latestExecutionCard(t, st, anchor)
		steps := card.IntakeCard.ExecutionSteps
		if len(steps) != 2 || steps[0].Count != 5 || steps[0].Notice != (store.ExecutionNotice{}) ||
			!steps[0].At.Equal(at) || steps[1].Count != 2 {
			t.Fatalf("legacy row must stay untouched and new notices group apart: %+v", steps)
		}
	})
}

// sendRunFrame drives one encoded SSE frame through the normal handleEvent
// entry with the task pre-indexed, mirroring a live stream.
func sendRunFrame(t *testing.T, svc *Service, node *nodeState, id, event string, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.handleEvent(t.Context(), node, daemonclient.Event{ID: id, Type: event, Data: data}); err != nil {
		t.Fatal(err)
	}
}

func latestExecutionCard(t *testing.T, st *store.Store, anchor string) (store.Outbox, store.OutboundPayload) {
	t.Helper()
	item, err := st.LatestIntakeCardProgress(t.Context(), anchor, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	return item, decodePayload(t, item)
}

func timelineTexts(card *store.IntakeCard) []string {
	texts := make([]string, 0, len(card.ExecutionSteps))
	for _, step := range card.ExecutionSteps {
		texts = append(texts, step.Text)
	}
	return texts
}

func TestExecutionActorTurnsCollapseRowsAndRejectStaleFrames(t *testing.T) {
	svc, st := newTestService(t)
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}
	anchor := executionCardKey(testIssue)

	started := func(eventID string, runID, attempt int64) {
		t.Helper()
		sendRunFrame(t, svc, node, eventID, "run.started", daemonclient.RunLifecycle{
			TaskID: "t1", Role: "worker", RunID: runID, ActorID: "w-1", Attempt: attempt, Label: "组件接入"})
	}
	analyzing := func(eventID string, runID, attempt int64) {
		t.Helper()
		sendRunFrame(t, svc, node, eventID, "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: runID, ActorID: "w-1", Attempt: attempt,
			Label: "组件接入", Type: "thinking", TS: time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)})
	}

	// Turn 1 dispatch, then a failure whose summary carries a credential.
	started("11", 8, 1)
	analyzing("12", 8, 1)
	secret := "ghp_" + strings.Repeat("a", 30)
	sendRunFrame(t, svc, node, "13", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1, Label: "组件接入",
		Status: "failed", Summary: "exit 1: token " + secret + " rejected",
		FinishedAt: time.Date(2026, 12, 2, 15, 1, 0, 0, time.UTC)})
	_, card := latestExecutionCard(t, st, anchor)
	if len(card.IntakeCard.Workers) != 1 || card.IntakeCard.Workers[0].Turn != 1 ||
		card.IntakeCard.Workers[0].Status != "failed" ||
		card.IntakeCard.Workers[0].Activity != "exit 1: token [REDACTED] rejected" ||
		card.IntakeCard.Workers[0].Title != "🛠️ 组件接入" {
		t.Fatalf("turn 1 worker row = %+v", card.IntakeCard.Workers)
	}
	if got, want := timelineTexts(card.IntakeCard),
		[]string{"已派发 🛠️ 组件接入", "🛠️ 组件接入 · 正在分析", "🛠️ 组件接入 未完成 · exit 1: token [REDACTED] rejected"}; !slices.Equal(got, want) {
		t.Fatalf("turn 1 timeline = %q", got)
	}
	if strings.Contains(card.IntakeCard.ExecutionSteps[2].Text, secret) {
		t.Fatalf("timeline leaked the credential: %q", card.IntakeCard.ExecutionSteps[2].Text)
	}

	// Turn 2 of the same actor collapses onto the same row with the round
	// suffix, transitioning straight from failed to running.
	started("14", 9, 2)
	_, card = latestExecutionCard(t, st, anchor)
	workers := card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 9 || workers[0].Turn != 2 ||
		workers[0].ActorID != "w-1" || workers[0].Status != "running" ||
		workers[0].Title != "🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("turn 2 worker row = %+v", workers)
	}
	if got := timelineTexts(card.IntakeCard); len(got) != 4 || got[3] != "已派发 🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("turn 2 timeline = %q", got)
	}

	// Late old progress/finish from turn 1 is rejected wholesale, timeline
	// line included.
	analyzing("15", 8, 1)
	sendRunFrame(t, svc, node, "16", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1, Label: "组件接入",
		Status: "failed", Summary: "迟到的原因", FinishedAt: time.Date(2026, 12, 2, 15, 2, 0, 0, time.UTC)})
	item, card := latestExecutionCard(t, st, anchor)
	if item.Key != anchor+"/update/14" || len(card.IntakeCard.Workers) != 1 ||
		card.IntakeCard.Workers[0].RunID != 9 || len(card.IntakeCard.ExecutionSteps) != 4 {
		t.Fatalf("stale frames mutated the card: key=%s card=%+v", item.Key, card.IntakeCard)
	}

	// Turn 2 completes; then same-turn progress and a duplicate start after
	// the terminal outcome are rejected while exact-replay idempotency holds.
	sendRunFrame(t, svc, node, "17", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2, Label: "组件接入",
		Status: "completed", Summary: "交付完成", FinishedAt: time.Date(2026, 12, 2, 15, 3, 0, 0, time.UTC)})
	_, card = latestExecutionCard(t, st, anchor)
	if card.IntakeCard.Workers[0].Status != "completed" || card.IntakeCard.Workers[0].Activity != "交付完成" ||
		len(card.IntakeCard.ExecutionSteps) != 5 ||
		card.IntakeCard.ExecutionSteps[4].Text != "🛠️ 组件接入（第 2 轮） 已完成 · 交付完成" {
		t.Fatalf("turn 2 completion = %+v", card.IntakeCard)
	}
	analyzing("18", 9, 2)
	started("19", 9, 2)
	sendRunFrame(t, svc, node, "17", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2, Label: "组件接入",
		Status: "completed", Summary: "交付完成", FinishedAt: time.Date(2026, 12, 2, 15, 3, 0, 0, time.UTC)})
	item, card = latestExecutionCard(t, st, anchor)
	if item.Key != anchor+"/update/17" || card.IntakeCard.Workers[0].Status != "completed" ||
		len(card.IntakeCard.ExecutionSteps) != 5 || countKeys(t, st, anchor+"/update/") != 4 {
		t.Fatalf("post-terminal frames mutated the card: key=%s card=%+v keys=%v",
			item.Key, card.IntakeCard, pendingKeys(t, st))
	}
}

func TestExecutionLegacyRowsEnrichWithoutDuplicating(t *testing.T) {
	svc, st := newTestService(t)
	ctx := t.Context()
	anchor := executionCardKey(testIssue)
	// A legacy persisted snapshot: old ExecutionWorker JSON without actor id
	// or turn, title carrying the global run id.
	previous, err := json.Marshal(store.OutboundPayload{IntakeCard: &store.IntakeCard{
		Anchor: anchor, CardOnly: true,
		ExecutionSteps: []store.ExecutionStep{{Text: "已派发 Worker #8（组件接入）"}},
		Workers:        []store.ExecutionWorker{{RunID: 8, Title: "Worker #8（组件接入）", Status: "running"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor + "/update/100", Payload: previous}); err != nil {
		t.Fatal(err)
	}
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}

	// Legacy daemon frame (no actor id/attempt, no label) matches by the
	// exact run id: the known label survives from the legacy title while the
	// misleading global run id is dropped, and no actor turn is claimed.
	sendRunFrame(t, svc, node, "101", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, Attempt: 3, Type: "bash", Action: "bash npm run build"})
	_, card := latestExecutionCard(t, st, anchor)
	workers := card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 8 || workers[0].Activity != "运行构建" ||
		workers[0].ActorID != "" || workers[0].Turn != 0 || workers[0].Label != "组件接入" ||
		workers[0].Title != "🛠️ 组件接入" {
		t.Fatalf("legacy frame update = %+v", workers)
	}

	// The actor id reconciles onto that exact-run legacy row instead of
	// duplicating it, and the identity persists in the stored JSON.
	sendRunFrame(t, svc, node, "102", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1, Type: "thinking"})
	_, card = latestExecutionCard(t, st, anchor)
	workers = card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].ActorID != "w-1" || workers[0].Turn != 1 ||
		workers[0].Title != "🛠️ 组件接入" {
		t.Fatalf("actor enrichment = %+v", workers)
	}

	// The actor's next turn keeps one row per actor.
	sendRunFrame(t, svc, node, "103", "run.started", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2, Label: "组件接入"})
	_, card = latestExecutionCard(t, st, anchor)
	workers = card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 9 || workers[0].Turn != 2 ||
		workers[0].Title != "🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("actor next turn = %+v", workers)
	}

	// A distinct legacy run id is never inferred into the known identity:
	// it gets its own anonymous row, updated by its own legacy finish.
	sendRunFrame(t, svc, node, "104", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 12, Type: "thinking"})
	sendRunFrame(t, svc, node, "105", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 12, Status: "aborted", Summary: "人工中止",
		FinishedAt: time.Date(2026, 12, 2, 15, 5, 0, 0, time.UTC)})
	_, card = latestExecutionCard(t, st, anchor)
	workers = card.IntakeCard.Workers
	if len(workers) != 2 || workers[0].ActorID != "w-1" || workers[0].Status != "running" ||
		workers[1].ActorID != "" || workers[1].RunID != 12 || workers[1].Status != "aborted" {
		t.Fatalf("distinct legacy run rows = %+v", workers)
	}
}

func TestExecutionTerminalLegacyRunEnrichesWithoutRestarting(t *testing.T) {
	for _, tc := range []struct {
		name          string
		hasOlderActor bool
		event         string
	}{
		{"duplicate with late start", true, "run.started"},
		{"duplicate with late progress", true, "run.progress"},
		{"exact legacy row with late progress", false, "run.progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t)
			ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
			node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
				progress: map[string]*progressWindow{}, revs: map[string]int64{}}
			anchor := executionCardKey(testIssue)
			if tc.hasOlderActor {
				sendRunFrame(t, svc, node, "11", "run.started", daemonclient.RunLifecycle{
					TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1, Label: "组件接入"})
			}

			finishedAt := time.Date(2026, 12, 2, 15, 1, 0, 0, time.UTC)
			sendRunFrame(t, svc, node, "12", "run.finished", daemonclient.RunLifecycle{
				TaskID: "t1", Role: "worker", RunID: 9, Status: "failed", Label: "组件接入",
				Summary: "验证失败", FinishedAt: finishedAt})
			_, before := latestExecutionCard(t, st, anchor)
			if tc.hasOlderActor && (len(before.IntakeCard.Workers) != 2 || before.IntakeCard.Workers[1].ActorID != "") {
				t.Fatalf("legacy finish inferred actor identity: %+v", before.IntakeCard.Workers)
			}

			if tc.event == "run.started" {
				sendRunFrame(t, svc, node, "13", tc.event, daemonclient.RunLifecycle{
					TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2})
			} else {
				sendRunFrame(t, svc, node, "13", tc.event, daemonclient.Progress{
					TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2,
					Type: "thinking", TS: finishedAt.Add(time.Minute)})
			}

			item, after := latestExecutionCard(t, st, anchor)
			want := store.ExecutionWorker{RunID: 9, ActorID: "w-1", Turn: 2, Label: "组件接入",
				Title: "🛠️ 组件接入（第 2 轮）", Status: "failed", Activity: "验证失败", UpdatedAt: finishedAt}
			if item.Key != anchor+"/update/13" || !slices.Equal(after.IntakeCard.Workers, []store.ExecutionWorker{want}) {
				t.Fatalf("reconciled snapshot = %s, %+v, want %+v", item.Key, after.IntakeCard.Workers, want)
			}
			if !slices.Equal(after.IntakeCard.ExecutionSteps, before.IntakeCard.ExecutionSteps) {
				t.Fatalf("stale frame changed timeline: %+v", after.IntakeCard.ExecutionSteps)
			}
		})
	}
}

func TestSanitizeSummaryRedactsAndBounds(t *testing.T) {
	token := "ghp_" + strings.Repeat("x", 36)
	cases := []struct{ in, want string }{
		{"缺少模型凭据", "缺少模型凭据"},
		{"exit 1: token " + token + " rejected", "exit 1: token [REDACTED] rejected"},
		{"auth failed: bearer " + strings.Repeat("k", 20) + " expired", "auth failed: bearer [REDACTED] expired"},
		{"auth failed:\r\n bearer\t" + strings.Repeat("k", 20) + "\n expired", "auth failed: bearer [REDACTED] expired"},
		{"HTTP 401 Authorization: Bearer a", "HTTP 401 Authorization: Bearer [REDACTED]"},
		{"HTTP 401 Authorization: Bearer zQ7nP4", "HTTP 401 Authorization: Bearer [REDACTED]"},
		{"clone https://user:secret123@github.com/o/r failed", "clone [REDACTED]github.com/o/r failed"},
	}
	for _, tc := range cases {
		if got := SanitizeSummary(tc.in, 120); got != tc.want {
			t.Errorf("SanitizeSummary(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := SanitizeSummary(tc.want, 120); got != tc.want {
			t.Errorf("redacting an already sanitized summary = %q, want %q", got, tc.want)
		}
	}
	// Bounding happens after redaction so no fragment of the secret can
	// survive at the cut.
	got := SanitizeSummary("deployment failed with exit status 1: "+token+" tail", 20)
	if strings.Contains(got, "ghp_") || len([]rune(got)) > 21 || !strings.HasSuffix(got, "…") {
		t.Errorf("bounded sanitize = %q", got)
	}

	// The old 480-rune pre-truncation left a short fragment of the second
	// token that was visible after the long first token was redacted.
	if got := executionSummary("ghp_" + strings.Repeat("y", 464) + "\n" + token); got != "[REDACTED] [REDACTED]" {
		t.Errorf("run summary at credential boundary = %q", got)
	}
}

func TestExecutionFailureRedactsShortBearer(t *testing.T) {
	svc, st := newTestService(t)
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref}}
	anchor := executionCardKey(testIssue)
	const secret = "zQ7nP4"
	const reason = "HTTP 401 Authorization: Bearer [REDACTED]"
	for i, status := range []string{"aborted", "failed"} {
		sendRunFrame(t, svc, node, fmt.Sprint(i+1), "run.finished", daemonclient.RunLifecycle{
			TaskID: "t1", Role: "worker", RunID: int64(i + 8), Status: status,
			Summary: "HTTP 401 Authorization: Bearer " + secret,
		})
		item, payload := latestExecutionCard(t, st, anchor)
		if strings.Contains(string(item.Payload), secret) {
			t.Fatal("execution outbox payload contains the cleartext Bearer value")
		}
		if card := payload.IntakeCard; card.Workers[i].Activity != reason ||
			!strings.Contains(card.ExecutionSteps[i].Text, reason) {
			t.Fatalf("missing redacted diagnosis for %s: %+v", status, card)
		}
	}
}

func TestExecutionAnalyzingHeartbeatEnrichesAttemptAndReconcilesDuplicate(t *testing.T) {
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	actor := store.ExecutionWorker{RunID: 8, ActorID: "w-1", Label: "Worker", Title: "🛠️ Worker",
		Status: "running", Activity: "正在分析", UpdatedAt: at}
	update := actor
	update.Turn, update.UpdatedAt = 1, at.Add(time.Second)
	for _, tc := range []struct{ name, duplicateStatus string }{
		{"missing attempt", ""},
		{"running duplicate", "running"},
		{"terminal duplicate", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duplicate := actor
			duplicate.ActorID, duplicate.Status = "", tc.duplicateStatus
			want := actor
			want.Turn = 1
			if tc.duplicateStatus == "failed" {
				duplicate.Activity = "HTTP 401"
				want.Status, want.Activity = duplicate.Status, duplicate.Activity
			}
			card := store.IntakeCard{Workers: []store.ExecutionWorker{actor}}
			if tc.duplicateStatus != "" {
				withAttempt := actor
				withAttempt.Turn = 1
				card.Workers = []store.ExecutionWorker{duplicate, withAttempt}
			}
			if title, ok := updateExecutionWorker(&card, update); !ok || title != "" ||
				!slices.Equal(card.Workers, []store.ExecutionWorker{want}) {
				t.Fatalf("heartbeat must reconcile metadata and retain the outcome: %q %t %+v", title, ok, card.Workers)
			}
			if title, ok := updateExecutionWorker(&card, update); ok || title != "" {
				t.Fatalf("ordinary heartbeat changed the card: %q %t", title, ok)
			}
		})
	}
}

func TestExecutionActorIdentityEdges(t *testing.T) {
	svc, st := newTestService(t)
	ctx := t.Context()
	anchor := executionCardKey(testIssue)
	// A run-only row sits EARLIER in the slice than the actor row.
	previous, err := json.Marshal(store.OutboundPayload{IntakeCard: &store.IntakeCard{
		Anchor: anchor, CardOnly: true,
		Workers: []store.ExecutionWorker{
			{RunID: 12, Title: "🛠️ Worker", Status: "running"},
			{RunID: 9, ActorID: "w-1", Turn: 1, Label: "组件接入", Title: "🛠️ 组件接入",
				Status: "failed", Activity: "boom"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor + "/update/100", Payload: previous}); err != nil {
		t.Fatal(err)
	}
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}

	// A run-only row earlier in the slice never wins over the actor row: the
	// same-run frame is rejected as a same-turn restart after terminal
	// instead of being folded into the run-only row.
	sendRunFrame(t, svc, node, "101", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 1, Type: "thinking"})
	_, card := latestExecutionCard(t, st, anchor)
	if len(card.IntakeCard.Workers) != 2 || card.IntakeCard.Workers[0].RunID != 12 ||
		card.IntakeCard.Workers[0].Activity != "" || card.IntakeCard.Workers[1].Activity != "boom" {
		t.Fatalf("run-only row captured the actor frame: %+v", card.IntakeCard.Workers)
	}

	// The actor's newer run folds into the actor row wherever it sits, and
	// the run-only duplicate of the same run is reconciled away so the
	// aggregated counts never double-count. The labelless started frame
	// keeps the known label with the current round suffix in row and
	// timeline alike.
	sendRunFrame(t, svc, node, "102", "run.started", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 12, ActorID: "w-1", Attempt: 2})
	item, card := latestExecutionCard(t, st, anchor)
	workers := card.IntakeCard.Workers
	if item.Key != anchor+"/update/102" || len(workers) != 1 ||
		workers[0].RunID != 12 || workers[0].ActorID != "w-1" || workers[0].Turn != 2 ||
		workers[0].Status != "running" || workers[0].Title != "🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("actor fold over earlier run-only row = key=%s %+v", item.Key, workers)
	}
	if got := timelineTexts(card.IntakeCard); len(got) != 1 ||
		got[0] != "已派发 🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("resolved timeline line = %q", got)
	}

	// The turn completes; a newer run of the same actor starts a new turn
	// even though the frame carries no attempt at all.
	sendRunFrame(t, svc, node, "103", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 12, ActorID: "w-1", Attempt: 2, Label: "组件接入",
		Status: "failed", Summary: "再次失败", FinishedAt: time.Date(2026, 12, 2, 15, 7, 0, 0, time.UTC)})
	sendRunFrame(t, svc, node, "104", "run.started", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 13, ActorID: "w-1"})
	_, card = latestExecutionCard(t, st, anchor)
	workers = card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 13 || workers[0].Status != "running" ||
		workers[0].Turn != 2 || workers[0].Title != "🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("attempt-less new turn = %+v", workers)
	}

	// A legacy attempt without an actor id is never adopted as an actor
	// turn: the row keeps its identity and current turn, only refreshing
	// the activity.
	sendRunFrame(t, svc, node, "105", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 13, Attempt: 5, Type: "bash", Action: "bash go test ./..."})
	_, card = latestExecutionCard(t, st, anchor)
	workers = card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 13 || workers[0].ActorID != "w-1" ||
		workers[0].Turn != 2 || workers[0].Activity != "运行测试" ||
		workers[0].Title != "🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("legacy attempt must not claim the actor turn: %+v", workers)
	}
}

func TestDisplayWorkerTitleDropsLegacyRunID(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Worker #8（组件接入）", "🛠️ 组件接入"},
		{"Worker #8", "🛠️ Worker"},
		{"Worker #8 · 运行构建", "🛠️ Worker · 运行构建"},
		{"Worker #8（组件接入） · 正在分析", "🛠️ 组件接入 · 正在分析"},
		{"Worker · 运行构建", "🛠️ Worker · 运行构建"},
		{"🛠️ 组件接入（第 2 轮）", "🛠️ 组件接入（第 2 轮）"},
	} {
		if got := DisplayWorkerTitle(tc.in); got != tc.want {
			t.Errorf("DisplayWorkerTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// --- Issue #240: merged terminal snapshots carry the compact-summary
// metadata (bounded single-line title and delivered PR URL). ---

// TestExecutionMergedSnapshotCarriesCompactSummary drives the full SSE path
// (notifyIndexedTask → recordExecutionLine): the merged terminal snapshot
// persists the task's PR URL and bounded title next to its folded history,
// and a same-state replay stays idempotent.
func TestExecutionMergedSnapshotCarriesCompactSummary(t *testing.T) {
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

	send("11", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "lead"})
	send("12", "run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8, Label: "组件接入"})
	merged := testTask("merged")
	merged.Revision = running.Revision + 1
	// A long multi-line title must persist as one bounded line (issue #240).
	merged.Title = "首页优化，含标点！\t\n第二行 " + strings.Repeat("字", 130)
	daemon.setTask(merged, nil)
	send("13", "task.updated", merged)

	item, err := st.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	card := decodePayload(t, item).IntakeCard
	wantTitle := "首页优化，含标点！ 第二行 " + strings.Repeat("字", 106) + "…"
	if card == nil || !card.Finished || card.Phase != stateMerged ||
		card.PRURL != "https://github.com/1b-coach/mr-1b/pull/12" || card.MergedTitle != wantTitle ||
		item.Key != anchor+"/update/state/merged/"+fmt.Sprint(merged.Revision) ||
		len(card.ExecutionSteps) != 2 || len(card.Workers) != 1 {
		t.Fatalf("merged snapshot = key %s card %+v", item.Key, card)
	}

	// Same-state replay: no new update row, metadata unchanged.
	send("14", "task.updated", merged)
	if item, _ := latestExecutionCard(t, st, anchor); item.Key != anchor+"/update/state/merged/"+fmt.Sprint(merged.Revision) ||
		countKeys(t, st, anchor+"/update/state/merged/") != 1 {
		t.Fatalf("merged replay must stay idempotent: key=%s keys=%v", item.Key, pendingKeys(t, st))
	}
}
