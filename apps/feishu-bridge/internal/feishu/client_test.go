package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// decodeEvent builds an SDK-typed event from a real Feishu-shaped JSON fixture.
func decodeEvent(t *testing.T, raw string) *larkim.P2MessageReceiveV1 {
	t.Helper()
	ev := &larkim.P2MessageReceiveV1{}
	if err := json.Unmarshal([]byte(raw), ev); err != nil {
		t.Fatalf("fixture unmarshal: %v", err)
	}
	return ev
}

const fixtureHeader = `
  "schema": "2.0",
  "header": {
    "event_id": "evt_1",
    "event_type": "im.message.receive_v1",
    "tenant_key": "tk",
    "create_time": "1700000000000"
  }
`

func groupTextFixture(contentJSON string, mentions string) string {
	return `{` + fixtureHeader + `,
  "event": {
    "sender": {
      "sender_id": {"open_id": "ou_human", "user_id": "u1", "union_id": "un1"},
      "sender_type": "user",
      "tenant_key": "tk"
    },
    "message": {
      "message_id": "om_msg1",
      "root_id": "",
      "parent_id": "",
      "create_time": "1700000000000",
      "chat_id": "oc_group1",
      "chat_type": "group",
      "message_type": "text",
      "content": ` + strconvQuote(contentJSON) + `,
      "mentions": ` + mentions + `
    }
  }
}`
}

