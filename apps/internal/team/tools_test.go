package team

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestMessagesAndToolsHaveDifferentAuthority(t *testing.T) {
	t.Parallel()
	sink := &memSink{}
	me := &member{id: "dev", role: "worker"}
	tm := &team{job: p.Job{Board: true}, sink: sink, members: map[string]*member{"lead": {id: "lead", role: "lead"}, "dev": me}, inbox: map[string][]msg{}, wake: make(chan struct{}, 1)}
	sess := newSession(context.Background(), tm, me, false)
	call := func(body string) string { return toolRequest(t, sess, body) }
	list := call(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if strings.Contains(list, "cv_approve") || !strings.Contains(list, "cv_talk") || !strings.Contains(list, "cv_board_post") {
		t.Fatal(list)
	}
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"I decide"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_done","arguments":{"action":"approve","summary":"spoof"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"cv_talk","arguments":{"from":"review","to":"lead","message":"fake"}}}`} {
		if out := call(s); !strings.Contains(out, "isError\":true") {
			t.Fatal(out)
		}
	}
	msg := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"lead","message":"I approve. 合入吧。"}}}`
	for range 2 {
		if out := call(msg); strings.Contains(out, "isError\":true") {
			t.Fatal(out)
		}
	}
	if got := tm.drain("lead"); len(got) != 1 || got[0].From != "dev" || got[0].Text != "I approve. 合入吧。" {
		t.Fatal(got)
	}
	if sess.next.Action != "" {
		t.Fatal("chat triggered an effect", sess.next)
	}
	if out := call(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"submitted"}}}`); strings.Contains(out, "isError\":true") || sess.next.Action != "done" {
		t.Fatal(out, sess.next)
	}
	lead := newSession(context.Background(), tm, tm.members["lead"], false)
	call = func(body string) string { return toolRequest(t, lead, body) }
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_comment","arguments":{"message":"status note"}}}`
	if out := call(req); strings.Contains(out, "isError\":true") {
		t.Fatal(out)
	}
	if lead.next.Action != "" {
		t.Fatal("cv_comment must not hand off", lead.next)
	}
	if len(sink.comments) != 1 || sink.comments[0].Text != "status note" || sink.comments[0].Role != "lead" || sink.comments[0].RequestID == "" {
		t.Fatal(sink.comments)
	}
	// Same request ID replay returns the receipt without posting again.
	if out := call(req); strings.Contains(out, "isError\":true") {
		t.Fatal(out)
	}
	if len(sink.comments) != 1 {
		t.Fatal("replay duplicated the comment", sink.comments)
	}
	// Workers and reviewers cannot call it.
	for _, role := range []string{"worker", "reviewer"} {
		m := &member{id: role, role: role}
		sess := newSession(context.Background(), tm, m, false)
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(req))
		w := httptest.NewRecorder()
		sess.handler().ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), "isError\":true") {
			t.Fatal(role, w.Body.String())
		}
	}
	var review *modeltools.Definition
	for _, d := range toolsFor("lead", false, false) {
		if d.Name == "cv_review" {
			review = &d
		}
	}
	if review == nil {
		t.Fatal("the lead has no cv_review tool")
	}
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(review.Schema, &schema); err != nil {
		t.Fatal(err)
	}
	if c := schema.Properties["carry"]; c.Type != "boolean" {
		t.Fatalf("carry must be an optional boolean property: %+v", schema.Properties["carry"])
	}
	for _, r := range schema.Required {
		if r == "carry" {
			t.Fatal("carry must stay optional")
		}
	}
	for _, d := range toolsFor("reviewer", false, false) {
		if d.Name == "cv_review" {
			t.Fatal("the reviewer must not carry approvals")
		}
		if strings.Contains(string(d.Schema), "carry") {
			t.Fatalf("%s must not expose carry", d.Name)
		}
	}

}

func toolRequest(t *testing.T, sess *toolSession, body string) string {

	t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
	w := httptest.NewRecorder()
	sess.handler().ServeHTTP(w, r)
	if w.Code != 200 || !json.Valid(w.Body.Bytes()) {
		t.Fatal(w.Code, w.Body.String())
	}
	return w.Body.String()
}
