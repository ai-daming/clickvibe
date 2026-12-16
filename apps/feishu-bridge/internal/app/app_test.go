package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// ---------------------------------------------------------------------------
// Offline fakes: local httptest servers stand in for Feishu and the Daemon;
// the Agent and GitHub interfaces are faked in-process. No external writes.
// ---------------------------------------------------------------------------

// feishuFake records transport calls without retaining payload text in
// failures; tests assert on endpoints and target ids only.
type feishuFake struct {
	mu            sync.Mutex
	replies       []string // target message ids of /reply calls
	textReplies   []string // serialized plain-text /reply content
	reacts        [][2]string
	creates       int
	cards         []testCardWrite
	srv           *httptest.Server
	failNext      string // when non-empty, next create/reply returns 500
	failNextPatch bool
}

type testCardWrite struct {
	method, target, content string
}

func newFeishuFake(t *testing.T) *feishuFake {
	t.Helper()
	f := &feishuFake{}
	f.srv = httptest.NewServer(f.handler())
	t.Cleanup(f.srv.Close)
	return f
}

func (f *feishuFake) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"msg":"ok","tenant_access_token":"test-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failNext != "" {
			f.failNext = ""
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		f.creates++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"message_id":"om_sent_new","root_id":"","thread_id":""}}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case strings.HasSuffix(rest, "/reply"):
			if f.failNext != "" {
				f.failNext = ""
				http.Error(w, "nope", http.StatusInternalServerError)
				return
			}
			f.replies = append(f.replies, strings.TrimSuffix(rest, "/reply"))
			var body struct {
				Type    string `json:"msg_type"`
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			messageID := "om_sent_reply"
			if body.Type == "interactive" {
				f.cards = append(f.cards, testCardWrite{r.Method, strings.TrimSuffix(rest, "/reply"), body.Content})
				if len(f.replies) > 1 {
					messageID = fmt.Sprintf("om_sent_reply_%d", len(f.replies))
				}
			} else if body.Type == "text" {
				f.textReplies = append(f.textReplies, body.Content)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"message_id":%q,"root_id":"om_root","thread_id":"om_thread"}}`, messageID)
		case r.Method == http.MethodPatch:
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.cards = append(f.cards, testCardWrite{r.Method, rest, body.Content})
			if f.failNextPatch {
				f.failNextPatch = false
				http.Error(w, "temporary patch failure", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"msg":"ok"}`)
		case strings.HasSuffix(rest, "/reactions"):
			id := strings.TrimSuffix(rest, "/reactions")
			var body struct {
				ReactionType struct {
					EmojiType string `json:"emoji_type"`
				} `json:"reaction_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.reacts = append(f.reacts, [2]string{id, body.ReactionType.EmojiType})
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"reaction_id":"re_1"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	return mux
}

// cardHeader decodes the outer card header (title and color template) from
// one outgoing rendered payload, so tests can assert the phase-driven header
// without re-testing the renderer's full phase table.
func cardHeader(t *testing.T, content string) (title, template string) {
	t.Helper()
	var env struct {
		Header struct {
			Title struct {
				Content string `json:"content"`
			} `json:"title"`
			Template string `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(content), &env); err != nil {
		t.Fatalf("decode card header: %v", err)
	}
	return env.Header.Title.Content, env.Header.Template
}

func TestExecutionReplyCardsFromSSE(t *testing.T) {
	const (
		issue   = testRepo + "#7"
		anchor  = "execution-card:" + issue
		root    = "om_root1"
		rootKey = "test:execution:reply:root"
		secret  = "synthetic-local-credential"
	)
	long := "保留现有结构\n仅改\x00\u202e导出。 " + strings.Repeat("中文", 75)
	bounded := string([]rune("保留现有结构 仅改导出。 " + strings.Repeat("中文", 75))[:119]) + "…"
	for _, tc := range []struct {
		name, source, summary, line string
		failPatch, direct           bool
	}{
		{"web", "web_console", long, "收到回复（Web Console）：" + bounded, false, false},
		{"github", "github_comment", "仅同步 API\nBearer\u00a0" + secret, "收到回复（GitHub）：仅同步 API Bearer [REDACTED]", true, false},
		{"private-key", "github_comment", "保留配置 private_key=" + secret + " 再核验", "收到回复（GitHub）：保留配置 private_key=[REDACTED] 再核验", false, false},
		{"private-pem", "feishu", "先核验\r\n-----BEGIN ENCRYPTED PRIVATE KEY-----\r\n" + secret + strings.Repeat("密", 145) + "\r\n-----END ENCRYPTED PRIVATE KEY-----\r\n保留原样", "收到回复（飞书）：先核验 [REDACTED] 保留原样", false, false},
		{"feishu", "feishu", "<只读> **原样**", "收到回复（飞书）：<只读> **原样**", false, false},
		{"missing", "web_console", " \n\u202e ", "已收到回复，继续执行", false, false},
		{"legacy", "", "", "已收到回复，继续执行", false, false},
		{"direct", "feishu", "沿用现有接口", "收到回复（飞书）：沿用现有接口", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := t.Context()
			if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
				IssueKey: issue, Bot: testBotName, ChatID: testChatID, TaskID: testTaskID, DaemonNodeID: testNodeID,
			}, store.Outbox{Key: rootKey}); err != nil {
				t.Fatal(err)
			}
			if err := h.db.CompleteOutbox(ctx, rootKey, root); err != nil {
				t.Fatal(err)
			}
			if err := h.db.RecordNotification(ctx, issue, "needs_input", 5, store.Outbox{}); err != nil {
				t.Fatal(err)
			}
			paused, err := json.Marshal(store.OutboundPayload{ReplyTo: root, IntakeCard: &store.IntakeCard{
				Anchor: anchor, Phase: "needs_input", Finished: true, WaitingForInput: true, CardOnly: true,
			}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
				Key: anchor, IssueKey: issue, Bot: testBotName, ChatID: testChatID, RootMessageID: root, Payload: paused,
			}); err != nil {
				t.Fatal(err)
			}
			h.pollOutbox(t, ctx)

			nodeCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- h.app.Bridge.RunNode(nodeCtx, h.app.Nodes[testNodeID]) }()
			defer func() {
				cancel()
				<-done
			}()
			h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unnecessary daemon read: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			send := func(id string, event daemonclient.TaskUpdated) {
				t.Helper()
				h.daemon.sendTaskUpdated(t, id, event)
				waitFor(t, "reply event cursor "+id, func() bool {
					cursor, err := h.db.Cursor(ctx, testNodeID)
					return err == nil && cursor == id
				})
			}
			at := time.Date(2026, 12, 7, 6, 32, 37, 0, time.UTC)
			event := daemonclient.TaskUpdated{Task: daemonclient.Task{
				ID: testTaskID, IssueKey: issue, Repo: testRepo, IssueNumber: 7,
				Title: "确认导出范围", State: "queued", Revision: 12, CreatedAt: at, UpdatedAt: at,
			}}
			if tc.name != "legacy" {
				event.HumanReply = &daemonclient.HumanReply{Source: tc.source, Summary: tc.summary}
			}
			if tc.direct {
				event.State = "running"
			}
			send("11", event)
			queuedReply := event.HumanReply != nil && !tc.direct
			if queuedReply {
				h.pollOutbox(t, ctx)
				h.feishu.mu.Lock()
				writes := slices.Clone(h.feishu.cards)
				h.feishu.mu.Unlock()
				// Issue #417: the accepted reply opens a NEW card below the
				// closed waiting card instead of patching that card back open.
				if len(writes) != 2 || writes[1].method != http.MethodPost || writes[1].target != root {
					t.Fatalf("queued reply card writes = %d (%+v), want the closed card POST plus one new card POST", len(writes), writes)
				}
				checkExecutionReplyCard(t, tc.name+"-queued", writes[1].content, "等待调度", tc.line, secret)
			}

			if !tc.direct {
				event.HumanReply = nil
				event.State, event.Revision = "running", 13
				send("12", event)
			}
			if queuedReply && tc.failPatch {
				h.feishu.mu.Lock()
				h.feishu.failNextPatch = true
				h.feishu.mu.Unlock()
			}
			h.pollOutbox(t, ctx)
			h.feishu.mu.Lock()
			writes := slices.Clone(h.feishu.cards)
			h.feishu.mu.Unlock()
			wantWrites := 2
			if queuedReply {
				wantWrites++
			}
			if len(writes) != wantWrites {
				t.Fatalf("resumed card writes = %d, want %d", len(writes), wantWrites)
			}
			if !queuedReply {
				if writes[1].method != http.MethodPost || writes[1].target != root {
					t.Fatalf("resumed card write = %+v, want a new card POST in the original thread", writes[1])
				}
				checkExecutionReplyCard(t, tc.name+"-running", writes[1].content, "点点正在开发中", tc.line, secret)
			} else {
				// The reply card POST received its own distinct message id
				// (om_sent_reply_2 vs the closed card om_sent_reply); the
				// running transition PATCHes exactly that card and never the
				// frozen waiting card.
				resumedCard, err := h.db.LatestExecutionCardProgress(ctx, anchor)
				if err != nil {
					t.Fatal(err)
				}
				replyCard, _, _ := strings.Cut(resumedCard.Key, "/update/")
				replyCardMessage := "om_sent_reply_2"
				if writes[2].method != http.MethodPatch || writes[2].target != replyCardMessage {
					t.Fatalf("running write = %+v, want a PATCH of the new reply card %s, never the closed card om_sent_reply", writes[2], replyCardMessage)
				}
				checkExecutionReplyCard(t, tc.name+"-running", writes[2].content, "点点正在开发中", tc.line, secret)
				updateKey := replyCard + "/update/state/running/13"
				if tc.failPatch {
					// The uncertain PATCH stays parked against the new anchor's
					// update row and no later poll retries or re-PATCHes it.
					item, err := h.db.OutboxItem(ctx, updateKey)
					if err != nil || item.Status != store.OutboxParked {
						t.Fatalf("ambiguous Feishu PATCH on %s = %s, %v", updateKey, item.Status, err)
					}
					h.pollOutbox(t, ctx)
					h.feishu.mu.Lock()
					retried := slices.Clone(h.feishu.cards)
					h.feishu.mu.Unlock()
					if len(retried) != len(writes) {
						t.Fatalf("parked patch retried: %d writes after re-poll", len(retried))
					}
					if item, err := h.db.OutboxItem(ctx, updateKey); err != nil || item.Status != store.OutboxParked {
						t.Fatalf("parked patch left parking: %s, %v", item.Status, err)
					}
				}
			}
			h.daemon.mu.Lock()
			defer h.daemon.mu.Unlock()
			if len(h.daemon.actions) != 0 || len(h.daemon.scans) != 0 {
				t.Fatal("reply display called a Daemon mutation")
			}
		})
	}
}

