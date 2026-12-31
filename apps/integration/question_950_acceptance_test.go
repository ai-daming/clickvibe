package integration

// #950 acceptance across the real Server, connector Web HTTP + Feishu
// webhook, Node Runner and Team.Run waiting loop on a real local Git
// repository. Only the model CLIs and the Feishu provider are deterministic
// test doubles; host storage, Server, Connector, Node and Team are the
// production implementations. The Lead's second and third turns are started
// only by the Team's own awaitReply/answered path — the test never writes a
// lead.answered event.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	iofs "io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestQuestionWaitLoopAcrossChannels(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	pr := repo(t)
	archive := t.TempDir()
	desk, _ := open(t, pr, archive)

	// Test-owned evidence endpoint: every real Lead launch posts the exact
	// prompt it received here before calling its MCP tool. It is a fixture
	// observer, not a replacement for Team or Server behaviour.
	var evMu sync.Mutex
	leadPrompts := map[int]string{}
	evidence := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/lead/") {
			http.NotFound(w, r)
			return
		}
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/lead/"))
		if err != nil || n < 1 {
			http.Error(w, "bad lead turn", http.StatusBadRequest)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		evMu.Lock()
		leadPrompts[n] = string(b)
		evMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer evidence.Close()

	// Feishu provider double: it records outbound replies/cards and answers
	// token, reply, root and in-place patch requests the connector makes.
	// fsReplyRecord is one reply the fake acknowledged under a dedicated
	// topic root.
	type fsReplyRecord struct{ id, content string }
	var fsMu sync.Mutex
	var fsReplies []string
	var fsPatches []string
	// #1142 route records: fsRoots holds the ids the fake returned for
	// top-level anchor POSTs (the dedicated topics), fsByRoot holds each
	// reply (id + content) keyed by the topic root it was posted under —
	// "topic" is the demand conversation, an anchor id a dedicated topic.
	var fsRoots []string
	fsByRoot := map[string][]fsReplyRecord{}
	var fsSeq atomic.Int32
	fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"test","expire":3600}`)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && strings.HasSuffix(r.URL.Path, "/reply"):
			var m struct {
				Content string `json:"content"`
				Type    string `json:"msg_type"`
			}
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil || !json.Valid([]byte(m.Content)) {
				t.Error("invalid Feishu reply body")
				http.Error(w, "invalid reply", http.StatusBadRequest)
				return
			}
			id := fmt.Sprintf("om_msg_%d", fsSeq.Add(1))
			root := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
			fsMu.Lock()
			fsReplies = append(fsReplies, m.Content)
			if root == "topic" && m.Type == "interactive" {
				// #1142 the demand topic never carries execution cards; only
				// the text creation receipt replies there.
				fsMu.Unlock()
				t.Errorf("demand topic received an execution card: %s", m.Content)
				http.Error(w, "execution card on demand topic", http.StatusBadRequest)
				return
			}
			if root != "topic" {
				fsByRoot[root] = append(fsByRoot[root], fsReplyRecord{id: id, content: m.Content})
			}
			fsMu.Unlock()
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages":
			id := fmt.Sprintf("om_msg_%d", fsSeq.Add(1))
			fsMu.Lock()
			fsRoots = append(fsRoots, id)
			fsMu.Unlock()
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/"):
			fsMu.Lock()
			fsPatches = append(fsPatches, filepath.Base(r.URL.Path))
			fsMu.Unlock()
			fmt.Fprint(w, `{"code":0}`)
		case r.Method == http.MethodGet && r.URL.Path == "/open-apis/im/v1/chats/group/members":
			// #999 display-name lookup: empty member list, labels degrade to tails.
			fmt.Fprint(w, `{"code":0,"data":{"items":[],"has_more":false}}`)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/resources/"):
			w.Header().Set("Content-Type", "application/octet-stream")
			fmt.Fprint(w, "fixture attachment")
		default:
			t.Errorf("unexpected Feishu route %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer fs.Close()

	// The teardown drain does not guess with a quiescence window: it reads
	// the Server's durable channel audit (the same per-finish-request
	// correlation connector exercises in
	// TestFeishuAuditNotificationCorrelatesFinishRequestID) and waits for
	// the terminal fact of the end-of-run delivery. Under #1142 the finish
	// request R serializes: topic_reply (attempt→sent), then the progress
	// card patch (attempt→confirmed), then the work-order action card send
	// (attempt→sent, request id R/actions) — the last provider write of the
	// run. A terminal audit fact is archived only after its provider write
	// returned, so waiting for the action card's terminal fact proves the
	// reply, the patch and the card send all finished and their audit landed
	// while the provider and TempDirs are still alive. Which provider
	// message ids carry the dedicated topic root and the progress card is
	// read from this fake's own route records (waitFeishuFinished), never
	// assumed from send sequencing.
	auditFacts := func() []p.Event {
		t.Helper()
		var facts []p.Event
		_ = filepath.WalkDir(archive, func(path string, d iofs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
				return nil
			}
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			var ev p.Event
			if json.Unmarshal(b, &ev) == nil && ev.Audit != nil {
				facts = append(facts, ev)
			}
			return nil
		})
		return facts
	}
	waitAuditFact := func(desc string, match func(p.Event) bool) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		var have []p.Event
		for {
			have = auditFacts()
			for _, ev := range have {
				if match(ev) {
					return
				}
			}
			if time.Now().After(deadline) {
				seen := ""
				for _, ev := range have {
					seen += fmt.Sprintf(" %s/%s/%s", ev.Audit.Entry, ev.Audit.RequestID, ev.Audit.Outcome)
				}
				t.Fatalf("channel audit never recorded %s; archived facts:%s", desc, seen)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// waitFeishuFinished blocks until the finish comment (the last
	// cv_no_changes turn, identified by its stable request id) has fully
	// drained through the connector: its topic reply is sent, the final
	// progress-card patch is confirmed and the terminal action-card fact —
	// the run's last provider write — is archived.
	waitFeishuFinished := func(finishReq, issueID string) {
		t.Helper()
		// #1142 the dedicated topic root (the anchor POST's returned id) and
		// the first progress-card message id (the first progress reply under
		// that root) come from the fake provider's route records — never from
		// assumed allocation order. Exactly one anchor must exist for the
		// issue; a second would mean the RootPending dedup failed.
		var root, cardID string
		for deadline := time.Now().Add(15 * time.Second); ; {
			fsMu.Lock()
			anchors := append([]string(nil), fsRoots...)
			if len(anchors) == 1 {
				root = anchors[0]
				for _, rp := range fsByRoot[root] {
					if strings.Contains(rp.content, "阶段：") {
						cardID = rp.id
						break
					}
				}
			}
			fsMu.Unlock()
			if root != "" && cardID != "" {
				break
			}
			if len(anchors) > 1 {
				t.Fatalf("expected exactly one auto-topic anchor, got %v", anchors)
			}
			if time.Now().After(deadline) {
				t.Fatalf("provider never recorded the auto-topic anchor and first progress card: anchors=%v", anchors)
			}
			time.Sleep(20 * time.Millisecond)
		}
		waitAuditFact(fmt.Sprintf("topic_reply sent for finish request %s", finishReq), func(ev p.Event) bool {
			return ev.Audit.Entry == "topic_reply" && ev.Audit.RequestID == finishReq && ev.Audit.Outcome == "sent"
		})
		waitAuditFact(fmt.Sprintf("confirmed terminal progress card patch (closed stage) on the first progress card %s under auto root %s", cardID, root), func(ev p.Event) bool {
			// The per-issue card is patched repeatedly during the run, so an
			// earlier pulse must never satisfy this wait: the final patch both
			// targets the provider message the fake issued for the first
			// progress card and carries the terminal closed stage (this
			// scenario closes without a merge, so its stage is 已关闭; a
			// merged close would render 已完成 — both are the closed family,
			// no running stage contains either name).
			return ev.Audit.Entry == "progress_card_patch" && ev.Audit.MessageID == cardID &&
				ev.Audit.RequestID == "progress-"+root+"/"+issueID && ev.Audit.Outcome == "confirmed" &&
				(strings.Contains(ev.Audit.Effect, "已关闭") || strings.Contains(ev.Audit.Effect, "已完成"))
		})
		waitAuditFact("terminal action card send for finish request "+finishReq, func(ev p.Event) bool {
			return ev.Audit.Entry == "card_send" && ev.Audit.RequestID == finishReq+"/actions" && ev.Audit.Outcome == "skipped" && ev.Audit.Reason == "status_has_no_card"
		})
	}
	// Reuse the existing intake creation flow so the Feishu topic is really
	// bound to the issue; the intake model only creates the fixture issue.
	intakeModel := fake(t, t.TempDir(), "chat", `input=$(cat)
