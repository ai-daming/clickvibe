package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// digestTestContent builds a representative digest content: rows carry the
// downstream count (always rendered, including zero) and both validated
// links when available.
func digestTestContent() DigestCardContent {
	return DigestCardContent{
		Heading: "待人工介入汇总 · 2 项 · 触发 10:00（Asia/Shanghai）",
		Items: []DigestItem{
			{Line: "octo/demo#242 · 等待输入 · 滞留 1小时30分 · 下游 2 个",
				IssueLink: "https://github.com/octo/demo/issues/242",
				PRLink:    "https://github.com/octo/demo/pull/311"},
			{Line: "octo/demo#239 · 待批准合并 · 滞留 2小时05分 · 下游 0 个",
				IssueLink: "https://github.com/octo/demo/issues/239"},
		},
		Notices: []string{"部分 daemon 节点不可见（node-b），下游阻塞计数可能不完整。"},
	}
}

func digestTestMentions() []string {
	return []string{"ou_0123456789abcdef0123456789abcdef", "ou_0123456789abcdef0123456789abcdef",
		"not-an-open-id", "ou_</at><script>alert(1)</at>"}
}

// digestElementTexts decodes the rendered card's markdown elements.
func digestElementTexts(t *testing.T, rendered string) []string {
	t.Helper()
	var card struct {
		Body struct {
			Elements []struct {
				Tag     string `json:"tag"`
				Content string `json:"content"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(rendered), &card); err != nil {
		t.Fatalf("rendered card is not valid JSON: %v\n%s", err, rendered)
	}
	var texts []string
	for _, el := range card.Body.Elements {
		if el.Tag == "markdown" {
			texts = append(texts, el.Content)
		}
	}
	return texts
}

// TestRenderDigestCard pins the Schema 2.0 envelope, trusted-mention markup,
// injection safety, both validated links, the closing task/topic direction
// and the orange header.
func TestRenderDigestCard(t *testing.T) {
	rendered, err := RenderDigestCard(digestTestContent(), digestTestMentions())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var skeleton struct {
		Schema string `json:"schema"`
		Header struct {
			Title    map[string]string `json:"title"`
			Template string            `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(rendered), &skeleton); err != nil {
		t.Fatalf("rendered payload invalid: %v", err)
	}
	if skeleton.Schema != "2.0" || skeleton.Header.Title["content"] != "待人工介入汇总" || skeleton.Header.Template != "orange" {
		t.Fatalf("card skeleton wrong: %s", rendered)
	}
	joined := strings.Join(digestElementTexts(t, rendered), "\n---\n")
	// Native mentions: exactly one per trusted open id; the invalid and
	// hostile strings never appear.
	if strings.Count(joined, `<at id=ou_0123456789abcdef0123456789abcdef></at>`) != 1 {
		t.Fatalf("trusted mention missing or duplicated: %s", joined)
	}
	for _, hostile := range []string{"not-an-open-id", "<script>alert(1)</at>", "at user_id"} {
		if strings.Contains(joined, hostile) {
			t.Fatalf("untrusted mention material leaked: %q in %s", hostile, joined)
		}
	}
	// Rows, heading, notice, both links, the zero downstream count and the
	// closing direction survive.
	for _, want := range []string{
		"octo/demo#242", "等待输入", "滞留 1小时30分", "下游 2 个",
		"[查看 Issue](https://github.com/octo/demo/issues/242)",
		"[查看 PR](https://github.com/octo/demo/pull/311)",
		"octo/demo#239", "待批准合并", "下游 0 个",
		"[查看 Issue](https://github.com/octo/demo/issues/239)",
		"待人工介入汇总 · 2 项", "部分 daemon 节点不可见", DigestFooter,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("rendered card lost %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "approve_merge") || strings.Contains(joined, "/resolve-unmerged") {
		t.Fatalf("digest carries a mutation hint:\n%s", joined)
	}
}

// TestRenderDigestCardLinkSafety pins that unvalidated URLs are never
// rendered and that raw AND HTML-entity-encoded at-markup in content are
// escaped.
func TestRenderDigestCardLinkSafety(t *testing.T) {
	content := DigestCardContent{
		Heading: "标题",
		Items: []DigestItem{
			{Line: "octo/demo#1 · 等待输入 · 滞留 5分钟 · 下游 0 个",
				IssueLink: "https://evil.example/steal?token=x",
				PRLink:    "https://evil.example/pull/1"},
			{Line: "octo/demo#2 · 等待输入 · 滞留 6分钟 · 下游 0 个",
				IssueLink: "https://github.com/octo/demo/issues/2",
				PRLink:    "https://github.com/octo/demo/pull/2"},
			{Line: "注入 <at user_id=\"ou_forged\"></at> 与 &lt;at user_id=\"ou_forged\"&gt; 与 <script>"},
		},
	}
	rendered, err := RenderDigestCard(content, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(rendered, "evil.example") {
		t.Fatal("unvalidated links must never be rendered")
	}
	joined := strings.Join(digestElementTexts(t, rendered), "\n")
	if !strings.Contains(joined, "[查看 Issue](https://github.com/octo/demo/issues/2)") ||
		!strings.Contains(joined, "[查看 PR](https://github.com/octo/demo/pull/2)") {
		t.Fatalf("validated links must render:\n%s", joined)
	}
	for _, hostile := range []string{`<at user_id=`, "&lt;at user_id=", "<script>"} {
		if strings.Contains(joined, hostile) {
			t.Fatalf("at-markup (raw or encoded) must be escaped: %q in %s", hostile, joined)
		}
	}
	if !strings.Contains(joined, "＜at user_id=") {
		t.Fatalf("at-markup must be visibly escaped (full-width bracket):\n%s", joined)
	}
}

// TestRenderDigestCardBudgetOverflow pins the wire budget: many rows are
// dropped whole with one explicit overflow element; heading, mentions,
// notices and the closing direction always survive; every admitted row keeps
// both of its links.
func TestRenderDigestCardBudgetOverflow(t *testing.T) {
	var items []DigestItem
	for i := 1; i <= 400; i++ {
		items = append(items, DigestItem{
			Line:      fmt.Sprintf("octo/demo#%d · 等待输入 · 滞留 %d小时03分 · 下游 1 个", i, i),
			IssueLink: fmt.Sprintf("https://github.com/octo/demo/issues/%d", i),
			PRLink:    fmt.Sprintf("https://github.com/octo/demo/pull/%d", i),
		})
	}
	content := DigestCardContent{
		Heading: "待人工介入汇总 · 400 项 · 触发 10:00（Asia/Shanghai）",
		Items:   items,
		Notices: []string{"任务明细核对不完整（1 个任务未能逐项核对），统计可能不完整"},
	}
	rendered, err := RenderDigestCard(content, []string{"ou_0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatalf("render with overflow: %v", err)
	}
	if !strings.Contains(rendered, "另有") || !strings.Contains(rendered, "项未展示") {
		t.Fatal("overflow must be explicit")
	}
	if strings.Contains(rendered, "octo/demo#400") {
		t.Fatal("dropped row must not render")
	}
	texts := digestElementTexts(t, rendered)
	joined := strings.Join(texts, "\n")
	for _, must := range []string{"待人工介入汇总", "<at id=", "未能逐项核对", DigestFooter, "octo/demo#1 "} {
		if !strings.Contains(joined, must) {
			t.Fatalf("heading/mentions/notices/footer/first row must survive overflow: %q", must)
		}
	}
	shown := 0
	for _, text := range texts {
		if strings.Contains(text, "· 等待输入 ·") {
			shown++
			if !strings.Contains(text, "[查看 Issue](https://github.com/octo/demo/issues/") ||
				!strings.Contains(text, "[查看 PR](https://github.com/octo/demo/pull/") {
				t.Fatalf("admitted row lost a link: %s", text)
			}
		}
	}
	if hidden := 400 - shown; hidden <= 0 {
		t.Fatalf("overflow expected: shown=%d", shown)
	}
	if !strings.Contains(joined, fmt.Sprintf("另有 %d 项未展示（共 400 项）。", 400-shown)) {
		t.Fatalf("exact overflow count missing:\n%s", joined)
	}
}

// TestDigestCardExchange pins the group-level create transport for the
// digest card: one gated POST per write, stable UUID, confirmed throttle,
// definite card refusal classified, ambiguous results never written twice.
// The text fallback reuses the existing SendAttentionText create path.
func TestDigestCardExchange(t *testing.T) {
	const (
		chatID   = "oc_digest_chat"
		token    = "t-digest"
		cardKey  = "digest:main-bot:oc_digest_chat:octo/demo:1781001660"
		textKey  = cardKey + "/text-fallback"
		success  = 0
		refused  = 1
		throttle = 2
		ambient  = 3
	)
	type createRecord struct{ uuid, msgType string }
	for _, tc := range []struct {
		name         string
		mode         int
		text         bool
		invalid      bool
		gateErr      bool
		reset        string
		wantPosts    int
		wantMsgType  string
		wantUUIDKey  string
		wantRefused  bool
		wantThrottle time.Duration
		wantErr      string
	}{
		{name: "card create", mode: success, wantPosts: 1, wantMsgType: "interactive", wantUUIDKey: cardKey},
		{name: "text create (existing SendAttentionText)", text: true, wantPosts: 1, wantMsgType: "text", wantUUIDKey: textKey},
		{name: "definite card refusal", mode: refused, wantPosts: 1, wantMsgType: "interactive",
			wantRefused: true, wantUUIDKey: cardKey},
		{name: "throttle retries once with the same uuid", mode: throttle, wantPosts: 2, wantMsgType: "interactive",
			wantThrottle: 7 * time.Second, reset: "7", wantUUIDKey: cardKey},
		{name: "ambiguous result never writes twice", mode: ambient, wantPosts: 1, wantMsgType: "interactive",
			wantErr: "not confirmed status=502", wantUUIDKey: cardKey},
		{name: "invalid card sends nothing", invalid: true, wantPosts: 0},
		{name: "gate failure sends nothing", gateErr: true, wantPosts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var posts []createRecord
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case tokenPath:
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
				case "/open-apis/im/v1/messages":
					if r.Method != http.MethodPost || r.URL.Query().Get("receive_id_type") != "chat_id" ||
						r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("invalid create request line or credential")
					}
					raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					if err != nil {
						t.Error(err)
						return
					}
					var body struct {
						ReceiveID string `json:"receive_id"`
						MsgType   string `json:"msg_type"`
						Content   string `json:"content"`
						UUID      string `json:"uuid"`
					}
					if json.Unmarshal(raw, &body) != nil || body.ReceiveID != chatID || body.UUID == "" {
						t.Errorf("invalid create body: %s", raw)
					}
					if strings.Contains(string(raw), "reply_in_thread") {
						t.Error("group digest create must never carry reply_in_thread")
					}
					mu.Lock()
					call := calls
					calls++
					posts = append(posts, createRecord{body.UUID, body.MsgType})
					mu.Unlock()
					respondJSON(w, http.StatusOK, `{"code":0,"data":{"message_id":"om_digest_root"}}`)
					_ = call
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			if tc.mode == refused || tc.mode == throttle || tc.mode == ambient {
				srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/open-apis/im/v1/messages" {
						raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
						var body struct {
							MsgType string `json:"msg_type"`
							UUID    string `json:"uuid"`
						}
						_ = json.Unmarshal(raw, &body)
						mu.Lock()
						call := calls
						calls++
						posts = append(posts, createRecord{body.UUID, body.MsgType})
						mu.Unlock()
						switch {
						case tc.mode == refused:
							respondJSON(w, http.StatusBadRequest, `{"code":230001,"msg":"private"}`)
						case tc.mode == throttle && call == 0:
							w.Header().Set("x-ogw-ratelimit-reset", tc.reset)
							respondJSON(w, http.StatusTooManyRequests, `{"code":99991400,"msg":"private"}`)
						case tc.mode == ambient:
							respondJSON(w, http.StatusBadGateway, `{"code":99991679,"msg":"private"}`)
						default:
							respondJSON(w, http.StatusOK, `{"code":0,"data":{"message_id":"om_digest_root"}}`)
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"code":0,"tenant_access_token":"t","expire":7200}`)
				})
			}
			client := New(Options{AppID: "cli_test", AppSecret: "s", Domain: srv.URL, HTTPClient: srv.Client()})
			gates := 0
			gate := func(context.Context) error {
				gates++
				if tc.gateErr {
					return errors.New("blocked before dispatch")
				}
				return nil
			}
			var sent SentMessage
			var err error
			switch {
			case tc.invalid:
				broken := digestTestContent()
				broken.Heading = ""
				sent, err = client.SendDigestCard(context.Background(), chatID, cardKey, broken, digestTestMentions(), gate)
			case tc.text:
				sent, err = client.SendAttentionText(context.Background(), chatID, textKey, "人工处理摘要\nhttps://github.com/octo/demo/issues/242", nil, gate)
			default:
				sent, err = client.SendDigestCard(context.Background(), chatID, cardKey, digestTestContent(), digestTestMentions(), gate)
			}
			var throttled *AttentionReplyThrottled
			switch {
			case tc.invalid:
				if !errors.Is(err, ErrDigestCardInvalid) {
					t.Fatalf("invalid heading: err=%v", err)
				}
			case tc.gateErr:
				if err == nil || gates != 1 {
					t.Fatalf("gate failure: err=%v gates=%d", err, gates)
				}
			case tc.wantThrottle > 0:
				if !errors.As(err, &throttled) || throttled.Delay != tc.wantThrottle {
					t.Fatalf("throttle: sent=%+v err=%v", sent, err)
				}
				sent, err = client.SendDigestCard(context.Background(), chatID, cardKey, digestTestContent(), digestTestMentions(), gate)
				if err != nil {
					t.Fatalf("retry after throttle: %v", err)
				}
			case tc.wantRefused:
				if !errors.Is(err, ErrAttentionCardRefused) || sent != (SentMessage{}) {
					t.Fatalf("refusal: sent=%+v err=%v", sent, err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || sent != (SentMessage{}) {
					t.Fatalf("ambiguous: sent=%+v err=%v", sent, err)
				}
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), srv.URL) {
					t.Fatalf("unredacted error: %q", err)
				}
			default:
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				if sent.MessageID != "om_digest_root" {
					t.Fatalf("receipt=%+v", sent)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if len(posts) != tc.wantPosts {
				t.Fatalf("posts=%d want=%d", len(posts), tc.wantPosts)
			}
			for _, post := range posts {
				if post.msgType != tc.wantMsgType {
					t.Fatalf("msg_type=%q want=%q", post.msgType, tc.wantMsgType)
				}
				if post.uuid != idempotencyUUID(tc.wantUUIDKey) {
					t.Fatalf("uuid %q is not the stable key hash", post.uuid)
				}
			}
			if !tc.invalid && !tc.gateErr && gates != len(posts) {
				t.Fatalf("gates=%d posts=%d: the gate must run exactly once per write", gates, len(posts))
			}
		})
	}
}

// TestDigestCardQAExport pins the opt-in QA export: when
// CLICKVIBE_DIGEST_EXPORT_DIR is set, a test writes the actual generated
// Schema 2.0 payload to that directory. Product code never exports anything.
func TestDigestCardQAExport(t *testing.T) {
	rendered, err := RenderDigestCard(digestTestContent(), digestTestMentions())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var card map[string]any
	if err := json.Unmarshal([]byte(rendered), &card); err != nil {
		t.Fatalf("rendered payload is not valid JSON: %v", err)
	}
	if card["schema"] != "2.0" {
		t.Fatalf("schema=%v want 2.0", card["schema"])
	}
	dir := os.Getenv("CLICKVIBE_DIGEST_EXPORT_DIR")
	if dir == "" {
		t.Log("CLICKVIBE_DIGEST_EXPORT_DIR not set; skipping file export")
		return
	}
	path := filepath.Join(dir, "attention-digest-card.schema2.json")
	if err := os.WriteFile(path, []byte(rendered), 0600); err != nil {
		t.Fatalf("export digest payload: %v", err)
	}
	t.Logf("exported QA payload to %s", path)
}
