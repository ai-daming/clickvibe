package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/intake"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/node"
	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Only Feishu and model responses are simulated. Use a real project and the
// public web, webhook and claim endpoints throughout the conversation.
func TestFeishuIssueCommentsAcrossChannels(t *testing.T) {
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	replies := make(chan string, 6)
	fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"test","expire":3600}`)
		case "/open-apis/im/v1/messages/topic/reply":
			var m struct{ Content string }
			var c struct{ Text string }
			if json.NewDecoder(r.Body).Decode(&m) != nil || json.Unmarshal([]byte(m.Content), &c) != nil {
				t.Error("invalid reply")
				return
			}
			replies <- c.Text
			fmt.Fprint(w, `{"code":0}`)
		default:
			t.Errorf("unexpected Feishu route %s", r.URL.Path)
		}
	}))
	defer fs.Close()
	model := fake(t, t.TempDir(), "chat", `input=$(cat)
case "$CLICKVIBE_TOOLS" in
 *cv_authorize_issue*) name=cv_authorize_issue; args='{}';;
 *cv_create_issue*) name=cv_create_issue; args='{"title":"选图标","body":"实现图标"}';;
 *cv_authorize_action*) name=cv_authorize_action; args='{}';;
 *cv_issue_action*) case "$input" in *绿色*蓝色*第二个*) ;; *) exit 11;; esac
 name=cv_issue_action; args='{"action":"reply","text":"蓝色"}';;
 *) exit 12;;
esac
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$name"'","arguments":'"$args"'}}' "$CLICKVIBE_MCP" >/dev/null
`)
	ui, err := intake.New(desk, intake.Config{Model: model, Feishu: intake.FeishuConfig{
		AppID: "app", AppSecret: "secret", VerificationToken: "verify", Project: pr.Name, BaseURL: fs.URL, AllowedUsers: []string{"uid"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(desk.Handler("exec", "admin", "pw", ui))
	defer srv.Close()
	send := func(id, text string) {
		t.Helper()
		c, _ := json.Marshal(map[string]string{"text": text})
		b := fmt.Sprintf(`{"header":{"token":"verify","event_id":%q,"event_type":"im.message.receive_v1"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"uid"}},"message":{"message_id":%q,"root_id":"topic","chat_id":"group","chat_type":"group","message_type":"text","content":%q}}}`, id, id, c)
		r, e := http.Post(srv.URL+"/feishu/webhook", "application/json", bytes.NewBufferString(b))
		if e != nil {
			t.Fatal(e)
		}
		r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatal(r.Status)
		}
	}
	receive := func(want string) {
		t.Helper()
		select {
		case got := <-replies:
			if !strings.Contains(got, want) {
				t.Fatalf("Feishu wanted %q, got %q", want, got)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("Feishu reply timed out", want)
		}
	}
	ctx := t.Context()
	send("m1", "私聊草稿已确认，可以开始了")
	receive("已创建")
	j, err := desk.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	cli := node.NewClient(srv.URL, "exec", j.Claim, t.TempDir())
	const question = "用绿色还是蓝色？"
	const answer = "第二个，浅一些"
	if err = cli.Comment(ctx, p.Comment{RequestID: "ask123", Role: "lead", Text: question}); err != nil {
		t.Fatal(err)
	}
	receive(question)
	send("m2", answer)
	receive("交给开发团队")
	send("m2", answer)
	got, err := cli.Comments(ctx)
	if err != nil || len(got) != 3 || got[0].Text != question || got[1].Text != answer || got[2].Role != "assistant" {
		t.Fatal(err, got)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/issues/discussion?project="+pr.Name+"&issue="+j.Issue.ID, nil)
	req.SetBasicAuth("admin", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(data, []byte(question)) || bytes.Count(data, []byte(answer)) != 1 || bytes.Contains(data, []byte("私聊草稿")) {
		t.Fatal(err, string(data))
	}
}