func checkExecutionReplyCard(t *testing.T, name, content, header, line, secret string) {
	t.Helper()
	if got, _ := cardHeader(t, content); got != header {
		t.Errorf("header = %q, want %q", got, header)
	}
	type element struct {
		Text struct {
			Tag, Content string
		}
		Elements []element
	}
	var card struct{ Body element }
	if err := json.Unmarshal([]byte(content), &card); err != nil {
		t.Fatal(err)
	}
	hits := 0
	var visit func([]element)
	visit = func(elements []element) {
		for _, node := range elements {
			for _, text := range strings.Split(node.Text.Content, "\n") {
				_, step, _ := strings.Cut(text, " · ")
				if node.Text.Tag == "plain_text" && step == line {
					hits++
				}
			}
			visit(node.Elements)
		}
	}
	visit(card.Body.Elements)
	if hits != 1 || !utf8.ValidString(content) || strings.Contains(content, secret) ||
		(line != "已收到回复，继续执行" && strings.Contains(content, "已收到回复，继续执行")) {
		t.Fatalf("expected one safe, literal reply line %q, found %d in %s", line, hits, content)
	}
	if dir := os.Getenv("CLICKVIBE_REPLY_CARD_FIXTURE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIntakeCardOutboxUpdatesAndFoldsOneTopicReply(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	anchor := "notice:intake:in_1:card:om_user"
	queue := func(key, text string, timeline []string, finished bool) {
		t.Helper()
		payload, err := json.Marshal(store.OutboundPayload{
			Text: text, ReplyTo: "om_root1",
			IntakeCard: &store.IntakeCard{Anchor: anchor, Timeline: timeline, Finished: finished},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	queue(anchor, "", []string{"正在分析"}, false)
	queue(anchor+"/update/1", "", []string{"正在分析", "已读取 web/src/App.tsx"}, false)
	queue("notice:intake:in_1:reply:om_user", "我建议保留现有对话组件。", nil, true)
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)

	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	writes := h.feishu.cards
	if len(h.feishu.replies) != 1 || len(writes) != 3 || writes[0].method != http.MethodPost || writes[0].target != "om_root1" ||
		writes[1].method != http.MethodPatch || writes[1].target != "om_sent_reply" || writes[2].target != "om_sent_reply" {
		t.Fatalf("unexpected card delivery: %#v", writes)
	}
	if !strings.Contains(writes[0].content, `"expanded":true`) || !strings.Contains(writes[1].content, "web/src/App.tsx") ||
		!strings.Contains(writes[2].content, `"expanded":false`) || !strings.Contains(writes[2].content, "web/src/App.tsx") ||
		!strings.Contains(writes[2].content, "我建议保留现有对话组件。") {
		t.Fatalf("unexpected card contents: %#v", writes)
	}
	// These payloads omit Phase entirely (historical rows): creation keeps the
	// legacy blue running header and the finished patch keeps legacy grey.
	if title, template := cardHeader(t, writes[0].content); title != "点点正在处理" || template != "blue" {
		t.Fatalf("unexpected legacy creation header: %q %q", title, template)
	}
	if title, template := cardHeader(t, writes[2].content); title != "本轮处理结束" || template != "grey" {
		t.Fatalf("unexpected legacy finished header: %q %q", title, template)
	}
}

// App-side delivery of a durable preflight notice: both existing outbox
// paths — the intake-card update on the batch anchor and the ordinary text
// fallback — complete the notice with a nonempty remote id, and the atomic
// handled internal delivery receipt is committed for the intake. Ordinary
// reply notices never write a receipt.
func TestPreflightNoticeDeliveryRecordsReceipt(t *testing.T) {
	ctx := t.Context()
	const intakeID = "in_pfcard"

	queueIntake := func(h *harness, key string, card store.IntakeCard, text string) {
		t.Helper()
		payload, err := json.Marshal(store.OutboundPayload{
			Text: text, ReplyTo: "om_root1", IntakeCard: &card,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
			Key: key, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload,
		}); err != nil {
			t.Fatal(err)
		}
	}
	receiptCount := func(h *harness) int {
		t.Helper()
		rows, err := h.db.Messages(ctx, intakeID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range rows {
			if r.Intent == store.PreflightReceiptIntent && r.Handled &&
				r.Role == store.RoleAssistant && r.SenderOpenID == "" {
				n++
			}
		}
		return n
	}

	// Card-update path: the batch anchor exists and was sent as a card, so
	// the notice is delivered as an update and completes with the anchor id.
	h := newHarness(t)
	if _, err := h.db.CreateIntake(ctx, store.Intake{
		ID: intakeID, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: "om_root1", RequesterOpenID: testRequester,
		State: store.IntakeCollecting,
	}); err != nil {
		t.Fatal(err)
	}
	anchor := "notice:intake:" + intakeID + ":card:om_1"
	noticeKey := "notice:intake:" + intakeID + ":preflight:om_1"
	queueIntake(h, anchor, store.IntakeCard{Anchor: anchor, Timeline: []string{"正在分析"}}, "")
	queueIntake(h, noticeKey, store.IntakeCard{Anchor: anchor, Finished: true}, "点点核对了当前分支的代码…")
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)

	item, err := h.db.OutboxItem(ctx, noticeKey)
	if err != nil || item.Status != store.OutboxSent || item.MessageID == "" {
		t.Fatalf("notice item = %+v (err=%v), want sent with a remote id", item, err)
	}
	if n := receiptCount(h); n != 1 {
		t.Fatalf("receipt rows after card delivery = %d, want 1", n)
	}
	rows, err := h.db.Messages(ctx, intakeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Intent == store.PreflightReceiptIntent &&
			r.MessageID != store.PreflightReceiptMessageID(noticeKey) {
			t.Fatalf("receipt keyed to the wrong item: %+v", r)
		}
	}
	// Idempotent: re-polling never duplicates the receipt.
	h.pollOutbox(t, ctx)
	if n := receiptCount(h); n != 1 {
		t.Fatalf("receipt rows after re-poll = %d, want 1", n)
	}

	// Text-fallback path: no anchor progress card exists, so the notice is
	// sent as an ordinary in-thread text reply and still commits a receipt.
	h2 := newHarness(t)
	if _, err := h2.db.CreateIntake(ctx, store.Intake{
		ID: intakeID, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: "om_root1", RequesterOpenID: testRequester,
		State: store.IntakeCollecting,
	}); err != nil {
		t.Fatal(err)
	}
	queueIntake(h2, noticeKey, store.IntakeCard{Anchor: anchor, Finished: true}, "点点核对了当前分支的代码…")
	// An ordinary reply notice delivered alongside must NOT write a receipt.
	ordinaryPayload, err := json.Marshal(store.OutboundPayload{Text: "普通回复", ReplyTo: "om_root1"})
	if err != nil {
		t.Fatal(err)
	}
	ordinaryKey := "notice:intake:" + intakeID + ":reply:om_1"
	if _, err := h2.db.EnqueueOutbox(ctx, store.Outbox{
		Key: ordinaryKey, Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: ordinaryPayload,
	}); err != nil {
		t.Fatal(err)
	}
	h2.pollOutbox(t, ctx)
	h2.pollOutbox(t, ctx)

	item, err = h2.db.OutboxItem(ctx, noticeKey)
	if err != nil || item.Status != store.OutboxSent || item.MessageID == "" {
		t.Fatalf("fallback notice item = %+v (err=%v), want sent with a remote id", item, err)
	}
	targets := h2.feishu.replyTargets()
	if len(targets) != 2 || targets[0] != "om_root1" || targets[1] != "om_root1" {
		t.Fatalf("reply targets = %v, want both on om_root1", targets)
	}
	if n := receiptCount(h2); n != 1 {
		t.Fatalf("receipt rows after text fallback = %d, want exactly the notice's", n)
	}
}

func TestExecutionCardTimelineTrimsExistingSnapshots(t *testing.T) {
	card := store.IntakeCard{Anchor: "execution-card:octo/demo#7", OmittedSteps: 4}
	legacy := card
	for i := range 31 {
		line := fmt.Sprintf("动作 %d", i+1)
		card.ExecutionSteps = append(card.ExecutionSteps, store.ExecutionStep{Text: line})
		legacy.Timeline = append(legacy.Timeline, line)
	}
	for _, snapshot := range []*store.IntakeCard{&card, &legacy} {
		lines := cardTimeline(snapshot)
		if len(lines) != 17 || lines[0] != "另有 19 条较早记录" || lines[1] != "动作 16" || lines[16] != "动作 31" {
			t.Fatalf("unexpected timeline: %v", lines)
		}
	}
}

func TestExecutionCardWritesRedactHistoricalCredentials(t *testing.T) {
	const issue = testRepo + "#7"
	const anchor = "execution-card:" + issue
	const root = "om_root1"
	const secret = "zQ7nP4"
	const reason = "HTTP 401 Authorization: Bearer " + secret
	const redactedReason = "HTTP 401 Authorization: Bearer [REDACTED]"
	const activity = "Lead · 查找项目文件 · grep 'A  B' src/"
	h := newHarness(t)
	const rootKey = "test:execution:redaction:root"
	if _, err := h.db.ReserveExternalBinding(t.Context(), store.Binding{
		IssueKey: issue, Bot: testBotName, ChatID: testChatID,
	}, store.Outbox{Key: rootKey}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(t.Context(), rootKey, root); err != nil {
		t.Fatal(err)
	}
	queue := func(key string, card store.IntakeCard) {
		t.Helper()
		card.Anchor, card.CardOnly = anchor, true
		payload, err := json.Marshal(store.OutboundPayload{ReplyTo: root, IntakeCard: &card})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.EnqueueOutbox(t.Context(), store.Outbox{
			Key: key, Bot: testBotName, ChatID: testChatID, IssueKey: issue, RootMessageID: root, Payload: payload,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const key = "synthetic-stored-key"
	const pem = "synthetic-stored-pem"
	queue(anchor, store.IntakeCard{Timeline: []string{"Lead 已开始 · privateKey: '" + key + "' · 保留原文"}})
	at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
	queue(anchor+"/update/5", store.IntakeCard{
		Timeline: []string{activity, "Worker #8（组件接入） 未完成 · " + reason},
		ExecutionSteps: []store.ExecutionStep{
			{Text: "Review 未完成 · " + reason, Since: at, At: at.Add(time.Second), Count: 2},
			{Text: "🛠️ 组件接入（第 2 轮） 已完成 · 交付完成"},
		},
		Groups: []store.ExecutionGroup{{
			Role: "lead", Title: "Lead 已恢复",
			Events: []store.ExecutionStep{{Text: "核验 · -----BEGIN RSA PRIVATE KEY-----\n" + pem +
				strings.Repeat("密", 205) + "\n-----END RSA PRIVATE KEY-----\n完成"}},
		}},
		Workers: []store.ExecutionWorker{{
			RunID: 9, ActorID: "w-1", Turn: 2, Title: "🛠️ 组件接入（第 2 轮）", Status: "completed", Activity: "交付完成",
		}},
	})
	h.pollOutbox(t, t.Context())
	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	writes := h.feishu.cards
	if len(writes) != 2 || writes[0].method != http.MethodPost || writes[0].target != root ||
		writes[1].method != http.MethodPatch || writes[1].target != "om_sent_reply" {
		t.Fatal("expected a card reply and a PATCH to the same message")
	}
	for _, write := range writes {
		if strings.Contains(write.content, secret) || strings.Contains(write.content, key) || strings.Contains(write.content, pem) {
			t.Fatal("Feishu card request contains a credential from the historical snapshot")
		}
	}
	if !strings.Contains(writes[0].content, "privateKey: '[REDACTED]' · 保留原文") {
		t.Fatal("Feishu POST did not retain the safe parts of the historical line")
	}
	patch := writes[1].content
	for _, want := range []string{
		"🧑‍✈️ " + activity,
		"核验 · [REDACTED]\\n完成",
		"🛠️ 组件接入 未完成 · " + redactedReason,
		"23:46:13–23:46:14 · 🔍 Review 未完成 · " + redactedReason + " ×2",
		"本轮已派发 1 个 Worker · 执行中 0 · 已完成 1 · 未完成 0",
		"🛠️ 组件接入（第 2 轮） · — · 已完成 · 交付完成 · —",
	} {
		if !strings.Contains(patch, want) {
			t.Errorf("Feishu PATCH missing %q", want)
		}
	}
}

func TestExecutionCardPatchesEachRoundOnItsOwnMessage(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	const issue = testRepo + "#7"
	const anchor = "execution-card:" + issue
	const rootKey = "test:execution:root"
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: issue, Bot: testBotName, ChatID: testChatID,
	}, store.Outbox{Key: rootKey}); err != nil {
		t.Fatal(err)
	}
	queue := func(cardAnchor, key, phase, result string, lines ...string) {
		t.Helper()
		card := store.IntakeCard{Anchor: cardAnchor, Timeline: lines, Finished: result != "",
			WaitingForInput: result == "等待补充信息", CardOnly: true, Phase: phase}
		if result != "" {
			at := time.Date(2026, 12, 2, 15, 46, 13, 0, time.UTC)
			card.ExecutionSteps = []store.ExecutionStep{
				{Text: "Worker #8 · 查询依赖信息", At: at.Add(time.Second), Since: at, Count: 3},
				{Text: "Review · 运行测试", At: at.Add(2 * time.Second)},
			}
			card.Workers = []store.ExecutionWorker{
				{RunID: 8, Title: "Worker #8（组件接入）", Status: "failed", Activity: "agent output error",
					UpdatedAt: at},
				{RunID: 9, Title: "Worker #9（Flow 迁移）", Status: "done"},
			}
		}
		payload, err := json.Marshal(store.OutboundPayload{
			Text: result, IntakeCard: &card,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.db.EnqueueOutbox(ctx, store.Outbox{
			Key: key, Bot: testBotName, ChatID: testChatID, IssueKey: issue, Payload: payload,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	queue(anchor, anchor, "running", "", "Lead 已开始")
	queue(anchor, anchor+"/update/1", "running", "", "Lead 已开始", "Worker · 运行构建")
	queue(anchor, anchor+"/update/state/needs_input/5", "needs_input", "等待补充信息", "Lead 已开始", "已派发 Worker #8（组件接入）", "Worker · 运行构建")
	if err := h.db.CompleteOutbox(ctx, rootKey, "om_root1"); err != nil {
		t.Fatal(err)
	}
	const resumed = anchor + "/resume/4"
	queue(resumed, resumed, "reviewing", "", "已收到回复，继续执行")
	queue(resumed, resumed+"/update/9", "merged", "", "已收到回复，继续执行", "Lead 已开始")
	h.pollOutbox(t, ctx)

	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	writes := h.feishu.cards
	if len(writes) != 4 || len(h.feishu.replies) != 2 || writes[0].method != http.MethodPost || writes[0].target != "om_root1" ||
		writes[1].method != http.MethodPatch || writes[1].target != "om_sent_reply" || !strings.Contains(writes[1].content, `"expanded":false`) ||
		!strings.Contains(writes[1].content, "运行构建") || !strings.Contains(writes[1].content, "等待补充信息") ||
		!strings.Contains(writes[1].content, "23:46:13–23:46:14 · 🛠️ Worker · 查询依赖信息 ×3") ||
		!strings.Contains(writes[1].content, "23:46:15 · 🔍 Review · 运行测试") ||
		!strings.Contains(writes[1].content, "已派发 🛠️ 组件接入") ||
		!strings.Contains(writes[1].content, "已派发 2 个 Worker") || !strings.Contains(writes[1].content, "🛠️ 组件接入 · — · 未完成 · agent output error · —") ||
		writes[2].method != http.MethodPost || writes[2].target != "om_root1" || !strings.Contains(writes[2].content, "已收到回复，继续执行") ||
		writes[3].method != http.MethodPatch || writes[3].target != "om_sent_reply_2" || !strings.Contains(writes[3].content, `"expanded":false`) ||
		!strings.Contains(writes[3].content, "🧑‍✈️ Lead 已开始") || strings.Contains(writes[3].content, "运行构建") {
		t.Fatalf("unexpected execution card writes: %#v", writes)
	}
	// Outgoing rendered headers follow the payload phase on creation and on
	// patch: running → needs_input on the first round, reviewing → merged on
	// the resumed round.
	wantHeaders := [][2]string{
		{"点点正在开发中", "blue"}, {"等待补充信息", "orange"},
		{"点点正在审查代码", "indigo"}, {"已完成并合并", "green"},
	}
	for i, want := range wantHeaders {
		if title, template := cardHeader(t, writes[i].content); title != want[0] || template != want[1] {
			t.Fatalf("write %d header: got %q %q, want %q %q", i, title, template, want[0], want[1])
		}
	}
}

func (f *feishuFake) replyTargets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.replies...)
}

func (f *feishuFake) createsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

func (f *feishuFake) reactions() [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]string(nil), f.reacts...)
}

// daemonFake serves the minimum Daemon contract surface: discovery, task
// detail, scan, task actions and an SSE event stream fed by the test,
// recording mutations. detail access is mutex-synchronized with test writes.
type daemonFake struct {
	mu        sync.Mutex
	scans     []string
	actions   []string // "taskID/action"
	approvals int
	detail    func(w http.ResponseWriter, r *http.Request)
	sse       chan string
	srv       *httptest.Server
}

func newDaemonFake(t *testing.T) *daemonFake {
	t.Helper()
	d := &daemonFake{sse: make(chan string, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/node/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"node_id":"node1","healthy":true,"repos":["octo/demo"]}`)
	})
	mux.HandleFunc("/api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"tasks":[],"stream_cursor":"0"}`)
	})
	mux.HandleFunc("/api/v1/tasks/t1/", func(w http.ResponseWriter, r *http.Request) {
		// Mutations: /reply, /steer, /actions/{action} — recorded, accepted.
		d.mu.Lock()
		d.actions = append(d.actions, strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/t1/"))
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	})
	mux.HandleFunc("/api/v1/tasks/t1", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		detail := d.detail
		d.mu.Unlock()
		if detail != nil {
			detail(w, r)
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/api/v1/events/stream", d.handleStream)
	mux.HandleFunc("/api/v1/discovery/scan", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.scans = append(d.scans, r.Header.Get("Idempotency-Key"))
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	})
	mux.HandleFunc("/api/v1/tasks/t1/actions/", func(w http.ResponseWriter, r *http.Request) {
		action := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/t1/actions/")
		d.mu.Lock()
		defer d.mu.Unlock()
		d.actions = append(d.actions, action)
		if action == "approve_merge" {
			d.approvals++
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{}")
	})
	d.srv = httptest.NewServer(mux)
	t.Cleanup(d.srv.Close)
	return d
}

func (d *daemonFake) scanKeys() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.scans...)
}

func (d *daemonFake) approvalCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.approvals
}

// setDetail installs (or clears, with nil) the task detail handler under the
// fake's mutex so concurrent stream-driven reads see a consistent value.
func (d *daemonFake) setDetail(fn func(w http.ResponseWriter, r *http.Request)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.detail = fn
}

// handleStream serves the SSE subscription: the test pushes frames into the
// channel; the handler forwards them until the request context ends.
func (d *daemonFake) handleStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	fmt.Fprint(w, "retry: 50\n\n")
	flusher.Flush()
	for {
		select {
		case frame := <-d.sse:
			if _, err := fmt.Fprint(w, frame); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// sendTaskUpdated queues one task.updated SSE frame; it fails the test when the
// running node does not consume it in time.
func (d *daemonFake) sendTaskUpdated(t *testing.T, id string, task any) {
	t.Helper()
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatalf("marshal task: %v", err)
	}
	frame := fmt.Sprintf("id: %s\nevent: task.updated\ndata: %s\n\n", id, data)
	select {
	case d.sse <- frame:
	case <-time.After(5 * time.Second):
		t.Fatalf("sse frame not consumed: %s", id)
	}
}

// scriptAgent is the fake intake.Agent. It decides supplement ONLY before
// an explicit requester confirmation appears in the turns; the
// confirmation turn then anchors the complete decision.
type scriptAgent struct {
	mu          sync.Mutex
	supplements int
	completes   int
}

func (s *scriptAgent) supplementCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.supplements
}

func (s *scriptAgent) Intake(ctx context.Context, req intake.Request) (intake.Result, error) {
	decision := ""
	for _, turn := range req.Turns {
		if turn.SenderOpenID == testRequester && !turn.Handled &&
			(strings.TrimSpace(turn.Text) == "确认建单" || strings.HasPrefix(turn.Text, "请新建 Issue：")) {
			decision = turn.MessageID
		}
	}
	if decision == "" {
		s.mu.Lock()
		s.supplements++
		s.mu.Unlock()
		return intake.Result{
			Intent:           intake.IntentSupplement,
			Reply:            "请核对本次需求。",
			ScopeRestatement: "为当前页面加一个导出按钮。",
		}, nil
	}
	s.mu.Lock()
	s.completes++
	s.mu.Unlock()
	return intake.Result{
		Intent:               intake.IntentComplete,
		Reply:                "已整理为 Issue 草稿。",
		DecisionMessageID:    decision,
		DecisionSenderOpenID: testRequester,
		Draft: &intake.Draft{
			Title: "测试需求", Goal: "提供导出入口", ProblemEvidence: "现有页面没有导出入口",
			NonGoals: "不改导出文件格式", AcceptanceCriteria: "点击导出按钮可以下载文件",
			ArchitectureImpact: "沿用已有导出服务",
		},
	}, nil
}

func (s *scriptAgent) Dedupe(ctx context.Context, req intake.DedupeRequest) (intake.DedupeResult, error) {
	return intake.DedupeResult{DuplicateIssue: 0}, nil
}

// fakeGH is the fake intake.GitHub: no duplicates, deterministic new issue.
// The embedded attachment capability is unused by these flows; the stubs
// exist only to satisfy the interface.
type fakeGH struct{}

func (fakeGH) ListOpenIssues(ctx context.Context, ghConfigDir, repo string) ([]intake.IssueRef, error) {
	return nil, nil
}

func (fakeGH) RepositoryID(ctx context.Context, ghConfigDir, repo string) (int64, error) {
	return 1, nil
}

func (fakeGH) UploadAttachment(ctx context.Context, ghConfigDir string, repositoryID int64, name, contentType, localPath string) (string, error) {
	return "", errors.New("attachment upload not expected in app tests")
}

func (fakeGH) GetIssue(ctx context.Context, ghConfigDir, repo string, number int) (intake.IssueRef, error) {
	return intake.IssueRef{Number: number, Title: "x", URL: fmt.Sprintf("https://github.com/%s/issues/%d", repo, number)}, nil
}

func (fakeGH) CreateIssue(ctx context.Context, ghConfigDir, repo string, in intake.CreateIssueRequest) (intake.IssueRef, error) {
	for _, section := range []string{"## Problem & Evidence", "## Goal", "## Non-goals", "## Architecture & Technical Constraints",
		"## Acceptance Criteria\n\n- [ ] 点击导出按钮可以下载文件", "## Dependencies\n\n- None"} {
		if !strings.Contains(in.Body, section) {
			return intake.IssueRef{}, fmt.Errorf("product contract is missing %q", section)
		}
	}
	return intake.IssueRef{Number: 7, Title: in.Title, URL: "https://github.com/" + repo + "/issues/7"}, nil
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

const (
	testBotName    = "main-bot"
	testChatID     = "oc_chat"
	testRepo       = "octo/demo"
	testRequester  = "ou_requester"
	testApprover   = "ou_approver"
	testNodeID     = "node1"
	testTaskID     = "t1"
	feishuTokenURL = "/open-apis/auth/v3/tenant_access_token/internal"
)

func testConfig(t *testing.T, feishuURL, daemonURL string) config.Config {
	t.Helper()
	t.Setenv("TEST_FEISHU_SECRET", "s")
	t.Setenv("TEST_DAEMON_TOKEN", "t")
	raw := `{
      "database": "` + t.TempDir() + `/bridge.sqlite",
      "bots": {"` + testBotName + `": {"app_id": "cli_test", "app_secret_env": "TEST_FEISHU_SECRET",
               "open_id": "ou_bot", "domain": "` + feishuURL + `"}},
      "daemons": [{"node_id": "` + testNodeID + `", "base_url": "` + daemonURL + `", "token_env": "TEST_DAEMON_TOKEN"}],
      "routes": [{"bot": "` + testBotName + `", "chat_id": "` + testChatID + `", "repo": "` + testRepo + `",
                  "allow_intake": true, "merge_approvers": ["` + testApprover + `"]}]
    }`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg, err = cfg.ResolveSecrets()
	if err != nil {
		t.Fatalf("resolve secrets: %v", err)
	}
	return cfg
}

type harness struct {
	app    *App
	db     *store.Store
	feishu *feishuFake
	daemon *daemonFake
	intake *intake.Service
	agent  *scriptAgent
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fe := newFeishuFake(t)
	da := newDaemonFake(t)
	cfg := testConfig(t, fe.srv.URL, da.srv.URL)
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	bots := map[string]*feishu.Client{
		testBotName: feishu.New(feishu.Options{
			AppID: "cli_test", AppSecret: "s", Domain: fe.srv.URL, OpenID: "ou_bot",
		}),
	}
	daemonClient := daemonclient.New(testNodeID, da.srv.URL, "t", nil)
	routing := map[string]*daemonclient.Client{testRepo: daemonClient}

	agent := &scriptAgent{}
	svc := intake.New(intake.Options{
		Store:         db,
		Routes:        cfg.Routes,
		AttachmentDir: t.TempDir(),
		Debounce:      20 * time.Millisecond,
		Agent:         agent,
		GitHub:        fakeGH{},
		DefaultBranch: fixtureDefaultBranch,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, fmt.Errorf("no downloads expected in offline test")
		},
	})
	bridgeSvc := &bridge.Service{Config: &cfg, Store: db, Owners: routing, Logger: testLogger()}
	a := &App{
		Config:  &cfg,
		Store:   db,
		Bridge:  bridgeSvc,
		topics:  legacyTopics{svc},
		Bots:    bots,
		Nodes:   map[string]*daemonclient.Client{testNodeID: daemonClient},
		Routing: routing,
		Logger:  testLogger(),
	}
	return &harness{app: a, db: db, feishu: fe, daemon: da, intake: svc, agent: agent}
}

func (h *harness) admit(t *testing.T, ctx context.Context, msg feishu.Message) {
	t.Helper()
	bot := h.app.Config.Bots[testBotName]
	if err := h.app.onMessage(testBotName, bot)(ctx, msg); err != nil {
		t.Fatalf("admit %s: %v", msg.MessageID, err)
	}
}

func (h *harness) pollInbound(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := h.app.pollInbound(ctx); err != nil {
		t.Fatalf("pollInbound: %v", err)
	}
}

func (h *harness) pollOutbox(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := h.app.pollOutbox(ctx); err != nil {
		t.Fatalf("pollOutbox: %v", err)
	}
}

func (h *harness) pendingInbound(t *testing.T, ctx context.Context) map[string]bool {
	t.Helper()
	items, err := h.db.PendingInbound(ctx, 100)
	if err != nil {
		t.Fatalf("pending inbound: %v", err)
	}
	out := map[string]bool{}
	for _, it := range items {
		var msg feishu.Message
		_ = json.Unmarshal(it.Payload, &msg)
		out[msg.MessageID] = true
	}
	return out
}

func (h *harness) pendingOutboxKeys(t *testing.T, ctx context.Context) map[string]bool {
	t.Helper()
	items, err := h.db.PendingOutbox(ctx, 100)
	if err != nil {
		t.Fatalf("pending outbox: %v", err)
	}
	out := map[string]bool{}
	for _, it := range items {
		out[it.Key] = true
	}
	return out
}

func baseMessage(eventID, messageID, sender string, at time.Time) feishu.Message {
	return feishu.Message{
		EventID:      eventID,
		MessageID:    messageID,
		SenderOpenID: sender,
		SenderType:   "user",
		ChatID:       testChatID,
		CreatedAt:    at,
	}
}

// ---------------------------------------------------------------------------
// Golden path: admission -> intake -> promotion -> receipt/scan -> approval.
// ---------------------------------------------------------------------------

// waitFor polls cond until it holds or the bounded deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestIntakeReceiptReactsOnceToEachAddressedMessage(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	first := baseMessage("receipt1", "om_receipt1", testRequester, time.Now())
	first.MentionedBot, first.Text = true, "请帮我看一下登录页"
	follow := baseMessage("receipt2", "om_receipt2", testApprover, time.Now())
	follow.RootID, follow.Text = first.MessageID, "另一个人的补充"
	chatter := baseMessage("receipt3", "om_receipt3", testRequester, time.Now())
	chatter.Text = "群里普通聊天"

	for _, msg := range []feishu.Message{first, first, follow, chatter} {
		h.admit(t, ctx, msg)
	}
	h.pollInbound(t, ctx)
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	got := h.feishu.reactions()
	if len(got) != 2 || got[0] != [2]string{first.MessageID, "OK"} || got[1] != [2]string{follow.MessageID, "OK"} {
		t.Fatalf("acknowledgements = %v", got)
	}
	targets := h.feishu.replyTargets()
	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	var opening struct {
		Text string `json:"text"`
	}
	if len(targets) != 1 || targets[0] != first.MessageID || len(h.feishu.textReplies) != 1 ||
		json.Unmarshal([]byte(h.feishu.textReplies[0]), &opening) != nil ||
		opening.Text != "收到！欢迎用文字、截图或文件补充需求。补充完毕后，需求提出人可以告诉我创建 Issue。" {
		t.Fatalf("opening acknowledgement delivery = %v, text=%q", targets, opening.Text)
	}
}

func TestGoldenJourneyIntakeToApproval(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	now := time.Now()

	// The real intake pipeline runs for the whole journey (fake agent +
	// fake GitHub); every wait below is bounded.
	runCtx, cancelIntake := context.WithCancel(ctx)
	defer cancelIntake()
	intakeDone := make(chan struct{})
	go func() {
		defer close(intakeDone)
		_ = h.intake.Run(runCtx)
	}()

	// 1. Requester opens a topic with an explicit @Bot message. A duplicate
	// admission of the same event collapses.
	msg1 := baseMessage("ev1", "om_msg1", testRequester, now)
	msg1.MentionedBot = true
	msg1.Text = "帮我提个需求：加一个导出按钮"
	h.admit(t, ctx, msg1)
	h.admit(t, ctx, msg1)
	if left := h.pendingInbound(t, ctx); len(left) != 1 || !left["om_msg1"] {
		t.Fatalf("duplicate admission produced pending rows %v", left)
	}
	h.pollInbound(t, ctx)

	// 2. Before explicit confirmation the fake agent may only decide
	// supplement: one pre-confirmation bot reply is allowed, but no Issue
	// binding may exist yet.
	waitFor(t, "pre-confirmation supplement decision", func() bool {
		return h.agent.supplementCount() >= 1
	})
	if _, err := h.db.BindingByIssue(ctx, testRepo+"#7"); err == nil {
		t.Fatal("issue binding committed before explicit requester confirmation")
	}
	// Deliver the pre-confirmation bot reply (notice) now; step 5 still
	// asserts every reply stays on the original message.
	waitFor(t, "pre-confirmation notice outbox row", func() bool {
		for key := range h.pendingOutboxKeys(t, ctx) {
			if strings.HasSuffix(key, ":scope:om_msg1") {
				return true
			}
		}
		return false
	})
	h.pollOutbox(t, ctx)
	// Feishu sends timestamps with millisecond precision.
	time.Sleep(2 * time.Millisecond)

	// 3. Separate explicit requester confirmation in the SAME thread.
	confirm := baseMessage("ev2", "om_msg2", testRequester, time.Now())
	confirm.RootID = "om_msg1"
	confirm.Text = "确认建单"
	h.admit(t, ctx, confirm)
	h.pollInbound(t, ctx)

	// 4. The pipeline promotes: issue #7 created, binding committed on the
	// ORIGINAL root message.
	var binding *store.Binding
	waitFor(t, "promotion binding", func() bool {
		b, err := h.db.BindingByIssue(ctx, testRepo+"#7")
		if err == nil && b != nil && b.RootMessageID == "om_msg1" {
			binding = b
			return true
		}
		return false
	})
	if binding.RequesterOpenID != testRequester || binding.Bot != testBotName || binding.ChatID != testChatID {
		t.Fatalf("binding scope mismatch: %+v", binding)
	}

	// 5. Delivering the outbox sends the receipt as an in-thread reply on
	// the ORIGINAL message (the extra pre-confirmation bot reply is
	// allowed) and hands the durable scan to the daemon.
	h.pollOutbox(t, ctx)
	for i, target := range h.feishu.replyTargets() {
		if target != "om_msg1" {
			t.Fatalf("reply %d targeted %s, want the original om_msg1", i, target)
		}
	}
	scans := h.daemon.scanKeys()
	if len(scans) != 1 || scans[0] != "scan:"+testRepo+"#7" {
		t.Fatalf("daemon scans = %v, want [scan:octo/demo#7]", scans)
	}
	if left := h.pendingOutboxKeys(t, ctx); len(left) != 0 {
		t.Fatalf("outbox not drained: %v", left)
	}

	// 6. Start the actual bridge node consumer against the fake daemon's
	// SSE stream (controllable event channel). The task detail carries an
	// open ready_to_merge attention OLDER than the approver's messages.
	attentionAt := now.Add(-1 * time.Hour)
	readyTask := daemonclient.Task{
		ID: testTaskID, IssueKey: testRepo + "#7", Repo: testRepo,
		Title: "测试需求", State: "ready_to_merge",
		IssueNumber: 7, Revision: 1,
		CreatedAt: attentionAt, UpdatedAt: attentionAt,
	}
	h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"issue_key":%q,"repo":%q,"state":"ready_to_merge",`+
			`"issue_number":7,"revision":1,`+
			`"attention":{"id":5,"task_id":%q,"kind":"ready_to_merge","revision":1,"status":"open",`+
			`"created_at":%q}}`,
			testTaskID, testRepo+"#7", testRepo, testTaskID, attentionAt.Format(time.RFC3339))
	})
	nodeCtx, cancelNode := context.WithCancel(ctx)
	defer cancelNode()
	nodeDone := make(chan error, 1)
	go func() { nodeDone <- h.app.Bridge.RunNode(nodeCtx, h.app.Nodes[testNodeID]) }()

	// A valid task.updated ready event: the event path itself links the
	// task to the binding (no manual UpdateBindingTask shortcut).
	h.daemon.sendTaskUpdated(t, "1", readyTask)
	waitFor(t, "binding task link via SSE event", func() bool {
		b, err := h.db.BindingByIssue(ctx, testRepo+"#7")
		return err == nil && b != nil && b.TaskID == testTaskID && b.DaemonNodeID == testNodeID
	})
	waitFor(t, "ready_to_merge prompt outbox row", func() bool {
		for key := range h.pendingOutboxKeys(t, ctx) {
			if strings.Contains(key, "ready_to_merge") {
				return true
			}
		}
		return false
	})
	h.pollOutbox(t, ctx)

	// 7. An authorized explicit approval command from the approver, carrying a
	// fresh CreatedAt, reaches the daemon as approve_merge with the open
	// attention id/revision.
	approve := baseMessage("ev3", "om_appr", testApprover, now)
	approve.RootID = "om_msg1"
	approve.Text = "/approve"
	h.admit(t, ctx, approve)
	h.pollInbound(t, ctx)
	waitFor(t, "approve_merge daemon action", func() bool {
		return h.daemon.approvalCount() == 1
	})

	// 8. A stale copy of an approval (CreatedAt OLDER than the attention)
	// never approves. Neither does a rich message carrying caption "/approve"
	// plus a file attachment.
	stale := baseMessage("ev4", "om_stale", testApprover, now.Add(-2*time.Hour))
	stale.RootID = "om_msg1"
	stale.Text = "/approve"
	h.admit(t, ctx, stale)
	rich := baseMessage("ev5", "om_rich", testApprover, now)
	rich.RootID = "om_msg1"
	rich.Text = "/approve"
	rich.Resources = []feishu.Resource{{Key: "f1", Kind: "file", Name: "报告.pdf"}}
	h.admit(t, ctx, rich)
	h.pollInbound(t, ctx)
	waitFor(t, "stale/rich messages consumed", func() bool {
		left := h.pendingInbound(t, ctx)
		return !left["om_stale"] && !left["om_rich"]
	})
	if n := h.daemon.approvalCount(); n != 1 {
		t.Fatalf("stale or rich approval mutated the daemon (%d calls)", n)
	}

	// 9. The merged task.updated delivers the merged confirmation as an
	// in-thread reply on the ORIGINAL om_msg1 and never opens a new group
	// root. Any stale or rich reply hints left over from step 8 are drained
	// BEFORE the merged event so the merged evidence is unambiguous.
	for {
		left := h.pendingOutboxKeys(t, ctx)
		if len(left) == 0 {
			break
		}
		h.pollOutbox(t, ctx)
	}
	repliesBeforeMerged := len(h.feishu.replyTargets())

	merged := readyTask
	merged.State = "merged"
	merged.Revision = 2
	merged.PRURL = "https://github.com/octo/demo/pull/42"
	h.daemon.sendTaskUpdated(t, "2", merged)

	// The binding's notified state and the exact pending outbox key are the
	// merged evidence; a generic phrase or pending hint is never enough.
	waitFor(t, "binding LastNotifiedState=merged", func() bool {
		b, err := h.db.BindingByIssue(ctx, testRepo+"#7")
		return err == nil && b != nil && b.LastNotifiedState == "merged"
	})
	var mergedItem store.Outbox
	waitFor(t, "exact merged outbox key", func() bool {
		items, err := h.db.PendingOutbox(ctx, 100)
		if err != nil {
			return false
		}
		for _, it := range items {
			if it.Key == "notify:"+testRepo+"#7:merged" && it.RootMessageID == "om_msg1" {
				mergedItem = it
				return true
			}
		}
		return false
	})
	var mergedPayload store.OutboundPayload
	if err := json.Unmarshal(mergedItem.Payload, &mergedPayload); err != nil {
		t.Fatalf("decode merged payload: %v", err)
	}
	if !strings.Contains(mergedPayload.Text, "已合并交付") {
		t.Fatalf("merged text %q lacks 已合并交付", mergedPayload.Text)
	}
	if mergedPayload.ReplyTo != "" {
		t.Fatalf("merged payload ReplyTo = %q, want empty (route uses RootMessageID)", mergedPayload.ReplyTo)
	}
	if !strings.Contains(mergedPayload.Text, merged.PRURL) {
		t.Fatalf("merged text %q lacks PR link %s", mergedPayload.Text, merged.PRURL)
	}

	// Drain exactly once; exactly one new reply lands on the original root.
	h.pollOutbox(t, ctx)
	targets := h.feishu.replyTargets()
	if len(targets) != repliesBeforeMerged+1 {
		t.Fatalf("replies after merged = %d, want %d", len(targets), repliesBeforeMerged+1)
	}
	if last := targets[len(targets)-1]; last != "om_msg1" {
		t.Fatalf("merged reply targeted %s, want om_msg1", last)
	}
	if n := h.feishu.createsCount(); n != 0 {
		t.Fatalf("new group-root sends happened (%d)", n)
	}

	// 10. Shutdown: workers stop on context cancellation.
	cancelNode()
	select {
	case <-nodeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("RunNode did not stop after cancel")
	}
	cancelIntake()
	select {
	case <-intakeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("intake Run did not stop after cancel")
	}
}

// ---------------------------------------------------------------------------
// Per-topic ordering under the root/thread alias race.
// ---------------------------------------------------------------------------

func TestInboundAliasRaceBlocksBothKeys(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// A promoting intake: every Submit returns ErrPromotionPending, i.e. a
	// deterministic handling failure for topic messages.
	if _, err := h.db.CreateIntake(ctx, store.Intake{
		ID: "in_promoting", Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: "om_root1", ThreadID: "", RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatalf("seed intake: %v", err)
	}
	// Move the seeded intake into promoting: Submit answers
	// ErrPromotionPending, a deterministic handling failure for this topic.
	if err := h.db.TransitionIntake(ctx, "in_promoting", store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatalf("promote seed: %v", err)
	}

	now := time.Now()
	a := baseMessage("ea", "om_a", testRequester, now)
	a.RootID = "om_root1"
	a.ThreadID = "om_thread1"
	a.MentionedBot = true
	b := baseMessage("eb", "om_b", testRequester, now)
	b.ThreadID = "om_thread1" // thread alias only
	b.MentionedBot = true
	c := baseMessage("ec", "om_c", testRequester, now) // unrelated topic
	c.RootID = "om_other"
	c.MentionedBot = true

	for _, m := range []feishu.Message{a, b, c} {
		h.admit(t, ctx, m)
	}
	h.pollInbound(t, ctx)

	pending := h.pendingInbound(t, ctx)
	if !pending["om_a"] || !pending["om_b"] {
		t.Fatalf("topic messages must stay pending (a=%v b=%v)", pending["om_a"], pending["om_b"])
	}
	if pending["om_c"] {
		t.Fatal("unrelated topic message must have progressed")
	}

	// The thread-only alias of the SAME topic stays blocked even though its
	// own root key was never seen: both scoped aliases are blocked together.
	if _, err := h.db.AdmitInbound(ctx, store.Inbound{
		Bot: testBotName, EventID: "eb2", MessageID: "om_b", Payload: mustJSONMsg(t, b),
	}); err != nil {
		t.Fatalf("readmit: %v", err)
	}
	h.pollInbound(t, ctx)
	if !h.pendingInbound(t, ctx)["om_b"] {
		t.Fatal("thread alias of blocked topic must keep waiting")
	}
}

func mustJSONMsg(t *testing.T, msg feishu.Message) []byte {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	return raw
}

// ---------------------------------------------------------------------------
// Outbox: reaction-only rows, route guard, missing-root rejection.
// ---------------------------------------------------------------------------

func TestOutboxReactionScanAndGuards(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// Reaction-only row: React on the exact reply target, never the
	// empty-text send API; completion only after transport success.
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "react:test", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"reaction":"OK","reply_to":"om_msg1"}`),
	}); err != nil {
		t.Fatalf("enqueue reaction: %v", err)
	}
	// Normal text reply.
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "text:test", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"text":"hello","reply_to":"om_msg1"}`),
	}); err != nil {
		t.Fatalf("enqueue text: %v", err)
	}
	// Reply without any known root stays pending forever (never sent).
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "rootless:test", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"text":"no root"}`),
	}); err != nil {
		t.Fatalf("enqueue rootless: %v", err)
	}
	// Row from an old bot/chat configuration must not be delivered.
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "ghost:test", Bot: "ghost-bot", ChatID: "oc_gone",
		Payload: []byte(`{"text":"stale route"}`),
	}); err != nil {
		t.Fatalf("enqueue ghost: %v", err)
	}

	h.pollOutbox(t, ctx)

	reacts := h.feishu.reactions()
	if len(reacts) != 1 || reacts[0][0] != "om_msg1" || reacts[0][1] != "OK" {
		t.Fatalf("reactions = %v, want [om_msg1 OK]", reacts)
	}
	replies := h.feishu.replyTargets()
	if len(replies) != 1 || replies[0] != "om_msg1" {
		t.Fatalf("text replies = %v, want [om_msg1]", replies)
	}
	if h.feishu.creates != 0 {
		t.Fatalf("empty-text group sends happened (%d)", h.feishu.creates)
	}
	left := h.pendingOutboxKeys(t, ctx)
	if len(left) != 2 || !left["rootless:test"] || !left["ghost:test"] {
		t.Fatalf("guarded rows must stay pending, got %v", left)
	}

	// Scan delivery targets the owning daemon node by repo routing.
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "scan:test", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"scan_repo":"octo/demo"}`),
	}); err != nil {
		t.Fatalf("enqueue scan: %v", err)
	}
	h.pollOutbox(t, ctx)
	if scans := h.daemon.scanKeys(); len(scans) != 1 || scans[0] != "scan:test" {
		t.Fatalf("daemon scans = %v, want [scan:test]", scans)
	}
}

// ---------------------------------------------------------------------------
// Repair CLI helpers.
// ---------------------------------------------------------------------------

func TestResolvePromotionFlagValidation(t *testing.T) {
	// Flag mistakes must fail BEFORE the store is opened; the database path
	// is deliberately unusable to prove no store access happens.
	cfg := config.Config{Database: "definitely/not/opened.sqlite"}
	if err := ResolvePromotion(cfg, "", "o/r#1", false); err == nil {
		t.Fatal("missing id must error")
	}
	if err := ResolvePromotion(cfg, "id", "", false); err == nil {
		t.Fatal("neither issue nor reopen must error")
	}
	if err := ResolvePromotion(cfg, "id", "o/r#1", true); err == nil {
		t.Fatal("both issue and reopen must error")
	}
}

func TestIssueRepoOfCanonicalRules(t *testing.T) {
	if repo, err := issueRepoOf("Octo/.github#5"); err != nil || repo != "Octo/.github" {
		t.Fatalf("meta repo = %q, %v; want Octo/.github", repo, err)
	}
	if repo, err := issueRepoOf(" o/r #12 "); err != nil || repo != "o/r" {
		t.Fatalf("trimmed = %q, %v", repo, err)
	}
	for _, bad := range []string{"o/r#0", "o/r#", "o/r#x", "o#1", "/r#1", "o/r/x#1"} {
		if _, err := issueRepoOf(bad); err == nil {
			t.Fatalf("issueRepoOf(%q) accepted", bad)
		}
	}
}

func TestRouteExactCasing(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	// Feishu Bot/Chat IDs are opaque: casing must distinguish. Only the
	// exact configured pair matches; any casing drift is a different id.
	if _, ok := cfg.Route(testBotName, testChatID); !ok {
		t.Fatal("exact bot+chat route lookup failed")
	}
	if _, ok := cfg.Route(strings.ToUpper(testBotName), testChatID); ok {
		t.Fatal("mismatched bot casing must not match")
	}
	if _, ok := cfg.Route(testBotName, strings.ToUpper(testChatID)); ok {
		t.Fatal("mismatched chat casing must not match")
	}
	if _, ok := cfg.Route("other-bot", testChatID); ok {
		t.Fatal("unknown bot must not match")
	}
}

func TestRunStartsWithLegacyFrontDeskReportDirs(t *testing.T) {
	daemon := newHotDaemonFake(t)
	legacy := testConfig(t, "http://feishu.test", daemon.srv.URL)
	legacy.FrontDeskReportDirs = []string{"  ./obsolete/../reports  ", ""}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		t.Fatalf("parse legacy config: %v", err)
	}
	cfg, err = cfg.ResolveSecrets()
	if err != nil {
		t.Fatal(err)
	}
	// Use the same offline startup seam as the hot-restart test. The
	// production Run path starts against a local daemon with no Feishu socket.
	cfg.Bots = nil
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, testLogger()) }()
	select {
	case <-daemon.ready:
	case err := <-done:
		t.Fatalf("bridge exited before connecting to daemon stream: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not connect to daemon stream")
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("bridge shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not stop after cancellation")
	}
}

func fixtureDefaultBranch(context.Context, string) (string, error) { return "main", nil }
