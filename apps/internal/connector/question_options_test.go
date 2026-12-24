package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A Lead question exposes the exact identity and explicit options to the
// console, while an option answer exposes the question it answered and its
// own request identity. Ordinary manual comments stay free-form and keep
// their request identity private.
func TestDiscussionQuestionOptionsAndAnswerIdentity(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "登录错位"}, Status: "running", QuestionID: "q2"})
	ctx := context.Background()
	for _, c := range []p.Comment{
		{Role: "lead", RequestID: "q1", Text: "旧问题？", Options: []string{"旧方案"}},
		{Role: "user", RequestID: "reply-1", QuestionID: "q1", Text: "旧方案"},
		{Role: "lead", RequestID: "q2", Text: "选哪个？", Options: []string{"允许自动切换", "先不切换"}},
		{Role: "lead", RequestID: "q2-progress", Text: "进展更新"},
		{Role: "user", RequestID: "manual-1", Text: "手写补充"},
		{Role: "user", RequestID: "reply-2", QuestionID: "q2", Text: "允许自动切换"},
	} {
		if err := d.Comment(ctx, "demo", "541", c); err != nil {
			t.Fatal(err)
		}
	}
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "542", Title: "旧工单"}, Status: "running"})
	if err := d.Comment(ctx, "demo", "542", p.Comment{Role: "lead", RequestID: "old-lead", Text: "旧提问"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Comment(ctx, "demo", "542", p.Comment{Role: "user", RequestID: "old-reply", Text: "旧手写"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Comment(ctx, "demo", "542", p.Comment{Role: "user", RequestID: "old-opt", QuestionID: "old-q", Text: "旧选项"}); err != nil {
		t.Fatal(err)
	}
	e := mustEngine(t, d, nil, t.TempDir())
	h := Handler{eng: e}
	read := func(issue string) (map[string]json.RawMessage, []map[string]json.RawMessage) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.discussion(rec, httptest.NewRequest("GET", "/api/issues/discussion?project=demo&issue="+issue, nil), "alice")
		if rec.Code != 200 {
			t.Fatalf("discussion %s: %d %s", issue, rec.Code, rec.Body.String())
		}
		var view struct {
			Item     map[string]json.RawMessage   `json:"item"`
			Messages []map[string]json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view.Item, view.Messages
	}
	rawString := func(m map[string]json.RawMessage, key string) string {
		var s string
		if raw, ok := m[key]; ok {
			if err := json.Unmarshal(raw, &s); err != nil {
				t.Fatalf("%s=%s: %v", key, raw, err)
			}
		}
		return s
	}
	rawStrings := func(m map[string]json.RawMessage, key string) []string {
		var out []string
		if raw, ok := m[key]; ok {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("%s=%s: %v", key, raw, err)
			}
		}
		return out
	}
	has := func(m map[string]json.RawMessage, key string) bool {
		_, ok := m[key]
		return ok
	}
	byText := func(msgs []map[string]json.RawMessage, text string) map[string]json.RawMessage {
		t.Helper()
		for _, m := range msgs {
			if rawString(m, "text") == text {
				return m
			}
		}
		t.Fatalf("missing message %q in %+v", text, msgs)
		return nil
	}

	item, msgs := read("541")
	if got := rawString(item, "status"); got != "running" || rawString(item, "question_id") != "q2" {
		t.Fatalf("item must expose running + question_id: %s %s", item["status"], item["question_id"])
	}
	if m := byText(msgs, "选哪个？"); rawString(m, "request_id") != "q2" ||
		!reflect.DeepEqual(rawStrings(m, "options"), []string{"允许自动切换", "先不切换"}) {
		t.Fatalf("lead question identity/options wrong: %+v", m)
	}
	if m := byText(msgs, "旧问题？"); rawString(m, "request_id") != "q1" ||
		!reflect.DeepEqual(rawStrings(m, "options"), []string{"旧方案"}) {
		t.Fatalf("earlier lead question must keep its own binding: %+v", m)
	}
	if m := byText(msgs, "进展更新"); rawString(m, "request_id") != "q2-progress" || has(m, "options") {
		t.Fatalf("lead comment without options must omit options: %+v", m)
	}
	for _, answer := range []struct{ text, question, request string }{
		{"旧方案", "q1", "reply-1"},
		{"允许自动切换", "q2", "reply-2"},
	} {
		m := byText(msgs, answer.text)
		if rawString(m, "question_id") != answer.question || rawString(m, "request_id") != answer.request {
			t.Fatalf("option answer must expose question/request identity: %+v", m)
		}
	}
	if m := byText(msgs, "手写补充"); has(m, "question_id") || has(m, "request_id") || has(m, "options") {
		t.Fatalf("manual reply must stay unbound and hide request identity: %+v", m)
	}

	// A legacy ticket without a current question keeps the old message shape:
	// no fabricated question_id, no options, and no user request ID leak.
	oldItem, oldMsgs := read("542")
	if has(oldItem, "question_id") {
		t.Fatalf("legacy item without a question must omit question_id: %s", oldItem["question_id"])
	}
	if m := byText(oldMsgs, "旧提问"); rawString(m, "request_id") != "old-lead" || has(m, "options") {
		t.Fatalf("lead comment without options must omit options: %+v", m)
	}
	if m := byText(oldMsgs, "旧手写"); has(m, "request_id") || has(m, "question_id") {
		t.Fatalf("legacy manual reply must not expose identity: %+v", m)
	}
	if m := byText(oldMsgs, "旧选项"); rawString(m, "question_id") != "old-q" || rawString(m, "request_id") != "old-opt" {
		t.Fatalf("option answer identity changed: %+v", m)
	}
}

type questionActDesk struct {
	*mockDesk
	actErr error
	calls  int
	last   p.Action
}

func (d *questionActDesk) Act(_ context.Context, a p.Action) error {
	d.calls++
	d.last = a
	if d.actErr != nil {
		return d.actErr
	}
	return d.mockDesk.Act(context.Background(), a)
}

func questionActionHandler(t *testing.T) (*Handler, *questionActDesk) {
	t.Helper()
	d := &questionActDesk{mockDesk: newMockDesk()}
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running", QuestionID: "q2"})
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d
	return &Handler{eng: e}, d
}

func postAction(t *testing.T, h *Handler, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.actions(rec, httptest.NewRequest("POST", "/api/actions", strings.NewReader(string(raw))), "alice")
	return rec
}

// /api/actions reply carries question_id verbatim to Action.QuestionID and
// keeps request_id for reconciliation. Invalid bindings never fall back to an
// unbound free-form write, and old manual replies keep their old wire shape.
func TestActionsReplyQuestionIDPassThroughAndValidation(t *testing.T) {
	t.Run("option reply passes binding and request id", func(t *testing.T) {
		h, d := questionActionHandler(t)
		rec := postAction(t, h, map[string]any{
			"project": "demo", "issue": "541", "action": "reply",
			"text": "允许自动切换", "expected_status": "running",
			"question_id": " q2 ", "request_id": "req-reply-1",
		})
		if rec.Code != 200 {
			t.Fatalf("option reply: %d %s", rec.Code, rec.Body.String())
		}
		if len(d.acts) != 1 || d.acts[0].QuestionID != "q2" || d.acts[0].RequestID != "req-reply-1" ||
			d.acts[0].ExpectedStatus != "running" || d.acts[0].Text != "允许自动切换" ||
			d.acts[0].Source != "web" || d.acts[0].Actor != "alice" {
			t.Fatalf("option reply action mismatch: %+v", d.acts)
		}
	})

	t.Run("manual reply stays compatible", func(t *testing.T) {
		h, d := questionActionHandler(t)
		rec := postAction(t, h, map[string]any{
			"project": "demo", "issue": "541", "action": "reply",
			"text": "手写补充", "expected_status": "needs_input", "request_id": "req-manual-1",
		})
		if rec.Code != 200 {
			t.Fatalf("manual reply: %d %s", rec.Code, rec.Body.String())
		}
		if len(d.acts) != 1 || d.acts[0].QuestionID != "" || d.acts[0].RequestID != "req-manual-1" ||
			d.acts[0].ExpectedStatus != "needs_input" {
			t.Fatalf("manual reply action mismatch: %+v", d.acts)
		}
		// An old caller that never sent request_id still gets a server id.
		rec = postAction(t, h, map[string]any{
			"project": "demo", "issue": "541", "action": "reply", "text": "旧调用",
		})
		if rec.Code != 200 || len(d.acts) != 2 || d.acts[1].QuestionID != "" || d.acts[1].RequestID == "" {
			t.Fatalf("legacy reply without request_id: %d %s %+v", rec.Code, rec.Body.String(), d.acts)
		}
	})

	t.Run("invalid bindings are rejected without fallback", func(t *testing.T) {
		h, d := questionActionHandler(t)
		cases := []struct {
			name string
			body map[string]any
		}{
			{"explicit empty", map[string]any{"project": "demo", "issue": "541", "action": "reply", "text": "允许自动切换", "question_id": "", "request_id": "r1"}},
			{"whitespace", map[string]any{"project": "demo", "issue": "541", "action": "reply", "text": "允许自动切换", "question_id": "   ", "request_id": "r1"}},
			{"null", map[string]any{"project": "demo", "issue": "541", "action": "reply", "text": "允许自动切换", "question_id": nil, "request_id": "r1"}},
			{"non-reply", map[string]any{"project": "demo", "issue": "541", "action": "pause", "question_id": "q2", "request_id": "r1"}},
			{"non-reply empty", map[string]any{"project": "demo", "issue": "541", "action": "resume", "question_id": "", "request_id": "r1"}},
			{"missing request id", map[string]any{"project": "demo", "issue": "541", "action": "reply", "text": "允许自动切换", "question_id": "q2"}},
			{"blank request id", map[string]any{"project": "demo", "issue": "541", "action": "reply", "text": "允许自动切换", "question_id": "q2", "request_id": "  "}},
		}
		for _, tc := range cases {
			rec := postAction(t, h, tc.body)
			if rec.Code != 400 || !strings.Contains(rec.Body.String(), "question_id") && !strings.Contains(rec.Body.String(), "request_id") {
				t.Fatalf("%s: want 400 question binding diagnostic, got %d %s", tc.name, rec.Code, rec.Body.String())
			}
		}
		if d.calls != 0 || len(d.acts) != 0 {
			t.Fatalf("invalid binding must never reach desk.Act: calls=%d acts=%+v", d.calls, d.acts)
		}
	})
}

// Option reply conflicts and unknown outcomes stay explicit and redacted,
// preserving the binding on the attempted action; a generic write failure is
// still one failed attempt, never retried as a free-form answer.
func TestActionsReplyQuestionIDFailurePaths(t *testing.T) {
	cases := []struct {
		name   string
		actErr error
		status int
		phase  string
	}{
		{"conflict", fmt.Errorf("option mismatch s3cret: %w", p.ErrReplyConflict), 409, "答复"},
		{"unknown", fmt.Errorf("read failed s3cret: %w", p.ErrReplyUnknown), 503, "答复"},
		{"write failure", errors.New("write failed s3cret\nsecond line"), 500, "操作"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, d := questionActionHandler(t)
			d.actErr = tc.actErr
			rec := postAction(t, h, map[string]any{
				"project": "demo", "issue": "541", "action": "reply",
				"text": "允许自动切换", "expected_status": "running",
				"question_id": "q2", "request_id": "req-reply-fail",
			})
			if rec.Code != tc.status {
				t.Fatalf("want %d, got %d: %s", tc.status, rec.Code, rec.Body.String())
			}
			body := strings.TrimSpace(rec.Body.String())
			if !strings.Contains(body, tc.phase) || strings.Contains(body, "s3cret") || strings.Contains(body, "\n") {
				t.Fatalf("failure must name the phase and stay redacted: %s", body)
			}
			if d.calls != 1 || d.last.QuestionID != "q2" || d.last.RequestID != "req-reply-fail" {
				t.Fatalf("failure must preserve the original binding in one attempt: calls=%d last=%+v", d.calls, d.last)
			}
		})
	}
}

func TestEngineActRejectsInvalidQuestionBindingBeforeDesk(t *testing.T) {
	for _, a := range []p.Action{
		{Project: "demo", Issue: "541", Action: "reply", Text: "允许自动切换", QuestionID: "q2"},
		{Project: "demo", Issue: "541", Action: "reply", Text: "允许自动切换", QuestionID: "   ", RequestID: "r1"},
		{Project: "demo", Issue: "541", Action: "resume", QuestionID: "q2", RequestID: "r1"},
	} {
		h, d := questionActionHandler(t)
		if err := h.eng.Act(context.Background(), a); err == nil {
			t.Fatalf("invalid binding accepted: %+v", a)
		}
		if d.calls != 0 {
			t.Fatalf("invalid binding must not reach desk.Act: %+v", a)
		}
	}
}

type discussionFailDesk struct {
	*mockDesk
	err error
}

func (d *discussionFailDesk) Discussion(context.Context, string, string) (p.Item, []p.Comment, error) {
	return p.Item{}, nil, d.err
}

// A failed discussion read returns a redacted desk error instead of an empty
// or fabricated question/options view.
func TestDiscussionReadFailureIsExplicitAndRedacted(t *testing.T) {
	d := &discussionFailDesk{
		mockDesk: newMockDesk(),
		err:      errors.New("discussion read failed s3cret\nsecond line"),
	}
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d
	h := Handler{eng: e}
	rec := httptest.NewRecorder()
	h.discussion(rec, httptest.NewRequest("GET", "/api/issues/discussion?project=demo&issue=541", nil), "alice")
	body := strings.TrimSpace(rec.Body.String())
	if rec.Code != 500 || !strings.Contains(body, "desk") || strings.Contains(body, "s3cret") ||
		strings.Contains(body, "\n") || !strings.Contains(body, "[已脱敏]") {
		t.Fatalf("discussion read failure must be explicit and redacted: %d %s", rec.Code, body)
	}
}
