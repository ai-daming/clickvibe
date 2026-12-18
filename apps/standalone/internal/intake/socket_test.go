package intake

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
	if _, e := r["B"].approve(context.Background(), job, "2 abc"); e == nil {
		t.Fatal("another group's approval leaked")
	}
	// An unmentioned follow-up must belong to the original topic and sender.
	h := r["B"]
	h.eng.mu.Lock()
	h.eng.lockedConversation("", job.Project, job.Who, job.Chat, job.Root)
	h.eng.mu.Unlock()
	send("followup", "B", "else", "m")
	if len(h.queue) != 1 {
		t.Fatal("lost follow-up in an active conversation")
	}
	if next := <-h.queue; next.Who != job.Who || next.Root != job.Root {
		t.Fatal("follow-up lost original topic")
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
