package connector

// #558 Feishu acceptance: attachment-only openings and threaded supplements
// keep order and the original bytes, per-item download failures keep the
// successful items usable, and two bot configurations alternating over the
// same data directory never share sessions, materials or notifications.

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fsMediaBody builds one im.message.receive_v1 webhook body whose message
// type and content are chosen by the test (image, audio, file, media, post).
func fsMediaBody(evtID, msgID, rootID, chatID, chatType, msgType, content string) string {
	return fmt.Sprintf(`{"schema":"2.0","header":{"event_id":%q,"event_type":"im.message.receive_v1","token":"vtok-1","tenant_key":"tk"},
"event":{"sender":{"sender_id":{"open_id":"ou_a"},"sender_type":"user"},"message":{"message_id":%q,"root_id":%q,"parent_id":"","chat_id":%q,"chat_type":%q,"message_type":%q,"content":%q}}}`,
		evtID, msgID, rootID, chatID, chatType, msgType, content)
}

// fsPNG is a real 1x1 PNG so the image decoder accepts it.
var fsPNG = mustFSPNG()

func mustFSPNG() []byte {
	b, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		panic(err)
	}
	return b
}

// fsPost builds a rich-text content string with inline resources, mirroring
// what Feishu delivers for a message that mixes screenshots and documents.
func fsPost(paragraphs ...string) string {
	return `{"content":[[` + strings.Join(paragraphs, ",") + `]]}`
}

func fsPostImg(key string) string { return fmt.Sprintf(`{"tag":"img","image_key":%q}`, key) }
func fsPostFile(key, name string) string {
	return fmt.Sprintf(`{"tag":"file","file_key":%q,"file_name":%q}`, key, name)
}

func fsConvCount(t *testing.T, ft *feishuTest) int {
	t.Helper()
	ft.eng.mu.Lock()
	defer ft.eng.mu.Unlock()
	return len(ft.eng.st.st.Convs)
}

// TestFeishuAttachmentOnlyOpeningKeepsOrderAndOriginals covers: a pure
// screenshot opens the topic, voice/document/screen-recording supplements
// follow in the same thread, every original is stored under its own name
// with its exact bytes, and the conversation is stamped with the bot.
func TestFeishuAttachmentOnlyOpeningKeepsOrderAndOriginals(t *testing.T) {
	ft := newFeishuTest(t, "请补充更多细节。", nil)
	const chat = "oc_media"
	ft.feishu.addMedia("om_1", "ik_shot", "shot.png", "image/png", fsPNG)
	ft.feishu.addMedia("om_2", "fk_voice", "voice.opus", "audio/opus", []byte("opus-bytes-voice"))
	ft.feishu.addMedia("om_3", "fk_doc", "ignored-name.docx", "application/octet-stream", []byte("docx-bytes"))
	ft.feishu.addMedia("om_4", "fk_rec", "recording.mp4", "video/mp4", []byte("mp4-bytes-recording"))

	type step struct {
		msgID, msgType, content string
		wantName                string
		wantBytes               string
	}
	steps := []step{
		{"om_1", "image", `{"image_key":"ik_shot"}`, "image.png", string(fsPNG)},
		{"om_2", "audio", `{"file_key":"fk_voice"}`, "voice.opus", "opus-bytes-voice"},
		{"om_3", "file", `{"file_key":"fk_doc","file_name":"需求说明.docx"}`, "需求说明.docx", "docx-bytes"},
		{"om_4", "media", `{"file_key":"fk_rec","file_name":"录屏.mp4"}`, "录屏.mp4", "mp4-bytes-recording"},
	}
	for i, s := range steps {
		// The fake download serves the same registered name for the file
		// kind, so the document name comes from the message itself; assert
		// it after the round below via the stored attachment.
		if code, _ := ft.postEvent(fsMediaBody("evt_"+s.msgID, s.msgID,
			map[bool]string{true: "", false: "om_1"}[i == 0], chat, "group", s.msgType, s.content)); code != 200 {
			t.Fatalf("webhook rejected message %s: %d", s.msgID, code)
		}
		rep := ft.feishu.waitReply(t)
		if !strings.Contains(rep.text, "请补充更多细节") {
			t.Fatalf("round %d reply: %q", i, rep.text)
		}
		if rep.rootID != "om_1" {
			t.Fatalf("round %d replied to %q, want topic root om_1", i, rep.rootID)
		}
	}

	if got := fsConvCount(t, ft); got != 1 {
		t.Fatalf("got %d conversations, want 1 continuous session", got)
	}
	ft.eng.mu.Lock()
	var conv *conversation
	for _, c := range ft.eng.st.st.Convs {
		conv = c
	}
	bot := conv.Bot
	var userMsgs []message
	for _, m := range conv.Messages {
		if m.Role == "user" {
			userMsgs = append(userMsgs, m)
		}
	}
	ft.eng.mu.Unlock()
	if bot != "cli_x" {
		t.Fatalf("conversation bot = %q, want cli_x", bot)
	}
	if len(userMsgs) != len(steps) {
		t.Fatalf("stored %d user messages, want %d (order preserved)", len(userMsgs), len(steps))
	}
	for i, m := range userMsgs {
		if len(m.Attachments) != 1 {
			t.Fatalf("message %d carries %d attachments, want 1", i, len(m.Attachments))
		}
		a := m.Attachments[0]
		if a.Name != steps[i].wantName {
			t.Fatalf("attachment %d name = %q, want %q", i, a.Name, steps[i].wantName)
		}
		b, err := ft.eng.readFile(a)
		if err != nil {
			t.Fatalf("read original %d: %v", i, err)
		}
		if string(b) != steps[i].wantBytes {
			t.Fatalf("original %d bytes changed: %q", i, b)
		}
	}
}

