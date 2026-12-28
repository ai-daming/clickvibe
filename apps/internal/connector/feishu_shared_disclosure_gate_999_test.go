package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gateHarness builds one persistent-state engine + real webhook server with
// a scripted Intake stub. The stub records every dispatched round so tests
// can assert whether (and with what) the shared native session advanced.
type gateHarness struct {
	fake   *fakeFeishu
	desk   *mockDesk
	eng    *Engine
	hub    *feishuHub
	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []dialog.Request
	answer func() dialog.Response
}

func newGateHarness(t *testing.T, dataDir string, answer func() dialog.Response) *gateHarness {
	t.Helper()
	fake := newFakeFeishu("fs-secret-xyz")
	ld := &lostCommentDesk{mockDesk: newMockDesk()}
	cfg := Config{
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
		DataDir:  dataDir,
	}
	h := &gateHarness{fake: fake, desk: ld.mockDesk, answer: answer}
	cfg.streamFn = func(_ context.Context, q dialog.Request, _ func(string, string)) (dialog.Response, error) {
		h.mu.Lock()
		h.reqs = append(h.reqs, q)
		h.mu.Unlock()
		return h.answer(), nil
	}
	cfg.Feishu = FeishuConfig{
		BaseURL:           fake.server(t).URL,
		AppID:             "cli_x",
		AppSecret:         fake.secret,
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a", "ou_b", "ou_app"},
		Approvers:         []string{"ou_app"},
	}
	eng, err := newEngine(ld, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	h.eng = eng
	hub := newFeishuHub(eng, cfg.Feishu)
	h.hub = hub
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	h.srv = httptest.NewServer(mux)
	// A provider reply precedes the final reference-ledger save. Stop
	// accepting new events and drain that save before removing the store.
	t.Cleanup(func() {
		h.srv.Close()
		waitHubIdle999(t, hub)
	})
	return h
}

func (h *gateHarness) post(t *testing.T, evtID, msgID, root, openID, text string) {
	t.Helper()
	res, err := http.Post(h.srv.URL+"/feishu/webhook", "application/json",
		strings.NewReader(fsMsgBody(evtID, msgID, root, "oc_g", "group", "user", `{"open_id":"`+openID+`"}`, text)))
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("webhook status %d", res.StatusCode)
	}
}

func (h *gateHarness) lastReq() dialog.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reqs[len(h.reqs)-1]
}

func (h *gateHarness) reqCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.reqs)
}

func (h *gateHarness) flag(key string) string {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.st.st.SharedRebuilds[key]
}

func gateKey(root string) string { return "cli_x\x00oc_g\x00" + root }

func waitFlagClear(t *testing.T, h *gateHarness, key string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if h.flag(key) == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pending-disclosure flag never cleared")
}

// The round gate (#999): when the pending-disclosure fact cannot be made
// durable, the round must not advance the shared native session at all — a
// restarted engine obeys only the durable state, so dispatching would let
// another member resume undisclosed model output. roundLocked is the one
// entry every dispatch (webhook, socket, confirm, start-dev) funnels
// through, so the gate is exercised exactly there, against the real
// persisted-state store.
func TestSharedRoundMarkPersistFailureBlocksDispatch999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("engine state path swap requires a POSIX filesystem")
	}
	h := newGateHarness(t, t.TempDir(), func() dialog.Response {
		return dialog.Response{Question: "目标分支是哪个？"}
	})
	eng := h.eng
	eng.mu.Lock()
	c := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), "demo", "oc_g")
	c.Root = "om_root"

	// Round with a broken state path: the mark cannot persist, so nothing
	// may be dispatched.
	broken := eng.st.path
	eng.st.path = filepath.Join(broken, "missing", "connector-state.json")
	_, roundErr := eng.roundLocked(context.Background(), c, dialog.Request{}, 0)
	kept := eng.st.st.SharedRebuilds[gateKey("om_root")]
	eng.st.path = broken
	eng.mu.Unlock()
	if h.reqCount() != 0 {
		t.Fatalf("a shared round whose pending-disclosure mark cannot persist must not dispatch the shared call")
	}
	if roundErr == nil {
		t.Fatalf("the round must fail with a bounded notice instead")
	}
	if msg := roundErr.Error(); !strings.Contains(msg, "已保留") || strings.Contains(msg, broken) {
		t.Fatalf("failure notice must be bounded and keep the input, got %q", msg)
	}
	if kept == "" {
		t.Fatalf("the in-memory pending flag must survive the failed persist")
	}

	// Restored state path: the same round now dispatches, carrying the
	// rebuild flag so the generation is invalidated before the resume.
	eng.mu.Lock()
	_, roundErr = eng.roundLocked(context.Background(), c, dialog.Request{}, 0)
	eng.mu.Unlock()
	if roundErr != nil {
		t.Fatalf("round after state restore: %v", roundErr)
	}
	if h.reqCount() != 1 {
		t.Fatalf("restored round must dispatch exactly once, got %d", h.reqCount())
	}
	if !h.lastReq().SharedRebuild {
		t.Fatalf("the round after a failed persist must carry SharedRebuild")
	}
}

