package feishu

// Offline transport tests for the durable dashboard card (issue #243):
// local httptest servers stand in for Feishu; every assertion is on the
// recorded HTTP exchange. Covers render bounds and overflow, the gated
// one-shot create and PATCH, the replacement-authorizing missing/recalled
// classification (exact documented code at HTTP 400 only — never generic
// 404/403/429/5xx/malformed), the one-shot pin POST and the read-only GET
// used for quarantine reconciliation.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func dashboardTestContent() DashboardCardContent {
	return DashboardCardContent{
		Title: dashboardTitle,
		Items: []DashboardItem{
			{Line: "octo/demo#243 · 等待输入 · 核对原因：待确认合并结果 · 下游阻塞 2 个：octo/demo#240、octo/demo#241",
				IssueLink: "https://github.com/octo/demo/issues/243",
				PRLink:    "https://github.com/octo/demo/pull/320"},
			{Line: "octo/demo#239 · 待批准合并 · 下游阻塞 0 个",
				IssueLink: "https://github.com/octo/demo/issues/239"},
			{Line: "octo/demo#235 · 对账核查 · 下游阻塞 1 个：octo/demo#236"},
		},
		Notices: []string{"另有 1 位相关人员未逐一提及。"},
	}
}

// dashboardElementTexts decodes the rendered card's markdown elements.
func dashboardElementTexts(t *testing.T, rendered string) []string {
	t.Helper()
	var card struct {
		Schema string `json:"schema"`
		Header struct {
			Title    map[string]string `json:"title"`
			Template string            `json:"template"`
		} `json:"header"`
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
	if card.Schema != "2.0" {
		t.Fatalf("schema=%v want 2.0", card.Schema)
	}
	var texts []string
	for _, el := range card.Body.Elements {
		if el.Tag == "markdown" {
			texts = append(texts, el.Content)
		}
	}
	return texts
}

// TestRenderDashboardCard pins the actionable view: orange header, stable
// rows, both validated links, notices, the closing direction — and that no
// mention markup or command hints ever appear (the dashboard has no
// mentions/bindings and no mutation affordances).
func TestRenderDashboardCard(t *testing.T) {
	rendered, err := RenderDashboardCard(dashboardTestContent())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var skeleton struct {
		Header struct {
			Title    map[string]string `json:"title"`
			Template string            `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(rendered), &skeleton); err != nil {
		t.Fatalf("rendered payload invalid: %v", err)
	}
	if skeleton.Header.Title["content"] != dashboardTitle || skeleton.Header.Template != "orange" {
		t.Fatalf("card header wrong: %s", rendered)
	}
	joined := strings.Join(dashboardElementTexts(t, rendered), "\n---\n")
	for _, want := range []string{
		"octo/demo#243", "等待输入", "核对原因：待确认合并结果", "下游阻塞 2 个：octo/demo#240、octo/demo#241",
		"[查看 Issue](https://github.com/octo/demo/issues/243)",
		"[查看 PR](https://github.com/octo/demo/pull/320)",
		"octo/demo#239", "待批准合并", "下游阻塞 0 个",
		"octo/demo#235", "对账核查", "下游阻塞 1 个：octo/demo#236",
		"另有 1 位相关人员未逐一提及。", DigestFooter,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("rendered card lost %q:\n%s", want, joined)
		}
	}
	for _, banned := range []string{"<at ", "approve_merge", "/resolve-unmerged", "created_at", "updated_at"} {
		if strings.Contains(joined, banned) {
			t.Fatalf("dashboard must never render %q:\n%s", banned, joined)
		}
	}
}

// TestRenderDashboardCardGreenEmpty pins the green empty view: green
// header, the fixed empty line, no item rows and no overflow.
func TestRenderDashboardCardGreenEmpty(t *testing.T) {
	rendered, err := RenderDashboardCard(DashboardCardContent{Title: dashboardTitleEmpty})
	if err != nil {
		t.Fatalf("render empty: %v", err)
	}
	var skeleton struct {
		Header struct {
			Title    map[string]string `json:"title"`
			Template string            `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(rendered), &skeleton); err != nil {
		t.Fatalf("payload invalid: %v", err)
	}
	if skeleton.Header.Title["content"] != dashboardTitleEmpty || skeleton.Header.Template != "green" {
		t.Fatalf("green empty header wrong: %s", rendered)
	}
	joined := strings.Join(dashboardElementTexts(t, rendered), "\n")
	if !strings.Contains(joined, dashboardEmptyLine) {
		t.Fatalf("green empty body wrong:\n%s", joined)
	}
	if strings.Contains(joined, "未展示") {
		t.Fatalf("green empty must never overflow:\n%s", joined)
	}
	if strings.Contains(joined, DigestFooter) {
		t.Fatalf("the simple empty view carries no closing direction:\n%s", joined)
	}
	// The default title also picks the empty variant without an explicit one.
	implicit, err := RenderDashboardCard(DashboardCardContent{})
	if err != nil {
		t.Fatalf("render implicit empty: %v", err)
	}
	if !strings.Contains(implicit, dashboardTitleEmpty) {
		t.Fatalf("implicit empty title missing: %s", implicit)
	}
}

// TestRenderDashboardCardBounds pins overflow disclosure, unsafe-link
// dropping and at-markup escaping.
func TestRenderDashboardCardBounds(t *testing.T) {
	var items []DashboardItem
	for i := 1; i <= 400; i++ {
		items = append(items, DashboardItem{
			Line:      fmt.Sprintf("octo/demo#%d · 等待输入 · 下游阻塞 1 个：octo/demo#%d", i, i+1000),
			IssueLink: fmt.Sprintf("https://github.com/octo/demo/issues/%d", i),
		})
	}
	content := DashboardCardContent{
		Title:   dashboardTitle,
		Items:   items,
		Notices: []string{"trusted notice"},
	}
	rendered, err := RenderDashboardCard(content)
	if err != nil {
		t.Fatalf("render with overflow: %v", err)
	}
	if !strings.Contains(rendered, "项未展示") || !strings.Contains(rendered, "共 400 项") {
		t.Fatal("overflow must be explicit with the total")
	}
	if strings.Contains(rendered, "octo/demo#400 ") {
		t.Fatal("dropped row must not render")
	}
	// Admitted rows keep both links; unvalidated URLs never render.
	unsafe := DashboardCardContent{
		Title: dashboardTitle,
		Items: []DashboardItem{{
			Line:      "octo/demo#1 · 等待输入 · 下游阻塞 0 个 · 伪造 <at user_id=\"x\"></at> 尾巴",
			IssueLink: "https://evil.example.com/issues/1",
			PRLink:    "https://github.com/octo/demo/pull/9",
		}},
	}
	rendered, err = RenderDashboardCard(unsafe)
	if err != nil {
		t.Fatalf("render unsafe: %v", err)
	}
	joined := strings.Join(dashboardElementTexts(t, rendered), "\n")
	if strings.Contains(joined, "evil.example.com") || strings.Contains(joined, "javascript:") {
		t.Fatalf("unsafe destination leaked:\n%s", joined)
	}
	if strings.Contains(joined, "<at user_id=") {
		t.Fatalf("at markup must be escaped:\n%s", joined)
	}
	if !strings.Contains(joined, "[查看 PR](https://github.com/octo/demo/pull/9)") {
		t.Fatalf("validated PR link lost:\n%s", joined)
	}
	// An empty title is a local refusal, never a write.
	if _, err := RenderDashboardCard(DashboardCardContent{Title: "   "}); !errors.Is(err, ErrDashboardCardInvalid) {
		t.Fatalf("blank title: err=%v", err)
	}
}

// dashboardExchangeServer is one offline Feishu: token endpoint plus the
// create / patch / pins / read endpoints, each scripted per status+code and
// recording every request body.
type dashboardExchangeServer struct {
	t    *testing.T
	mu   sync.Mutex
	srv  *httptest.Server
	seen map[string][]string // path -> recorded raw bodies
	// rawPatch maps message id -> "status\x00rawBody" override.
	rawPatch map[string]string
	// create/patch/pins/read answer with the scripted status (0 = 200
	// success envelope) and code.
	createStatus, createCode        int
	patchStatus, patchCode          int
	pinsStatus, pinsCode            int
	readStatus, readCode            int
	readBody                        string
	authInvalidOnPatch              bool
	patchCalls, pinsCalls, readsGet int
}

func newDashboardExchangeServer(t *testing.T) *dashboardExchangeServer {
	t.Helper()
	s := &dashboardExchangeServer{t: t, seen: map[string][]string{}, rawPatch: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, `{"code":0,"tenant_access_token":"t-dashboard","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		s.record("/create", raw)
		if r.Method != http.MethodPost || r.URL.Query().Get("receive_id_type") != "chat_id" ||
			r.Header.Get("Authorization") != "Bearer t-dashboard" {
			t.Error("invalid create request line or credential")
		}
		if s.createStatus == 0 {
			respondJSON(w, http.StatusOK, `{"code":0,"data":{"message_id":"om_dash_card"}}`)
			return
		}
		respondJSON(w, s.createStatus, fmt.Sprintf(`{"code":%d,"msg":"private"}`, s.createCode))
	})
	mux.HandleFunc("/open-apis/im/v1/messages/om_dash_card", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		s.record("/patch", raw)
		if r.Method != http.MethodPatch {
			// The read-only reconciliation GET lands on the same path.
			s.recordGet()
			if s.readStatus == 0 && s.readBody != "" {
				respondJSON(w, http.StatusOK, s.readBody)
				return
			}
			if s.readStatus != 0 {
				respondJSON(w, s.readStatus, fmt.Sprintf(`{"code":%d,"msg":"private"}`, s.readCode))
				return
			}
			respondJSON(w, http.StatusOK, `{"code":0,"data":{"items":[]}}`)
			return
		}
		if raw, ok := func() (string, bool) {
			s.mu.Lock()
			defer s.mu.Unlock()
			v, ok := s.rawPatch["om_dash_card"]
			return v, ok
		}(); ok {
			parts := strings.SplitN(raw, "\x00", 2)
			code := 0
			fmt.Sscanf(parts[0], "%d", &code)
			w.WriteHeader(code)
			_, _ = io.WriteString(w, parts[1])
			return
		}
		if s.authInvalidOnPatch && s.patchStatus == 0 {
			respondJSON(w, http.StatusOK, `{"code":99991663,"msg":"private"}`)
			return
		}
		if s.patchStatus == 0 {
			respondJSON(w, http.StatusOK, `{"code":0,"msg":"success"}`)
			return
		}
		respondJSON(w, s.patchStatus, fmt.Sprintf(`{"code":%d,"msg":"private"}`, s.patchCode))
	})
	mux.HandleFunc("/open-apis/im/v1/pins", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		s.record("/pins", raw)
		if r.Method != http.MethodPost {
			t.Errorf("pins endpoint must only receive POST, got %s", r.Method)
		}
		if s.pinsStatus == 0 {
			respondJSON(w, http.StatusOK, `{"code":0,"data":{}}`)
			return
		}
		respondJSON(w, s.pinsStatus, fmt.Sprintf(`{"code":%d,"msg":"private"}`, s.pinsCode))
	})
	mux.HandleFunc("/open-apis/im/v1/pins/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("unpin endpoint must only receive DELETE, got %s", r.Method)
		}
		s.record("/unpin", []byte(strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/pins/")))
		if s.pinsStatus == 0 {
			respondJSON(w, http.StatusOK, `{"code":0,"data":{}}`)
			return
		}
		respondJSON(w, s.pinsStatus, fmt.Sprintf(`{"code":%d,"msg":"private"}`, s.pinsCode))
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *dashboardExchangeServer) record(path string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[path] = append(s.seen[path], string(body))
}

func (s *dashboardExchangeServer) recordGet() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readsGet++
}

func (s *dashboardExchangeServer) bodies(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen[path]...)
}

// scriptRawPatch makes the PATCH endpoint answer with a raw non-JSON body.
func (s *dashboardExchangeServer) scriptRawPatch(id string, status int, raw string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rawPatch[id] = fmt.Sprintf("%d\x00%s", status, raw)
}

func (s *dashboardExchangeServer) client() *Client {
	return New(Options{AppID: "cli_dash", AppSecret: "s", Domain: s.srv.URL, HTTPClient: s.srv.Client()})
}

// TestDashboardCardCreateExchange pins the create path: exactly one gated
// POST with the stable UUID, the receipt, definite refusals and ambiguous
// results classified, and gate failures sending nothing.
func TestDashboardCardCreateExchange(t *testing.T) {
	const chatID = "oc_dash_chat"
	content, err := RenderDashboardCard(dashboardTestContent())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, tc := range []struct {
		name        string
		status, cde int
		gateErr     bool
		wantPosts   int
		wantRefused bool
		wantErr     string
	}{
		{name: "create receipt", wantPosts: 1},
		{name: "definite refusal", status: http.StatusBadRequest, cde: 230001, wantPosts: 1, wantRefused: true},
		{name: "forbidden refusal", status: http.StatusForbidden, cde: 99991672, wantPosts: 1, wantRefused: true},
		{name: "ambiguous 5xx", status: http.StatusBadGateway, cde: 99991679, wantPosts: 1,
			wantErr: "create not confirmed status=502"},
		{name: "missing receipt", wantPosts: 1, wantErr: "missing card message id"},
		{name: "gate failure sends nothing", gateErr: true, wantPosts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDashboardExchangeServer(t)
			if tc.name == "missing receipt" {
				s.createStatus = 200 // 200 with no message_id in data
			} else {
				s.createStatus, s.createCode = tc.status, tc.cde
			}
			gates := 0
			gate := func(context.Context) error {
				gates++
				if tc.gateErr {
					return errors.New("blocked before dispatch")
				}
				return nil
			}
			sent, err := s.client().SendDashboardCard(context.Background(), chatID, "dashboard:main-bot:oc_dash_chat", content, gate)
			switch {
			case tc.gateErr:
				if err == nil || gates != 1 {
					t.Fatalf("gate failure: err=%v gates=%d", err, gates)
				}
			case tc.wantRefused:
				if !errors.Is(err, ErrIntakeCardRejected) || sent != (SentMessage{}) {
					t.Fatalf("refusal: sent=%+v err=%v", sent, err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || sent != (SentMessage{}) {
					t.Fatalf("ambiguous: sent=%+v err=%v", sent, err)
				}
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), s.srv.URL) {
					t.Fatalf("unredacted error: %q", err)
				}
			default:
				if err != nil || sent.MessageID != "om_dash_card" {
					t.Fatalf("create: sent=%+v err=%v", sent, err)
				}
			}
			posts := s.bodies("/create")
			if len(posts) != tc.wantPosts {
				t.Fatalf("posts=%d want=%d", len(posts), tc.wantPosts)
			}
			if tc.wantPosts == 1 {
				var body struct {
					ReceiveID string `json:"receive_id"`
					MsgType   string `json:"msg_type"`
					Content   string `json:"content"`
					UUID      string `json:"uuid"`
				}
				if json.Unmarshal([]byte(posts[0]), &body) != nil || body.ReceiveID != chatID ||
					body.MsgType != "interactive" || body.Content != content ||
					body.UUID != idempotencyUUID("dashboard:main-bot:oc_dash_chat") {
					t.Fatalf("create body wrong: %s", posts[0])
				}
				if gates != 1 {
					t.Fatalf("gates=%d: the gate must run exactly once per write", gates)
				}
			}
		})
	}
}

// TestDashboardPatchExchange pins the strict raw PATCH classification: the
// exact documented missing/recalled code at HTTP 400 authorizes a
// replacement; generic 404/403/429/5xx/malformed never do; definite
// refusals stay operable; success is exactly 200/code=0; the gate runs
// exactly once; and exactly one PATCH is ever sent per call.
func TestDashboardPatchExchange(t *testing.T) {
	content, err := RenderDashboardCard(dashboardTestContent())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, tc := range []struct {
		name        string
		status, cde int
		rawBody     string
		invalidBody bool
		gateErr     bool
		wantMissing bool
		wantExpired bool
		wantRefused bool
		wantErr     string
	}{
		{name: "success"},
		{name: "official recalled code authorizes replacement",
			status: http.StatusBadRequest, cde: 230011, wantMissing: true},
		{name: "official deleted code authorizes replacement",
			status: http.StatusBadRequest, cde: 230110, wantMissing: true},
		{name: "out-of-edit-window code is a distinct structured expiry",
			status: http.StatusBadRequest, cde: 230031, wantExpired: true},
		{name: "malformed envelope with the expiry code never expires",
			status: http.StatusBadRequest, rawBody: "<html>230031</html>", wantRefused: true},
		{name: "malformed envelope with a replacement code never replaces",
			status: http.StatusBadRequest, rawBody: "<html>230011</html>", wantRefused: true},
		{name: "wrong-typed message with a replacement code never replaces",
			status: http.StatusBadRequest, rawBody: `{"code":230110,"msg":{}}`, wantRefused: true},
		{name: "oversized body with a replacement code never replaces",
			status: http.StatusBadRequest, rawBody: `{"code":230110}` + strings.Repeat(" ", maxReactionAckBytes), wantRefused: true},
		{name: "replacement code at 403 is governed by the status refusal",
			status: http.StatusForbidden, cde: 230011, wantRefused: true},
		{name: "replacement code at 5xx stays ambiguous",
			status: http.StatusBadGateway, cde: 230011, wantErr: "patch not confirmed status=502"},
		{name: "generic 404 never authorizes replacement",
			status: http.StatusNotFound, cde: 230002, wantRefused: true},
		{name: "403 refusal", status: http.StatusForbidden, cde: 99991672, wantRefused: true},
		{name: "known refusal code at 200", status: http.StatusOK, cde: 230025, wantRefused: true},
		{name: "429 stays ambiguous", status: http.StatusTooManyRequests, cde: 99991400,
			wantErr: "patch not confirmed status=429"},
		{name: "5xx stays ambiguous", status: http.StatusBadGateway, cde: 99991679,
			wantErr: "patch not confirmed status=502"},
		{name: "unknown nonzero code stays ambiguous", status: http.StatusOK, cde: 230049,
			wantErr: "patch not confirmed status=200 code=230049"},
		{name: "malformed body stays ambiguous", status: http.StatusOK, invalidBody: true,
			wantErr: "patch not confirmed"},
		{name: "gate failure sends nothing", gateErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDashboardExchangeServer(t)
			if tc.rawBody != "" {
				s.scriptRawPatch("om_dash_card", tc.status, tc.rawBody)
			}
			switch {
			case tc.invalidBody:
				s.patchStatus, s.patchCode = http.StatusOK, 0
				// Malformed: non-JSON body at 200 — serve it through the
				// generic script by an impossible code shape.
				s.patchStatus = -1 // marker handled below
			default:
				s.patchStatus, s.patchCode = tc.status, tc.cde
			}
			srv := s.srv
			if tc.invalidBody {
				srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case tokenPath:
						respondJSON(w, http.StatusOK, `{"code":0,"tenant_access_token":"t-dashboard","expire":7200}`)
					case "/open-apis/im/v1/messages/om_dash_card":
						raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
						s.record("/patch", raw)
						respondJSON(w, http.StatusOK, `<html>gateway</html>`)
					default:
						t.Errorf("unexpected endpoint %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				})
			}
			gates := 0
			gate := func(context.Context) error {
				gates++
				if tc.gateErr {
					return errors.New("blocked before dispatch")
				}
				return nil
			}
			err := s.client().PatchDashboardCard(context.Background(), "om_dash_card", content, gate)
			patches := s.bodies("/patch")
			if tc.gateErr {
				if err == nil || gates != 1 || len(patches) != 0 {
					t.Fatalf("gate failure: err=%v gates=%d patches=%d", err, gates, len(patches))
				}
				return
			}
			if len(patches) != 1 {
				t.Fatalf("patches=%d want exactly one", len(patches))
			}
			var body struct {
				Content string `json:"content"`
			}
			if json.Unmarshal([]byte(patches[0]), &body) != nil || body.Content != content {
				t.Fatalf("patch body must carry the exact card content: %s", patches[0])
			}
			if gates != 1 {
				t.Fatalf("gates=%d: the gate must run exactly once per write", gates)
			}
			switch {
			case tc.wantMissing:
				if !errors.Is(err, ErrDashboardCardMissing) {
					t.Fatalf("replacement authorization: err=%v", err)
				}
				if errors.Is(err, ErrDashboardCardRefused) {
					t.Fatal("missing/recalled must be distinguishable from a plain refusal")
				}
			case tc.wantExpired:
				if !errors.Is(err, ErrDashboardCardExpired) {
					t.Fatalf("edit-window expiry: err=%v", err)
				}
				if errors.Is(err, ErrDashboardCardMissing) || errors.Is(err, ErrDashboardCardRefused) {
					t.Fatalf("expiry must be distinguishable: %v", err)
				}
			case tc.wantRefused:
				if !errors.Is(err, ErrDashboardCardRefused) || errors.Is(err, ErrDashboardCardMissing) {
					t.Fatalf("refusal: err=%v", err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ambiguous: err=%v", err)
				}
				if errors.Is(err, ErrDashboardCardMissing) || errors.Is(err, ErrDashboardCardRefused) {
					t.Fatalf("ambiguous outcome must not classify as missing or refused: %v", err)
				}
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), srv.URL) {
					t.Fatalf("unredacted error: %q", err)
				}
			default:
				if err != nil {
					t.Fatalf("success: err=%v", err)
				}
			}
		})
	}
}

// TestDashboardPinExchange pins the one-shot pin: exactly one POST to
// /open-apis/im/v1/pins with the message_id, success only on the strict
// acknowledgement, every failure bounded and terminal for the caller.
func TestDashboardPinExchange(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, cde  int
		messageID    string
		wantPosts    int
		wantRefused  bool
		wantErrPiece string
	}{
		{name: "pin acknowledged", messageID: "om_dash_card", wantPosts: 1},
		{name: "pin refused is terminal", status: http.StatusBadRequest, cde: 230001,
			messageID: "om_dash_card", wantPosts: 1, wantErrPiece: "rejected status=400"},
		{name: "structured 400 permission refusal is distinct", status: http.StatusBadRequest, cde: 230027,
			messageID: "om_dash_card", wantPosts: 1, wantRefused: true},
		{name: "structured 400 delivery permission refusal is distinct", status: http.StatusBadRequest, cde: 230046,
			messageID: "om_dash_card", wantPosts: 1, wantRefused: true},
		{name: "structured 403 missing scope refusal is distinct", status: http.StatusForbidden, cde: 99991672,
			messageID: "om_dash_card", wantPosts: 1, wantRefused: true},
		{name: "pin 5xx is uncertain, never a confirmed refusal", status: http.StatusInternalServerError, cde: 99991679,
			messageID: "om_dash_card", wantPosts: 1, wantErrPiece: "rejected status=500"},
		{name: "malformed acknowledgement fails", messageID: "om_dash_card", wantPosts: 1,
			wantErrPiece: "malformed"},
		{name: "invalid message id sends nothing", messageID: "javascript:", wantPosts: 0,
			wantErrPiece: "invalid message id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDashboardExchangeServer(t)
			if tc.name == "malformed acknowledgement fails" {
				s.pinsStatus = -1 // marker: 200 with a truncated/garbage body
				s.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case tokenPath:
						respondJSON(w, http.StatusOK, `{"code":0,"tenant_access_token":"t-dashboard","expire":7200}`)
					case "/open-apis/im/v1/pins":
						raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
						s.record("/pins", raw)
						respondJSON(w, http.StatusOK, `{"code":0,"data":{"trunc`)
					default:
						t.Errorf("unexpected endpoint %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				})
			} else {
				s.pinsStatus, s.pinsCode = tc.status, tc.cde
			}
			gates := 0
			gate := func(context.Context) error {
				gates++
				return nil
			}
			err := s.client().PinDashboardCard(context.Background(), tc.messageID, gate)
			pins := s.bodies("/pins")
			if len(pins) != tc.wantPosts {
				t.Fatalf("pin posts=%d want=%d", len(pins), tc.wantPosts)
			}
			if tc.wantPosts == 1 {
				var body struct {
					MessageID string `json:"message_id"`
				}
				if json.Unmarshal([]byte(pins[0]), &body) != nil || body.MessageID != tc.messageID {
					t.Fatalf("pin body must carry the message id: %s", pins[0])
				}
				if gates != 1 {
					t.Fatalf("gates=%d: the pin gate must run exactly once per write", gates)
				}
			} else if gates != 0 {
				t.Fatalf("gates=%d: nothing may be attempted for an invalid message id", gates)
			}
			if tc.wantRefused {
				if !errors.Is(err, ErrDashboardPinRefused) {
					t.Fatalf("confirmed pin refusal: err=%v", err)
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("unredacted pin error: %q", err)
				}
				return
			}
			if tc.wantErrPiece != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrPiece) {
					t.Fatalf("pin failure: err=%v", err)
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("unredacted pin error: %q", err)
				}
				if errors.Is(err, ErrDashboardPinRefused) {
					t.Fatalf("unconfirmed outcome must never classify as a confirmed refusal: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("pin success: err=%v", err)
			}
		})
	}
}

// TestDashboardUnpinExchange pins the strict one-shot unpin: exactly one
// DELETE to /open-apis/im/v1/pins/:message_id with the after-prep gate,
// only the strict HTTP 200 code=0 receipt confirms, every unconfirmed
// result is an error — and a structured permission refusal is
// distinguishable while 5xx/unknown/malformed never are.
func TestDashboardUnpinExchange(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status, cde  int
		messageID    string
		wantDeletes  int
		wantRefused  bool
		wantErrPiece string
	}{
		{name: "unpin acknowledged", messageID: "om_dash_card", wantDeletes: 1},
		{name: "structured 400 permission refusal is distinct", status: http.StatusBadRequest, cde: 230027,
			messageID: "om_dash_card", wantDeletes: 1, wantRefused: true},
		{name: "structured 400 delivery permission refusal is distinct", status: http.StatusBadRequest, cde: 230046,
			messageID: "om_dash_card", wantDeletes: 1, wantRefused: true},
		{name: "structured 403 missing scope refusal is distinct", status: http.StatusForbidden, cde: 99991672,
			messageID: "om_dash_card", wantDeletes: 1, wantRefused: true},
		{name: "generic 400 refusal is not a permission refusal", status: http.StatusBadRequest, cde: 230001,
			messageID: "om_dash_card", wantDeletes: 1, wantErrPiece: "rejected status=400"},
		{name: "5xx stays unconfirmed", status: http.StatusBadGateway, cde: 99991679,
			messageID: "om_dash_card", wantDeletes: 1, wantErrPiece: "rejected status=502"},
		{name: "malformed acknowledgement stays unconfirmed", messageID: "om_dash_card",
			wantDeletes: 1, wantErrPiece: "malformed"},
		{name: "invalid message id sends nothing", messageID: "javascript:", wantDeletes: 0,
			wantErrPiece: "invalid message id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDashboardExchangeServer(t)
			if tc.name == "malformed acknowledgement stays unconfirmed" {
				// Truncated body at 200: a well-formed envelope is required
				// for confirmation, so this must stay unconfirmed.
				s.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == tokenPath:
						respondJSON(w, http.StatusOK, `{"code":0,"tenant_access_token":"t-dashboard","expire":7200}`)
					case r.URL.Path == "/open-apis/im/v1/pins/om_dash_card" && r.Method == http.MethodDelete:
						s.record("/unpin", []byte("om_dash_card"))
						respondJSON(w, http.StatusOK, `{"code":0,"data":{"trunc`)
					default:
						t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				})
			} else {
				s.pinsStatus, s.pinsCode = tc.status, tc.cde
			}
			gates := 0
			gate := func(context.Context) error {
				gates++
				return nil
			}
			err := s.client().UnpinDashboardCard(context.Background(), tc.messageID, gate)
			unpins := s.bodies("/unpin")
			if len(unpins) != tc.wantDeletes {
				t.Fatalf("unpin calls=%d want=%d", len(unpins), tc.wantDeletes)
			}
			if tc.wantDeletes == 1 {
				if unpins[0] != tc.messageID {
					t.Fatalf("unpin path must carry the exact message id: %s", unpins[0])
				}
				if gates != 1 {
					t.Fatalf("gates=%d: the gate must run exactly once per write", gates)
				}
			} else if gates != 0 {
				t.Fatalf("gates=%d: nothing may be attempted for an invalid message id", gates)
			}
			if tc.wantRefused {
				if !errors.Is(err, ErrDashboardPinRefused) {
					t.Fatalf("confirmed unpin refusal: err=%v", err)
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("unredacted unpin error: %q", err)
				}
				return
			}
			if tc.wantErrPiece != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrPiece) {
					t.Fatalf("unpin failure: err=%v", err)
				}
				if errors.Is(err, ErrDashboardPinRefused) {
					t.Fatalf("unconfirmed unpin must never classify as a confirmed refusal: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unpin success: err=%v", err)
			}
		})
	}
}

