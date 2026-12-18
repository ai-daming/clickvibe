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
	opens             int
	project, revision string
	fail              error
}

func (s *scopedDesk) IntakeSource(_ context.Context, project, revision string) (protocol.Source, error) {
	s.opens++
	s.project, s.revision = project, revision
	return s, s.fail
}
func (*scopedDesk) Files(_ context.Context, f string) (string, error)       { return "files " + f, nil }
func (*scopedDesk) Read(_ context.Context, p string, _ int) (string, error) { return "read " + p, nil }
func (*scopedDesk) Search(_ context.Context, q string) (string, error)      { return "search " + q, nil }

func TestDiscussionSourceBoundToGroupAndTurn(t *testing.T) {
	desk := &scopedDesk{mockDesk: newMockDesk()}
	desk.projects = []string{"demo", "other"}
	cfg := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{"chat": {Project: "demo"}}}
	src := SourceConfig{Revision: strings.Repeat("a", 40), Entry: "console/main.go"}
	routes, err := socketRoutes(desk, Config{Sources: map[string]SourceConfig{"demo": src, "other": {Entry: "elsewhere"}}}, cfg, "secret")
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
	if desk.opens != 1 || desk.project != "demo" || desk.revision != src.Revision {
		t.Fatalf("wrong source %+v", desk)
	}
	prompt := buildPrompt(&conversation{Project: "demo"}, nil, "聊聊", nil, "contract", src)
	if !strings.Contains(prompt, src.Entry) || !strings.Contains(prompt, src.Revision) {
		t.Fatal("missing deployed app context")
	}
	desk.fail = errors.New("fetch failed\ntoken=nope")
	h = discussionTools(t.Context(), &capture, open)
	got := h.Call("1", "cv_files", []byte("{}"))
	if !got.IsError || desk.opens != 2 || !strings.Contains(got.Content[0]["text"], "fetch failed") || strings.Contains(got.Content[0]["text"], "nope") {
		t.Fatal(got)
	}
}
