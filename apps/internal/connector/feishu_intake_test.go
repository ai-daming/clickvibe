package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// The intake progress card tests reuse the fake Feishu endpoint, clock and
// card helpers from feishu_progress_test.go, driven through the engine's
// OnRoundUpdate callback exactly as the roundHub delivers it.

type intakeTest struct {
	t      *testing.T
	feishu *progressFeishu
	eng    *Engine
	hub    *feishuHub
	clock  *progressClock
}

func newIntakeTest(t *testing.T, dataDir string, pf *progressFeishu) *intakeTest {
	t.Helper()
	if pf == nil {
		pf = newProgressFeishu(t)
	}
	clock := newProgressClock()
	cfg := Config{DataDir: dataDir, Feishu: FeishuConfig{
		BaseURL:           pf.server.URL,
		AppID:             "cli_x",
		AppSecret:         "s3cret-app",
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a"},
	}, Intake: Endpoint{URL: "http://intake.local"}, Registry: intakeapi.NewRegistry("intake-test-only"), Token: "intake-test-only"}
	var hub *feishuHub
	cfg.OnRoundUpdate = func(convID string, rs RoundState) {
		if hub != nil {
			hub.onRoundUpdate(convID, rs)
		}
	}
	eng, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	eng.st.now = clock.Now
	hub = newFeishuHub(eng, cfg.Feishu)
	return &intakeTest{t: t, feishu: pf, eng: eng, hub: hub, clock: clock}
}

func (it *intakeTest) bindConv(chat, root, openID string) *conversation {
	it.t.Helper()
	it.eng.mu.Lock()
	defer it.eng.mu.Unlock()
	c := it.eng.st.newConversation("feishu", fsIdentity(fsChatGrp, chat, root, openID), "demo", chat)
	c.Root = root
	if err := it.eng.st.save(); err != nil {
		it.t.Fatalf("persist binding: %v", err)
	}
	return c
}

func (it *intakeTest) conv(id string) *conversation {
	it.t.Helper()
	it.eng.mu.Lock()
	defer it.eng.mu.Unlock()
	return it.eng.st.st.Convs[id]
}

func (it *intakeTest) update(c *conversation, rs RoundState) {
	it.t.Helper()
	it.hub.onRoundUpdate(c.ID, rs)
}

func (it *intakeTest) waitReq() progressReq {
	it.t.Helper()
	select {
	case r := <-it.feishu.reqs:
		return r
	case <-time.After(5 * time.Second):
		it.t.Fatal("timed out waiting for a Feishu card request")
		return progressReq{}
	}
}