// TestGetCardMessage pins the read-only reconciliation GET: strict envelope,
// exactly one matching interactive item, bounded failures, one GET per call.
func TestGetCardMessage(t *testing.T) {
	cardJSON, err := RenderDashboardCard(dashboardTestContent())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	itemsBody := func(messageID, msgType, content string) string {
		return fmt.Sprintf(`{"code":0,"data":{"items":[{"message_id":%q,"msg_type":%q,"body":{"content":%q}}]}}`,
			messageID, msgType, content)
	}
	itemsBodyDeleted := func(messageID string) string {
		return fmt.Sprintf(`{"code":0,"data":{"items":[{"message_id":%q,"msg_type":"interactive","deleted":true,"body":{"content":""}}]}}`,
			messageID)
	}
	for _, tc := range []struct {
		name         string
		status, cde  int
		body         string
		wantErrPiece string
		wantMissing  bool
	}{
		{name: "read receipt", body: itemsBody("om_dash_card", "interactive", cardJSON)},
		{name: "nonzero code fails", status: http.StatusOK, cde: 230002,
			body: `{"code":230002,"msg":"private"}`, wantErrPiece: "read rejected"},
		{name: "missing items fails", body: `{"code":0,"data":{"items":[]}}`, wantErrPiece: "unexpected read reply shape"},
		{name: "wrong type fails", body: itemsBody("om_dash_card", "text", "hello"), wantErrPiece: "not the requested card"},
		{name: "id mismatch fails", body: itemsBody("om_other", "interactive", cardJSON), wantErrPiece: "not the requested card"},
		{name: "empty content fails", body: itemsBody("om_dash_card", "interactive", ""), wantErrPiece: "not the requested card"},
		{name: "official deleted marker proves disappearance", wantMissing: true,
			body: itemsBodyDeleted("om_dash_card")},
		{name: "official deletion code proves disappearance", wantMissing: true,
			status: http.StatusBadRequest, cde: 230110, body: `{"code":230110,"msg":"private"}`},
		{name: "generic 404 never proves disappearance", wantErrPiece: "read not confirmed status=404",
			status: http.StatusNotFound, cde: 230002, body: `{"code":230002,"msg":"private"}`},
		{name: "malformed deletion envelope never proves disappearance", wantErrPiece: "read not confirmed status=400",
			status: http.StatusBadRequest, body: `<html>230110</html>`},
		{name: "transport refusal bounded", status: http.StatusForbidden, cde: 99991672,
			body: `{"code":99991672,"msg":"private"}`, wantErrPiece: "read not confirmed status=403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDashboardExchangeServer(t)
			s.readStatus, s.readCode, s.readBody = tc.status, tc.cde, tc.body
			got, err := s.client().GetCardMessage(context.Background(), "om_dash_card")
			if tc.wantMissing {
				if !errors.Is(err, ErrDashboardCardMissing) {
					t.Fatalf("disappearance proof: got=%q err=%v", got, err)
				}
				if got != "" {
					t.Fatalf("missing sentinel carries no content: %q", got)
				}
				return
			}
			if tc.wantErrPiece != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrPiece) {
					t.Fatalf("read failure: got=%q err=%v", got, err)
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("unredacted read error: %q", err)
				}
				if errors.Is(err, ErrDashboardCardMissing) {
					t.Fatalf("generic read failure must never prove disappearance: %v", err)
				}
				return
			}
			if err != nil || !DashboardContentEqual(got, cardJSON) {
				t.Fatalf("read: got=%q err=%v", got, err)
			}
			if s.readsGet != 1 {
				t.Fatalf("reads=%d want exactly one GET", s.readsGet)
			}
		})
	}
}

