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
		{`bash find src '-exec' sh -c 'private command body' \;`, `查找项目文件 · find src …`},
		{`bash find src "$mode" sh -c 'private command body' \;`, `查找项目文件 · find src …`},
		{"bash find src -ex\\\nec sh -c 'private command body' \\;", "查找项目文件 · find src …"},
		{`bash find src $'\x2dexec' sh -c 'private command body' \;`, `查找项目文件 · find src …`},
		{`bash rg needle --pre='private command body' src`, `查找项目文件 · rg needle …`},
		{`bash rg "$(echo private)" src`, `查找项目文件 · rg … src`},
		{`bash /bin/bash -lc 'rg -n "AppShell" src'`, `查找项目文件 · rg -n "AppShell" src`},
		{`bash rg private src; echo 'unclosed`, "查找项目文件（rg）"},
		{`bash /bin/bash -lc 'rg private src; echo "unclosed'`, "查找项目文件（rg）"},
		{`bash /bin/bash -lc 'rg private src; echo "unclosed' && /bin/bash -lc 'rg safe src'`, "查找项目文件（rg）"},
		{"bash rg 'two\nlines' ./pkg", "查找项目文件 · rg 'two lines' ./pkg"},
		{`bash rg 'Bearer fixtureToken!opaque' ./pkg`, `查找项目文件 · rg 'Bearer [REDACTED]' ./pkg`},
		{`bash rg 'Bearer token="whole multiword credential"' ./pkg`, `查找项目文件 · rg 'Bearer [REDACTED]' ./pkg`},
		// A quoted rg mention inside an arbitrary command never renders as a
		// search action — and arbitrary commands carry no detail at all.
		{`bash echo 'rg -n fake src'`, ""},
		{`bash private_function() { rg -n fake src; }`, ""},
	} {
		if got := executionActivity(daemonclient.Progress{Type: "bash", Action: tc.action}); got != tc.want {
			t.Errorf("activity for %q = %q, want %q", tc.action, got, tc.want)
		}
	}
}

func TestExecutionBashProjectionKeepsStatementBoundaries(t *testing.T) {
	const command = "bash go test ./pkg"
	for _, tc := range []struct{ action, want string }{
		{"bash", ""},
		{command, "运行测试 · go test ./pkg"},
		{command + "\nunrelated private words", "运行测试"},
		// A legacy action at the old daemon limit might have lost a
		// compound or unparseable suffix that the AST never gets to see.
		{command + strings.Repeat("x", 1024-len(command)), "运行测试"},
		{command + strings.Repeat("x", 1024), "运行测试"},
	} {
		if got := executionActivity(daemonclient.Progress{Type: "bash", Action: tc.action}); got != tc.want {
			t.Errorf("bash activity = %q, want %q", got, tc.want)
		}
	}
}

func TestExecutionActivityUsesOnlyKnownSuppressedCommandKinds(t *testing.T) {
	for _, tc := range []struct{ action, kind, want string }{
		{"bash", "test", "运行测试"},
		{"bash", "build", "运行构建"},
		{"bash", "install", "安装依赖"},
		{"bash", "git", "检查代码改动"},
		{"bash", "", ""},
		{"bash", "TEST", ""},
		{"bash", "private raw script", ""},
		{"bash go test ./pkg", "", "运行测试 · go test ./pkg"},
		{"bash go test ./pkg", "private raw script", "运行测试 · go test ./pkg"},
	} {
		got := executionActivity(daemonclient.Progress{Type: "bash", Action: tc.action, CommandKind: tc.kind})
		if got != tc.want {
			t.Errorf("activity for %q with kind %q = %q, want %q", tc.action, tc.kind, got, tc.want)
		}
	}
}

