package connector

// Regression coverage for #876 (review finding F6, web channel): the Web
// console sends expected_wait_id on every reply and other desk actions; the
// connector's JSON decode must not silently drop it, or the server-side wait
// identity check never runs for web actions. Pointer semantics matter:
// a missing field stays nil (legacy callers keep their behaviour), while an
// explicit empty string stays a non-nil pointer so it is verified against
// the desk instead of silently degrading into no expectation.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestActionsForwardExpectedWaitID(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{
		Status: "needs_input",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	cases := []struct {
		name string
		sent string // JSON snippet appended to the request body
		want *string
	}{
		{"missing", "", nil},
		{"explicit empty", `,"expected_wait_id":""`, strPtr("")},
		{"padded", `,"expected_wait_id":"  w1  "`, strPtr("w1")},
		{"value", `,"expected_wait_id":"w1"`, strPtr("w1")},
		{"null", `,"expected_wait_id":null`, strPtr("")},
	}
	for _, tc := range cases {
		desk.mu.Lock()
		desk.acts = nil
		desk.mu.Unlock()
		body := `{"project":"demo","issue":"d1","action":"reply","text":"ok"` + tc.sent + `}`
		res, raw := c.do("POST", "/api/actions", "application/json", body, "alice")
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d body %s", tc.name, res.StatusCode, raw)
		}
		desk.mu.Lock()
		acts := append([]protocol.Action(nil), desk.acts...)
		desk.mu.Unlock()
		if len(acts) != 1 {
			t.Fatalf("%s: want exactly one action, got %+v", tc.name, acts)
		}
		got := acts[0].ExpectedWaitID
		switch {
		case tc.want == nil && got != nil:
			t.Fatalf("%s: ExpectedWaitID = %q, want nil", tc.name, *got)
		case tc.want != nil && got == nil:
			t.Fatalf("%s: ExpectedWaitID = nil, want %q", tc.name, *tc.want)
		case tc.want != nil && *got != *tc.want:
			t.Fatalf("%s: ExpectedWaitID = %q, want %q", tc.name, *got, *tc.want)
		}
	}
}

// The question_id option-answer path must keep working when expected_wait_id
// rides along: both identities land on the same action.
func TestActionsForwardExpectedWaitIDWithQuestionID(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{
		Status: "needs_input",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	body, _ := json.Marshal(map[string]any{
		"project": "demo", "issue": "d1", "action": "reply", "text": "选 A",
		"expected_wait_id": "w1", "question_id": "q1", "request_id": "req-1",
	})
	res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, raw)
	}
	if len(desk.acts) != 1 || desk.acts[0].ExpectedWaitID == nil || *desk.acts[0].ExpectedWaitID != "w1" || desk.acts[0].QuestionID != "q1" {
		t.Fatalf("want wait and question identities together, got %+v", desk.acts)
	}
}

// A legacy caller that never sends the field keeps the exact old Action
// shape: nil expectation, nothing else changed.
func TestActionsLegacyCallerKeepsNilWaitID(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{
		Status: "needs_input",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1", "action": "reply", "text": "ok"})
	res, raw := c.do("POST", "/api/actions", "application/json", string(body), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, raw)
	}
	if len(desk.acts) != 1 || desk.acts[0].ExpectedWaitID != nil {
		t.Fatalf("legacy action must carry nil ExpectedWaitID, got %+v", desk.acts)
	}
}

func strPtr(s string) *string { return &s }

// The issue-bound development send (POST /api/conversations/talk) forwards
// expected_wait_id onto the desk comment with the same pointer semantics;
// a missing field must keep producing a nil expectation, not an empty one.
func TestTalkForwardsExpectedWaitID(t *testing.T) {
	var desk *mockDesk
	srv := newTestServer(t, func(m *mockDesk) {
		desk = m
		m.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "needs_input"})
	}, "")
	c := newClient(t, srv)

	cases := []struct {
		name string
		sent string
		want *string
	}{
		{"missing", "", nil},
		{"explicit empty", `,"expected_wait_id":""`, strPtr("")},
		{"padded", `,"expected_wait_id":"  w2  "`, strPtr("w2")},
		{"value", `,"expected_wait_id":"w2"`, strPtr("w2")},
		{"null", `,"expected_wait_id":null`, strPtr("")},
	}
	for i, tc := range cases {
		desk.mu.Lock()
		desk.comments = nil
		desk.mu.Unlock()
		body := `{"project":"demo","issue":"541","text":"补充 ` + string(rune('a'+i)) + `","request_id":"req-t-` + strings.ReplaceAll(tc.name, " ", "_") + `"` + tc.sent + `}`
		res, raw := c.do("POST", "/api/conversations/talk", "application/json", body, "alice")
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d body %s", tc.name, res.StatusCode, string(raw))
		}
		desk.mu.Lock()
		comments := append([]p.Comment(nil), desk.comments...)
		desk.mu.Unlock()
		var user int
		for _, cm := range comments {
			if cm.Role == "user" {
				user++
				got := cm.ExpectedWaitID
				switch {
				case tc.want == nil && got != nil:
					t.Fatalf("%s: ExpectedWaitID = %q, want nil", tc.name, *got)
				case tc.want != nil && got == nil:
					t.Fatalf("%s: ExpectedWaitID = nil, want %q", tc.name, *tc.want)
				case tc.want != nil && *got != *tc.want:
					t.Fatalf("%s: ExpectedWaitID = %q, want %q", tc.name, *got, *tc.want)
				}
			}
		}
		if user == 0 {
			t.Fatalf("%s: no user comment reached the desk: %+v", tc.name, comments)
		}
	}
}

// A private intake conversation (no bound issue) keeps its exact old
// behaviour: the field is absent there and no wait identity is produced.
func TestTalkPrivateConversationIgnoresWaitID(t *testing.T) {
	var desk *mockDesk
	srv := newTestServer(t, func(m *mockDesk) {
		desk = m
		m.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	}, "")
	c := newClient(t, srv)

	res, raw := c.do("POST", "/api/conversations/talk", "application/json",
		`{"project":"demo","text":"我想做个首页","expected_wait_id":"w3"}`, "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, string(raw))
	}
	// No issue was bound: nothing may have been written to the desk under
	// the issue path, and no comment carries a wait identity.
	desk.mu.Lock()
	comments := append([]p.Comment(nil), desk.comments...)
	desk.mu.Unlock()
	for _, cm := range comments {
		if cm.ExpectedWaitID != nil {
			t.Fatalf("private conversation must not carry a wait identity: %+v", cm)
		}
	}
}