// TestDashboardContentEqual pins the reconciliation equality: member order
// and whitespace never matter; genuinely different documents and invalid
// JSON never compare equal.
func TestDashboardContentEqual(t *testing.T) {
	a := `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"行"}]}}`
	b := `{ "body" : { "elements" : [ { "content" : "行", "tag" : "markdown" } ] }, "schema" : "2.0" }`
	if !DashboardContentEqual(a, b) {
		t.Fatal("reordered equivalents must compare equal")
	}
	if DashboardContentEqual(a, `{"schema":"2.0","body":{"elements":[]}}`) {
		t.Fatal("different documents must not compare equal")
	}
	if DashboardContentEqual(a, `{invalid`) || DashboardContentEqual(`{invalid`, a) {
		t.Fatal("invalid JSON must never compare equal")
	}
	if !DashboardContentEqual(a, a) {
		t.Fatal("identical strings must compare equal")
	}
}

// TestRenderDashboardCardUnverified pins the unverified disclosure: a
// positive Unverified keeps the actionable orange view even with zero
// confirmed items, discloses the exact unchecked count as its own body
// notice (distinct from the display overflow), never renders the green
// empty sentence — and a zero count renders byte-identically to the
// production view.
func TestRenderDashboardCardUnverified(t *testing.T) {
	// Unverified-only view: orange header, no green empty sentence, the
	// exact unchecked count, footer direction retained.
	rendered, err := RenderDashboardCard(DashboardCardContent{Unverified: 3})
	if err != nil {
		t.Fatalf("render unverified-only: %v", err)
	}
	var skeleton struct {
		Header struct {
			Title    map[string]string `json:"title"`
			Template string            `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(rendered), &skeleton); err != nil {
		t.Fatalf("payload invalid: %v", err)
	}
	if skeleton.Header.Template != "orange" || skeleton.Header.Title["content"] != dashboardTitle {
		t.Fatalf("unverified view must stay actionable orange: %s", rendered)
	}
	joined := strings.Join(dashboardElementTexts(t, rendered), "\n")
	if strings.Contains(joined, dashboardEmptyLine) {
		t.Fatalf("an unverified view must never render the green empty sentence:\n%s", joined)
	}
	if !strings.Contains(joined, "另有 3 个候选任务未逐项核对，看板可能不完整。") {
		t.Fatalf("exact unchecked count missing:\n%s", joined)
	}
	if strings.Contains(joined, "未展示（共") {
		t.Fatalf("the unverified notice is not the display overflow:\n%s", joined)
	}
	if !strings.Contains(joined, DigestFooter) {
		t.Fatalf("actionable view keeps the closing direction:\n%s", joined)
	}

	// Unverified plus confirmed items: rows and the disclosure coexist.
	withItems, err := RenderDashboardCard(DashboardCardContent{
		Items:      dashboardTestContent().Items,
		Unverified: 7,
	})
	if err != nil {
		t.Fatalf("render unverified with items: %v", err)
	}
	joined = strings.Join(dashboardElementTexts(t, withItems), "\n")
	if !strings.Contains(joined, "octo/demo#243") || !strings.Contains(joined, "另有 7 个候选任务未逐项核对") {
		t.Fatalf("items and unverified disclosure must coexist:\n%s", joined)
	}

	// Unverified == 0 renders identically with and without the field.
	base, err := RenderDashboardCard(DashboardCardContent{Items: dashboardTestContent().Items})
	if err != nil {
		t.Fatalf("render base: %v", err)
	}
	zero, err := RenderDashboardCard(DashboardCardContent{Items: dashboardTestContent().Items, Unverified: 0})
	if err != nil {
		t.Fatalf("render zero: %v", err)
	}
	if base != zero {
		t.Fatal("Unverified=0 must not change the production rendering")
	}
	// And the fully empty view stays green exactly as before.
	empty, err := RenderDashboardCard(DashboardCardContent{})
	if err != nil {
		t.Fatalf("render empty: %v", err)
	}
	if !strings.Contains(empty, `"template":"green"`) || !strings.Contains(empty, dashboardEmptyLine) {
		t.Fatalf("zero unverified empty view must stay green: %s", empty)
	}
}

func TestDashboardWriteCredentialRefusalExchange(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		for _, test := range []struct {
			name         string
			status, code int
			badEnvelope  bool
			concurrent   bool
			wantRefusal  bool
			wantToken    string
			wantFetches  int32
		}{
			{name: "confirmed refusal", status: 200, code: 99991663, wantRefusal: true, wantToken: "token-2", wantFetches: 2},
			{name: "refusal keeps concurrently refreshed credential", status: 200, code: 99991671, concurrent: true, wantRefusal: true, wantToken: "newer-token", wantFetches: 1},
			{name: "ambiguous malformed response", status: 200, code: 99991663, badEnvelope: true, wantToken: "token-1", wantFetches: 1},
			{name: "ambiguous gateway response", status: 502, code: 99991663, wantToken: "token-1", wantFetches: 1},
			{name: "ambiguous unknown status", status: 401, code: 99991663, wantToken: "token-1", wantFetches: 1},
			{name: "auth body at a generic refusal status", status: 403, code: 99991663, wantToken: "token-1", wantFetches: 1},
		} {
			t.Run(method+"/"+test.name, func(t *testing.T) {
				var tokenFetches, writes atomic.Int32
				bearers := make(chan string, 4)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == tokenPath {
						token := tokenFetches.Add(1)
						respondJSON(w, 200, fmt.Sprintf(`{"code":0,"tenant_access_token":"token-%d","expire":7200}`, token))
						return
					}
					if r.Method != method {
						t.Errorf("write method = %s, want %s", r.Method, method)
					}
					bearers <- r.Header.Get("Authorization")
					if writes.Add(1) > 1 {
						respondJSON(w, 200, `{"code":0,"data":{"message_id":"om_dash_card"}}`)
						return
					}
					msg := `"private-response"`
					if test.badEnvelope {
						msg = `{"private-response":"token-1"}`
					}
					respondJSON(w, test.status, fmt.Sprintf(`{"code":%d,"msg":%s}`, test.code, msg))
				}))
				defer srv.Close()
				client := New(Options{AppID: "app", AppSecret: "secret", Domain: srv.URL, HTTPClient: srv.Client()})
				call := func(gate func(context.Context) error) error {
					if method == http.MethodPost {
						_, err := client.SendDashboardCard(context.Background(), "oc_dash_chat", "dashboard", `{}`, gate)
						return err
					}
					return client.PatchDashboardCard(context.Background(), "om_dash_card", `{}`, gate)
				}
				err := call(func(context.Context) error {
					if test.concurrent {
						client.tokens.mu.Lock()
						client.tokens.token = "newer-token"
						client.tokens.expireAt = time.Now().Add(time.Hour)
						client.tokens.mu.Unlock()
					}
					return nil
				})
				if err == nil || errors.Is(err, ErrDashboardCardRefused) != test.wantRefusal ||
					errors.Is(err, ErrIntakeCardRejected) || errors.Is(err, ErrDashboardCardMissing) {
					t.Fatalf("credential classification = %v", err)
				}
				if !strings.Contains(err.Error(), fmt.Sprintf("status=%d code=%d", test.status, test.code)) ||
					strings.Contains(err.Error(), "private-response") || strings.Contains(err.Error(), "token-1") ||
					strings.Contains(err.Error(), srv.URL) || strings.ContainsAny(err.Error(), "\r\n") {
					t.Fatalf("unsafe or incomplete diagnostic: %q", err)
				}
				if writes.Load() != 1 || tokenFetches.Load() != 1 || <-bearers != "Bearer token-1" {
					t.Fatal("first write was replayed or used an unexpected credential")
				}
				if err := call(nil); err != nil {
					t.Fatalf("independent write: %v", err)
				}
				if writes.Load() != 2 || tokenFetches.Load() != test.wantFetches || <-bearers != "Bearer "+test.wantToken {
					t.Fatal("independent write used an unexpected credential")
				}
			})
		}
	}
}