// waitQuiet gives the serialized roundHub delivery goroutine a bounded,
// deterministic-by-quiescence window to prove nothing further is sent.
func (it *intakeTest) waitQuiet(d time.Duration) {
	it.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		select {
		case r := <-it.feishu.reqs:
			it.t.Fatalf("unexpected late Feishu card request: %s %s %s", r.kind, r.id, r.body)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func intakeCardOf(t *testing.T, r progressReq) map[string]any {
	t.Helper()
	return progressCardOf(t, r)
}

// cardPanelText extracts the collapsed expandable record panel content.
func cardPanelText(t *testing.T, card map[string]any) string {
	t.Helper()
	body, _ := card["body"].(map[string]any)
	elems, _ := body["elements"].([]any)
	for _, el := range elems {
		m, _ := el.(map[string]any)
		if m["tag"] == "collapsible_panel" {
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatalf("panel marshal: %v", err)
			}
			return string(raw)
		}
	}
	t.Fatalf("card has no collapsible record panel: %v", card)
	return ""
}

// ---- single card: immediate first send, in-place patches ----

func TestFeishuIntakeSingleCardImmediateThenPatch(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")

	// The opening running notification sends exactly one progress card into
	// the original topic, right away and with no recorded step yet.
	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	first := it.waitReq()
	if first.kind != "post" || first.id != "om_r1" {
		t.Fatalf("first update must POST into the original root, got %s %s", first.kind, first.id)
	}
	card := intakeCardOf(t, first)
	if card["schema"] != "2.0" {
		t.Fatalf("card schema: %v", card["schema"])
	}
	if cfg, _ := card["config"].(map[string]any); cfg["update_multi"] != true {
		t.Fatalf("card must allow in-place updates: %v", card["config"])
	}
	if text := cardText(t, card); strings.Contains(text, "button") {
		t.Fatalf("intake card must have no buttons: %s", text)
	}
	header, _ := card["header"].(map[string]any)
	title, _ := header["title"].(map[string]any)
	if title["content"] != "需求处理进行中" || header["template"] != "blue" {
		t.Fatalf("unexpected running header: %v %v", title["content"], header["template"])
	}
	cardPanelText(t, card) // the expandable record is present from the start
	if got := it.conv(c.ID).IntakeCardID; got != "om_prog_1" {
		t.Fatalf("first-send message id must persist, got %q", got)
	}

	// A step inside the throttle window is merged, never sent.
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	it.waitQuiet(300 * time.Millisecond)

	// Past the window the latest step updates the same card in place.
	it.clock.Add(5 * time.Second)
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"},
		{Seq: 2, Phase: roundPhaseSearch, Summary: "搜索代码内容"}}})
	patch := it.waitReq()
	if patch.kind != "patch" || patch.id != "om_prog_1" {
		t.Fatalf("steps must PATCH the persisted card, got %s %s", patch.kind, patch.id)
	}
	card = intakeCardOf(t, patch)
	if text := cardText(t, card); !strings.Contains(text, "查看代码：搜索代码内容") {
		t.Fatalf("patch must carry the latest step, got %s", text)
	}
	if got := it.feishu.posts.Load(); got != 1 {
		t.Fatalf("exactly one card must exist, got %d posts", got)
	}
	it.waitQuiet(300 * time.Millisecond)
}

// ---- high-frequency events stay bounded; the terminal fold is last ----

func TestFeishuIntakeHighFrequencyThrottledAndFolded(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first update must post, got %s", r.kind)
	}
	// Thirty events inside one throttle window: every one merges into the
	// same card, nothing else is sent.
	for n := 1; n <= 30; n++ {
		it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
			{Seq: n, Phase: roundPhaseAction, Summary: "处理中"}}})
	}
	it.waitQuiet(400 * time.Millisecond)
	if got := it.feishu.posts.Load(); got != 1 {
		t.Fatalf("high-frequency round must not post extra cards, got %d", got)
	}
	if got := it.feishu.patches.Load(); got != 0 {
		t.Fatalf("high-frequency round must not patch inside the window, got %d", got)
	}

	// The terminal fold bypasses the throttle and is always rendered.
	it.update(c, RoundState{Seq: 1, State: RoundDone, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseOrganize, Summary: "整理需求草稿"}}})
	fold := it.waitReq()
	if fold.kind != "patch" || fold.id != "om_prog_1" {
		t.Fatalf("terminal must PATCH the same card, got %s %s", fold.kind, fold.id)
	}
	card := intakeCardOf(t, fold)
	header, _ := card["header"].(map[string]any)
	title, _ := header["title"].(map[string]any)
	if title["content"] != "需求处理完成" || header["template"] != "green" {
		t.Fatalf("terminal fold header: %v %v", title["content"], header["template"])
	}
	panel := cardPanelText(t, card)
	if !strings.Contains(panel, "整理需求草稿") {
		t.Fatalf("folded record must keep the steps: %s", panel)
	}
	it.waitQuiet(300 * time.Millisecond)
}

// ---- terminal is never overridden; engine drops late events ----

