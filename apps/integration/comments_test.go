package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// deliverySummarySignal wraps the concrete *server.Server (not the
// protocol.Desk interface) so every optional capability the Connector
// checks for — IntakeArchive, the decision-event source, the deferred
// message hook — stays promoted from the real Server; only PreserveAudit
// is observed. It signals after the real Server call returned an archived
// result for the exact delivered-summary fact, so the signal marks a
// completed audit write rather than mere filesystem visibility.
type deliverySummarySignal struct {
	*server.Server
	project     string
	summarySent chan struct{}
}

func (s *deliverySummarySignal) PreserveAudit(ctx context.Context, e p.Event) p.AuditWriteResult {
	res := s.Server.PreserveAudit(ctx, e)
	if res.Outcome == p.AuditArchived && e.Project == s.project && e.Issue == "" &&
		e.Audit != nil && e.Audit.Entry == "delivery_summary_send" &&
		e.Audit.Outcome == "sent" && e.Audit.MessageID == "om_reply" &&
		strings.HasPrefix(e.Audit.Effect, "deliverysummary=") {
		select {
		case s.summarySent <- struct{}{}:
		default:
		}
	}
	return res
}

// Only Feishu and model responses are simulated. Use a real project and the
// public web, webhook and claim endpoints throughout the conversation.
func TestFeishuIssueCommentsAcrossChannels(t *testing.T) {
	pr := repo(t)
	pr.Manual = true
	archive := t.TempDir()
	real, _ := open(t, pr, archive)
	desk := &deliverySummarySignal{Server: real, project: pr.Name, summarySent: make(chan struct{}, 1)}
	replies := make(chan string, 16)
	var downloads, progressPosts, anchorPosts atomic.Int32
	progress := make(chan string, 16)
	releasePatch := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releasePatch) })
	var firstPatch atomic.Bool
	fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"test","expire":3600}`)
		case "/open-apis/im/v1/messages/om_progress":
			var m struct{ Content string }
			if r.Method != http.MethodPatch || json.NewDecoder(r.Body).Decode(&m) != nil || !json.Valid([]byte(m.Content)) {
				t.Error("expected progress update on the original card")
				return
			}
			progress <- m.Content
			if firstPatch.CompareAndSwap(false, true) {
				// Keep the progress PATCH in flight across the user's reply,
				// Team handoff and signed action delivery, then rate-limit it.
				select {
				case <-releasePatch:
					http.Error(w, "slow progress", http.StatusTooManyRequests)
				case <-r.Context().Done():
					t.Error("progress timed out before the original conversation could continue")
				}
				return
			}
			fmt.Fprint(w, `{"code":0}`)
		case "/open-apis/im/v1/messages/om_resume", "/open-apis/im/v1/messages/om_approve", "/open-apis/im/v1/messages/om_reply":
			var m struct{ Content string }
			if r.Method != http.MethodPatch || json.NewDecoder(r.Body).Decode(&m) != nil || !json.Valid([]byte(m.Content)) {
				t.Error("expected original card update")
				return
			}
			replies <- filepath.Base(r.URL.Path) + ":" + m.Content
			fmt.Fprint(w, `{"code":0}`)
		case "/open-apis/im/v1/messages/m2/resources/file_v2_note":
			if r.Method != "GET" || r.URL.Query().Get("type") != "file" {
				t.Error("unexpected file request")
			}
			downloads.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			fmt.Fprint(w, "private attachment")
		case "/open-apis/im/v1/messages":
			// #1142 the issue's dedicated auto topic is anchored by exactly one
			// top-level POST into the bound group chat; the demand conversation
			// (chat "group", root "topic") only ever receives the creation
			// receipt. A strict count here keeps the RootPending dedup visible:
			// a retry would mean a second topic anchor for the same issue.
			if r.Method != http.MethodPost || r.URL.Query().Get("receive_id_type") != "chat_id" {
				t.Errorf("unexpected method/query for topic anchor: %s %s", r.Method, r.URL.RawQuery)
				return
			}
			var anchor struct {
				ReceiveID string `json:"receive_id"`
				MsgType   string `json:"msg_type"`
				Content   string `json:"content"`
				UUID      string `json:"uuid"`
			}
			if json.NewDecoder(r.Body).Decode(&anchor) != nil || anchor.ReceiveID != "group" ||
				anchor.MsgType != "text" || anchor.UUID == "" || !json.Valid([]byte(anchor.Content)) {
				t.Errorf("invalid auto-topic anchor: %+v", anchor)
				return
			}
			if n := anchorPosts.Add(1); n != 1 {
				t.Errorf("auto-topic anchor was POSTed %d times", n)
			}
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_auto"}}`)
		case "/open-apis/im/v1/messages/topic/reply", "/open-apis/im/v1/messages/om_auto/reply":
			// #1142 replies split by destination topic: the demand topic root
			// "topic" only ever carries the text creation receipt, while every
			// execution notice — progress cards, question cards, alerts and the
			// completion notice — replies into the dedicated "om_auto" topic.
			inAuto := r.URL.Path == "/open-apis/im/v1/messages/om_auto/reply"
			var m struct {
				Content string
				Type    string `json:"msg_type"`
			}
			var c struct{ Text string }
			if json.NewDecoder(r.Body).Decode(&m) != nil || json.Unmarshal([]byte(m.Content), &c) != nil {
				t.Error("invalid reply")
				return
			}
			if !inAuto && m.Type == "interactive" {
				t.Errorf("demand topic received an execution card: %s", m.Content)
				http.Error(w, "execution card on demand topic", http.StatusBadRequest)
				return
			}
			if m.Type != "interactive" {
				if !inAuto && !strings.Contains(c.Text, "已创建") {
					t.Errorf("demand topic received a non-receipt text: %s", c.Text)
					http.Error(w, "non-receipt text on demand topic", http.StatusBadRequest)
					return
				}
				replies <- c.Text
				fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_text"}}`)
				return
			}
			if strings.Contains(m.Content, "当前无需你操作") || strings.Contains(m.Content, "需要你拍板") {
				if progressPosts.Add(1) != 1 {
					t.Error("progress was reposted")
				}
				progress <- m.Content
				fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_progress"}}`)
				return
			}
			replies <- "card:" + m.Content
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_reply"}}`)
		case "/open-apis/im/v1/chats/group/members":
			// #999 display-name lookup: this strict integration fake serves
			// an empty member list so labels degrade to tails.
			fmt.Fprint(w, `{"code":0,"data":{"items":[],"has_more":false}}`)
		case "/open-apis/im/v1/messages/om_auto/reactions":
			// The completion notice now fires at the afterMerge transition, so
			// the connector's ✅ topic reaction (#624) lands within the test's
			// lifetime; the strict fake acknowledges the bounded attempt.
			if r.Method != http.MethodPost {
				t.Errorf("unexpected method %s for %s", r.Method, r.URL.Path)
				return
			}
			fmt.Fprint(w, `{"code":0}`)
		default:
			t.Errorf("unexpected Feishu route %s", r.URL.Path)
		}
	}))
	defer fs.Close()
	defer unblock()
	var invocations atomic.Int32
	// #1017 the model process runs inside the fsbox boundary: host paths
	// are not writable, so invocations are recorded through the localhost
	// test sink that the sandbox's inherited network already authorizes.
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/invoked" {
			http.NotFound(w, r)
			return
		}
		invocations.Add(1)
		fmt.Fprint(w, "ok")
	}))
	defer sink.Close()
	script := "curl -fsS --noproxy '*' " + sink.URL + "/invoked >/dev/null\n"
	model := fake(t, t.TempDir(), "chat", script+`input=$(cat)
case "$CLICKVIBE_TOOLS" in
 *cv_authorize_issue*) name=cv_authorize_issue; args='{}';;
 *cv_create_issue*)
   curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
   name=cv_create_issue; args='{"title":"选图标","body":"实现图标"}';;
 *) exit 12;;
esac
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$name"'","arguments":'"$args"'}}' "$CLICKVIBE_MCP" >/dev/null
`)
	registry := intakeapi.NewRegistry("separate")
	callbacks := httptest.NewServer(registry)
	defer callbacks.Close()
	discussion := httptest.NewServer(intake.Handler(intake.Config{DataDir: t.TempDir(), Server: callbacks.URL, Model: model}, "separate"))
	defer discussion.Close()
	ui, err := connector.New(desk, connector.Config{Registry: registry, Token: "separate", Intake: connector.Endpoint{URL: discussion.URL}, Feishu: connector.FeishuConfig{
		AppID: "app", AppSecret: "secret", VerificationToken: "verify", Project: pr.Name, BaseURL: fs.URL, AllowedUsers: []string{"uid"}, Approvers: []string{"uid"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(desk.Handler("exec", "admin", "pw", ui))
	defer srv.Close()
	send := func(id, text string) {
		t.Helper()
		kind := "text"
		c, _ := json.Marshal(map[string]string{"text": text})
		if id == "m2" {
			kind = "post"
			c = []byte(fmt.Sprintf(`{"zh_cn":{"content":[[{"tag":"text","text":%q},{"tag":"file","file_key":"file_v2_note","file_name":"private.txt"}]]}}`, text))
		}
		b := fmt.Sprintf(`{"header":{"token":"verify","event_id":%q,"event_type":"im.message.receive_v1"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"uid"}},"message":{"message_id":%q,"root_id":"topic","chat_id":"group","chat_type":"group","message_type":%q,"content":%q}}}`, id, id, kind, c)
		r, e := http.Post(srv.URL+"/feishu/webhook", "application/json", bytes.NewBufferString(b))
		if e != nil {
			t.Fatal(e)
		}
		r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatal(r.Status)
		}
	}
	receive := func(want string) string {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			select {
			case got := <-replies:
				if strings.Contains(got, want) {
					return got
				}
				// An answer card emitted after an ordinary comment is not a
				// text notice; only card expectations inspect card messages.
				if strings.HasPrefix(got, "card:") && !strings.HasPrefix(want, "card:") {
					continue
				}
				t.Fatalf("Feishu wanted %q, got %q", want, got)
			case <-deadline:
				t.Fatal("Feishu reply timed out", want)
				return ""
			}
		}
	}
	// cardElement mirrors the Feishu card JSON 2.0 nodes: buttons carry
	// signed behaviors, form containers nest more elements.
	type cardElement struct {
		Tag       string
		Behaviors []struct{ Value json.RawMessage }
		Elements  []cardElement
	}
	// clickCard drives one real signed card callback through the public
	// webhook, with optional form fields. It returns the in-place patch of
	// the clicked card.
	clickCard := func(card, action string, form map[string]string) string {
		t.Helper()
		var doc struct {
			Body struct {
				Elements []cardElement
			}
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(card, "card:")), &doc); err != nil {
			t.Fatal(err)
		}
		// #668 prepends decision facts to approval cards, so the signed
		// button is no longer the first element: search by action instead.
		var value json.RawMessage
		var walk func(els []cardElement)
		walk = func(els []cardElement) {
			for _, el := range els {
				if el.Tag != "button" {
					walk(el.Elements)
					continue
				}
				for _, b := range el.Behaviors {
					var v struct{ Action string }
					if err := json.Unmarshal(b.Value, &v); err != nil {
						t.Fatal(err, string(b.Value))
					}
					if v.Action == action && value == nil {
						value = b.Value
					}
				}
			}
		}
		walk(doc.Body.Elements)
		if value == nil {
			t.Fatalf("no signed %q button on card: %s", action, card)
		}
		actionPayload := map[string]any{"value": value}
		if form != nil {
			actionPayload["form_value"] = form
		}
		event := map[string]any{
			"schema": "2.0",
			"header": map[string]any{
				"event_id": "evt_" + action, "app_id": "app", "token": "verify",
				"event_type": "card.action.trigger",
			},
			"event": map[string]any{
				"operator": map[string]string{"open_id": "uid"},
				"context":  map[string]string{"open_chat_id": "group", "open_message_id": "om_" + action},
				"action":   actionPayload,
			},
		}
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.Post(srv.URL+"/feishu/webhook", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		ack, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 || !bytes.Contains(ack, []byte(`"type":"raw"`)) || bytes.Contains(ack, []byte(`"behaviors"`)) {
			t.Fatalf("expected immediate non-actionable card, got %s %v", ack, err)
		}
		return receive("om_" + action + ":")
	}
	ctx := t.Context()
	send("m1", "私聊草稿已确认，可以开始了")
	receive("等待 Team 领取")
	discussion.Close() // Stop Intake before the first Lead interaction.
	j, err := desk.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	cli := node.NewClient(srv.URL, "exec", j.Claim, t.TempDir())
	if err := cli.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team.start"}); err != nil {
		t.Fatal(err)
	}
	receive("开始干活")
	expectProgress := func(want string) {
		t.Helper()
		deadline := time.After(12 * time.Second)
		for {
			select {
			case card := <-progress:
				for _, hidden := range []string{j.Claim, j.Branch, "私聊草稿", "用绿色还是蓝色", "private attachment", "behaviors"} {
					if hidden != "" && strings.Contains(card, hidden) {
						t.Fatalf("unexpected progress content: %s", card)
					}
				}
				if strings.Contains(card, want) {
					return
				}
			case <-deadline:
				t.Fatalf("progress card never showed %q", want)
			}
		}
	}
	expectProgress("当前无需你操作")
	const question = "用绿色还是蓝色？"
	const answer = "第二个，浅一些"
	const cardAnswer = "明确答复：浅一些"
	if err = cli.Comment(ctx, p.Comment{RequestID: "ask123", Role: "lead", Text: question, NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	if alert := receive(question); !strings.HasPrefix(alert, "🟠 等待你答复") || !strings.Contains(alert, "#"+j.Issue.ID) ||
		!strings.Contains(alert, "答复卡片") || !strings.Contains(alert, "普通话题留言") || !strings.Contains(alert, "Web Console") {
		t.Fatal(alert)
	}
	questionCard := receive("card:")
	if !strings.Contains(questionCard, question) || !strings.Contains(questionCard, `"action":"reply"`) || !strings.Contains(questionCard, `"wait_id":"ask123"`) {
		t.Fatalf("question card must expose the bound reply form: %s", questionCard)
	}
	if it, cs, err := desk.Discussion(ctx, pr.Name, j.Issue.ID); err != nil || it.Status != "running" || it.QuestionID != "ask123" || it.Detail != question || len(cs) != 1 || cs[0].RequestID != it.QuestionID {
		t.Fatal("missing live question", it, cs, err)
	}
	expectProgress("需要你拍板")
	// 普通飞书文字自 #999 起是私有讨论轮次，不再写评论；补充留言改走
	// Web 工单页的显式发送入口（discussion 已停用也不影响该路径）。
	webTalk := func(id, text string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"project": pr.Name, "issue": j.Issue.ID, "text": text, "request_id": id})
		req, _ := http.NewRequest("POST", srv.URL+"/api/conversations/talk", bytes.NewReader(payload))
		req.SetBasicAuth("admin", "pw")
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("web supplement %s: %v %v", id, err, res)
		}
		res.Body.Close()
	}
	webTalk("supplement-1", answer)
	var got []p.Comment
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		got, err = cli.Comments(ctx)
		if err != nil || len(got) >= 2 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	// 普通飞书文字（即使带附件）是私有讨论轮次：Intake 停用时附件不下载、
	// 输入保留、不写评论；评论文本经 Web 显式补充入口到达。
	if err != nil || downloads.Load() != 0 || len(got) != 2 || got[0].Text != question || got[1].Text != answer || got[1].Role != "user" || got[1].QuestionID != "" {
		t.Fatal(err, got, downloads.Load())
	}
	// An ordinary Feishu reply (even with an attachment) is a supplement:
	// it adds its comment but leaves the live question and its options.
	if it, err := desk.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.QuestionID != "ask123" || it.Status != "running" {
		t.Fatal("plain Feishu reply cleared the live question", it, err)
	}
	// No refreshed answer card is emitted for an ordinary reply: the card
	// stays bound to ask123 exactly as delivered; only its signed form decides.
	select {
	case extra := <-replies:
		t.Fatalf("ordinary reply must not emit a new card: %s", extra)
	case <-time.After(200 * time.Millisecond):
	}
	if err = cli.Comment(ctx, p.Comment{RequestID: "lead-reply", Role: "lead", Text: "收到，改用浅蓝色"}); err != nil {
		t.Fatal(err)
	}
	if msg := receive("浅蓝色"); strings.Contains(msg, "等待你答复") {
		t.Fatal("ordinary progress was marked as a question", msg)
	}
	if it, err := desk.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.QuestionID != "ask123" || it.Status != "running" {
		t.Fatal("ordinary Lead comment cleared the live question", it, err)
	}
	// Only the signed Feishu answer card submits a bound reply to the exact
	// question it showed; the server (not a manually written answered event)
	// ends that question.
	if result := clickCard(questionCard, "reply", map[string]string{"feedback": cardAnswer}); !strings.Contains(result, "已提交答复") {
		t.Fatal(result)
	}
	if it, err := desk.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.QuestionID != "" || it.Status != "running" {
		t.Fatal("signed Feishu answer did not clear the question", it, err)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/issues/discussion?project="+pr.Name+"&issue="+j.Issue.ID, nil)
	req.SetBasicAuth("admin", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(data, []byte(question)) || bytes.Count(data, []byte(answer)) != 1 || bytes.Count(data, []byte(cardAnswer)) != 1 || bytes.Contains(data, []byte("私聊草稿")) || bytes.Contains(data, []byte("private")) {
		t.Fatal(err, string(data))
	}
	got, err = cli.Comments(ctx)
	if err != nil || len(got) != 4 || got[3].Text != cardAnswer || got[3].QuestionID != "ask123" {
		t.Fatal(got, err)
	}
	if err = desk.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "缺少最终图标", FeedbackDigest: p.FeedbackDigest(p.Transcript(got))}); err != nil {
		t.Fatal(err)
	}
	receive("缺少最终图标")
	// #999: the needs_input answer card arrives with the state change; a
	// plain follow-up no longer re-renders a status reply in the topic.
	resume := receive("card:")
	unblock()
	webTalk("resume-ask", "恢复，批准合并")
	it, err := desk.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "needs_input" {
		t.Fatal(err, it)
	}
	// Drive the real signed buttons through the public webhook. A callback
	// updates its own card, never the thread root or a second message.
	click := func(card, action string) string {
		return clickCard(card, action, nil)
	}
	if result := click(resume, "resume"); !strings.Contains(result, "恢复") {
		t.Fatal(result)
	}
	next, err := desk.Claim(ctx)
	if err != nil || next.Issue.ID != j.Issue.ID || next.Claim == "" {
		t.Fatal(err, next)
	}
	if err := desk.Finish(ctx, next.Claim, featureResult(t, next)); err != nil {
		t.Fatal(err)
	}
	// The approval notice (#783) precedes the release's own finish line,
	// and both carry 等待批准: skip the text lines until the approval card
	// arrives, whichever route delivered them.
	seenApproval, card := false, ""
	for i := 0; i < 5 && card == ""; i++ {
		var got string
		select {
		case got = <-replies:
		case <-time.After(15 * time.Second):
			t.Fatal("Feishu approval card timed out")
		}
		if strings.Contains(got, "card:") {
			card = got
		} else if strings.Contains(got, "等待批准") {
			seenApproval = true
		}
	}
	if !seenApproval || card == "" {
		t.Fatalf("expected an approval line and card, got approval=%v card=%q", seenApproval, card)
	}
	result := click(card, "approve")
	if !strings.Contains(result, pr.Base) || !strings.Contains(result, "已合并") || !strings.Contains(result, "已完成") {
		t.Fatal(result)
	}
	it, err = desk.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || !it.Issue.Closed || !it.PR.Merged || git(t, pr.Path, "rev-parse", pr.Base) != it.PR.Head {
		t.Fatal(err, it)
	}
	if it.Progress == nil || it.Progress.NeedsAction || it.Progress.Stage != "已完成" || it.Progress.Pulse == "" {
		t.Fatalf("unexpected final progress: %+v", it.Progress)
	}
	expectProgress(it.Progress.Pulse)
	if n := invocations.Load(); n != 2 {
		t.Fatal("expected only pre-issue intake and creation verification", n)
	}
	// #958: the delivery summary settles asynchronously on its own
	// goroutine after the issue closes. Wait for the real
	// Server.PreserveAudit call to finish archiving the exact sent summary
	// fact — the wrapper signals only after that call returns, so the
	// complete archive write (including the index update after the JSON
	// rename) is done before the test returns. After that callback the
	// settle path only updates in-memory delivery slots and card refs
	// (DataDir is empty); no further archive write follows. The summary
	// card itself may interleave with the approval-result receives above;
	// the archived sent fact — not the reply channel — is the authoritative
	// delivery confirmation.
	select {
	case <-desk.summarySent:
	case <-time.After(15 * time.Second):
		t.Fatal("confirmed delivery summary was never archived")
	}
	// The summary send is not the last asynchronous writer: the terminal
	// completion notice callback (topic reply + reaction), the finish-notice
	// clear and queued progress patches may still be settling through the
	// connector and Server. Drain both through their real completion
	// signals while the provider and TempDirs are still alive, so no late
	// background write can race the test's TempDir cleanup.
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelDrain()
	if err := ui.WaitFeishuDrained(drainCtx); err != nil {
		t.Fatalf("Feishu background work did not drain: %v", err)
	}
	if err := desk.WaitBackground(drainCtx); err != nil {
		t.Fatalf("Server background work did not settle: %v", err)
	}
}

