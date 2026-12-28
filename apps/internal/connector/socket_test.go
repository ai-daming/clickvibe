package connector

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestSocketOnlyRoutesMentionedGroup(t *testing.T) {
	desk := newMockDesk()
	desk.projects = []string{"demo", "second"}
	cfg := SocketConfig{AppID: "example", OpenID: "bot", Groups: map[string]SocketGroup{"A": {Project: "demo", Approvers: []string{"ou_a"}}, "B": {Project: "second"}}}
	r, e := socketRoutes(desk, Config{DataDir: t.TempDir()}, cfg, "very-secret")
	if e != nil {
		t.Fatal(e)
	}
	if r["B"].cfg.Project != "second" || len(r["B"].cfg.Approvers) != 0 || !containsID(r["A"].cfg.Approvers, "ou_a") {
		t.Fatal("incorrect group scope")
	}

	send := func(id, group, bot, root string) {
		text := fsMsgBody("ev-"+id, id, root, group, "group", "user", fsOIDA, "@_user_1 请帮我提需求")
		text = strings.Replace(text, `"header":{`, `"header":{"app_id":"example",`, 1)
		text = strings.Replace(text, `"message":{`, `"message":{"mentions":[{"id":{"open_id":"`+bot+`"}}],`, 1)
		var ev larkim.P2MessageReceiveV1
		if err := json.Unmarshal([]byte(text), &ev); err != nil {
			t.Fatal(err)
		}
		if e := cfg.deliver(r, &ev); e != nil {
			t.Fatal(e)
		}
	}
	send("x", "other", "bot", "")
	send("n", "A", "else", "")
	send("u", "B", "else", "foreign")
	send("m", "B", "bot", "")
	send("m", "B", "bot", "")
	if len(r["A"].queue) != 0 || len(r["B"].queue) != 1 {
		t.Fatal("message routed twice, outside channel or without mention")
	}
	job := <-r["B"].queue
	if job.Project != "second" || job.Root != "m" || job.Text != "请帮我提需求" {
		t.Fatal(job)
	}
	if containsID(r["B"].cfg.Approvers, job.User) {
		t.Fatal("another group's approval leaked")
	}
	// An unmentioned follow-up must belong to the original topic and sender.
	h := r["B"]
	h.eng.mu.Lock()
	c := h.eng.lockedConversation("", job.Project, job.Who, job.Chat, job.Root)
	c.IssueID = "2"
	h.eng.mu.Unlock()
	desk.addItem("second", protocol.Item{Issue: protocol.Issue{ID: "2"}, Status: "approval", PR: protocol.PR{Head: "abc"}})
	job.Text = "同意合入这一版"
	// Plain text is a private Intake round (#999): without an Intake here it
	// fails with the kept-input error and never acts on or comments on the
	// foreign issue.
	_, err := h.eng.TalkByFeishu(t.Context(), FeishuRef{OpenID: job.User, Chat: job.Chat, Root: job.Root}, job.Who, job.Text)
	if err == nil || !strings.Contains(err.Error(), "讨论未启用") {
		t.Fatal("plain text must stay private", err)
	}
	if len(desk.acts) != 0 {
		t.Fatal("another group approved", desk.acts)
	}
	if len(desk.comments) != 0 {
		t.Fatal("plain text must never comment", desk.comments)
	}
	send("followup", "B", "else", "m")
	if len(h.queue) != 1 {
		t.Fatal("lost follow-up in an active conversation")
	}
	if next := <-h.queue; next.Who != job.Who || next.Root != job.Root {
		t.Fatal("follow-up lost original topic")
	}
	// Another group participant can reply on a bound topic without
	// opening the proposer's private conversation.
	var other larkim.P2MessageReceiveV1
	raw := fsMsgBody("ev-b", "b", "m", "B", "group", "user", fsOIDB, "新要求")
	raw = strings.Replace(raw, `"header":{`, `"header":{"app_id":"example",`, 1)
	if err := json.Unmarshal([]byte(raw), &other); err != nil {
		t.Fatal(err)
	}
	if err := cfg.deliver(r, &other); err != nil || len(h.queue) != 1 {
		t.Fatal("bound group follow-up missing", err)
	}
	if next := <-h.queue; next.Who == job.Who || next.Root != job.Root {
		t.Fatal("wrong topic or sender", next)
	}
	if _, err := socketRoutes(desk, Config{Feishu: FeishuConfig{AppID: "also-webhook"}}, cfg, "secret"); err == nil {
		t.Fatal("competing transports accepted")
	}
	if _, err := socketRoutes(desk, Config{}, cfg, ""); err == nil {
		t.Fatal("missing socket credentials accepted")
	}
	cfg.Groups["A"] = SocketGroup{Project: "missing"}
	if _, e := socketRoutes(desk, Config{}, cfg, "secret"); e == nil {
		t.Fatal("accepted bad mapping")
	}
}

func TestSocketAcceptsMediaWhileTopicIsStillQueued(t *testing.T) {
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	cfg := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{"g": {Project: "demo"}}}
	hubs, err := socketRoutes(desk, Config{DataDir: t.TempDir()}, cfg, "fake")
	if err != nil {
		t.Fatal(err)
	}
	h := hubs["g"]
	send := func(id, root, kind, content, user string, mention bool) {
		raw := fsMsgBody("e-"+id, id, root, "g", "group", "user", user, "")
		raw = strings.Replace(raw, `"header":{`, `"header":{"app_id":"app",`, 1)
		if mention {
			raw = strings.Replace(raw, `"message":{`, `"message":{"mentions":[{"id":{"open_id":"bot"}}],`, 1)
		}
		var ev larkim.P2MessageReceiveV1
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatal(err)
		}
		ev.Event.Message.MessageType = &kind
		ev.Event.Message.Content = &content
		if err := cfg.deliver(hubs, &ev); err != nil {
			t.Fatal(err)
		}
	}
	send("start", "", "post", `{"content":[[{"tag":"text","text":"看看这里"},{"tag":"img","image_key":"img_A"}]]}`, fsOIDA, true)
	send("wrong", "start", "file", `{"file_key":"file_other"}`, fsOIDB, false)
	send("file", "start", "file", `{"file_key":"file_B","file_name":"需求.md"}`, fsOIDA, false)
	if len(h.queue) != 2 {
		t.Fatalf("wanted post and matching follow-up before first reply, got %d", len(h.queue))
	}
	job := <-h.queue
	if job.Text != "看看这里" || len(job.Resources) != 1 || job.Resources[0].Key != "img_A" {
		t.Fatal(job)
	}
	if err := h.begin(job); err != nil {
		t.Fatal(err)
	}
	if next := <-h.queue; next.Root != job.Root || next.Who != job.Who || len(next.Resources) != 1 || next.Resources[0].Name != "需求.md" {
		t.Fatal(next)
	}
	send("pic", "start", "image", `{"image_key":"img_C"}`, fsOIDA, false)
	if len(h.queue) != 1 {
		t.Fatal("lost image during download")
	}
}