func TestFeishuIntakeTerminalOrderAndLateEventsDropped(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")

	// A real round through the engine: the stub discuss emits many events,
	// then returns; the terminal fold must be the last rendered state.
	events := 0
	it.eng.cfg.discussFn = func(ctx context.Context, q dialog.Request) (dialog.Response, error) {
		for i := 0; i < 8; i++ {
			events++
			it.eng.roundEvent(it.conv(c.ID), roundPhaseReadFile, "读取代码文件")
		}
		return dialog.Response{Question: "需求已清楚"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := it.eng.TalkByFeishu(ctx, FeishuRef{Chat: "oc1", Root: "om_r1", OpenID: "ou_a"},
		fsIdentity(fsChatGrp, "oc1", "om_r1", "ou_a"), "帮我看看"); err != nil {
		t.Fatalf("round: %v", err)
	}
	// One POST, then the terminal PATCH (all in-round steps merged by the
	// throttle); the fold must be the last rendered state.
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first update must post, got %s", r.kind)
	}
	card := intakeCardOf(t, it.waitReq())
	header, _ := card["header"].(map[string]any)
	if header["template"] != "green" {
		t.Fatalf("round must fold green on done, got %v", header["template"])
	}

	// After the round ended, a late engine event is dropped before any
	// channel sees it: nothing more may be sent.
	it.eng.roundEvent(it.conv(c.ID), roundPhaseSearch, "迟到的搜索")
	it.waitQuiet(500 * time.Millisecond)
	if got := it.feishu.posts.Load(); got != 1 {
		t.Fatalf("late events must never post, got %d posts", got)
	}
}

// ---- PATCH failures degrade without interrupting the round ----

func TestFeishuIntakePatchFailureDegrades(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	logs := captureProgressLogs(t, it.hub)
	it.feishu.mu.Lock()
	it.feishu.patchHook = func() (int, int) { return http.StatusTooManyRequests, 0 }
	it.feishu.mu.Unlock()

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first update must post, got %s", r.kind)
	}
	// A failing in-round patch is logged once, redacted, and suppresses
	// same-round retries — the round itself keeps running.
	it.clock.Add(5 * time.Second)
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	it.waitReq()
	it.clock.Add(5 * time.Second)
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"},
		{Seq: 2, Phase: roundPhaseSearch, Summary: "搜索代码内容"}}})
	it.waitQuiet(300 * time.Millisecond)
	if got := it.feishu.patches.Load(); got != 1 {
		t.Fatalf("a failed patch must suppress same-round retries, got %d patches", got)
	}
	if out := logs.String(); strings.Contains(out, "tok-fs-prog") || strings.Contains(out, "s3cret-app") {
		t.Fatalf("diagnostics must be redacted: %s", out)
	}

	// The terminal fold is a state change: attempted on the same card with
	// a bounded retry (default three attempts), each failure logged redacted;
	// it never produces a second card and never interrupts the round.
	it.hub.foldBackoff = time.Millisecond
	it.update(c, RoundState{Seq: 1, State: RoundFailed, Error: "上游失败"})
	for i := 0; i < 1+it.hub.foldRetries; i++ {
		fold := it.waitReq()
		if fold.kind != "patch" || fold.id != "om_prog_1" {
			t.Fatalf("terminal fold must retry the same card, got %s %s", fold.kind, fold.id)
		}
		card := intakeCardOf(t, fold)
		header, _ := card["header"].(map[string]any)
		if header["template"] != "red" {
			t.Fatalf("failed fold must be red, got %v", header["template"])
		}
	}
	// Past the bound the fold degrade recalls the misleading loading card;
	// the recall succeeds here, so no further message is sent and no second
	// card ever appears.
	if r := it.waitReq(); r.kind != "delete" || r.id != "om_prog_1" {
		t.Fatalf("exhausted fold must recall the card, got %s %s", r.kind, r.id)
	}
	it.waitQuiet(300 * time.Millisecond)
	if got := it.feishu.patches.Load(); got != int64(2+it.hub.foldRetries) {
		t.Fatalf("terminal fold recovery must stay bounded, got %d patches", got)
	}
	if got := it.feishu.deletes.Load(); got != 1 {
		t.Fatalf("the degrade ladder must attempt exactly one recall, got %d", got)
	}
	if got := it.feishu.posts.Load(); got != 1 {
		t.Fatalf("a successful recall must not add a closing message, got %d posts", got)
	}
	if out := logs.String(); strings.Contains(out, "收尾降级未确认") {
		t.Fatalf("a successful recall needs no further diagnostic: %s", out)
	}
	if got := it.feishu.posts.Load(); got != 1 {
		t.Fatalf("failures must never produce a second card, got %d posts", got)
	}
}

// ---- the fold degrade ladder: recall, then one closing note ----

