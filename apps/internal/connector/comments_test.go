package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Once a conversation is bound to an issue, every user message reaches the
// desk as a comment exactly once — even when the model is disabled or would
// fail — and no desk action ever runs. The status template is the only reply.
func TestBoundIssueUserCommentReachesDesk(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	e := mustEngine(t, d, nil, t.TempDir()) // model disabled
	ctx := context.Background()
	text := "登录页在 Safari 下按钮错位，附截图说明"
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: text})
	if err != nil || len(d.acts) != 0 {
		t.Fatalf("model-off round %+v %v %+v", turn, err, d.acts)
	}
	if turn.Item == nil || turn.Reply != "" {
		t.Fatalf("a running issue must return the item with an empty reply: %+v %q", turn.Item, turn.Reply)
	}
	if len(d.comments) != 1 || d.comments[0].Role != "user" || d.comments[0].Text != text || d.comments[0].RequestID == "" {
		t.Fatalf("user comment missing: %+v", d.comments)
	}

	// Even a model scripted to request an action must stay out of the bound path.

	e.cfg.setModel(t, toolCLI(t, "cv_issue_action", `{"action":"reply","text":"非原文"}`, true))
	turn2, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "第二次补充"})
	if err != nil {
		t.Fatalf("a bound round must not depend on the model: %v", err)
	}
	if len(d.comments) != 2 || d.comments[1].Text != "第二次补充" || d.comments[1].RequestID == d.comments[0].RequestID {
		t.Fatalf("each round delivers its own comment: %+v", d.comments)
	}
	if turn2.Item == nil || turn2.Reply != "" || d.comments[1].Role != "user" || d.comments[1].RequestID == "" || turn2.Item.Issue.ID != "541" || len(d.acts) != 0 {
		t.Fatalf("expected the issue item and no action: %+v %+v", turn2.Item, d.acts)
	}
}

// A bound web development round keeps attachment bytes on the uploader's
// side only: the turn carries no model-produced attachments, the comment
// reaches the desk without the bytes, and after reopening, the discussion
// view merges them back onto their own comment for the owner, while other
// users see the shared comments with no attachments and no private identity.
func TestWebBoundDiscussionMaterialsPerUser(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	desk.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	cfg := Config{DataDir: dir} // No Intake endpoint is available, even after restart.
	open := func() http.Handler {
		h, err := New(desk, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := open()
	pic := samplePNG(t)
	res := upload(t, h, `{"project":"demo","issue":"541","text":"截图说明"}`, "截图.png", pic)
	if res.Code != 200 {
		t.Fatalf("upload %d %s", res.Code, res.Body)
	}
	var turn struct {
		ConversationID string `json:"conversation_id"`
		Attachments    []struct{ Name string }
		Item           *struct {
			Issue struct{ ID string }
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &turn); err != nil || turn.ConversationID == "" {
		t.Fatalf("turn %s %v", res.Body, err)
	}
	if len(turn.Attachments) != 0 {
		t.Fatalf("a bound turn must carry no model attachments: %+v", turn.Attachments)
	}
	if turn.Item == nil || turn.Item.Issue.ID != "541" {
		t.Fatalf("a bound turn must return the desk item: %+v", turn.Item)
	}
	if len(desk.comments) != 1 || desk.comments[0].Role != "user" || desk.comments[0].Text != "截图说明" {
		t.Fatalf("the words must reach the desk as one user comment: %+v", desk.comments)
	}
	// A second round delivers its own comment under its own request ID.
	res = upload(t, h, `{"project":"demo","issue":"541","text":"补充一张"}`, "补充.png", pic)
	if res.Code != 200 {
		t.Fatalf("second upload %d %s", res.Code, res.Body)
	}
	if len(desk.comments) != 2 || desk.comments[0].RequestID == "" || desk.comments[1].RequestID == "" || desk.comments[0].RequestID == desk.comments[1].RequestID {
		t.Fatalf("round IDs must differ: %+v", desk.comments)
	}
	// Reopen from the persisted journal before reading the discussion.
	h = open()
	get := func(user string) string {
		r := httptest.NewRequest("GET", "/api/issues/discussion?project=demo&issue=541", nil)
		r.SetBasicAuth(user, "pw")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("discussion %s %d %s", user, w.Code, w.Body)
		}
		return w.Body.String()
	}
	var v struct {
		ID       string `json:"id"`
		Messages []struct {
			Role        string                  `json:"role"`
			Text        string                  `json:"text"`
			Attachments []struct{ Name string } `json:"attachments"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(get("alice")), &v); err != nil {
		t.Fatal(err)
	}
	if v.ID != turn.ConversationID {
		t.Fatalf("conversation id %q != %q", v.ID, turn.ConversationID)
	}
	var userAtts, userTexts, others int
	for _, m := range v.Messages {
		if m.Role == "user" {
			userTexts++
			userAtts += len(m.Attachments)
		} else {
			others++
		}
	}
	if userTexts != 2 || others != 0 {
		t.Fatalf("the view must hold only the two user comments: %+v", v.Messages)
	}
	if userAtts != 2 {
		t.Fatalf("alice must see her own attachment bytes back: %d", userAtts)
	}
	// Bob shares the comments but never sees Alice's attachment bytes.
	bob := get("bob")
	var bv struct {
		Messages []struct {
			Role        string                  `json:"role"`
			Attachments []struct{ Name string } `json:"attachments"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(bob), &bv); err != nil {
		t.Fatal(err)
	}
	for _, m := range bv.Messages {
		if len(m.Attachments) != 0 {
			t.Fatalf("leaked attachments to bob: %+v", m)
		}
	}
	// No private identity in either view.
	for _, body := range []string{get("alice"), bob} {
		if strings.Contains(body, "alice") || strings.Contains(body, "author") {
			t.Fatal("private identity leaked", body)
		}
	}
}