// TestFeishuPartialDownloadFailureKeepsSuccessfulItems covers: one of three
// inline resources fails to download; the round still runs over the two
// successful ones, the failure notice names exactly the failed item with its
// stage, and a message whose attachments all fail never reaches the model.
func TestFeishuPartialDownloadFailureKeepsSuccessfulItems(t *testing.T) {
	ft := newFeishuTest(t, "收到可用部分。", nil)
	const chat = "oc_partial"
	ft.feishu.addMedia("om_p1", "ik_ok1", "a.png", "image/png", fsPNG)
	ft.feishu.addMedia("om_p1", "ik_ok2", "b.png", "image/png", fsPNG)
	ft.feishu.setFailMedia("ik_bad")

	content := fsPost(fsPostImg("ik_ok1"), fsPostFile("ik_bad", "坏掉的图.png"), fsPostImg("ik_ok2"))
	if code, _ := ft.postEvent(fsMediaBody("evt_p1", "om_p1", "", chat, "group", "post", content)); code != 200 {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	if !strings.Contains(rep.text, "收到可用部分") {
		t.Fatalf("model round did not run over the successful items: %q", rep.text)
	}
	notice := ft.feishu.waitReply(t)
	if !strings.Contains(notice.text, "第 2 件「坏掉的图.png」") || !strings.Contains(notice.text, "下载失败") {
		t.Fatalf("failure notice does not name the failed item: %q", notice.text)
	}
	if strings.Contains(notice.text, "internal error from fake") || strings.Contains(notice.text, "secret") {
		t.Fatalf("failure notice leaked internals: %q", notice.text)
	}
	// Exactly the two successful originals are stored, in message order.
	ft.eng.mu.Lock()
	var conv *conversation
	for _, c := range ft.eng.st.st.Convs {
		conv = c
	}
	var atts []Attachment
	for _, m := range conv.Messages {
		if m.Role == "user" {
			atts = append(atts, m.Attachments...)
		}
	}
	ft.eng.mu.Unlock()
	if len(atts) != 2 || atts[0].Name != "image.png" || atts[1].Name != "image.png" {
		t.Fatalf("stored attachments %v, want the two successful originals in order", atts)
	}

	// All attachments fail and there is no text: nothing reaches the model,
	// the failure reply names the whole batch, no extra notice is sent.
	if code, _ := ft.postEvent(fsMediaBody("evt_p2", "om_p2", "om_p1", chat, "group", "post",
		fsPost(fsPostImg("ik_bad"), fsPostImg("ik_bad2")))); code != 200 {
		t.Fatalf("webhook rejected all-failed message: %d", code)
	}
	failRep := ft.feishu.waitReply(t)
	if !strings.Contains(failRep.text, "处理失败") || !strings.Contains(failRep.text, "全部 2 个附件均未接收成功") {
		t.Fatalf("all-failed reply: %q", failRep.text)
	}
}

// TestFeishuValidationFailureKeepsValidAttachments covers: one attachment of
// two downloads fine but its content fails validation (sniffed as an image
// yet undecodable); the round still runs over the valid one, the failure
// notice names exactly the failed item with its validation stage, and the
// valid original is stored with its exact bytes.
func TestFeishuValidationFailureKeepsValidAttachments(t *testing.T) {
	ft := newFeishuTest(t, "部分有效。", nil)
	const chat = "oc_valid"
	ft.feishu.addMedia("om_v1", "ik_good", "good.png", "image/png", fsPNG)
	// PNG signature so the sniffer calls it an image, garbage after the
	// signature so the decoder rejects it: download succeeds, validation fails.
	corrupt := append([]byte("\x89PNG\r\n\x1a\n"), []byte("not-a-real-png-body")...)
	ft.feishu.addMedia("om_v1", "fk_corrupt", "corrupt.png", "image/png", corrupt)

	content := fsPost(fsPostImg("ik_good"), fsPostFile("fk_corrupt", "corrupt.png"))
	if code, _ := ft.postEvent(fsMediaBody("evt_v1", "om_v1", "", chat, "group", "post", content)); code != 200 {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	if !strings.Contains(rep.text, "部分有效。") {
		t.Fatalf("model round did not run over the valid item: %q", rep.text)
	}
	notice := ft.feishu.waitReply(t)
	if !strings.Contains(notice.text, "第 2 件「corrupt.png」") || !strings.Contains(notice.text, "校验失败") {
		t.Fatalf("failure notice does not name the failed item: %q", notice.text)
	}
	ft.eng.mu.Lock()
	var conv *conversation
	for _, c := range ft.eng.st.st.Convs {
		conv = c
	}
	var atts []Attachment
	for _, m := range conv.Messages {
		if m.Role == "user" {
			atts = append(atts, m.Attachments...)
		}
	}
	ft.eng.mu.Unlock()
	if len(atts) != 1 {
		t.Fatalf("stored %d attachments, want only the valid one", len(atts))
	}
	b, err := ft.eng.readFile(atts[0])
	if err != nil || string(b) != string(fsPNG) {
		t.Fatalf("valid original lost or altered: %v %q", err, b)
	}
}

// TestFeishuTwoBotConfigsAlternateOnSharedDataDir covers #558's bot
// isolation: swapping bot configurations over one data directory must not
// let the new bot continue, read or confirm the old bot's session, while
// the old bot keeps its own binding when it comes back.
func TestFeishuTwoBotConfigsAlternateOnSharedDataDir(t *testing.T) {
	// waitHubIdle waits until the hub has fully drained — including the
	// post-send reference-ledger writes that happen after the last reply
	// the fake Feishu already confirmed. waitReply alone proves only that
	// the reply request arrived; the worker's final save into the shared
	// data directory can still be in flight, and a swap or the end of the
	// test racing that save once left TempDir cleanup with a non-empty
	// directory. No assertion is loosened: this only closes the worker
	// drain before the next swap.
	waitHubIdle := func(t *testing.T, h *feishuHub) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !h.idle() {
			if time.Now().After(deadline) {
				t.Fatalf("hub did not drain: %d in flight, %d queued", h.inflight.Load(), len(h.queue))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	newSwapBot := func(t *testing.T, dataDir, appID, script string) (*feishuTest, *Engine, *feishuHub) {
		t.Helper()
		ft := newFeishuTest(t, script, nil)
		cfg := ft.eng.cfg
		cfg.DataDir = dataDir
		cfg.Feishu.AppID = appID
		eng, err := newEngine(ft.desk, cfg)
		if err != nil {
			t.Fatalf("newEngine(%s): %v", appID, err)
		}
		ft.eng = eng
		ft.srv.Close()
		hub := newFeishuHub(eng, cfg.Feishu)
		mux := http.NewServeMux()
		mux.Handle("/feishu/webhook", hub)
		ft.srv = httptest.NewServer(mux)
		return ft, eng, hub
	}
	draftOf := func(t *testing.T, e *Engine, bot string) (string, string, string, map[string]bool) {
		t.Helper()
		e.mu.Lock()
		defer e.mu.Unlock()
		var conv *conversation
		for _, c := range e.st.st.Convs {
			if c.Bot == bot {
				conv = c
			}
		}
		if conv == nil {
			t.Fatalf("no conversation stamped %s", bot)
		}
		draft := ""
		if d := current(conv); d != nil {
			draft = d.Title + d.Body
		}
		materials := map[string]bool{}
		for id := range e.st.st.Materials {
			materials[id] = true
		}
		return conv.ID, draft, conv.Bot, materials
	}

	dataDir := t.TempDir()
	const chat = "oc_swap"
	ftA, engA, hubA := newSwapBot(t, dataDir, "cli_x", testDraftJSON)
	if code, _ := ftA.postEvent(fsMediaBody("evt_a1", "om_a1", "", chat, "group", "text", `{"text":"第一版需求"}`)); code != 200 {
		t.Fatalf("bot A webhook rejected: %d", code)
	}
	if rep := ftA.feishu.waitReply(t); !strings.Contains(rep.text, "草稿 v1") {
		t.Fatalf("bot A reply: %q", rep.text)
	}
	// A also uploads one document, so material isolation can be checked.
	ftA.feishu.addMedia("om_a1f", "fk_docA", "A的文档.docx", "application/octet-stream", []byte("doc-bytes-A"))
	if code, _ := ftA.postEvent(fsMediaBody("evt_a1f", "om_a1f", "om_a1", chat, "group", "file",
		`{"file_key":"fk_docA","file_name":"A的文档.docx"}`)); code != 200 {
		t.Fatalf("bot A file webhook rejected: %d", code)
	}
	if rep := ftA.feishu.waitReply(t); !strings.Contains(rep.text, "草稿") {
		t.Fatalf("bot A file round reply: %q", rep.text)
	}
	idA, draftA, _, materialsA := draftOf(t, engA, "cli_x")
	if idA == "" || draftA == "" || len(materialsA) == 0 {
		t.Fatalf("bot A session incomplete: conv=%q draft=%q materials=%d", idA, draftA, len(materialsA))
	}
	waitHubIdle(t, hubA)

	// Bot B takes over the same data directory: same chat id and user, a
	// different AppID must open its own session, not continue A's.
	draftBJSON := strings.Replace(testDraftJSON, "修复登录超时", "换版后需求", 1)
	ftB, engB, hubB := newSwapBot(t, dataDir, "cli_b", draftBJSON)
	if code, _ := ftB.postEvent(fsMediaBody("evt_b1", "om_b1", "om_a1", chat, "group", "text", `{"text":"换 B 继续说"}`)); code != 200 {
		t.Fatalf("bot B webhook rejected: %d", code)
	}
	if rep := ftB.feishu.waitReply(t); !strings.Contains(rep.text, "草稿 v1") {
		t.Fatalf("bot B reply: %q", rep.text)
	}
	idB, draftB, botB, _ := draftOf(t, engB, "cli_b")
	if idB == idA {
		t.Fatal("bot B continued bot A's conversation")
	}
	if draftB == "" || draftB == draftA {
		t.Fatalf("bot B session draft not its own: %q", draftB)
	}
	if botB != "cli_b" {
		t.Fatalf("bot B conversation stamped %q, want cli_b", botB)
	}
	waitHubIdle(t, hubB)
	// A's materials and routing view are invisible through B.
	for id := range materialsA {
		if _, err := engB.readFile(Attachment{ID: id}); err == nil {
			t.Fatalf("bot B read bot A's material %s", id)
		}
	}
	if v, ok := engB.ConversationByFeishu(chat, "feishu:group:"+chat+":om_a1:ou_a"); ok && v.ID == idA {
		t.Fatal("bot B's routing view resolved bot A's conversation")
	}

	// Bot A returns: its own session, drafts and materials continue.
	ftA2, engA2, hubA2 := newSwapBot(t, dataDir, "cli_x", testDraftJSON)
	if code, _ := ftA2.postEvent(fsMediaBody("evt_a2", "om_a2", "om_a1", chat, "group", "text", `{"text":"A 回来了"}`)); code != 200 {
		t.Fatalf("bot A (return) webhook rejected: %d", code)
	}
	if rep := ftA2.feishu.waitReply(t); !strings.Contains(rep.text, "草稿 v3") {
		t.Fatalf("bot A return reply: %q", rep.text)
	}
	idA2, draftA2, _, _ := draftOf(t, engA2, "cli_x")
	if idA2 != idA {
		t.Fatalf("bot A return opened %q, want its original %q", idA2, idA)
	}
	if draftA2 != draftA {
		t.Fatalf("bot A draft not preserved across the swap: %q vs %q", draftA, draftA2)
	}
	waitHubIdle(t, hubA2)
}