func TestFeishuIntakeFoldDegradeRecallFailsSendsClosingNote(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	logs := captureProgressLogs(t, it.hub)
	it.feishu.mu.Lock()
	it.feishu.patchHook = func() (int, int) { return http.StatusTooManyRequests, 0 }
	it.feishu.deleteHook = func() (int, int) { return http.StatusTooManyRequests, 99991672 }
	it.feishu.mu.Unlock()

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first update must post, got %s", r.kind)
	}
	// A running card never promises a finished state: even if every later
	// write fails, its own copy points at the reliable reply below it.
	it.clock.Add(5 * time.Second)
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	patch := it.waitReq()
	if text := cardText(t, intakeCardOf(t, patch)); !strings.Contains(text, "最终结果以下方回复为准") {
		t.Fatalf("a running card must not read as a finished state, got %s", text)
	}

	// The fold retries stay bounded, then the ladder falls through the
	// failed recall to exactly one closing note that marks the round ended.
	it.hub.foldBackoff = time.Millisecond
	it.update(c, RoundState{Seq: 1, State: RoundDone, Events: []RoundEvent{
		{Seq: 2, Phase: roundPhaseOrganize, Summary: "整理需求草稿"}}})
	for i := 0; i < 1+it.hub.foldRetries; i++ {
		if r := it.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
			t.Fatalf("fold must retry the same card, got %s %s", r.kind, r.id)
		}
	}
	if r := it.waitReq(); r.kind != "delete" || r.id != "om_prog_1" {
		t.Fatalf("the degrade ladder must recall once, got %s %s", r.kind, r.id)
	}
	close_ := it.waitReq()
	if close_.kind != "post" || close_.id != "om_r1" {
		t.Fatalf("a failed recall must fall through to one closing note, got %s %s", close_.kind, close_.id)
	}
	var note struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(close_.body, &note); err != nil {
		t.Fatalf("closing note body: %v", err)
	}
	if !strings.Contains(note.Content, "本轮已结束") || !strings.Contains(note.Content, "以下方回复为准") {
		t.Fatalf("the closing note must mark the round ended, got %q", note.Content)
	}
	it.waitQuiet(300 * time.Millisecond)
	if got := it.feishu.posts.Load(); got != 2 {
		t.Fatalf("exactly one closing note beyond the card, got %d posts", got)
	}
	if out := logs.String(); strings.Contains(out, "收尾降级未确认") {
		t.Fatalf("a delivered closing note is not a failure: %s", out)
	}
}

func TestFeishuIntakeFoldDegradeAllWritesFailKeepsDiagnostic(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	logs := captureProgressLogs(t, it.hub)
	it.feishu.mu.Lock()
	it.feishu.postHook = func(seq int) (int, string) {
		if seq == 1 {
			return http.StatusOK, "om_prog_1" // only the first card gets through
		}
		return http.StatusTooManyRequests, ""
	}
	it.feishu.patchHook = func() (int, int) { return http.StatusTooManyRequests, 0 }
	it.feishu.deleteHook = func() (int, int) { return http.StatusTooManyRequests, 99991672 }
	it.feishu.mu.Unlock()

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first update must post, got %s", r.kind)
	}
	it.hub.foldBackoff = time.Millisecond
	it.update(c, RoundState{Seq: 1, State: RoundDone})
	for i := 0; i < 1+it.hub.foldRetries; i++ {
		it.waitReq()
	}
	it.waitReq() // the recall
	it.waitReq() // the closing note, which fails too
	it.waitQuiet(300 * time.Millisecond)
	if got := it.feishu.deletes.Load(); got != 1 {
		t.Fatalf("the recall stays bounded, got %d", got)
	}
	if got := it.feishu.posts.Load(); got != 2 {
		t.Fatalf("the closing note stays bounded, got %d posts", got)
	}
	out := logs.String()
	if strings.Count(out, "终态卡片收尾降级未确认") != 1 {
		t.Fatalf("all writes failing keeps one bounded diagnostic: %s", out)
	}
	if strings.Contains(out, "tok-fs-prog") || strings.Contains(out, "s3cret-app") {
		t.Fatalf("diagnostics must be redacted: %s", out)
	}
}

// ---- throttle: the window's end flushes the latest merged action ----