// Result-hint replies (#999): a round whose reply replaces the model output
// with a result hint — here a draft view — must keep the pending-disclosure
// flag even when every hint segment is confirmed delivered, because the
// hint's delivery does not disclose what the shared session carries. A
// following raw model-output reply that is fully confirmed then drops the
// flag: the session content is genuinely public and the next round may
// resume it.
func TestSharedTopicHintReplyKeepsFlagRawReplyClears999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	draftRound := true
	h := newGateHarness(t, t.TempDir(), func() dialog.Response {
		if draftRound {
			return dialog.Response{Draft: &dialog.Draft{
				RequestID: "req-draft-1", Version: 1,
				Title: "扩展上传格式", Body: "上传链路支持 HEIC，入库转码并保留原图。",
			}}
		}
		return dialog.Response{Question: "按草稿范围继续，确认转码保留原图吗？", ModelReply: true}
	})
	// Seed the pending fact the way a restart would have left it.
	key := gateKey("om_root")
	h.eng.mu.Lock()
	if h.eng.st.st.SharedRebuilds == nil {
		h.eng.st.st.SharedRebuilds = map[string]string{}
	}
	h.eng.st.st.SharedRebuilds[key] = "重启前一轮输出未确认公开送达"
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("seed flag persist: %v", err)
	}
	h.eng.mu.Unlock()

	// Member A drives a draft round through the real webhook; the draft
	// hint is fully confirmed delivered.
	h.post(t, "evt-h1", "om_h1", "om_root", "ou_a", "整理一下范围")
	_ = h.fake.waitReply(t)
	if h.flag(key) == "" {
		t.Fatalf("a fully confirmed draft-hint reply must not clear the pending-disclosure flag")
	}

	// The next round's raw model output is confirmed delivered: now the
	// session content is public, the flag drops and a following round
	// resumes the session without a rebuild.
	draftRound = false
	h.post(t, "evt-h2", "om_h2", "om_root", "ou_b", "按刚才的草稿继续")
	_ = h.fake.waitReply(t)
	waitFlagClear(t, h, key)
	if !h.lastReq().SharedRebuild {
		t.Fatalf("the raw-reply round must consume the pending flag into its rebuild request")
	}
}

