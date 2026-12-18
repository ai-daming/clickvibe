package intake

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

type scopedDesk struct {
	*mockDesk
	opens   int
	project string
	fail    error
}

func (s *scopedDesk) IntakeSource(_ context.Context, project string) (protocol.Source, error) {
	s.opens++
	s.project = project
	return s, s.fail
}
func (*scopedDesk) Files(_ context.Context, f string) (string, error)       { return "files " + f, nil }
func (*scopedDesk) Read(_ context.Context, p string, _ int) (string, error) { return "read " + p, nil }
func (*scopedDesk) Search(_ context.Context, q string) (string, error)      { return "search " + q, nil }

func TestDiscussionSourceBoundToGroupAndTurn(t *testing.T) {
	desk := &scopedDesk{mockDesk: newMockDesk()}
	desk.projects = []string{"demo", "other"}
	cfg := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{"chat": {Project: "demo"}}}
	routes, err := socketRoutes(desk, Config{}, cfg, "secret")
	if err != nil {
		t.Fatal(err)
	}
	e := routes["chat"].eng
	var capture proposal
	open := e.source(e.cfg.Feishu.Project)
	h := discussionTools(t.Context(), &capture, open)
	for _, test := range []struct{ name, args string }{
		{"cv_read", `{"path":"readme","project":"other"}`},
		{"cv_search", `{"query":"hello","revision":"HEAD"}`},
		{"cv_files", `{"entry":"other"}`},
		{"cv_authorize_issue", `{}`},
	} {
		if got := h.Call("1", test.name, []byte(test.args)); !got.IsError {
			t.Fatal("scope override", got)
		}
	}
	if desk.opens != 0 {
		t.Fatal("snapshot opened for rejected request")
	}
	for _, test := range []struct{ name, args, want string }{
		{"cv_files", `{"filter":"console"}`, "files console"},
		{"cv_search", `{"query":"logo"}`, "search logo"},
		{"cv_read", `{"path":"console.html"}`, "read console.html"},
	} {
		got := h.Call("1", test.name, []byte(test.args))
		if got.IsError || got.Content[0]["text"] != test.want {
			t.Fatal(got)
		}
	}
	if desk.opens != 1 || desk.project != "demo" {
		t.Fatalf("wrong source opens=%d project=%q", desk.opens, desk.project)
	}
	// Failure: one sync per turn, error redacted, cached for the rest of the turn.
	desk.fail = errors.New("fetch failed\ntoken=nope")
	h = discussionTools(t.Context(), &capture, open)
	got := h.Call("1", "cv_files", []byte("{}"))
	if !got.IsError || desk.opens != 2 || !strings.Contains(got.Content[0]["text"], "fetch failed") || strings.Contains(got.Content[0]["text"], "nope") {
		t.Fatal(got)
	}
	if got := h.Call("2", "cv_files", []byte("{}")); !got.IsError || desk.opens != 2 {
		t.Fatalf("same turn re-synced: opens=%d", desk.opens)
	}
	// Next turn re-syncs and recovers; no fallback to a stale snapshot.
	desk.fail = nil
	h = discussionTools(t.Context(), &capture, open)
	if got := h.Call("3", "cv_read", []byte(`{"path":"x"}`)); got.IsError || desk.opens != 3 {
		t.Fatalf("next turn did not re-sync: %v opens=%d", got, desk.opens)
	}
}