func TestFeishuIntakeThrottleFlushesAfterWindowWithoutNewEvents(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	it.hub.intakeThrottle = 200 * time.Millisecond
	c := it.bindConv("oc1", "om_r1", "ou_a")

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first update must post, got %s", r.kind)
	}
	// Two steps land inside the window and are merged; no further event ever
	// arrives. The window's end still flushes the latest action in place.
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"},
		{Seq: 2, Phase: roundPhaseSearch, Summary: "搜索代码内容"}}})
	flush := it.waitReq()
	if flush.kind != "patch" || flush.id != "om_prog_1" {
		t.Fatalf("window's end must flush the merged action in place, got %s %s", flush.kind, flush.id)
	}
	if text := cardText(t, intakeCardOf(t, flush)); !strings.Contains(text, "查看代码：搜索代码内容") {
		t.Fatalf("flush must carry the latest merged action, got %s", text)
	}
	it.waitQuiet(500 * time.Millisecond) // the flush fires exactly once
}

// ---- the terminal fold is ordered against the scheduled flush ----

func TestFeishuIntakeFlushYieldsToTerminalFold(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	it.hub.intakeThrottle = 400 * time.Millisecond
	c := it.bindConv("oc1", "om_r1", "ou_a")

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	it.waitReq()
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	// The fold renders before the armed flush may fire: it must be the last
	// state on the card, and the flush must be dropped, never patched after.
	it.update(c, RoundState{Seq: 1, State: RoundDone, Events: []RoundEvent{
		{Seq: 2, Phase: roundPhaseOrganize, Summary: "整理需求草稿"}}})
	fold := it.waitReq()
	if fold.kind != "patch" {
		t.Fatalf("fold must patch, got %s", fold.kind)
	}
	header, _ := intakeCardOf(t, fold)["header"].(map[string]any)
	if header["template"] != "green" {
		t.Fatalf("fold must be green, got %v", header["template"])
	}
	it.waitQuiet(800 * time.Millisecond) // the dropped flush never patches
	if got := it.feishu.patches.Load(); got != 1 {
		t.Fatalf("the fold must be the only and last patch, got %d", got)
	}
}

// ---- a flush armed by one round never reaches a later round's card ----

func TestFeishuIntakeFlushIsolatedAcrossRounds(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	it.hub.intakeThrottle = 400 * time.Millisecond
	c := it.bindConv("oc1", "om_r1", "ou_a")

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	it.waitReq()
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	// Round 2 opens while round 1's flush is still armed: the new round gets
	// its own fresh card and the stale flush must never patch either card.
	it.clock.Add(10 * time.Second)
	it.update(c, RoundState{Seq: 2, State: RoundRunning})
	r := it.waitReq()
	if r.kind != "post" {
		t.Fatalf("round 2 must post its own card, got %s", r.kind)
	}
	it.waitQuiet(800 * time.Millisecond)
	if got := it.feishu.posts.Load(); got != 2 {
		t.Fatalf("two rounds, two cards, got %d posts", got)
	}
	if got := it.feishu.patches.Load(); got != 0 {
		t.Fatalf("a stale flush must never patch a later round, got %d patches", got)
	}
}

// ---- a temporary terminal fold failure recovers in place ----

func TestFeishuIntakeFoldTransientFailureRecovers(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	logs := captureProgressLogs(t, it.hub)
	it.hub.foldBackoff = time.Millisecond

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	it.waitReq()
	it.feishu.mu.Lock()
	var once atomic.Bool
	it.feishu.patchHook = func() (int, int) {
		if once.CompareAndSwap(false, true) {
			return http.StatusTooManyRequests, 99991672 // rate limited once
		}
		return http.StatusOK, 0
	}
	it.feishu.mu.Unlock()

	it.update(c, RoundState{Seq: 1, State: RoundDone, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseOrganize, Summary: "整理需求草稿"}}})
	first := it.waitReq()
	retry := it.waitReq()
	for _, r := range []progressReq{first, retry} {
		if r.kind != "patch" || r.id != "om_prog_1" {
			t.Fatalf("fold recovery must stay on the same card, got %s %s", r.kind, r.id)
		}
	}
	header, _ := intakeCardOf(t, retry)["header"].(map[string]any)
	if header["template"] != "green" {
		t.Fatalf("the retried fold must render the terminal state, got %v", header["template"])
	}
	it.waitQuiet(300 * time.Millisecond)
	if out := logs.String(); strings.Contains(out, "s3cret-app") || strings.Contains(out, "tok-fs-prog") {
		t.Fatalf("diagnostics must be redacted: %s", out)
	}
}