func TestWebIssueLifecycleWithoutIntake(t *testing.T) {
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	ui, err := connector.New(desk, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(desk.Handler("exec", "admin", "pw", ui))
	defer srv.Close()
	call := func(path string, input any, output any) {
		t.Helper()
		method := "GET"
		var body bytes.Buffer
		if input != nil {
			method = "POST"
			if err := json.NewEncoder(&body).Encode(input); err != nil {
				t.Fatal(err)
			}
		}
		req, _ := http.NewRequest(method, srv.URL+"/api/"+path, &body)
		req.SetBasicAuth("admin", "pw")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatal(resp.Status, string(b))
		}
		if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
			t.Fatal(err)
		}
	}
	var created struct{ Issue p.Issue }
	// The direct-create endpoint is retired; a formerly valid POST must 404
	// without creating anything.
	retired, _ := json.Marshal(map[string]string{"project": pr.Name, "title": "替换图标", "body": "修改顶部图标"})
	req, _ := http.NewRequest("POST", srv.URL+"/api/issues", bytes.NewReader(retired))
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else if resp.StatusCode != http.StatusNotFound {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatal("retired direct create must 404, got", resp.StatusCode, string(b))
	} else {
		resp.Body.Close()
	}
	// Creating goes through the desk with a fixed request ID: repeating the
	// identical request still yields one issue.
	issue, err := desk.Create(t.Context(), pr.Name, "替换图标", "修改顶部图标", "fixture-direct")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := desk.Create(t.Context(), pr.Name, "替换图标", "修改顶部图标", "fixture-direct"); err != nil || again.ID != issue.ID {
		t.Fatal(err, again)
	}
	created.Issue = issue
	id := created.Issue.ID
	path := "issues/discussion?project=" + pr.Name + "&issue=" + id
	var view struct {
		Item     p.Item
		Messages []p.Comment
	}
	// Poll the desk status only: server notices live in per-channel
	// conversations, not in the issue discussion.
	waitStatus := func(status string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			call(path, nil, &view)
			if view.Item.Status == status {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal(view)
	}
	// Desk-created issues carry no creation comment; the direct-create
	// notification no longer exists.
	waitStatus("available")
	ctx := t.Context()
	j, err := desk.Claim(ctx)
	if err != nil || j.Issue.ID != id {
		t.Fatal(err, j)
	}
	waitStatus("starting")
	for _, eid := range []string{"first", "replay"} {
		if err := desk.Log(ctx, j.Claim, p.Event{Role: "system", Agent: "team", Kind: "start", ID: eid}); err != nil {
			t.Fatal(err)
		}
	}
	waitStatus("running")
	var turn connector.Turn
	call("conversations/talk", map[string]string{"issue": id, "project": pr.Name, "text": "进展如何？"}, &turn)
	if turn.Reply != "" || turn.Item == nil || turn.Item.Status != "running" {
		t.Fatal(turn)
	}
	if err := desk.Act(ctx, p.Action{Project: pr.Name, Issue: id, Action: "pause", Text: "等资源到位"}); err != nil {
		t.Fatal(err)
	}
	waitStatus("paused")
	call("conversations/talk", map[string]string{"issue": id, "project": pr.Name, "text": "恢复"}, &turn)
	if !strings.Contains(turn.Reply, "已暂停") {
		t.Fatal(turn)
	}
	waitStatus("paused")
	_, cs, err := desk.Discussion(ctx, pr.Name, id)
	if err != nil || len(cs) != 2 || cs[0].Text != "进展如何？" || cs[1].Text != "恢复" {
		t.Fatal(err, cs)
	}
}