func TestExecutionSearchRedactsLegacyFrameBeforeStoringDetail(t *testing.T) {
	svc, st := newTestService(t)
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	const prefix = "rg -n ./pkg "
	// The old 512-rune clip kept just "ghp_". Later credential detectors
	// could no longer recognize it as a complete credential.
	action := "bash " + prefix + strings.Repeat("a", 507-len(prefix)) + " " + token
	sendRunFrame(t, svc, node, "1", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", ActorID: "w-1", RunID: 8, Attempt: 1,
		Type: "bash", Action: action, TS: time.Now(),
	})
	item, payload := latestExecutionCard(t, st, executionCardKey(testIssue))
	if strings.Contains(string(item.Payload), "ghp_") || strings.Contains(string(item.Payload), "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		t.Fatal("stored execution snapshot contains a synthetic credential fragment")
	}
	group := findExecutionGroup(payload.IntakeCard, "worker", "w-1", 8)
	if group == nil || len(group.Events) != 1 ||
		!strings.HasPrefix(group.Events[0].Text, "查找项目文件 · "+prefix) ||
		!strings.HasSuffix(group.Events[0].Text, "…") ||
		strings.ContainsAny(group.Events[0].Text, "\r\n\t") {
		t.Fatalf("unexpected stored search detail: %+v", group)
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
		if err := svc.recordExecutionLine(ctx, ref, event, "", "", time.Now(), nil, nil); err != nil {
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
	if err := svc.recordExecutionLine(ctx, ref, "7", "Lead 已开始", "", time.Now(), nil, nil); err != nil {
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
		if err := svc.recordExecutionLine(ctx, cancelled, event, "", "任务已取消", time.Now(), nil, nil); err != nil {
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

// TestTransportNoticeGroupingEdges covers the grouped notice-window edges
// beyond the cross-window dispatch regression: distinct intervening entries
// break consecutiveness, a legacy run window binds to its actor while other
// runs stay apart, lead notices group by their own identity, and older rows
// without notice metadata never merge.
func TestTransportNoticeGroupingEdges(t *testing.T) {
	at := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	anchor := executionCardKey(testIssue)

	t.Run("a distinct intervening entry breaks the group", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		sendNotice(t, svc, clock, node, "21", "worker", "w-1", 8, "reconnect 1/5", at)
		sendNotice(t, svc, clock, node, "22", "worker", "w-1", 8, "fallback", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "23", "worker", "w-1", 8, "reconnect 1/5", at.Add(12*time.Second))
		_, payload := latestExecutionCard(t, st, anchor)
		group := findExecutionGroup(payload.IntakeCard, "worker", "w-1", 8)
		steps := payload.IntakeCard.ExecutionSteps
		if len(payload.IntakeCard.Groups) != 1 || len(steps) != 0 || group == nil ||
			len(group.Events) != 3 || group.Events[0].Count != 0 || group.Events[2].Count != 0 ||
			group.Events[0].Text != group.Events[2].Text || group.Events[1].Text != "传输方式降级" {
			t.Fatalf("intervening notice failed to split the groups: %+v %+v", group.Events, steps)
		}
	})

	t.Run("legacy run identity binds to its actor and stays apart from other runs", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		sendNotice(t, svc, clock, node, "31", "worker", "", 8, "reconnect 1/5", at)
		sendNotice(t, svc, clock, node, "32", "worker", "", 8, "reconnect 1/5", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "33", "worker", "", 9, "reconnect 1/5", at.Add(12*time.Second))
		// The actor frame binds the exact legacy run-8 window to its actor
		// and further run-8 notices fold into that same bound group.
		sendNotice(t, svc, clock, node, "34", "worker", "w-1", 8, "reconnect 1/5", at.Add(18*time.Second))
		sendNotice(t, svc, clock, node, "35", "worker", "", 8, "reconnect 1/5", at.Add(24*time.Second))
		_, payload := latestExecutionCard(t, st, anchor)
		bound := findExecutionGroup(payload.IntakeCard, "worker", "w-1", 8)
		other := findExecutionGroup(payload.IntakeCard, "worker", "", 9)
		if len(payload.IntakeCard.Groups) != 2 || bound == nil || other == nil ||
			bound.ActorID != "w-1" || len(bound.Events) != 1 || bound.Events[0].Count != 4 ||
			other.ActorID != "" || other.RunID != 9 || other.Events[0].Count != 0 {
			t.Fatalf("legacy/actor binding = %+v", payload.IntakeCard.Groups)
		}
	})

	t.Run("lead notices group by their own identity", func(t *testing.T) {
		svc, st, clock, node := noticeEdgeHarness(t)
		sendNotice(t, svc, clock, node, "41", "lead", "", 2, "reconnect 1/5", at)
		sendNotice(t, svc, clock, node, "42", "lead", "", 2, "reconnect 1/5", at.Add(6*time.Second))
		sendNotice(t, svc, clock, node, "43", "worker", "", 2, "reconnect 1/5", at.Add(12*time.Second))
		_, payload := latestExecutionCard(t, st, anchor)
		lead := findExecutionGroup(payload.IntakeCard, "lead", "", 0)
		worker := findExecutionGroup(payload.IntakeCard, "worker", "", 2)
		if len(payload.IntakeCard.Groups) != 2 || lead == nil || worker == nil ||
			lead.Title != "Lead" || len(lead.Events) != 1 || lead.Events[0].Count != 2 ||
			worker.Title != "🛠️ 组件接入" || worker.Events[0].Count != 0 {
			t.Fatalf("lead grouping = %+v", payload.IntakeCard.Groups)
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
		group := findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)
		if len(steps) != 1 || steps[0].Count != 5 || steps[0].Notice != (store.ExecutionNotice{}) ||
			!steps[0].At.Equal(at) || group == nil || len(group.Events) != 1 || group.Events[0].Count != 2 {
			t.Fatalf("legacy row must stay untouched and new notices roll into groups: %+v %+v", steps, card.IntakeCard.Groups)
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

// groupTexts renders one group's bare event texts for assertions.
func groupTexts(group store.ExecutionGroup) []string {
	texts := make([]string, 0, len(group.Events))
	for _, step := range group.Events {
		texts = append(texts, step.Text)
	}
	return texts
}

// findExecutionGroup returns the card's group for a worker actor (or the
// exact legacy run-only group when actorID is empty), or the stable role
// group for lead/reviewer (runID 0 means any).
func findExecutionGroup(card *store.IntakeCard, role, actorID string, runID int64) *store.ExecutionGroup {
	for i := range card.Groups {
		group := &card.Groups[i]
		if group.Role != role {
			continue
		}
		if role != "worker" || actorID != "" && group.ActorID == actorID ||
			actorID == "" && group.ActorID == "" && (runID == 0 || group.RunID == runID) {
			return group
		}
	}
	return nil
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
	// Issue #288: per-actor detail rolls into the worker's own group instead
	// of the shared timeline.
	group := findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)
	if group == nil || group.Title != "🛠️ 组件接入" || len(card.IntakeCard.ExecutionSteps) != 0 ||
		!slices.Equal(groupTexts(*group), []string{"已派发", "正在思考", "未完成 · exit 1: token [REDACTED] rejected"}) {
		t.Fatalf("turn 1 group = %+v, steps = %+v", card.IntakeCard.Groups, card.IntakeCard.ExecutionSteps)
	}
	if strings.Contains(group.Events[2].Text, secret) {
		t.Fatalf("group leaked the credential: %q", group.Events[2].Text)
	}

	// Turn 2 of the same actor collapses onto the same row with the round
	// suffix, transitioning straight from failed to running. The dispatch
	// resets the actor's rolling detail window for the fresh round.
	started("14", 9, 2)
	_, card = latestExecutionCard(t, st, anchor)
	workers := card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 9 || workers[0].Turn != 2 ||
		workers[0].ActorID != "w-1" || workers[0].Status != "running" ||
		workers[0].Title != "🛠️ 组件接入（第 2 轮）" {
		t.Fatalf("turn 2 worker row = %+v", workers)
	}
	group = findExecutionGroup(card.IntakeCard, "worker", "w-1", 9)
	if group == nil || group.Title != "🛠️ 组件接入（第 2 轮）" || group.RunID != 9 ||
		!slices.Equal(groupTexts(*group), []string{"正在思考", "未完成 · exit 1: token [REDACTED] rejected", "已派发"}) {
		t.Fatalf("turn 2 group must roll across attempts without reset = %+v", card.IntakeCard.Groups)
	}

	// Late old progress/finish from turn 1 is rejected wholesale, timeline
	// line included.
	analyzing("15", 8, 1)
	sendRunFrame(t, svc, node, "16", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1, Label: "组件接入",
		Status: "failed", Summary: "迟到的原因", FinishedAt: time.Date(2026, 12, 2, 15, 2, 0, 0, time.UTC)})
	item, card := latestExecutionCard(t, st, anchor)
	if item.Key != anchor+"/update/14" || len(card.IntakeCard.Workers) != 1 ||
		card.IntakeCard.Workers[0].RunID != 9 || len(card.IntakeCard.ExecutionSteps) != 0 ||
		len(findExecutionGroup(card.IntakeCard, "worker", "w-1", 9).Events) != 3 {
		t.Fatalf("stale frames mutated the card: key=%s card=%+v", item.Key, card.IntakeCard)
	}

	// Turn 2 completes; then same-turn progress and a duplicate start after
	// the terminal outcome are rejected while exact-replay idempotency holds.
	sendRunFrame(t, svc, node, "17", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2, Label: "组件接入",
		Status: "completed", Summary: "交付完成", FinishedAt: time.Date(2026, 12, 2, 15, 3, 0, 0, time.UTC)})
	_, card = latestExecutionCard(t, st, anchor)
	if card.IntakeCard.Workers[0].Status != "completed" || card.IntakeCard.Workers[0].Activity != "交付完成" {
		t.Fatalf("turn 2 completion row = %+v", card.IntakeCard.Workers)
	}
	group = findExecutionGroup(card.IntakeCard, "worker", "w-1", 9)
	if !slices.Equal(groupTexts(*group), []string{"未完成 · exit 1: token [REDACTED] rejected", "已派发", "已完成 · 交付完成"}) {
		t.Fatalf("turn 2 completion group = %+v", group.Events)
	}
	analyzing("18", 9, 2)
	started("19", 9, 2)
	sendRunFrame(t, svc, node, "17", "run.finished", daemonclient.RunLifecycle{
		TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2, Label: "组件接入",
		Status: "completed", Summary: "交付完成", FinishedAt: time.Date(2026, 12, 2, 15, 3, 0, 0, time.UTC)})
	item, card = latestExecutionCard(t, st, anchor)
	if item.Key != anchor+"/update/17" || card.IntakeCard.Workers[0].Status != "completed" ||
		len(card.IntakeCard.ExecutionSteps) != 0 ||
		!slices.Equal(groupTexts(*findExecutionGroup(card.IntakeCard, "worker", "w-1", 9)),
			[]string{"未完成 · exit 1: token [REDACTED] rejected", "已派发", "已完成 · 交付完成"}) || countKeys(t, st, anchor+"/update/") != 3 {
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
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor, IssueKey: testIssue, Payload: previous}); err != nil {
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
	flushDueExecutionProgress(t, svc, node)
	_, card := latestExecutionCard(t, st, anchor)
	workers := card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 8 || workers[0].Activity != "运行构建 · npm run build" ||
		workers[0].ActorID != "" || workers[0].Turn != 0 || workers[0].Label != "组件接入" ||
		workers[0].Title != "🛠️ 组件接入" {
		t.Fatalf("legacy frame update = %+v", workers)
	}

	// The actor id reconciles onto that exact-run legacy row instead of
	// duplicating it, and the identity persists in the stored JSON.
	sendRunFrame(t, svc, node, "102", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1, Type: "thinking"})
	flushDueExecutionProgress(t, svc, node)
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
				flushDueExecutionProgress(t, svc, node)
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

func TestExecutionReplyLineHandlesInvalidUTF8AndMultilineCredentials(t *testing.T) {
	reply := daemonclient.HumanReply{
		Source:  "web_console",
		Summary: "保留\xff\x00\u202e\n接口 api-key=\"secret-first-line\nsecret-second-line\"",
	}
	line, reason := executionReplyLine(reply)
	const want = "收到回复（Web Console）：保留� 接口 [REDACTED]"
	if line != want || reason != "" {
		t.Fatalf("reply line = %q (%s), want %q", line, reason, want)
	}
}

func TestExecutionReplyLineRedactsPrivateKeyBeforeFoldingAndClipping(t *testing.T) {
	const prefix = "收到回复（Web Console）："
	for _, tc := range []struct{ raw, safe string }{
		{"确认\nprivate_\x00key\u0085=\"synthetic\n" + strings.Repeat("密", 150) + "\"\n继续",
			"确认 private_key =\"[REDACTED]\" 继续"},
		{"确认 privateKey: >-\n  synthetic\n  " + strings.Repeat("密", 150),
			"确认 privateKey: [REDACTED]"},
		{strings.Repeat("边", 105) + " -----BEGIN EC PRIVATE KEY----- synthetic",
			strings.Repeat("边", 105) + " [REDACTED]"},
	} {
		line, reason := executionReplyLine(daemonclient.HumanReply{Source: "web_console", Summary: tc.raw})
		if line != prefix+tc.safe || reason != "" {
			t.Errorf("reply line = %q (%s), want %q", line, reason, prefix+tc.safe)
		}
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
		{`published API_KEY = "first second" next`, `published API_KEY = "[REDACTED]" next`},
		{`published "service-api-key" : 'first\' second' next`, `published "service-api-key" : '[REDACTED]' next`},
		{`published apikey = "Bearer shortSecret` + "\n" + `second" next`, `published apikey = "[REDACTED]" next`},
		{`published "service_APIKEY" = "clipped secret`, `published "service_APIKEY" = [REDACTED]`},
		{`API_KEY= "service_api-key": 'first second' next`, `API_KEY= "service_api-key": '[REDACTED]' next`},
		{"reported API_KEY :\n\t\"first second\" next", `reported API_KEY : "[REDACTED]" next`},
		{`reported "prod-service-apikey" = a next`, `reported "prod-service-apikey" = [REDACTED] next`},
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
	prefix := strings.Repeat("x", 128) + " "
	input := prefix + `api-key = "` + strings.Repeat("private ", 30) + `" retained`
	if got, want := SanitizeSummary(input, 160), prefix+`api-key = "[REDACTED]" retained`; got != want {
		t.Errorf("API key must be masked before clipping: %q, want %q", got, want)
	}
}

func TestRedactExecutionPathsKeepsColonsReadableAndURLsIntact(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"失败原因:/home/agent/secrets/build.log 已退出", "失败原因:[REDACTED] 已退出"},
		{"编译失败：/home/agent/secrets/build.log 请检查", "编译失败：[REDACTED] 请检查"},
		{"error:C:\\Users\\dev\\vault.log", "error:[REDACTED]"},
		{"driver:C:/Users/private/file.txt done", "driver:[REDACTED] done"},
		{"错误：C:\\Users\\dev\\vault.log 已处理", "错误：[REDACTED] 已处理"},
		{"unc:\\\\filer\\share\\plan.ini", "unc:[REDACTED]"},
		{"run:/srv/private/run.log 后续说明保留", "run:[REDACTED] 后续说明保留"},
		{"日志：/srv/private/app.log。继续", "日志：[REDACTED]。继续"},
		{"log:/var/private/app.log, continue", "log:[REDACTED], continue"},
		// Pre-existing boundaries keep working alongside the new colon ones.
		{"结果 /home/agent/secrets/old.log 保留", "结果 [REDACTED] 保留"},
		{"失败 C:\\Windows\\temp 展开", "失败 [REDACTED] 展开"},
		// Relative paths stay readable even directly behind a colon.
		{"查看 ./docs/notes.md 与 src/app.ts", "查看 ./docs/notes.md 与 src/app.ts"},
		{"reason:./relative/keep.md", "reason:./relative/keep.md"},
		// Normal URLs — including scheme, port and path — stay intact.
		{"https://example.com:8443/api/v1/items?tab=logs", "https://example.com:8443/api/v1/items?tab=logs"},
		{"See https://example.com:8443/docs/label:/public", "See https://example.com:8443/docs/label:/public"},
		{"日志：https://example.com/docs/guide.md", "日志：https://example.com/docs/guide.md"},
		{"http://example.com/path", "http://example.com/path"},
		// Clock-style colons never start a path.
		{"mid:12:30 与 18:02:30 保持", "mid:12:30 与 18:02:30 保持"},
	} {
		if got := RedactExecutionPaths(tc.in); got != tc.want {
			t.Errorf("RedactExecutionPaths(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRedactExecutionPathsShellEscapes(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"escaped spaces before a real parenthesis",
			`读取：(/srv/private\ dir/file\ name.pem) 完成`, `读取：([REDACTED]) 完成`},
		{"escaped tab before a real tab",
			"open /srv/private\\\tfile.pem\tthen", "open [REDACTED]\tthen"},
		{"paired backslashes before a real space",
			`open /srv/private\\ then`, `open [REDACTED] then`},
		{"odd backslash run escapes space",
			`open /srv/private\\\ file.pem then`, `open [REDACTED] then`},
		{"escaped brackets and quote before a real bracket",
			`open [/srv/private\[dir\]\"file.pem] then`, `open [[REDACTED]] then`},
		{"escaped punctuation before a prose comma",
			`open /srv/private\!, then`, `open [REDACTED], then`},
		{"paired backslashes before a prose comma",
			`open /srv/private\\, then`, `open [REDACTED], then`},
		{"Windows separators and real whitespace",
			`open C:\private\ then \\server\share\ then`, `open [REDACTED] then [REDACTED] then`},
		{"file URI before real whitespace",
			`open file:///srv/private%20directory then`, `open [REDACTED] then`},
		{"relative path and web URL",
			`open ./docs/work\ notes.md then http://example.test/guide%20notes`,
			`open ./docs/work\ notes.md then http://example.test/guide%20notes`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactExecutionPaths(tc.in)
			if got != tc.want {
				t.Fatalf("RedactExecutionPaths(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if twice := RedactExecutionPaths(got); twice != got {
				t.Errorf("redacting %q again = %q", got, twice)
			}
		})
	}
}

func TestExecutionPathBoundariesInSSEProjection(t *testing.T) {
	const marker = "private-canary"
	const publicURL = "https://example.test:8443/docs/label:/public"
	const boundedPrefix = "读取配置：「[REDACTED]」 完成 "
	cases := []struct{ name, action, want string }{
		{"quoted Windows", `读取配置："C:\Program Files\private-canary.txt" 完成`, `读取配置："[REDACTED]" 完成`},
		{"file URI", "读取配置：file:///var/private-canary.txt 完成", "读取配置：[REDACTED] 完成"},
		{"quoted web URL", "参见“" + publicURL + "”读取配置：/var/private-canary.txt 完成",
			"参见“" + publicURL + "”读取配置：[REDACTED] 完成"},
		{"quoted POSIX", "读取「/var/local entries/private-canary.txt」及 ./docs/notes.md",
			"读取「[REDACTED]」及 ./docs/notes.md"},
		{"quoted UNC", `读取 ‘\\server\fixture share\private-canary.txt’ 完成`, "读取 ‘[REDACTED]’ 完成"},
		{"quoted file authority", "读取『FiLe://localhost/C:/Program Files/private-canary.txt』完成",
			"读取『[REDACTED]』完成"},
		{"remote file authority", "读取 FILE://fixture-host/shared/private-canary.txt 完成", "读取 [REDACTED] 完成"},
		{"ASCII quote followed by path", `参见 "` + publicURL + `"/var/private-canary.txt 及 "相对路径"`,
			`参见 "` + publicURL + `"[REDACTED] 及 "相对路径"`},
		{"balanced parentheses", "参见 (HTTPS://[::1]:8443/wiki/File_(format))/var/private-canary.txt 完成",
			"参见 (HTTPS://[::1]:8443/wiki/File_(format))[REDACTED] 完成"},
		{"web URL followed by CJK punctuation", "参见 " + publicURL + "。/var/private-canary.txt 完成",
			"参见 " + publicURL + "。[REDACTED] 完成"},
		{"web URL adjacent to prose", "参见" + publicURL + "，以及 文档/说明.md",
			"参见" + publicURL + "，以及 文档/说明.md"},
		{"missing web authority", "读取 https:///var/private-canary.txt 完成", "读取 [REDACTED] 完成"},
		{"drive in web authority", "读取 https://C:/private-canary.txt 完成", "读取 [REDACTED] 完成"},
		{"backslash in web token", `读取 https://example.test\private-canary.txt 完成`, "读取 [REDACTED] 完成"},
		{"clipped closing quote", "读取 “/var/local entries/private-canary.txt", "读取 “[REDACTED]"},
		{"redaction before clipping",
			"读取配置：「/var/" + strings.Repeat("内", 180) + " private-canary.txt」 完成 " + strings.Repeat("续", 180) + "末尾",
			boundedPrefix + strings.Repeat("续", 160-len([]rune(boundedPrefix))) + "…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, st := newTestService(t)
			ref := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
			node := &nodeState{taskIndex: map[string]taskRef{"t1": ref}, progress: map[string]*progressWindow{}}
			sendRunFrame(t, svc, node, "1", "run.progress", daemonclient.Progress{
				TaskID: "t1", Role: "worker", ActorID: "w-1", RunID: 8, Attempt: 1,
				Type: "tool_error", Action: tc.action, TS: time.Now(),
			})
			item, payload := latestExecutionCard(t, st, executionCardKey(testIssue))
			if replies := countKeys(t, st, "progress:"); replies != 0 {
				t.Fatalf("SSE projection queued %d standalone replies", replies)
			}
			if strings.Contains(string(item.Payload), marker) {
				t.Fatal("stored SSE projection contains a synthetic private suffix")
			}
			group := findExecutionGroup(payload.IntakeCard, "worker", "w-1", 8)
			if group == nil || len(group.Events) != 1 || group.Events[0].Text != tc.want {
				t.Fatalf("stored activity = %+v, want %q", group, tc.want)
			}
			if got := RedactExecutionPaths(group.Events[0].Text); got != tc.want {
				t.Errorf("redacting projected activity again = %q, want %q", got, tc.want)
			}
		})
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
		// Issue #288: the failure diagnosis lives in the worker's grouped
		// detail window (and the aggregated row), still fully redacted.
		if card := payload.IntakeCard; card.Workers[i].Activity != reason ||
			card.Groups[i].RunID != int64(i+8) ||
			!strings.Contains(card.Groups[i].Events[0].Text, reason) {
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
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor, IssueKey: testIssue, Payload: previous}); err != nil {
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
	if got := card.IntakeCard.Groups; len(got) != 1 || got[0].ActorID != "w-1" || got[0].RunID != 12 ||
		got[0].Title != "🛠️ 组件接入（第 2 轮）" || !slices.Equal(groupTexts(got[0]), []string{"已派发"}) ||
		len(card.IntakeCard.ExecutionSteps) != 0 {
		t.Fatalf("resolved group = %+v", got)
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
	flushDueExecutionProgress(t, svc, node)
	_, card = latestExecutionCard(t, st, anchor)
	workers = card.IntakeCard.Workers
	if len(workers) != 1 || workers[0].RunID != 13 || workers[0].ActorID != "w-1" ||
		workers[0].Turn != 2 || workers[0].Activity != "运行测试 · go test ./..." ||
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
	merged.CreatedAt = time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
	merged.UpdatedAt = merged.CreatedAt.Add(5 * time.Minute)
	// A long multi-line title must persist as one bounded line (issue #240).
	merged.Title = "首页优化，含标点！\t\n第二行 " + strings.Repeat("字", 130)
	daemon.setTask(merged, nil)
	daemon.setRuns(merged.ID, []daemonclient.TaskRun{
		{Role: "worker", Status: "done", Model: "test-model", DurationMS: 60_000, TokensIn: 1200, TokensOut: 50},
	}, true)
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
		len(card.ExecutionSteps) != 0 || len(card.Groups) != 2 || len(card.Workers) != 1 {
		t.Fatalf("merged snapshot = key %s card %+v", item.Key, card)
	}
	if card.MergedTiming != "⏱️ 总耗时 5m（实际执行 1m） · 🛠️ 1 Worker / 1 轮（1m）" ||
		card.MergedTokens != "🪙 Token：🛠️ Worker(test-model) 入 1.2K/出 50" {
		t.Fatalf("merged statistics = %q / %q", card.MergedTiming, card.MergedTokens)
	}
	notice, err := st.OutboxItem(ctx, notifyKey(testIssue, "merged", ""))
	if err != nil || notice.ID <= item.ID {
		t.Fatalf("merged card item %d must precede delivery notice %d: %v", item.ID, notice.ID, err)
	}

	// Same-state replay: no new update row, metadata unchanged.
	send("14", "task.updated", merged)
	if item, _ := latestExecutionCard(t, st, anchor); item.Key != anchor+"/update/state/merged/"+fmt.Sprint(merged.Revision) ||
		countKeys(t, st, anchor+"/update/state/merged/") != 1 {
		t.Fatalf("merged replay must stay idempotent: key=%s keys=%v", item.Key, pendingKeys(t, st))
	}
}

func TestMergedStatsUnavailableKeepsCardAndNotice(t *testing.T) {
	for _, tc := range []struct {
		name, cause string
	}{
		{"http error", "daemon unavailable"},
		{"deadline", "context deadline exceeded"},
		{"empty history", "empty run history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := testTask(stateMerged)
			task.CreatedAt = time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
			task.UpdatedAt = task.CreatedAt.Add(5 * time.Minute)
			const secret = "test-private-daemon-token"
			calls := 0
			transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+task.ID {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) > mergedStatsTimeout {
					t.Error("merged stats GET lacks its short deadline")
				}
				w := httptest.NewRecorder()
				switch tc.name {
				case "deadline":
					<-r.Context().Done()
					return nil, r.Context().Err()
				case "http error":
					writeJSON(w, http.StatusServiceUnavailable,
						errBody("unavailable", "daemon unavailable\n"+secret+"\n"+strings.Repeat("x", 1024)))
				default:
					writeJSON(w, http.StatusOK, daemonclient.TaskDetail{Task: task, Runs: []daemonclient.TaskRun{}})
				}
				return w.Result(), nil
			})
			client := daemonclient.New(testNode, "http://daemon", secret, &http.Client{Transport: transport})
			route := testRoute("compact")
			svc, st := newTestService(t, route)
			var logs bytes.Buffer
			svc.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			ctx := t.Context()
			binding := seedBinding(t, st, testIssue, testRequester, stateRunning)
			ref := boundTaskRef(route, binding, &daemonclient.Task{IssueKey: testIssue, State: stateRunning})
			if err := svc.recordExecutionLine(ctx, ref, "1", "started", "", task.CreatedAt, nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := svc.notifyIndexedTask(ctx, &nodeState{client: client}, route, binding, task, nil); err != nil {
				t.Fatal(err)
			}
			_, payload := latestExecutionCard(t, st, executionCardKey(testIssue))
			card := payload.IntakeCard
			if calls != 1 || card == nil || card.MergedTiming != "⏱️ 总耗时 5m" || card.MergedTokens != "" {
				t.Fatalf("GET calls = %d, fallback card = %+v", calls, card)
			}
			if _, err := st.OutboxItem(ctx, notifyKey(testIssue, "merged", "")); err != nil {
				t.Fatal(err)
			}
			var log struct{ Cause string }
			if err := json.Unmarshal(logs.Bytes(), &log); err != nil {
				t.Fatalf("expected one JSON log: %v", err)
			}
			if strings.ContainsAny(log.Cause, "\r\n") || !strings.Contains(log.Cause, tc.cause) ||
				strings.Contains(log.Cause, secret) || len([]rune(log.Cause)) > recoveryCauseBudget+1 {
				t.Fatalf("invalid merged stats cause %q", log.Cause)
			}
		})
	}
}

// --- Issue #288 follow-up: conservative shell projection, grouped privacy
// and interleaved rolling windows. ---

// TestExecutionSafeCommandProjection: only recognized, conservatively
// shaped calls project their concrete redacted detail; everything else —
// arbitrary commands, compound segments, tails, assignments, redirection,
// substitutions, worker sends — keeps the generic verb or stays empty.
func TestExecutionSafeCommandProjection(t *testing.T) {
	for _, tc := range []struct{ action, want string }{
		{`bash go test ./internal/runner`, "运行测试 · go test ./internal/runner"},
		{`bash go test ./... -run TestX -count=1`, "运行测试 · go test ./... -run TestX -count=1"},
		{`bash /bin/bash -lc 'go test ./...'`, "运行测试 · go test ./..."},
		{`bash go build ./cmd/x`, "运行构建 · go build ./cmd/x"},
		{`bash go install example.invalid/tool@latest`, "安装依赖 · go install example.invalid/tool@latest"},
		{`bash /bin/bash -lc 'go install example.invalid/tool@v1.2.3'`, "安装依赖 · go install example.invalid/tool@v1.2.3"},
		{`bash go install example.invalid/ghp_abcdefghijklmnopqrstuvwxyz123456@latest`, "安装依赖 · go install example.invalid/[REDACTED]@latest"},
		{`bash npm run build`, "运行构建 · npm run build"},
		{`bash pnpm --dir apps/web-console build`, "运行构建 · pnpm --dir apps/web-console build"},
		{`bash yarn install`, "安装依赖 · yarn install"},
		{`bash tsc --noEmit`, "运行类型检查 · tsc --noEmit"},
		{`bash git status --short`, "检查代码改动 · git status --short"},
		{`bash git --no-pager diff main...HEAD`, "检查代码改动 · git --no-pager diff main...HEAD"},
		// Unsafe shapes never project: bare verbs only (or no line).
		{"bash npm run build -- secret-argument", "运行构建"},
		{"bash go test ./... -args private-argument", "运行测试"},
		{"bash go test -count=private-argument", "运行测试"},
		{`bash go test $(go list ./...)`, "运行测试"},
		{`bash go install $(printf private)`, ""},
		{`bash go install example.invalid/tool@latest > /tmp/private`, ""},
		{`bash go install example.invalid/tool@latest -- private`, ""},
		{`bash go install example.invalid/tool@latest; echo private`, ""},
		{"bash go test ./... > /tmp/out", "运行测试"},
		{"bash FOO=1 go test ./...", "运行测试"},
		{"bash cd web && pnpm build", "运行构建"},
		{"bash echo hi; go test ./...", "运行测试"},
		{"bash go test ./... | head -30", "运行测试"},
		{"bash go test <<EOF", "运行测试"}, // unparsable heredoc: bare verb
		{`bash TOKEN=shortsecret go test ./...`, "运行测试"},
		{`bash curl https://example.internal/private`, ""},
		{`bash ./scripts/deploy.sh staging`, ""},
	} {
		if got := executionActivity(daemonclient.Progress{Type: "bash", Action: tc.action}); got != tc.want {
			t.Errorf("activity for %q = %q, want %q", tc.action, got, tc.want)
		}
	}
}

// TestExecutionActivityBriefDiagnostics: error/tool_error/stderr frames
// surface only sanitized, bounded brief diagnostics.
func TestExecutionActivityBriefDiagnostics(t *testing.T) {
	token := "ghp_" + strings.Repeat("a", 30)
	for _, typ := range []string{"error", "tool_error", "stderr"} {
		if got := executionActivity(daemonclient.Progress{Type: typ, Action: "exit 1: token " + token}); !strings.HasPrefix(got, "exit 1: token [REDACTED]") {
			t.Errorf("diagnostic for %s = %q", typ, got)
		}
		if got := executionActivity(daemonclient.Progress{Type: typ}); got != "" {
			t.Errorf("empty diagnostic for %s = %q", typ, got)
		}
	}
	if got := executionActivity(daemonclient.Progress{Type: "error", Action: "pwd=q7short provider"}); strings.Contains(got, "q7short") {
		t.Errorf("short assignment leaked: %q", got)
	}
}

// TestExecutionGroupRollingInterleaved: repeated and interleaved frames
// keep every actor's rolling window bounded and its own; consecutive empty
// thinking dedups per group and resets after the same actor's transport
// notice even though notices never touch the worker row.
func TestExecutionGroupRollingInterleaved(t *testing.T) {
	svc, st := newTestService(t)
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}
	anchor := executionCardKey(testIssue)
	base := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	frame := func(id, actor string, run, attempt int64, typ, action string, at time.Time) {
		t.Helper()
		sendRunFrame(t, svc, node, id, "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: run, ActorID: actor, Attempt: attempt,
			Label: "组件接入", Type: typ, Action: action, TS: at})
	}
	started := func(id, actor string, run, attempt int64, at time.Time) {
		t.Helper()
		sendRunFrame(t, svc, node, id, "run.started", daemonclient.RunLifecycle{
			TaskID: "t1", Role: "worker", RunID: run, ActorID: actor, Attempt: attempt,
			Label: "组件接入", StartedAt: at})
	}

	started("11", "w-1", 8, 1, base)
	frame("12", "w-1", 8, 1, "thinking", "", base.Add(time.Second))
	// Consecutive empty thinking of the same actor dedups: no new snapshot.
	frame("13", "w-1", 8, 1, "thinking", "", base.Add(2*time.Second))
	started("14", "w-2", 9, 1, base.Add(3*time.Second))
	_, card := latestExecutionCard(t, st, anchor)
	w1 := findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)
	w2 := findExecutionGroup(card.IntakeCard, "worker", "w-2", 9)
	if len(card.IntakeCard.Groups) != 2 || w1 == nil || w2 == nil ||
		!slices.Equal(groupTexts(*w1), []string{"已派发", "正在思考"}) ||
		!slices.Equal(groupTexts(*w2), []string{"已派发"}) {
		t.Fatalf("interleaved groups = %+v", card.IntakeCard.Groups)
	}
	if item, _ := latestExecutionCard(t, st, anchor); item.Key != anchor+"/update/14" {
		t.Fatalf("deduped thinking must not snapshot: %s", item.Key)
	}

	// A recognized call projects its detail; a notice lands in the same
	// window without touching the worker row.
	frame("15", "w-1", 8, 1, "bash", "bash go test ./internal/runner", base.Add(4*time.Second))
	frame("16", "w-1", 8, 1, "transport_notice", "reconnect 2/5", base.Add(5*time.Second))
	_, card = latestExecutionCard(t, st, anchor)
	w1 = findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)
	if !slices.Equal(groupTexts(*w1), []string{"正在思考", "运行测试 · go test ./internal/runner", "连接重试中（2/5）"}) {
		t.Fatalf("w1 window = %+v", w1.Events)
	}

	// The next empty thinking is no longer consecutive with the marker: the
	// notice reset it, so a fresh marker event lands despite the untouched
	// worker row activity.
	frame("17", "w-1", 8, 1, "thinking", "", base.Add(6*time.Second))
	flushDueExecutionProgress(t, svc, node)
	item, card := latestExecutionCard(t, st, anchor)
	if item.Key != anchor+"/update/17" || card.IntakeCard.Workers[0].Activity != "运行测试 · go test ./internal/runner" {
		t.Fatalf("notice must reset the per-group marker dedup: %s %+v", item.Key, card.IntakeCard.Workers)
	}
	w1 = findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)
	if !slices.Equal(groupTexts(*w1), []string{"运行测试 · go test ./internal/runner", "连接重试中（2/5）", "正在思考"}) {
		t.Fatalf("w1 rolling window = %+v", w1.Events)
	}

	// The other actor's window stays independent across the interleaving.
	frame("18", "w-2", 9, 1, "thinking", "", base.Add(7*time.Second))
	flushDueExecutionProgress(t, svc, node)
	_, card = latestExecutionCard(t, st, anchor)
	if !slices.Equal(groupTexts(*findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)),
		[]string{"运行测试 · go test ./internal/runner", "连接重试中（2/5）", "正在思考"}) ||
		!slices.Equal(groupTexts(*findExecutionGroup(card.IntakeCard, "worker", "w-2", 9)),
			[]string{"已派发", "正在思考"}) {
		t.Fatalf("interleaved rolling lost a window boundary: %+v", card.IntakeCard.Groups)
	}
}