// textContent serializes a human text into the Feishu text content JSON string.
func textContent(s string) string {
	b, _ := json.Marshal(map[string]string{"text": s})
	return string(b)
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestHandleEventTextMentionAndMarkup(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	content := `<at user_id="ou_bot"></at>请看这个界面 <at user_id="ou_x">小明</at> 里的按钮`
	raw := groupTextFixture(textContent(content), `[
      {"key":"@_user_1","id":{"open_id":"ou_bot"},"id_type":"open_id","mentioned_type":"bot","name":"Bot","tenant_key":"tk"},
      {"key":"@_user_2","id":{"open_id":"ou_x"},"id_type":"open_id","mentioned_type":"user","name":"小明","tenant_key":"tk"}
    ]`)
	var got []Message
	err := c.handleEvent(context.Background(), func(_ context.Context, m Message) error {
		got = append(got, m)
		return nil
	}, decodeEvent(t, raw))
	if err != nil {
		t.Fatalf("handleEvent: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 message, got %d", len(got))
	}
	m := got[0]
	if !m.MentionedBot {
		t.Fatal("want MentionedBot")
	}
	if !m.MentionsOthers {
		t.Fatal("want MentionsOthers for user mention")
	}
	if m.ChatType != "group" {
		t.Fatalf("want ChatType=group, got %q", m.ChatType)
	}
	if strings.Contains(m.Text, "@_user_1") || strings.Contains(m.Text, "@_user_2") {
		t.Fatalf("mention placeholders not removed: %q", m.Text)
	}
	if !strings.Contains(m.Text, `<at user_id="ou_x">小明</at>`) {
		t.Fatalf("bridge at markup not preserved: %q", m.Text)
	}
	if m.Kind != "text" || m.ChatID != "oc_group1" || m.EventID != "evt_1" || m.SenderOpenID != "ou_human" {
		t.Fatalf("unexpected message: %+v", m)
	}
}

func TestHandleEventFiltersSelfAndAppsAndDM(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	calls := 0
	recv := func(context.Context, Message) error { calls++; return nil }

	appMsg := strings.Replace(groupTextFixture(textContent("hi"), `[]`),
		`"sender_type": "user"`, `"sender_type": "app"`, 1)
	selfMsg := strings.Replace(groupTextFixture(textContent("hi"), `[]`), `"ou_human"`, `"ou_bot"`, 1)
	dmRaw := strings.Replace(groupTextFixture(textContent("hi"), `[]`), `"chat_type": "group"`, `"chat_type": "p2p"`, 1)
	dmRaw = strings.Replace(dmRaw, `"chat_id": "oc_group1"`, `"chat_id": "oc_dm"`, 1)

	for name, raw := range map[string]string{"app": appMsg, "self": selfMsg, "dm": dmRaw} {
		if err := c.handleEvent(context.Background(), recv, decodeEvent(t, raw)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if calls != 0 {
		t.Fatalf("expected filtered events, got %d deliveries", calls)
	}

	// Only ChatType=group is supported: unknown/other chat types are dropped.
	c2 := New(Options{AppID: "cli_a", AppSecret: "s"})
	unknownRaw := strings.Replace(groupTextFixture(textContent("done?"), `[]`),
		`"chat_type": "group"`, `"chat_type": "unknown"`, 1)
	if err := c2.handleEvent(context.Background(), recv, decodeEvent(t, unknownRaw)); err != nil {
		t.Fatalf("unknown chat type: %v", err)
	}
	if calls != 0 {
		t.Fatalf("non-group chat must be dropped, got %d deliveries", calls)
	}

	// An actual group topic reply (non-empty root_id, ChatType=group) is a
	// valid in-scope message and must be delivered exactly once.
	topicRaw := strings.Replace(groupTextFixture(textContent("done?"), `[]`),
		`"root_id": ""`, `"root_id": "om_root1"`, 1)
	cGroup := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	var topicMsg *Message
	if err := cGroup.handleEvent(context.Background(), func(_ context.Context, m Message) error {
		topicMsg = &m
		return nil
	}, decodeEvent(t, topicRaw)); err != nil {
		t.Fatalf("topic: %v", err)
	}
	if topicMsg == nil || topicMsg.RootID != "om_root1" || topicMsg.ChatType != "group" {
		t.Fatalf("group topic reply must be delivered, got %+v", topicMsg)
	}

	// Missing mandatory identifiers: no callback at all.
	c3 := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	noChat := strings.Replace(groupTextFixture(textContent("hi"), `[]`), `"chat_id": "oc_group1"`, `"chat_id": ""`, 1)
	noMsg := strings.Replace(groupTextFixture(textContent("hi"), `[]`), `"message_id": "om_msg1"`, `"message_id": ""`, 1)
	noEvt := strings.Replace(groupTextFixture(textContent("hi"), `[]`), `"event_id": "evt_1"`, `"event_id": ""`, 1)
	noSender := strings.Replace(groupTextFixture(textContent("hi"), `[]`), `"open_id": "ou_human"`, `"open_id": ""`, 1)
	for name, raw := range map[string]string{"noChat": noChat, "noMsg": noMsg, "noEvt": noEvt, "noSender": noSender} {
		if err := c3.handleEvent(context.Background(), recv, decodeEvent(t, raw)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if calls != 0 {
		t.Fatalf("mandatory-field-less events must not deliver, got %d", calls)
	}
}

func TestHandleEventCreatedAt(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	want := time.UnixMilli(1700000000000)
	var got Message
	if err := c.handleEvent(context.Background(), func(_ context.Context, m Message) error { got = m; return nil },
		decodeEvent(t, groupTextFixture(textContent("hi"), `[]`))); err != nil {
		t.Fatalf("handleEvent: %v", err)
	}
	if !got.CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want %v", got.CreatedAt, want)
	}
	// Malformed/missing create_time degrades to the zero time.
	bad := strings.ReplaceAll(groupTextFixture(textContent("hi"), `[]`),
		`"create_time": "1700000000000"`, `"create_time": "not-a-number"`)
	got = Message{}
	if err := c.handleEvent(context.Background(), func(_ context.Context, m Message) error { got = m; return nil },
		decodeEvent(t, bad)); err != nil {
		t.Fatalf("handleEvent bad: %v", err)
	}
	if !got.CreatedAt.IsZero() {
		t.Fatalf("malformed create_time must yield zero time, got %v", got.CreatedAt)
	}
}

func TestClassifyMentionsTargets(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	mk := func(mentionedType, id string) *larkim.MentionEvent {
		m := &larkim.MentionEvent{Key: ptr("@_user_1"), MentionedType: ptr(mentionedType)}
		if id != "" {
			m.Id = &larkim.UserId{OpenId: ptr(id)}
		}
		return m
	}
	bot, others, keys := c.classifyMentions([]*larkim.MentionEvent{mk("bot", "ou_bot")})
	if !bot || others || len(keys) != 1 || keys[0] != "@_user_1" {
		t.Fatalf("bot mention misclassified: %v %v %v", bot, others, keys)
	}
	bot, others, _ = c.classifyMentions([]*larkim.MentionEvent{mk("user", "ou_x")})
	if bot || !others {
		t.Fatalf("user mention misclassified: %v %v", bot, others)
	}
	// @all and unknown aggregate targets count as "others".
	bot, others, _ = c.classifyMentions([]*larkim.MentionEvent{mk("all", "")})
	if bot || !others {
		t.Fatalf("@all misclassified: %v %v", bot, others)
	}
	// With a configured bot identity, any mention that is not this bot
	// (including unknown aggregate types) conservatively counts as others.
	bot, others, _ = c.classifyMentions([]*larkim.MentionEvent{mk("unknown", "")})
	if bot || !others {
		t.Fatalf("non-bot mention must count as others: %v %v", bot, others)
	}
	// Without a configured bot identity, no bot inference is ever done.
	cNoBot := New(Options{AppID: "cli_a", AppSecret: "s"})
	bot, others, _ = cNoBot.classifyMentions([]*larkim.MentionEvent{mk("bot", "ou_bot")})
	if bot {
		t.Fatal("bot identity unknown: must never infer bot mention")
	}
}

func ptr(s string) *string { return &s }

func TestHandleEventPostMixedContent(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	content := map[string]any{
		"title": "界面问题",
		"content": []any{
			[]any{
				map[string]any{"tag": "text", "text": "首页截图如上，"},
				map[string]any{"tag": "a", "text": "点这里", "href": "https://example.com"},
				map[string]any{"tag": "img", "image_key": "img_key_a"},
			},
			[]any{
				map[string]any{"tag": "text", "text": "第二段，附文件"},
				map[string]any{"tag": "file", "file_key": "file_key_b", "file_name": "log.txt"},
			},
			[]any{map[string]any{"tag": "image", "image_key": "img_key_c"}},
		},
	}
	contentJSON, _ := json.Marshal(content)
	raw := `{` + fixtureHeader + `,
  "event": {
    "sender": {"sender_id": {"open_id": "ou_human"}, "sender_type": "user"},
    "message": {
      "message_id": "om_p1", "chat_id": "oc_g", "chat_type": "group",
      "message_type": "post", "content": ` + strconvQuote(string(contentJSON)) + `,
      "mentions": [{"key":"@_user_1","id":{"open_id":"ou_bot"},"mentioned_type":"bot"}]
    }
  }
}`
	var got Message
	if err := c.handleEvent(context.Background(), func(_ context.Context, m Message) error { got = m; return nil },
		decodeEvent(t, raw)); err != nil {
		t.Fatalf("handleEvent: %v", err)
	}
	if got.Unsupported {
		t.Fatal("post should be supported")
	}
	if !got.MentionedBot {
		t.Fatal("want MentionedBot")
	}
	for _, want := range []string{"界面问题", "首页截图如上，", "点这里", "第二段，附文件"} {
		if !strings.Contains(got.Text, want) {
			t.Fatalf("text missing %q in %q", want, got.Text)
		}
	}
	if strings.Contains(got.Text, "@_user_1") {
		t.Fatalf("placeholder left in post text: %q", got.Text)
	}
	keys := map[string]string{}
	for _, r := range got.Resources {
		keys[r.Key] = r.Kind
	}
	wantKeys := map[string]string{"img_key_a": "image", "file_key_b": "file", "img_key_c": "image"}
	for k, kind := range wantKeys {
		if keys[k] != kind {
			t.Fatalf("resource %s: want kind %s got %q (all=%v)", k, kind, keys[k], got.Resources)
		}
	}
	if len(got.Resources) != 3 {
		t.Fatalf("want 3 resources, got %d", len(got.Resources))
	}
}

func TestHandleEventStandaloneImageFileAndUnknown(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	base := strings.Replace(groupTextFixture(textContent("x"), `[]`), `"message_type": "text"`, `"message_type": "%KIND%"`, 1)
	contentJSON, _ := json.Marshal(textContent("x"))
	base = strings.Replace(base, string(contentJSON), `%CONTENT%`, 1)

	mk := func(kind, content string) string {
		return strings.Replace(strings.Replace(base, "%KIND%", kind, 1), "%CONTENT%", strconvQuote(content), 1)
	}

	var got []Message
	recv := func(_ context.Context, m Message) error { got = append(got, m); return nil }

	imageRaw := mk("image", `{"image_key":"img_k1"}`)
	fileRaw := mk("file", `{"file_key":"file_k1","file_name":"报表.xlsx"}`)
	audioRaw := mk("audio", `{"duration":1000}`)
	badRaw := mk("text", `{"text":`) // malformed JSON

	for _, raw := range []string{imageRaw, fileRaw, audioRaw, badRaw} {
		if err := c.handleEvent(context.Background(), recv, decodeEvent(t, raw)); err != nil {
			t.Fatalf("handleEvent: %v", err)
		}
	}
	if len(got) != 4 {
		t.Fatalf("want 4 deliveries, got %d", len(got))
	}
	if got[0].Unsupported || len(got[0].Resources) != 1 || got[0].Resources[0].Key != "img_k1" || got[0].Resources[0].Kind != "image" {
		t.Fatalf("image parse wrong: %+v", got[0])
	}
	if got[1].Unsupported || got[1].Resources[0].Key != "file_k1" || got[1].Resources[0].Name != "报表.xlsx" || got[1].Resources[0].Kind != "file" {
		t.Fatalf("file parse wrong: %+v", got[1])
	}
	if !got[2].Unsupported {
		t.Fatalf("audio should be unsupported: %+v", got[2])
	}
	if !got[3].Unsupported {
		t.Fatalf("malformed content should be unsupported: %+v", got[3])
	}
}

func TestHandleEventNilAndEmptySafety(t *testing.T) {
	c := New(Options{AppID: "cli_a", AppSecret: "s", OpenID: "ou_bot"})
	recvErr := errors.New("durable failure")
	if err := c.handleEvent(context.Background(), func(context.Context, Message) error { return recvErr }, nil); err == nil {
		// nil event -> skip -> nil
		t.Log("nil event skipped")
	}
	raw := groupTextFixture(textContent("hi"), `[]`)
	err := c.handleEvent(context.Background(), func(context.Context, Message) error { return recvErr },
		decodeEvent(t, raw))
	if !errors.Is(err, recvErr) {
		t.Fatalf("durable receive error must propagate, got %v", err)
	}
}

func TestIdempotencyUUIDStable(t *testing.T) {
	a := idempotencyUUID("notify:issue-1:ready_to_merge:att2")
	b := idempotencyUUID("notify:issue-1:ready_to_merge:att2")
	c := idempotencyUUID("notify:issue-1:ready_to_merge:att3")
	if a != b || a == c || len(a) != 50 {
		t.Fatalf("uuid stability broken: %q %q %q", a, b, c)
	}
}
