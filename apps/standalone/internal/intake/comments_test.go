package intake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Real integration: once a conversation is bound to an issue, every user
// message reaches the desk as a comment before the model runs — even when
// the model is disabled or fails — so the original words always arrive at
// the development team, and no desk action runs without the model.
func TestBoundIssueUserCommentReachesDeskBeforeModel(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	e := mustEngine(t, d, nil, t.TempDir()) // model disabled
	ctx := context.Background()
	text := "登录页在 Safari 下按钮错位，附截图说明"
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: text})
	if err != nil || turn.Reply == "" || len(d.acts) != 0 {
		t.Fatalf("model-off round %+v %v %+v", turn, err, d.acts)
	}
	if len(d.comments) != 1 || d.comments[0].Role != "user" || d.comments[0].Text != text || d.comments[0].RequestID == "" {
		t.Fatalf("user comment missing: %+v", d.comments)
	}

	// A failing model must not lose or duplicate the user's words, and the
	// error must stay redacted.
	e.cfg.Model = []string{"/bin/sh", "-c", `cat >/dev/null; echo boom >&2; exit 7`}
	e.model.argv = e.cfg.Model
	if _, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "第二次补充"}); err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "sup3rsecret") {
		t.Fatalf("expected redacted model failure, got %v", err)
	}
	if len(d.comments) != 2 || d.comments[1].Text != "第二次补充" || d.comments[1].RequestID == d.comments[0].RequestID {
		t.Fatalf("failed round must still write the user comment: %+v", d.comments)
	}
}

// A bound web development round keeps attachment bytes on the uploader's
// side only: after reopening, the discussion view merges them back onto
// their own comment for the owner, while other users see the shared
// comments with no attachments and no private identity.
func TestWebBoundDiscussionMaterialsPerUser(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	desk.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	cfg := Config{DataDir: dir, Model: materialCLI(t), ModelTimeout: 10}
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
	}
	if err := json.Unmarshal(res.Body.Bytes(), &turn); err != nil || turn.ConversationID == "" || len(turn.Attachments) != 2 {
		t.Fatalf("turn %s %v", res.Body, err)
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
			Attachments []struct{ Name string } `json:"attachments"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(get("alice")), &v); err != nil {
		t.Fatal(err)
	}
	if v.ID != turn.ConversationID {
		t.Fatalf("conversation id %q != %q", v.ID, turn.ConversationID)
	}
	var userAtts, botAtts int
	for _, m := range v.Messages {
		if m.Role == "user" {
			userAtts = len(m.Attachments)
		}
		if m.Role == "assistant" {
			botAtts = len(m.Attachments)
		}
	}
	if userAtts != 1 || botAtts != 2 {
		t.Fatalf("alice attachments user=%d assistant=%d %+v", userAtts, botAtts, v.Messages)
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
	// Each round keeps its own unique request ID on the desk.
	if len(desk.comments) < 2 {
		t.Fatalf("comments %+v", desk.comments)
	}
	u, a := desk.comments[len(desk.comments)-2], desk.comments[len(desk.comments)-1]
	if u.Role != "user" || a.Role != "assistant" || u.RequestID == "" || a.RequestID == "" || u.RequestID == a.RequestID {
		t.Fatalf("round IDs must differ: %+v", desk.comments)
	}
}