// Restart isolation over durable state through the real webhook boundary
// (#999): member A's model output fails delivery and stays undisclosed;
// the whole engine is abandoned and a fresh engine reopens the same state
// directory. Another member's round must rebuild the shared generation,
// see the public history but never the undisclosed text, and after its own
// fully confirmed raw reply the session is reusable without a rebuild.
func TestSharedTopicRestartReopenHidesUndisclosedText999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	dir := t.TempDir()
	secret := "内部方案 secret-X：先改网关超时再回滚"
	answer := secret + "；请确认。"
	h := newGateHarness(t, dir, func() dialog.Response {
		return dialog.Response{Question: answer}
	})
	h.fake.setFailReply(true)
	// Member A opens the topic; the reply delivery fails, so the model
	// output never reaches the topic.
	h.post(t, "evt-r0", "om_a", "", "ou_a", "需求A")
	waitAudit(t, h.desk, func(e protocol.Event) bool {
		return e.Audit != nil && e.Audit.Entry == auditEntryReply && e.Audit.Outcome != auditSent
	})
	key := gateKey("om_a")
	if h.flag(key) == "" {
		t.Fatalf("failed delivery must flag the topic")
	}
	// The flag is durable: a reloaded state file carries it.
	h.eng.mu.Lock()
	raw, jerr := json.Marshal(h.eng.st.st)
	h.eng.mu.Unlock()
	if jerr != nil {
		t.Fatalf("marshal state: %v", jerr)
	}
	var reloaded state
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if reloaded.SharedRebuilds[key] == "" {
		t.Fatalf("pending-disclosure flag must survive a state reload")
	}
	// Engine one is abandoned entirely; a fresh engine reopens the same
	// durable state and member B speaks.
	waitHubIdle999(t, h.hub)
	h2 := newGateHarness(t, dir, func() dialog.Response {
		return dialog.Response{Question: "收到，按公开历史继续。", ModelReply: true}
	})
	h2.post(t, "evt-r1", "om_b", "om_a", "ou_b", "按刚才的公开讨论继续")
	_ = h2.fake.waitReply(t)
	if h2.reqCount() == 0 {
		t.Fatalf("member B's round must dispatch exactly one shared round")
	}
	req := h2.lastReq()
	b, _ := json.Marshal(req)
	if !req.SharedRebuild {
		t.Fatalf("reopened engine must rebuild the shared generation for member B: %s", b)
	}
	if strings.Contains(string(b), "secret-X") {
		t.Fatalf("the undisclosed model output must never reach another member's round: %s", b)
	}
	if !strings.Contains(string(b), "需求A") {
		t.Fatalf("public history must stay continuable across the restart: %s", b)
	}
	// Member B's raw reply is fully confirmed: the flag drops and member
	// B's next round resumes the session without a rebuild.
	waitFlagClear(t, h2, key)
	h2.post(t, "evt-r2", "om_c", "om_a", "ou_b", "再确认一下转码细节")
	_ = h2.fake.waitReply(t)
	if h2.lastReq().SharedRebuild {
		t.Fatalf("a quiescent, fully disclosed topic must reuse the shared session")
	}
}

// The quiescence guard (#999): while another same-topic round is in
// flight, a confirmed reply must not drop the topic flag — the in-flight
// round's output is already in (or about to enter) the shared session and
// is not provably disclosed yet. Once the topic is quiet, the flag clears.
func TestSharedClearWaitsForInFlightRound999(t *testing.T) {
	h := newGateHarness(t, t.TempDir(), func() dialog.Response {
		return dialog.Response{Question: "哪个环境？"}
	})
	eng := h.eng
	key := gateKey("om_root")
	eng.mu.Lock()
	a := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), "demo", "oc_g")
	a.Bot, a.Root = "cli_x", "om_root"
	b := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_b"), "demo", "oc_g")
	b.Bot, b.Root = "cli_x", "om_root"
	if eng.st.st.SharedRebuilds == nil {
		eng.st.st.SharedRebuilds = map[string]string{}
	}
	eng.st.st.SharedRebuilds[key] = "共享话题本轮模型输出尚未确认公开送达"
	eng.mu.Unlock()
	// Member B's round is in flight when member A's reply confirms.
	eng.mu.Lock()
	b.busy = true
	eng.mu.Unlock()
	eng.clearSharedRebuildIfQuiescent(a.ID)
	if h.flag(key) == "" {
		t.Fatalf("a confirmed reply must not clear the flag while another same-topic round is in flight")
	}
	eng.mu.Lock()
	b.busy = false
	eng.mu.Unlock()
	eng.clearSharedRebuildIfQuiescent(a.ID)
	if h.flag(key) != "" {
		t.Fatalf("a quiescent topic must clear the flag")
	}
}