func TestExecutionGroupRetentionBoundsCompletedWorkers(t *testing.T) {
	var card store.IntakeCard
	at := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	for _, role := range []string{"lead", "reviewer"} {
		appendExecutionDetail(&card, executionDetail{role: role, text: "quiet"}, at, role)
	}
	// This group survives the entire burst despite being the oldest worker.
	card.Workers = append(card.Workers, store.ExecutionWorker{ActorID: "active", RunID: 1, Status: "running"})
	appendExecutionDetail(&card, executionDetail{role: "worker", actorID: "active", runID: 1, text: "working"}, at, "Active")
	for i := range store.ExecutionGroupLimit + 3 {
		id := int64(i + 2)
		card.Workers = append(card.Workers, store.ExecutionWorker{RunID: id, Status: "done"})
		appendExecutionDetail(&card, executionDetail{role: "worker", runID: id, text: "done"},
			at.Add(time.Duration(i+1)*time.Second), "Finished")
	}
	if got := len(card.Groups); got != store.ExecutionGroupLimit+3 {
		t.Fatalf("retained %d groups, want two stable, one running, and %d completed", got, store.ExecutionGroupLimit)
	}
	for i, role := range []string{"lead", "reviewer", "worker"} {
		if card.Groups[i].Role != role {
			t.Fatalf("retained group %d has role %q, want %q", i, card.Groups[i].Role, role)
		}
	}
	if card.Groups[2].ActorID != "active" || card.Groups[3].RunID != 5 {
		t.Fatalf("unexpected retention boundary: %+v", card.Groups[:4])
	}
}