case "$CLICKVIBE_TOOLS" in
 *cv_authorize_issue*) name=cv_authorize_issue; args='{}';;
 *cv_create_issue*)
   curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
   name=cv_create_issue; args='{"title":"选择默认模型","body":"确认默认模型并记录 HEIC 格式反馈，无需修改代码"}';;
 *) exit 12;;
esac
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$name"'","arguments":'"$args"'}}' "$CLICKVIBE_MCP" >/dev/null
`)
	registry := intakeapi.NewRegistry("separate")
	callbacks := httptest.NewServer(registry)
	defer callbacks.Close()
	discussion := httptest.NewServer(intake.Handler(intake.Config{DataDir: t.TempDir(), Server: callbacks.URL, Model: intakeModel}, "separate"))
	defer discussion.Close()
	ui, err := connector.New(desk, connector.Config{
		Registry: registry, Token: "separate", Intake: connector.Endpoint{URL: discussion.URL},
		Feishu: connector.FeishuConfig{
			AppID: "app", AppSecret: "secret", VerificationToken: "verify", Project: pr.Name, BaseURL: fs.URL,
			AllowedUsers: []string{"uid"}, Approvers: []string{"uid"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(desk.Handler("exec", "admin", "pw", ui))
	defer srv.Close()

	sendFeishu := func(id, text string) {
		t.Helper()
		c, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"header":{"token":"verify","event_id":%q,"event_type":"im.message.receive_v1"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"uid"}},"message":{"message_id":%q,"root_id":"topic","chat_id":"group","chat_type":"group","message_type":"text","content":%q}}}`, id, id, string(c))
		resp, err := http.Post(srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Feishu webhook HTTP %d", resp.StatusCode)
		}
	}
	waitFeishu := func(want string) string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			fsMu.Lock()
			for i, text := range fsReplies {
				if strings.Contains(text, want) {
					got := text
					fsReplies = append(fsReplies[:i], fsReplies[i+1:]...)
					fsMu.Unlock()
					return got
				}
			}
			have := append([]string(nil), fsReplies...)
			fsMu.Unlock()
			if time.Now().After(deadline) {
				t.Fatalf("Feishu reply never contained %q; have %v", want, have)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("Feishu reply never contained %q", want)
		return ""
	}
	// waitFeishuCard consumes only the interactive question card (it
	// carries signed behaviors) so text notices about the same question
	// never shadow it.
	waitFeishuCard := func(want string) string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			fsMu.Lock()
			for i, text := range fsReplies {
				if strings.Contains(text, want) && strings.Contains(text, "behaviors") {
					got := text
					fsReplies = append(fsReplies[:i], fsReplies[i+1:]...)
					fsMu.Unlock()
					return got
				}
			}
			have := append([]string(nil), fsReplies...)
			fsMu.Unlock()
			if time.Now().After(deadline) {
				t.Fatalf("interactive Feishu card never contained %q; have %v", want, have)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("interactive Feishu card never contained %q", want)
		return ""
	}
	// waitFeishuPatch blocks until the connector updates the original card
	// in place, so the asynchronous card action goroutine has finished its
	// Feishu writes before the test tears the provider down.
	waitFeishuPatch := func(msgID string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			fsMu.Lock()
			found := false
			for _, p := range fsPatches {
				if p == msgID {
					found = true
					break
				}
			}
			fsMu.Unlock()
			if found {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("connector never patched card %s in place", msgID)
	}

	sendFeishu("m1", "私聊草稿已确认，可以开始了")
	waitFeishu("等待 Team 领取")
	discussion.Close() // intake is no longer needed once the issue exists

	var issueID string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		items, err := desk.Items(ctx, pr.Name)
		if err == nil && len(items) == 1 {
			issueID = items[0].Issue.ID
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if issueID == "" {
		t.Fatal("intake never created the fixture issue")
	}

	const (
		questionText = "默认图片格式选哪个？"
		optionA      = "方案 A：保持 JPEG"
		optionB      = "方案 B：增加 HEIC 支持"
		heicFeedback = "转交一条格式反馈：希望支持 HEIC 图片"
		webFeedback  = "补充：缩略图也要清楚"
		question2    = "历史记录保留多久？"
		optionQ2A    = "保留 7 天"
		optionQ2B    = "保留 30 天"
		question3    = "导出文件名用什么格式？"
		optionQ3A    = "带时间戳"
		optionQ3B    = "带日期"
		cardAnswer3  = "带日期"
	)
	lead := fake(t, t.TempDir(), "lead", fmt.Sprintf(`nfile="$TMPDIR/lead.n"
n=$(cat "$nfile" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$nfile" || exit 21
in="$TMPDIR/lead-prompt-$n"
cat > "$in" || exit 22
curl -fsS --noproxy '*' -X POST --data-binary @"$in" %q$n >/dev/null || exit 24
call() {
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$1,\"method\":\"tools/call\",\"params\":$2}" "$CLICKVIBE_MCP" > "$TMPDIR/tool-$n-$1.json" || exit 23
  if grep -q '"isError":true' "$TMPDIR/tool-$n-$1.json"; then
    echo "tool failed: $2" >&2
    cat "$TMPDIR/tool-$n-$1.json" >&2
    exit 26
  fi
}
case "$n" in
1) call 1 '{"name":"cv_needs_input","arguments":{"summary":%q,"options":[%q,%q]}}' ;;
2) call 2 '{"name":"cv_needs_input","arguments":{"summary":%q,"options":[%q,%q]}}' ;;
3) call 3 '{"name":"cv_needs_input","arguments":{"summary":%q,"options":[%q,%q]}}' ;;
4) call 4 '{"name":"cv_no_changes","arguments":{"summary":"已收到选型答复与 HEIC 反馈，无需修改代码"}}' ;;
*) echo "unexpected lead turn $n" >&2; exit 20 ;;
esac
echo 'Completed the tool request'
`, evidence.URL+"/lead/", questionText, optionA, optionB, question2, optionQ2A, optionQ2B, question3, optionQ3A, optionQ3B))

	models := p.Models{
		Lead: lead, Worker: []string{"false"}, Reviewer: []string{"false"},
		TimeoutSeconds: 30, MaxRunSeconds: 120, NoProgressSeconds: 60,
	}
	cfg := node.Config{
		Name: "question-950-fixture", Server: srv.URL, Runtime: t.TempDir(),
		Capacity: 1, PollSeconds: 1, Models: models,
		GoBuildCache: filepath.Join(t.TempDir(), "go-build"),
	}
	runnerDone := make(chan struct{})
	var runnerMu sync.Mutex
	var runnerErr error
	go func() {
		err := node.Serve(ctx, cfg, "exec", "", true, team.Run)
		runnerMu.Lock()
		runnerErr = err
		runnerMu.Unlock()
		close(runnerDone)
	}()
	runnerExited := false
	defer func() {
		cancel()
		if !runnerExited {
			select {
			case <-runnerDone:
			case <-time.After(20 * time.Second):
			}
		}
	}()
	runnerStatus := func() (bool, error) {
		select {
		case <-runnerDone:
			runnerMu.Lock()
			defer runnerMu.Unlock()
			return true, runnerErr
		default:
			return false, nil
		}
	}

	doWeb := func(method, path string, body any) (int, []byte, error) {
		var rd io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return 0, nil, err
			}
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, srv.URL+path, rd)
		if err != nil {
			return 0, nil, err
		}
		req.SetBasicAuth("admin", "pw")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return 0, nil, err
		}
		return res.StatusCode, data, nil
	}
	web := func(method, path string, body any) (int, []byte) {
		t.Helper()
		code, data, err := doWeb(method, path, body)
		if err != nil {
			t.Fatal(err)
		}
		return code, data
	}
	type discussionView struct {
		Item     p.Item      `json:"item"`
		Messages []p.Comment `json:"messages"`
	}
	readDiscussion := func() (p.Item, []p.Comment) {
		t.Helper()
		code, data := web(http.MethodGet, "/api/issues/discussion?project="+pr.Name+"&issue="+issueID, nil)
		if code != http.StatusOK {
			t.Fatalf("discussion HTTP %d: %s", code, data)
		}
		var view discussionView
		if err := json.Unmarshal(data, &view); err != nil {
			t.Fatal(err, string(data))
		}
		return view.Item, view.Messages
	}
	rawDiscussion := func() (p.Item, []p.Comment) {
		t.Helper()
		it, cs, err := desk.Discussion(ctx, pr.Name, issueID)
		if err != nil {
			t.Fatal(err)
		}
		return it, cs
	}
	waitHTTPItem := func(desc string, pred func(p.Item) bool) p.Item {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			it, _ := readDiscussion()
			if pred(it) {
				return it
			}
			if done, err := runnerStatus(); done {
				t.Fatalf("Runner ended before %s: %v", desc, err)
			}
			time.Sleep(40 * time.Millisecond)
		}
		it, cs := readDiscussion()
		t.Fatalf("timed out waiting for %s; item=%+v messages=%+v", desc, it, cs)
		return p.Item{}
	}
	waitRawUserComment := func(desc, text string) p.Comment {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			_, cs := rawDiscussion()
			for _, c := range cs {
				if c.Role == "user" && c.Text == text {
					return c
				}
			}
			if done, err := runnerStatus(); done {
				t.Fatalf("Runner ended before %s: %v", desc, err)
			}
			time.Sleep(40 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s %q", desc, text)
		return p.Comment{}
	}
	leadPrompt := func(n int) (string, bool) {
		evMu.Lock()
		defer evMu.Unlock()
		s, ok := leadPrompts[n]
		return s, ok
	}
	waitLeadTurn := func(n int) string {
		t.Helper()
		deadline := time.Now().Add(25 * time.Second)
		for time.Now().Before(deadline) {
			if s, ok := leadPrompt(n); ok {
				return s
			}
			if done, err := runnerStatus(); done {
				t.Fatalf("Runner ended before Lead turn %d: %v", n, err)
			}
			time.Sleep(40 * time.Millisecond)
		}
		t.Fatalf("Lead turn %d never started", n)
		return ""
	}
	answeredEvents := func() []p.Event {
		t.Helper()
		logs, err := desk.Logs(ctx, pr.Name, issueID)
		if err != nil {
			t.Fatal(err)
		}
		var out []p.Event
		for _, ev := range logs {
			if ev.Kind == "answered" {
				out = append(out, ev)
			}
		}
		return out
	}
	findLeadComment := func(cs []p.Comment, requestID string) *p.Comment {
		for i := range cs {
			if cs[i].Role == "lead" && cs[i].RequestID == requestID {
				return &cs[i]
			}
		}
		return nil
	}

	// ---- Lead asks Q1 with explicit options; the active wait is
	// running + Item.QuestionID. ----
	q1Item := waitHTTPItem("first Lead question", func(it p.Item) bool {
		return it.Status == "running" && it.QuestionID != "" && it.Detail == questionText
	})
	q1 := q1Item.QuestionID
	it, raw := rawDiscussion()
	if it.Status != "running" || it.QuestionID != q1 || it.Detail != questionText {
		t.Fatalf("raw live question = %+v", it)
	}
	q1Msg := findLeadComment(raw, q1)
	if q1Msg == nil || q1Msg.Text != questionText || strings.Join(q1Msg.Options, "|") != optionA+"|"+optionB {
		t.Fatalf("Q1 message/options = %+v, raw=%+v", q1Msg, raw)
	}
	_, viewMsgs := readDiscussion()
	viewQ1 := findLeadComment(viewMsgs, q1)
	if viewQ1 == nil || strings.Join(viewQ1.Options, "|") != optionA+"|"+optionB {
		t.Fatalf("Web discussion lost Q1 options: %+v", viewQ1)
	}
	code, itemsData := web(http.MethodGet, "/api/items?project="+pr.Name, nil)
	if code != http.StatusOK {
		t.Fatalf("items HTTP %d: %s", code, itemsData)
	}
	var itemList struct {
		Items []p.Item `json:"items"`
	}
	if err := json.Unmarshal(itemsData, &itemList); err != nil || len(itemList.Items) != 1 ||
		itemList.Items[0].Status != "running" || itemList.Items[0].QuestionID != q1 {
		t.Fatalf("Web pending indicator missing: %v %s", err, itemsData)
	}

	// ---- Ordinary HEIC feedback reaches the desk only through the explicit
	// Web supplement entry (#999): plain Feishu text is a private Intake
	// round and never a comment. It must not wake the Team or clear the
	// question. ----
	code, data := web(http.MethodPost, "/api/conversations/talk", map[string]any{
		"project": pr.Name, "issue": issueID, "text": heicFeedback,
		"expected_wait_id": q1, "request_id": "web-heic-1",
	})
	if code != http.StatusOK {
		t.Fatalf("HEIC supplement HTTP %d: %s", code, data)
	}
	heicComment := waitRawUserComment("HEIC supplement comment", heicFeedback)
	if heicComment.QuestionID != "" || len(heicComment.Options) != 0 {
		t.Fatalf("ordinary HEIC comment was bound as an answer: %+v", heicComment)
	}
	// A second ordinary supplement through the Web talk entry carries the
	// wait identity the console saw (expected_wait_id), but no question_id,
	// so it is still a supplement rather than an answer.
	code, data = web(http.MethodPost, "/api/conversations/talk", map[string]any{
		"project": pr.Name, "issue": issueID, "text": webFeedback,
		"expected_wait_id": q1, "request_id": "web-feedback-1",
	})
	if code != http.StatusOK {
		t.Fatalf("Web supplement HTTP %d: %s", code, data)
	}
	webComment := waitRawUserComment("Web supplement", webFeedback)
	if webComment.QuestionID != "" {
		t.Fatalf("ordinary Web comment was bound as an answer: %+v", webComment)
	}
	it, raw = rawDiscussion()
	if it.Status != "running" || it.QuestionID != q1 || it.Detail != questionText {
		t.Fatalf("ordinary comments cleared the live question: %+v", it)
	}
	if msg := findLeadComment(raw, q1); msg == nil || strings.Join(msg.Options, "|") != optionA+"|"+optionB {
		t.Fatalf("ordinary comments changed the question options: %+v", msg)
	}
	viewItem, viewMsgs := readDiscussion()
	if viewItem.Status != "running" || viewItem.QuestionID != q1 {
		t.Fatalf("Web pending indicator changed after ordinary comments: %+v", viewItem)
	}
	seenHeic, seenWeb := false, false
	for _, c := range viewMsgs {
		if c.Role != "user" {
			continue
		}
		if c.Text == heicFeedback {
			seenHeic = true
			if c.QuestionID != "" || len(c.Options) != 0 {
				t.Fatalf("Web view bound the ordinary HEIC comment as an answer: %+v", c)
			}
		}
		if c.Text == webFeedback {
			seenWeb = true
			if c.QuestionID != "" {
				t.Fatalf("Web view bound the ordinary Web comment as an answer: %+v", c)
			}
		}
	}
	if !seenHeic || !seenWeb {
		t.Fatalf("Web discussion missing ordinary feedback: HEIC=%v Web=%v messages=%+v", seenHeic, seenWeb, viewMsgs)
	}
	// Cover at least one complete real Team comment poll (10s) with the
	// supplements present: neither may end the wait or start Lead turn 2.
	time.Sleep(11 * time.Second)
	if p2, ok := leadPrompt(2); ok {
		t.Fatalf("ordinary HEIC/Web comments woke the real Team wait and started Lead turn 2:\n%s", p2)
	}
	if evs := answeredEvents(); len(evs) != 0 {
		t.Fatalf("ordinary comments produced a real lead.answered event: %+v", evs)
	}

	// ---- Explicit bound answer B through Web HTTP: one user comment bound
	// to Q1 ends that question, and the real Team records answered for Q1. ----
	actionB := map[string]any{
		"project": pr.Name, "issue": issueID, "action": "reply", "text": optionB,
		"question_id": q1, "expected_status": "running", "expected_wait_id": q1,
		"request_id": "web-answer-b",
	}
	code, data = web(http.MethodPost, "/api/actions", actionB)
	if code != http.StatusOK {
		t.Fatalf("bound option B answer HTTP %d: %s", code, data)
	}
	answerB := waitRawUserComment("bound option B answer", optionB)
	if answerB.QuestionID != q1 || answerB.RequestID != "web-answer-b" || len(answerB.Options) != 0 {
		t.Fatalf("bound option B comment = %+v", answerB)
	}
	waitHTTPItem("bound answer clears the live question", func(it p.Item) bool {
		return it.Status == "running" && it.QuestionID == ""
	})
	leadTurn2 := waitLeadTurn(2)
	for _, want := range []string{questionText, heicFeedback, webFeedback, optionB} {
		if !strings.Contains(leadTurn2, want) {
			t.Fatalf("Lead turn 2 did not see %q after the bound answer:\n%s", want, leadTurn2)
		}
	}
	var answered []p.Event
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		answered = answeredEvents()
		if len(answered) >= 1 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if len(answered) != 1 || answered[0].Agent != "lead" || answered[0].Role != "lead" ||
		answered[0].To != q1 || answered[0].Text != "Human reply received" {
		t.Fatalf("expected exactly the real Team answered event for Q1 %q, got %+v", q1, answered)
	}
	_, raw = rawDiscussion()
	var heicCount, webCount, answerCount int
	for _, c := range raw {
		if c.Role != "user" {
			continue
		}
		switch c.Text {
		case heicFeedback:
			heicCount++
		case webFeedback:
			webCount++
		case optionB:
			answerCount++
		}
	}
	if heicCount != 1 || webCount != 1 || answerCount != 1 {
		t.Fatalf("comment counts after B: HEIC=%d Web=%d B=%d comments=%+v", heicCount, webCount, answerCount, raw)
	}

	// ---- Lead asks a replacement question Q2 after reading Q1's answer. ----
	q2Item := waitHTTPItem("replacement Lead question", func(it p.Item) bool {
		return it.Status == "running" && it.QuestionID != "" && it.QuestionID != q1 && it.Detail == question2
	})
	q2 := q2Item.QuestionID
	_, raw = rawDiscussion()
	q2Msg := findLeadComment(raw, q2)
	if q2Msg == nil || q2Msg.Text != question2 || strings.Join(q2Msg.Options, "|") != optionQ2A+"|"+optionQ2B {
		t.Fatalf("Q2 message/options = %+v", q2Msg)
	}

	// A lost-response replay of the old bound action returns idempotent 200
	// but writes nothing and leaves Q2 live; a fresh stale answer to Q1 is
	// refused with 409 and also leaves Q2 live.
	commentsBefore := len(raw)
	code, data = web(http.MethodPost, "/api/actions", actionB)
	if code != http.StatusOK {
		t.Fatalf("lost-response replay of Q1 answer HTTP %d: %s", code, data)
	}
	it, raw = rawDiscussion()
	if it.QuestionID != q2 || len(raw) != commentsBefore {
		t.Fatalf("replay of old Q1 answer changed Q2 or wrote again: item=%+v comments=%d want %d", it, len(raw), commentsBefore)
	}
	stale := map[string]any{
		"project": pr.Name, "issue": issueID, "action": "reply", "text": optionB,
		"question_id": q1, "expected_status": "running", "expected_wait_id": q1,
		"request_id": "web-answer-old-q1",
	}
	code, data = web(http.MethodPost, "/api/actions", stale)
	if code != http.StatusConflict {
		t.Fatalf("fresh stale Q1 answer HTTP %d: %s", code, data)
	}
	it, raw = rawDiscussion()
	if it.QuestionID != q2 || len(raw) != commentsBefore {
		t.Fatalf("stale Q1 answer cleared Q2 or wrote a comment: item=%+v comments=%d want %d", it, len(raw), commentsBefore)
	}

	// Concurrent duplicate answers to Q2 must produce one comment/effect at
	// most: one request wins, any loser is refused or deduplicated, and Q2
	// is cleared once.
	type actionResult struct {
		code int
		body []byte
		err  error
	}
	results := make(chan actionResult, 2)
	var wg sync.WaitGroup
	for _, rid := range []string{"web-answer-q2-a", "web-answer-q2-b"} {
		wg.Add(1)
		go func(rid string) {
			defer wg.Done()
			body := map[string]any{
				"project": pr.Name, "issue": issueID, "action": "reply", "text": optionQ2B,
				"question_id": q2, "expected_status": "running", "expected_wait_id": q2,
				"request_id": rid,
			}
			code, data, err := doWeb(http.MethodPost, "/api/actions", body)
			results <- actionResult{code: code, body: data, err: err}
		}(rid)
	}
	wg.Wait()
	close(results)
	okCount := 0
	for res := range results {
		if res.err != nil {
			t.Fatal(res.err)
		}
		switch res.code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
		default:
			t.Fatalf("concurrent Q2 answer HTTP %d: %s", res.code, res.body)
		}
	}
	if okCount != 1 {
		t.Fatalf("concurrent Q2 answers accepted %d times, want exactly 1", okCount)
	}
	_, raw = rawDiscussion()
	var q2Answers int
	for _, c := range raw {
		if c.Role == "user" && c.Text == optionQ2B && c.QuestionID == q2 {
			q2Answers++
		}
	}
	if q2Answers != 1 {
		t.Fatalf("concurrent Q2 answers wrote %d bound comments, want 1: %+v", q2Answers, raw)
	}
	waitHTTPItem("concurrent Q2 answer clears Q2 once", func(it p.Item) bool {
		return it.Status == "running" && it.QuestionID == ""
	})
	leadTurn3 := waitLeadTurn(3)
	for _, want := range []string{question2, optionQ2B, heicFeedback, optionB} {
		if !strings.Contains(leadTurn3, want) {
			t.Fatalf("Lead turn 3 did not see %q:\n%s", want, leadTurn3)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		answered = answeredEvents()
		if len(answered) >= 2 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if len(answered) != 2 {
		t.Fatalf("expected exactly two real Team answered events, got %+v", answered)
	}
	targets := map[string]int{}
	for _, ev := range answered {
		if ev.Agent != "lead" || ev.Role != "lead" || ev.Text != "Human reply received" {
			t.Fatalf("unexpected answered event: %+v", ev)
		}
		targets[ev.To]++
	}
	if targets[q1] != 1 || targets[q2] != 1 || len(targets) != 2 {
		t.Fatalf("answered event targets = %v, want Q1 %q and Q2 %q once each", targets, q1, q2)
	}

	// ---- Follow-up question Q3: the only answer path is the real signed
	// Feishu question card callback. The card bind must carry the live
	// wait id, the server (not any fixture-written event) ends the
	// question, and the real Team itself records answered and starts the
	// Lead's final turn with the card feedback visible. ----
	q3Item := waitHTTPItem("follow-up Lead question", func(it p.Item) bool {
		return it.Status == "running" && it.QuestionID != "" && it.QuestionID != q2 && it.Detail == question3
	})
	q3 := q3Item.QuestionID
	questionCard := waitFeishuCard(question3)
	if !strings.Contains(questionCard, `"wait_id":"`+q3+`"`) || !strings.Contains(questionCard, `"action":"reply"`) {
		t.Fatalf("Feishu question card is not signed for the live question %q: %s", q3, questionCard)
	}
	// Drive one real signed card.action.trigger callback through the public
	// webhook, reusing the card JSON 2.0 shape the connector emitted.
	type cardElement struct {
		Tag       string
		Behaviors []struct{ Value json.RawMessage }
		Elements  []cardElement
	}
	var doc struct {
		Body struct{ Elements []cardElement }
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(questionCard, "card:")), &doc); err != nil {
		t.Fatal(err)
	}
	var bind json.RawMessage
	var optionBind json.RawMessage
	var walk func(els []cardElement)
	walk = func(els []cardElement) {
		for _, el := range els {
			if el.Tag != "button" {
				walk(el.Elements)
				continue
			}
			for _, b := range el.Behaviors {
				var v struct{ Action, Option string }
				if err := json.Unmarshal(b.Value, &v); err != nil {
					t.Fatal(err, string(b.Value))
				}
				// #1065: a question card carries both one-click option buttons
				// (reply binds naming their Option) and the free-input form's
				// reply bind without an Option. The free-input answer below
				// must use the latter; the option bind stays asserted as the
				// card's own one-click credential.
				if v.Action != "reply" {
					continue
				}
				if v.Option != "" {
					optionBind = b.Value
				} else if bind == nil {
					bind = b.Value
				}
			}
		}
	}
	walk(doc.Body.Elements)
	if bind == nil {
		t.Fatalf("no signed free-input reply button on the question card: %s", questionCard)
	}
	if optionBind == nil {
		t.Fatalf("question card carries no signed one-click option buttons: %s", questionCard)
	}
	callback := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id": "evt_q3", "app_id": "app", "token": "verify",
			"event_type": "card.action.trigger",
		},
		"event": map[string]any{
			"operator": map[string]string{"open_id": "uid"},
			"context":  map[string]string{"open_chat_id": "group", "open_message_id": "om_reply_q3"},
			"action": map[string]any{
				"value":      bind,
				"form_value": map[string]string{"feedback": cardAnswer3},
			},
		},
	}
	cbBody, err := json.Marshal(callback)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(srv.URL+"/feishu/webhook", "application/json", bytes.NewReader(cbBody))
	if err != nil {
		t.Fatal(err)
	}
	ack, readErr := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK || readErr != nil ||
		!bytes.Contains(ack, []byte(`"type":"raw"`)) || bytes.Contains(ack, []byte(`"behaviors"`)) {
		t.Fatalf("card callback did not return the immediate non-actionable card: HTTP %d %v %s", res.StatusCode, err, ack)
	}
	cardComment := waitRawUserComment("Feishu signed card answer", cardAnswer3)
	if cardComment.Role != "user" || cardComment.QuestionID != q3 || cardComment.RequestID != "card-evt_q3" {
		t.Fatalf("Feishu card answer was not bound to the live question: %+v", cardComment)
	}
	waitFeishuPatch("om_reply_q3")
	waitHTTPItem("card answer clears the follow-up question", func(it p.Item) bool {
		return it.Status == "running" && it.QuestionID == ""
	})
	leadTurn4 := waitLeadTurn(4)
	for _, want := range []string{question3, cardAnswer3, question2, optionQ2B, heicFeedback} {
		if !strings.Contains(leadTurn4, want) {
			t.Fatalf("Lead turn 4 did not see %q after the Feishu card answer:\n%s", want, leadTurn4)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		answered = answeredEvents()
		if len(answered) >= 3 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if len(answered) != 3 {
		t.Fatalf("expected exactly three real Team answered events, got %+v", answered)
	}
	targets = map[string]int{}
	for _, ev := range answered {
		if ev.Agent != "lead" || ev.Role != "lead" || ev.Text != "Human reply received" {
			t.Fatalf("unexpected answered event: %+v", ev)
		}
		targets[ev.To]++
	}
	if targets[q1] != 1 || targets[q2] != 1 || targets[q3] != 1 || len(targets) != 3 {
		t.Fatalf("answered event targets = %v, want Q1 %q, Q2 %q and Q3 %q once each", targets, q1, q2, q3)
	}

	// Lead turn 4 finishes with cv_no_changes after reading the real
	// answers, the last one consumed from the signed Feishu card. The
	// claim token is read from its lease while the run still holds it: the
	// end-of-run notice is announced with the deterministic request id
	// hash(<claim>, "finish"), which correlates every end-of-run channel
	// write in the Server's durable channel audit.
	leaseDir := filepath.Join(archive, "leases")
	var claimKey string
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if ents, err := os.ReadDir(leaseDir); err == nil {
			for _, e := range ents {
				if strings.HasSuffix(e.Name(), ".json") {
					claimKey = strings.TrimSuffix(e.Name(), ".json")
				}
			}
		}
		if claimKey != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if claimKey == "" {
		t.Fatal("no live claim lease before the run finished")
	}
	finishSum := sha256.Sum256([]byte(claimKey + "\x00finish"))
	finishReq := hex.EncodeToString(finishSum[:])
	select {
	case <-runnerDone:
		runnerExited = true
		if runnerErr != nil {
			t.Fatalf("real Team run failed after explicit answers: %v", runnerErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("real Team run did not finish after the explicit answers")
	}
	// Drain the connector's end-of-run asynchronous Feishu writes by the
	// real completion signal: the finish announcement's stable request id
	// must have its topic reply, final progress-card patch and terminal
	// work-order action-card fact in the Server's durable channel audit —
	// no duration inference — while the provider and TempDirs are alive.
	waitFeishuFinished(finishReq, issueID)
	final, err := desk.Item(ctx, pr.Name, issueID)
	if err != nil || final.Status != "closed" || final.Progress.NeedsAction || !final.Issue.Closed || final.PR.Merged || !strings.Contains(final.Detail, "HEIC") {
		t.Fatalf("the answered no-change issue should close without another human action: %+v %v", final, err)
	}
}