// ---- the folded card stays collapsed and carries no buttons ----

func TestFeishuIntakeFoldedCardCollapsedWithoutButtons(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	it.waitReq()
	it.update(c, RoundState{Seq: 1, State: RoundDone, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseOrganize, Summary: "整理需求草稿"}}})
	card := intakeCardOf(t, it.waitReq())
	if text := cardText(t, card); strings.Contains(text, "button") {
		t.Fatalf("the progress card never carries buttons, even folded: %s", text)
	}
	body, _ := card["body"].(map[string]any)
	for _, el := range body["elements"].([]any) {
		m, _ := el.(map[string]any)
		if m["tag"] == "collapsible_panel" && m["expanded"] != false {
			t.Fatalf("the record must stay collapsed by default: %v", m["expanded"])
		}
	}
}

func TestFeishuIntakeFirstSendFailureNeverReposts(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	it.feishu.mu.Lock()
	it.feishu.postHook = func(int) (int, string) { return http.StatusInternalServerError, "" }
	it.feishu.mu.Unlock()

	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	it.waitReq()
	if got := it.conv(c.ID).IntakeCardID; got != fsIntakeSentinel {
		t.Fatalf("the sentinel must persist before any POST, got %q", got)
	}
	// Every later update of the same round — including the terminal fold —
	// stays silent instead of reposting; the final reply still travels the
	// ordinary reliable path.
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	it.update(c, RoundState{Seq: 1, State: RoundDone})
	it.waitQuiet(400 * time.Millisecond)
	if got := it.feishu.posts.Load(); got != 1 {
		t.Fatalf("an unknown outcome must never repost, got %d posts", got)
	}
	if got := it.feishu.patches.Load(); got != 0 {
		t.Fatalf("no patch may run without a card id, got %d", got)
	}

	// A later round gets its own fresh card attempt (the sentinel is
	// per-round), again exactly once.
	it.feishu.mu.Lock()
	it.feishu.postHook = nil
	it.feishu.mu.Unlock()
	it.clock.Add(10 * time.Second)
	it.update(c, RoundState{Seq: 2, State: RoundRunning})
	r := it.waitReq()
	if r.kind != "post" {
		t.Fatalf("a new round posts its own card, got %s", r.kind)
	}
	if r.id != "om_r1" {
		t.Fatalf("new round card must go to the original root, got %s", r.id)
	}
}

// ---- the「开始开发」round feeds the same single-card flow ----

func TestFeishuIntakeStartDevelopmentRound(t *testing.T) {
	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	it.eng.mu.Lock()
	c.DevRound = "round-tok-1"
	it.eng.mu.Unlock()

	it.eng.cfg.discussFn = func(ctx context.Context, q dialog.Request) (dialog.Response, error) {
		if !q.Start {
			t.Errorf("the start round must carry Start, got %+v", q)
		}
		it.eng.roundEvent(it.conv(c.ID), roundPhaseCreate, "创建工单")
		return dialog.Response{Question: "已整理当前讨论"}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	turn, err := it.eng.StartDevelopment(ctx, fsIdentity(fsChatGrp, "oc1", "om_r1", "ou_a"), c.ID, "round-tok-1")
	if err != nil {
		t.Fatalf("start round: %v", err)
	}
	if turn.Item != nil {
		t.Fatalf("stub produced no issue, got %+v", turn.Item)
	}
	// Immediate card, then the terminal fold of the create round.
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("start round must post its own card, got %s", r.kind)
	}
	card := intakeCardOf(t, it.waitReq())
	header, _ := card["header"].(map[string]any)
	if header["template"] != "green" {
		t.Fatalf("start round must fold green, got %v", header["template"])
	}
	it.waitQuiet(300 * time.Millisecond)
}
