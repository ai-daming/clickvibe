package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Feishu webhook worker writes asynchronously while the simulated Runner
// polls, so the fixture's comment map needs the same synchronization as a host.
type reviewChannelHost struct {
	*fixture
	mu        sync.Mutex
	failRead  atomic.Bool
	failWrite atomic.Bool
}

func (h *reviewChannelHost) Comments(ctx context.Context, issue string) ([]p.Comment, error) {
	if h.failRead.Load() {
		return nil, errors.New("host discussion unavailable")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cs, err := h.fixture.Comments(ctx, issue)
	return slices.Clone(cs), err
}

func (h *reviewChannelHost) Comment(ctx context.Context, issue string, c p.Comment) error {
	if h.failWrite.Load() {
		return errors.New("host reply write rejected")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fixture.Comment(ctx, issue, c)
}

func TestReviewChannelsRoundTrip816(t *testing.T) {
	t.Parallel()
	const discussion = "/api/issues/discussion?project=demo&issue=opaque"
	s, f, pr, _ := setup(t, false)
	host := &reviewChannelHost{fixture: f}
	s.hosts[pr.Name] = host
	j, candidate := ready(t, s)
	f.issues = append(f.issues, p.Issue{ID: "other", Title: "Other issue", Body: "Independent"})

	connectorDir := t.TempDir()
	writeWorkFile(t, connectorDir, "connector-state.json", `{"next_conv":2,"convs":{
		"c1":{"id":"c1","kind":"feishu","user":"feishu:group:oc_group:om_topic:ou_alice","project":"demo","chat":"oc_group","root":"om_topic","bot":"app","issue_id":"opaque"},
		"c2":{"id":"c2","kind":"feishu","user":"ou_alice","project":"demo","chat":"oc_group","root":"om_other","bot":"app","issue_id":"other"}
	}}`)
	receipts := make(chan string, 8)
	var msgSeq atomic.Int64
	var rootMu sync.Mutex
	autoRoots := map[string]bool{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"test-token","expire":7200}`)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages" {
			// #1142: the dedicated auto topic anchors with a fresh message id.
			id := fmt.Sprintf("om_auto_%d", msgSeq.Add(1))
			rootMu.Lock()
			autoRoots[id] = true
			rootMu.Unlock()
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reply") {
			var payload struct {
				Content string `json:"content"`
				Thread  bool   `json:"reply_in_thread"`
			}
			var content struct{ Text string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil &&
				json.Unmarshal([]byte(payload.Content), &content) == nil && strings.HasPrefix(content.Text, "Lead ·") {
				root := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
				rootMu.Lock()
				auto := autoRoots[root]
				rootMu.Unlock()
				// #1142: the Lead reply belongs in the issue's dedicated auto
				// topic, never back in the original demand topic om_topic.
				if root == "om_topic" || !auto || !payload.Thread {
					t.Errorf("Lead reply escaped the dedicated auto topic: %s, in-thread=%t", r.URL.Path, payload.Thread)
				}
				receipts <- content.Text
			}
		}
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_bot_reply"}}`)
	}))
	t.Cleanup(provider.Close)

	ui, err := connector.New(s, connector.Config{DataDir: connectorDir, Feishu: connector.FeishuConfig{
		BaseURL: provider.URL, AppID: "app", AppSecret: "secret", VerificationToken: "verify",
		Project: pr.Name, AllowedUsers: []string{"ou_alice"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	web := s.Handler("runner-token", "admin", "pass", ui)
	server := httptest.NewServer(web)
	t.Cleanup(server.Close)
	t.Cleanup(func() { drainReworkNotices761(t, s) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	runner := node.NewClient(server.URL, "runner-token", j.Claim, t.TempDir())
	if err := runner.Log(ctx, p.Event{ID: "start", Agent: "team", Role: "system", Kind: "start"}); err != nil {
		t.Fatal(err)
	}
	snapshot := func(state string) {
		t.Helper()
		raw, err := json.Marshal(p.TeamSnapshot{Members: []p.MemberSnapshot{
			{ID: "lead", Role: "lead", State: "running"},
			{ID: "independent", Role: "reviewer", State: state},
		}})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, execPath+"tick", strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer runner-token")
		req.Header.Set("X-ClickVibe-Claim", j.Claim)
		rec := httptest.NewRecorder()
		web.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Runner heartbeat: %d %s", rec.Code, rec.Body)
		}
	}
	snapshot("running")

	readWeb := func(path string) connector.ConvView {
		t.Helper()
		got := webRework761(t, web, http.MethodGet, path, nil)
		var conv connector.ConvView
		if err := json.Unmarshal(got.Body.Bytes(), &conv); err != nil {
			t.Fatal(err)
		}
		return conv
	}
	assertReviewing := func(conv connector.ConvView) {
		t.Helper()
		if conv.Item == nil || conv.Item.QuestionID != "" || conv.Item.Progress == nil ||
			conv.Item.Progress.Stage != "独立审查中" || s.owner(pr.Name, j.Issue.ID) != j.Claim {
			t.Fatalf("discussion lost the live review or original claim: %+v", conv.Item)
		}
	}
	assertReviewing(readWeb(discussion))

	postFeishu := func(id, words string, replay bool) {
		t.Helper()
		content, _ := json.Marshal(map[string]string{"text": words})
		body := fmt.Sprintf(`{"schema":"2.0","header":{"token":"verify","event_type":"im.message.receive_v1","event_id":%q},"event":{
			"sender":{"sender_type":"user","sender_id":{"open_id":"ou_alice"}},
			"message":{"message_id":%q,"root_id":"om_topic","chat_id":"oc_group","chat_type":"group","message_type":"text","content":%q}
		}}`, "event-"+id, id, content)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/feishu/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		web.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"dedup":true`) != replay {
			t.Fatalf("Feishu webhook: %d %s", rec.Code, rec.Body)
		}
	}
	postWeb := func(id, words string) {
		t.Helper()
		webRework761(t, web, http.MethodPost, "/api/conversations/talk",
			map[string]string{"project": pr.Name, "issue": j.Issue.ID, "request_id": id, "text": words})
	}
	want := []p.Comment{}
	reply := func(userText, id, answer string) {
		t.Helper()
		want = append(want, p.Comment{Role: "user", Text: userText})
		for {
			cs, err := runner.Comments(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(cs) == len(want) {
				for i, c := range cs {
					if c.Role != want[i].Role || c.Text != want[i].Text {
						t.Fatalf("Runner got wrong discussion history: %+v", cs)
					}
				}
				break
			}
			if len(cs) > len(want) {
				t.Fatalf("Runner saw duplicate or foreign comments: %+v", cs)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("Runner never read %q: %v", userText, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
		if err := runner.Comment(ctx, p.Comment{Role: "lead", RequestID: id, Text: answer}); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-receipts:
			if got != "Lead · #opaque\n"+answer {
				t.Fatalf("Feishu got %q instead of the targeted reply %q", got, answer)
			}
		case <-ctx.Done():
			t.Fatalf("Feishu never received %q", answer)
		}
		want = append(want, p.Comment{Role: "lead", Text: answer})
		conv := readWeb(discussion)
		assertReviewing(conv)
		if len(conv.Messages) != len(want) {
			t.Fatalf("Web got wrong number of discussion messages: %+v", conv.Messages)
		}
		for i, msg := range conv.Messages {
			if msg.Role != want[i].Role || msg.Text != want[i].Text {
				t.Fatalf("Web got wrong discussion history: %+v", conv.Messages)
			}
		}
		t.Logf("Reviewer running | Runner read %q | Original Feishu topic and Web discussion show %q", userText, answer)
	}

	// 飞书普通文字自 #999 起是私有讨论轮次：Intake 未配置时保留输入，
	// 不写评论，Runner 读不到；Runner 可见的留言入口是 Web 工单页发送。
	// 话题去重与保留语义照旧生效。
	postFeishu("om_first", "有空间了", false)
	postFeishu("om_first", "有空间了", true)
	postWeb("web-space", "有空间了")
	reply("有空间了", "lead-first", "收到，目前可以继续跑磁盘相关检查。")
	postWeb("web-follow-up", "还需要多少磁盘空间？")
	postWeb("web-follow-up", "还需要多少磁盘空间？")
	reply("还需要多少磁盘空间？", "lead-second", "这轮检查需要预留 2 GB。")

	host.failRead.Store(true)
	if cs, err := runner.Comments(ctx); len(cs) != 0 || err == nil ||
		!strings.Contains(err.Error(), "comments:") || !strings.Contains(err.Error(), "host discussion unavailable") {
		t.Fatalf("Runner lost the read phase or cause: %v %v", cs, err)
	}
	req := httptest.NewRequest(http.MethodGet, discussion, nil)
	req.SetBasicAuth("admin", "pass")
	rec := httptest.NewRecorder()
	web.ServeHTTP(rec, req)
	if rec.Code < 400 || !strings.Contains(rec.Body.String(), "host discussion unavailable") {
		t.Fatalf("Web hid a discussion read failure: %d %s", rec.Code, rec.Body)
	}
	host.failRead.Store(false)
	host.failWrite.Store(true)
	if err := runner.Comment(ctx, p.Comment{Role: "lead", RequestID: "lead-recovery", Text: "旧缓存可以先清理。"}); err == nil ||
		!strings.Contains(err.Error(), "comment:") || !strings.Contains(err.Error(), "host reply write rejected") {
		t.Fatalf("Runner lost the reply write phase or cause: %v", err)
	}
	drainReworkNotices761(t, s)
	if len(receipts) != 0 || len(readWeb(discussion).Messages) != len(want) {
		t.Fatal("a failed reply write surfaced as delivered")
	}
	host.failWrite.Store(false)

	postWeb("web-follow-cache", "旧缓存可以清理吗？")
	reply("旧缓存可以清理吗？", "lead-recovery", "旧缓存可以先清理。")
	if conv := readWeb("/api/issues/discussion?project=demo&issue=other"); len(conv.Messages) != 0 {
		t.Fatalf("discussion leaked into another issue: %+v", conv.Messages)
	}

	before, err := runner.Feedback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshot("stopped")
	late := "请修改实现，磁盘不足时必须保留旧缓存。"
	postWeb("review-boundary-change", late)
	candidate.FeedbackDigest = p.FeedbackDigest(before)
	if err := s.Finish(ctx, j.Claim, candidate); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Claim == j.Claim || next.Head != candidate.Head ||
		!strings.Contains(next.Feedback, late) || f.merges != 0 || f.records != 0 {
		t.Fatalf("late change was bypassed or not carried to Lead: next candidate %q, merges %d, publishes %d, error %v",
			next.Head, f.merges, f.records, err)
	}
	t.Logf("Reviewer stopped | late change %q handed back to Lead before publication", late)
}
