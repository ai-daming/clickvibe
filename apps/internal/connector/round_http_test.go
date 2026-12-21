package connector

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// stubHTTPEngine is stubStreamEngine against a real HTTP intake endpoint:
// the production discussStream entry negotiates NDJSON over the wire, with
// no test stub in the round path.
func stubHTTPEngine(t *testing.T, desk *mockDesk, url string) (*Engine, <-chan roundNote) {
	t.Helper()
	cfg := Config{
		DataDir:  "",
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: url, Timeout: 5},
	}
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	notes := make(chan roundNote, 256)
	cfg.OnRoundUpdate = func(convID string, rs RoundState) {
		select {
		case notes <- roundNote{convID, rs}:
		default:
			t.Errorf("round notification queue overflow")
		}
	}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e, notes
}

// A real NDJSON HTTP stream feeds the round: events land in the
// conversation view in order and the round closes done after the reply.
func TestRoundRealHTTPStreamEventsAndDone(t *testing.T) {
	lines := strings.Join([]string{
		`{"event":{"seq":1,"phase":"查看文件","summary":"列出项目文件"}}`,
		`{"event":{"seq":2,"phase":"整理需求","summary":"整理草稿：修复登录超时"}}`,
		`{"result":{"question":"范围已经清楚。"}}`,
	}, "\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		fl, _ := w.(http.Flusher)
		for _, ln := range strings.Split(lines, "\n") {
			io.WriteString(w, ln+"\n")
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()
	e, notes := stubHTTPEngine(t, newMockDesk(), srv.URL)
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复", ClientRef: "ref-http-1"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	v, err := e.Conversation("alice", turn.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	r := v.Round
	if r == nil || r.State != RoundDone || r.Seq != 1 || r.Ref != "ref-http-1" || len(r.Events) != 2 || r.Error != "" {
		t.Fatalf("round view: %+v", r)
	}
	if r.Events[0].Phase != dialog.PhaseListFiles || r.Events[1].Phase != dialog.PhaseDraft {
		t.Fatalf("events: %+v", r.Events)
	}
	if len(v.Messages) == 0 || v.Messages[len(v.Messages)-1].Text != "范围已经清楚。" {
		t.Fatalf("final reply missing: %+v", v.Messages)
	}
}

// A stream cut before the terminal frame fails the whole round: the talk
// call returns the diagnostic error and the round view leaves running for
// failed, so no channel stays stuck in a loading state.
func TestRoundRealHTTPStreamCutFailsRound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, `{"event":{"seq":1,"phase":"搜索代码","summary":"搜索代码：登录超时"}}`+"\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()
	e, notes := stubHTTPEngine(t, newMockDesk(), srv.URL)
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复"})
	if err == nil || !errors.Is(err, unavailable) {
		t.Fatalf("expected unavailable, got %v", err)
	}
	drainRound(t, notes, func() string {
		e.mu.Lock()
		defer e.mu.Unlock()
		for id := range e.st.st.Convs {
			return id
		}
		return ""
	}(), RoundFailed)
	e.mu.Lock()
	var conv *conversation
	for _, c := range e.st.st.Convs {
		conv = c
	}
	r := func() RoundState {
		e.roundMu.Lock()
		defer e.roundMu.Unlock()
		return conv.round.snapshot()
	}()
	if r.State != RoundFailed || r.Error == "" || r.Ref != "" {
		t.Fatalf("round after cut: %+v", r)
	}
	// The failed round stays terminal: a late event is dropped.
	e.roundEvent(conv, "查看文件", "迟到的动作")
	r2 := func() RoundState {
		e.roundMu.Lock()
		defer e.roundMu.Unlock()
		return conv.round.snapshot()
	}()
	if len(r2.Events) != 1 {
		t.Fatalf("late event after failure was not dropped: %+v", r2.Events)
	}
}

// A plain-JSON Intake (legacy, ignores negotiation) completes the round
// done with no events, preserving the backward-compatibility contract.
func TestRoundRealPlainJSONCompat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"question":"好的。"}`)
	}))
	defer srv.Close()
	e, notes := stubHTTPEngine(t, newMockDesk(), srv.URL)
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	v, err := e.Conversation("alice", turn.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if v.Round == nil || v.Round.State != RoundDone || len(v.Round.Events) != 0 {
		t.Fatalf("round view: %+v", v.Round)
	}
}