// TestExecutionGroupIdentityReconciliation: an actor binds the exact
// legacy run-only window (preserving its details), and a run-only
// duplicate of the actor's own run reconciles into the existing actor
// group — mirroring the aggregated worker rows.
func TestExecutionGroupIdentityReconciliation(t *testing.T) {
	at := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	anchor := executionCardKey(testIssue)
	newNode := func() (*nodeState, taskRef) {
		ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
		return &nodeState{taskIndex: map[string]taskRef{"t1": ref},
			progress: map[string]*progressWindow{}, revs: map[string]int64{}}, ref
	}
	seed := func(t *testing.T, st *store.Store, card store.IntakeCard) {
		t.Helper()
		card.Anchor, card.CardOnly, card.LastExecutionEvent = anchor, true, 100
		payload, err := json.Marshal(store.OutboundPayload{IntakeCard: &card})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.EnqueueOutbox(t.Context(), store.Outbox{Key: anchor, IssueKey: testIssue, Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("actor binds the exact legacy run window", func(t *testing.T) {
		svc, st := newTestService(t)
		seed(t, st, store.IntakeCard{
			Workers: []store.ExecutionWorker{{RunID: 12, Title: "🛠️ Worker", Status: "running"}},
			Groups: []store.ExecutionGroup{{Role: "worker", RunID: 12, Title: "🛠️ Worker",
				Events: []store.ExecutionStep{
					{Text: "已派发", At: at}, {Text: "运行测试 · go test ./...", At: at.Add(time.Second)}}}},
		})
		node, _ := newNode()
		sendRunFrame(t, svc, node, "101", "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: 12, ActorID: "w-1", Attempt: 1, Type: "thinking", TS: at.Add(2 * time.Second)})
		flushDueExecutionProgress(t, svc, node)
		_, card := latestExecutionCard(t, st, anchor)
		bound := findExecutionGroup(card.IntakeCard, "worker", "w-1", 12)
		if len(card.IntakeCard.Groups) != 1 || bound == nil || bound.ActorID != "w-1" ||
			!slices.Equal(groupTexts(*bound), []string{"已派发", "运行测试 · go test ./...", "正在思考"}) {
			t.Fatalf("bound window = %+v", card.IntakeCard.Groups)
		}
	})

	t.Run("run-only duplicate reconciles into the actor group", func(t *testing.T) {
		svc, st := newTestService(t)
		seed(t, st, store.IntakeCard{
			Workers: []store.ExecutionWorker{{RunID: 9, ActorID: "w-1", Turn: 2, Label: "组件接入",
				Title: "🛠️ 组件接入（第 2 轮）", Status: "running", Activity: "正在思考", UpdatedAt: at}},
			Groups: []store.ExecutionGroup{
				{Role: "worker", ActorID: "w-1", RunID: 9, Title: "🛠️ 组件接入（第 2 轮）",
					Events: []store.ExecutionStep{{Text: "已派发", At: at}}},
				{Role: "worker", RunID: 9, Title: "🛠️ 组件接入",
					Events: []store.ExecutionStep{{Text: "已派发", At: at}, {Text: "读取 pkg/main.go", At: at}}},
			},
		})
		node, _ := newNode()
		sendRunFrame(t, svc, node, "101", "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: 9, ActorID: "w-1", Attempt: 2,
			Label: "组件接入", Type: "bash", Action: "bash go test ./...", TS: at.Add(time.Second)})
		flushDueExecutionProgress(t, svc, node)
		_, card := latestExecutionCard(t, st, anchor)
		actor := findExecutionGroup(card.IntakeCard, "worker", "w-1", 9)
		legacy := findExecutionGroup(card.IntakeCard, "worker", "", 9)
		if len(card.IntakeCard.Groups) != 1 || actor == nil || legacy != nil ||
			!slices.Equal(groupTexts(*actor), []string{"已派发", "读取 pkg/main.go", "运行测试 · go test ./..."}) {
			t.Fatalf("duplicate reconciliation = %+v", card.IntakeCard.Groups)
		}
	})

	t.Run("legacy steps and timeline survive grouped updates", func(t *testing.T) {
		svc, st := newTestService(t)
		seed(t, st, store.IntakeCard{
			ExecutionSteps: []store.ExecutionStep{{Text: "Worker #12（组件接入） · 正在分析", At: at}},
			Workers:        []store.ExecutionWorker{{RunID: 12, Title: "🛠️ Worker", Status: "running"}},
		})
		node, _ := newNode()
		sendRunFrame(t, svc, node, "101", "run.progress", daemonclient.Progress{
			TaskID: "t1", Role: "worker", RunID: 12, ActorID: "w-1", Attempt: 1, Type: "thinking", TS: at.Add(time.Second)})
		flushDueExecutionProgress(t, svc, node)
		_, card := latestExecutionCard(t, st, anchor)
		if got := timelineTexts(card.IntakeCard); len(got) != 1 || got[0] != "Worker #12（组件接入） · 正在分析" {
			t.Fatalf("legacy steps lost: %q", got)
		}
	})
}

// TestExecutionWorkerSendPrivacyStaysHidden: the private instruction
// payload behind cv-worker send never reaches the persisted payload, and
// worker-send strings stay redacted through the read-side sanitizer.
func TestExecutionWorkerSendPrivacyStaysHidden(t *testing.T) {
	svc, st := newTestService(t)
	ref := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	node := &nodeState{taskIndex: map[string]taskRef{"t1": ref},
		progress: map[string]*progressWindow{}, revs: map[string]int64{}}
	anchor := executionCardKey(testIssue)
	secret := strings.Repeat("p", 40)
	sendRunFrame(t, svc, node, "11", "run.progress", daemonclient.Progress{
		TaskID: "t1", Role: "worker", RunID: 8, ActorID: "w-1", Attempt: 1,
		Type: "bash", Action: `bash cv-worker send "请审查 ` + secret + ` 并合并"`})
	item, card := latestExecutionCard(t, st, anchor)
	if strings.Contains(string(item.Payload), secret) {
		t.Fatal("private worker-send instruction leaked into the persisted payload")
	}
	group := findExecutionGroup(card.IntakeCard, "worker", "w-1", 8)
	if group == nil || !slices.Equal(groupTexts(*group), []string{"向 Worker 发送指令"}) {
		t.Fatalf("worker-send window = %+v", card.IntakeCard.Groups)
	}
	// The exported read-side sanitizer also strips the private payload.
	if got := SanitizeSummary(`cv-worker send "请审查 `+secret+`"`, 200); strings.Contains(got, secret) {
		t.Fatalf("read-side sanitize leaked the payload: %q", got)
	}
}

func TestExecutionUsageReconnectDraftReceiptProof(t *testing.T) {
	const root, thread, receipt = "om_bound", "omt_bound", "om_card"
	type locators struct{ root, thread, reply string }
	explicit := locators{root, thread, root}
	for _, tc := range []struct {
		name                      string
		anchor, latest            locators
		anchorReceipt, receipt    string
		patchTarget, latestStatus string
		attemptedAnchor, want     bool
	}{
		{name: "pending pre-root update", anchorReceipt: receipt, latestStatus: store.OutboxPending, want: true},
		{name: "receipted pre-root update", anchorReceipt: receipt, receipt: receipt, patchTarget: receipt, want: true},
		{name: "explicit update with blank anchor locators", latest: explicit, anchorReceipt: receipt, receipt: receipt, patchTarget: receipt, want: true},
		{name: "contradictory latest root behind matching reply", latest: locators{"om_other", thread, root}, anchorReceipt: receipt, receipt: receipt},
		{name: "contradictory latest thread", latest: locators{root, "omt_other", root}, anchorReceipt: receipt, receipt: receipt},
		{name: "contradictory latest reply", latest: locators{root, thread, "om_other"}, anchorReceipt: receipt, receipt: receipt},
		{name: "contradictory anchor root behind matching reply", anchor: locators{"om_other", "", root}, latest: explicit, anchorReceipt: receipt, receipt: receipt},
		{name: "contradictory anchor thread", anchor: locators{"", "omt_other", ""}, latest: explicit, anchorReceipt: receipt, receipt: receipt},
		{name: "contradictory anchor reply", anchor: locators{"", "", "om_other"}, latest: explicit, anchorReceipt: receipt, receipt: receipt},
		{name: "uncertain anchor create", attemptedAnchor: true, latestStatus: store.OutboxPending},
		{name: "sent-empty anchor", latestStatus: store.OutboxPending},
		{name: "whitespace anchor receipt", anchorReceipt: " ", latestStatus: store.OutboxPending},
		{name: "sent-empty latest update", anchorReceipt: receipt},
		{name: "mismatched receipts", anchorReceipt: receipt, receipt: "om_other", patchTarget: "om_other"},
		{name: "receipt disagrees with dispatch target", anchorReceipt: receipt, receipt: receipt, patchTarget: "om_other"},
		{name: "pending journaled PATCH", anchorReceipt: receipt, patchTarget: receipt, latestStatus: store.OutboxPending},
		{name: "parked journaled PATCH", anchorReceipt: receipt, patchTarget: receipt, latestStatus: store.OutboxParked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			route := testRoute("compact")
			svc, db := newTestService(t, route)
			ref := taskRef{
				taskID: "t1", issueKey: testIssue, bot: route.Bot, chatID: route.ChatID,
				rootMessage: root, threadID: thread, lastNotifiedState: stateReviewing,
			}
			anchorKey := executionCardKey(ref.issueKey)
			row := func(key string, loc locators) store.Outbox {
				return store.Outbox{
					Key: key, IssueKey: ref.issueKey, Bot: ref.bot, ChatID: ref.chatID,
					RootMessageID: loc.root, ThreadID: loc.thread,
				}
			}
			snapshot := func(phase string, loc locators) executionSnapshot {
				return executionSnapshot{OutboundPayload: store.OutboundPayload{
					ExecutionTaskID: ref.taskID, ReplyTo: loc.reply,
					IntakeCard: &store.IntakeCard{Anchor: anchorKey, CardOnly: true, Phase: phase},
				}}
			}
			original := row(anchorKey, tc.anchor)
			payload, err := json.Marshal(snapshot(stateRunning, tc.anchor))
			if err != nil {
				t.Fatal(err)
			}
			original.Payload = payload
			if _, err := db.EnqueueOutbox(ctx, original); err != nil {
				t.Fatal(err)
			}
			if tc.attemptedAnchor {
				if begun, err := db.BeginOutbox(ctx, anchorKey); !begun || err != nil {
					t.Fatalf("begin anchor create: begun=%v err=%v", begun, err)
				}
			} else if err := db.CompleteOutbox(ctx, anchorKey, tc.anchorReceipt); err != nil {
				t.Fatal(err)
			}

			latest := row(anchorKey+"/update/20", tc.latest)
			latest.Status, latest.MessageID = tc.latestStatus, tc.receipt
			if latest.Status == "" {
				latest.Status = store.OutboxSent
			}
			previous := snapshot(stateReviewing, tc.latest)
			previous.ExecutionCardPatchMessageID = tc.patchTarget
			proven, err := svc.proveBoundExecutionCard(ctx, ref, latest, previous)
			if err != nil || proven != tc.want {
				t.Fatalf("proven=%v, want %v, err=%v", proven, tc.want, err)
			}
		})
	}
}

// TestQueuedReplyNeverReopensClosedCard is the issue #417 regression: an
// accepted human reply that re-queues a needs_input task must open a NEW
// card instead of patching the closed waiting card back open, running and
// reviewing then update that new anchor in place, late usage evidence keeps
// checkpointing without touching the frozen record, and a replayed accepted
// revision stays deduplicated.
func TestQueuedReplyNeverReopensClosedCard(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	ctx := t.Context()
	seedBinding(t, st, testIssue, testRequester, stateNeedsInput)
	anchor := executionCardKey(testIssue)
	running := taskRef{taskID: "t1", issueKey: testIssue, state: stateRunning, rootMessage: "omroot_7",
		mode: "compact", bot: testBot, chatID: testChat, threadID: "ot_thread_7", revision: 9}
	if _, err := svc.enqueueExecutionLine(ctx, running, "8", "Lead 已开始", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	waiting := running
	waiting.state, waiting.revision, waiting.lastNotifiedState = stateNeedsInput, 10, stateNeedsInput
	if _, err := svc.enqueueExecutionLine(ctx, waiting, "state/needs_input/10", "", executionWaitingText,
		time.Now(), nil, nil, store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	closed, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	closedCard := decodePayload(t, closed).IntakeCard
	if !closedCard.Finished || !closedCard.WaitingForInput || closedCard.Phase != stateNeedsInput {
		t.Fatalf("needs_input card = %+v", closedCard)
	}

	// The bug: task.updated queued with the accepted reply must not patch
	// the closed card open — it opens the round's new card.
	queued := waiting
	queued.state, queued.revision, queued.lastNotifiedState = stateQueued, 11, stateNeedsInput
	reply := &executionReply{eventID: "11", metadata: daemonclient.HumanReply{Source: "feishu", Summary: "用方案A"}}
	enqueued, err := svc.enqueueExecutionLine(ctx, queued, "11", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, reply, executionUsageDelta{}, nil, nil)
	if err != nil || !enqueued {
		t.Fatalf("queued reply = %v, %v", enqueued, err)
	}
	replyItem, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	replyCard := decodePayload(t, replyItem).IntakeCard
	if replyItem.Key == closed.Key || replyCard.Anchor != replyItem.Key || replyCard.Finished ||
		replyCard.Phase != stateQueued || !replyCard.ReplyCard ||
		len(replyCard.ExecutionSteps) != 1 || replyCard.ExecutionSteps[0].Text != "收到回复（飞书）：用方案A" {
		t.Fatalf("reply card = %s %+v", replyItem.Key, replyCard)
	}
	if still, err := st.OutboxItem(ctx, closed.Key); err != nil {
		t.Fatal(err)
	} else if payload := decodePayload(t, still); !payload.IntakeCard.Finished || !payload.IntakeCard.WaitingForInput {
		t.Fatalf("closed card was patched open: %+v", payload.IntakeCard)
	}

	// Running and reviewing transitions update the reply card in place.
	runningAgain := queued
	runningAgain.state, runningAgain.revision, runningAgain.lastNotifiedState = stateRunning, 12, stateQueued
	if _, err := svc.enqueueExecutionLine(ctx, runningAgain, "state/running/12", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || item.Key != replyItem.Key+"/update/state/running/12" {
		t.Fatalf("running transition = %s (%v)", item.Key, err)
	}
	card := decodePayload(t, item).IntakeCard
	if card.Anchor != replyItem.Key || card.Phase != stateRunning || card.Finished || !card.ReplyCard {
		t.Fatalf("running reply card = %+v", card)
	}

	// Late usage evidence on the frozen waiting card checkpoints without a
	// card write.
	frozen := waiting
	usage := executionUsageDelta{runID: 9, RunUsage: store.RunUsage{Role: "worker", ActorID: "w-9",
		TokensIn: ptrInt64(900)}}
	if _, err := svc.enqueueExecutionLine(ctx, frozen, "13", "", "", time.Time{}, nil, nil,
		store.ExecutionNotice{}, nil, nil, usage, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := countKeys(t, st, anchor+"/update/state/needs_input/"); n != 1 {
		t.Fatalf("frozen card gained late updates: %d (%v)", n, pendingKeys(t, st))
	}
	checkpoint, err := st.LatestExecutionUsageCheckpoint(ctx, executionUsageKey(taskRef{issueKey: testIssue, taskID: "t1"}))
	if err != nil || !containsJSON(checkpoint.Payload, `"tokens_in":900`) {
		t.Fatalf("frozen usage checkpoint lost counters: %s %v", checkpoint.Payload, err)
	}

	// A replayed accepted revision stays deduplicated: no new snapshot.
	before, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	if enqueued, err := svc.enqueueExecutionLine(ctx, queued, "99", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, reply, executionUsageDelta{}, nil, nil); enqueued ||
		err != nil && !errors.Is(err, errStaleExecutionReply) {
		t.Fatalf("reply replay = %v, %v", enqueued, err)
	}
	if after, err := st.LatestExecutionCardProgress(ctx, anchor); err != nil || after.ID != before.ID {
		t.Fatalf("reply replay created a snapshot: %s vs %s (%v)", after.Key, before.Key, err)
	}
}

// TestLegacyClosedAnchorFreezesAgainstTerminalEvents is the issue #417
// follow-up: a historical closed anchor recorded without task attribution
// (old JSON, no ExecutionTaskID) must not be repainted by a later terminal
// event or by late background activity, while the legacy resume via an
// active transition keeps opening a fresh card exactly as before.
func TestLegacyClosedAnchorFreezesAgainstTerminalEvents(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	ctx := t.Context()
	anchor := executionCardKey(testIssue)
	legacy := store.OutboundPayload{IntakeCard: &store.IntakeCard{
		Anchor: anchor, Finished: true, WaitingForInput: true, CardOnly: true,
	}}
	payload, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueOutbox(ctx, store.Outbox{Key: anchor, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	seeded, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}

	// A later merged transition must not repaint the legacy closed card.
	ref := taskRef{issueKey: testIssue, state: stateMerged, rootMessage: "om_root", mode: "compact"}
	if _, err := svc.enqueueExecutionLine(ctx, ref, "state/merged/3", "", "已合并交付", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil || item.ID != seeded.ID {
		t.Fatalf("legacy anchor repainted by a terminal event: %s (%v)", item.Key, err)
	}

	// Late background worker activity freezes the same way.
	waitingRef := taskRef{issueKey: testIssue, state: stateNeedsInput, rootMessage: "om_root", mode: "compact"}
	if _, err := svc.enqueueExecutionLine(ctx, waitingRef, "9", "🛠️ Worker · 正在分析", "", time.Now(),
		executionWorker("worker", 8, "w-1", 1, "组件接入", "🛠️ 组件接入", "running", "正在分析", time.Now()),
		&executionDetail{role: "worker", actorID: "w-1", runID: 8, title: "🛠️ 组件接入", text: "正在分析"},
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if item, err := st.LatestExecutionCardProgress(ctx, anchor); err != nil || item.ID != seeded.ID {
		t.Fatalf("legacy anchor repainted by late activity: %s (%v)", item.Key, err)
	}

	// The legacy resume via an active transition still opens a new card.
	running := taskRef{issueKey: testIssue, state: stateRunning, rootMessage: "om_root", mode: "compact"}
	if enqueued, err := svc.enqueueExecutionLine(ctx, running, "state/running/4", "", "", time.Now(), nil, nil,
		store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil); err != nil || !enqueued {
		t.Fatalf("legacy resume = %v, %v", enqueued, err)
	}
	if n := countKeys(t, st, anchor+"/resume/"); n != 1 {
		t.Fatalf("legacy resume lost: %d (%v)", n, pendingKeys(t, st))
	}
}

// TestAnchorRowsNeverCarryHeartbeat pins the app contract (issue #417
// follow-up): anchor creates marked as heartbeats are completed without a
// send, so every path opening a new card — queued reply, legacy resume,
// below-card conversion — must clear the flag.
func TestAnchorRowsNeverCarryHeartbeat(t *testing.T) {
	svc, st := newTestService(t, testRoute("compact"))
	ctx := t.Context()
	anchor := executionCardKey(testIssue)
	// An accepted reply opening the first card with a visual line.
	replyRef := taskRef{taskID: "t1", issueKey: testIssue, state: stateQueued, rootMessage: "om_root", mode: "compact", revision: 5}
	if _, err := svc.enqueueExecutionLine(ctx, replyRef, "5", "🛠️ Worker · 已派发", "", time.Now(),
		executionWorker("worker", 8, "w-1", 1, "组件接入", "🛠️ 组件接入", "running", "已派发", time.Now()),
		&executionDetail{role: "worker", actorID: "w-1", runID: 8, title: "🛠️ 组件接入", text: "已派发"},
		store.ExecutionNotice{}, nil, &executionReply{eventID: "5", metadata: daemonclient.HumanReply{Source: "feishu", Summary: "用方案A"}},
		executionUsageDelta{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	item, err := st.LatestExecutionCardProgress(ctx, anchor)
	if err != nil {
		t.Fatal(err)
	}
	snap := decodePayload(t, item)
	if item.Key != snap.IntakeCard.Anchor || snap.IntakeCard.Heartbeat {
		t.Fatalf("reply anchor row carries a heartbeat flag or drifted: %s %+v", item.Key, snap.IntakeCard)
	}
}
