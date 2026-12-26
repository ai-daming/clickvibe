package intake

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestActionEventsFromRealToolCalls(t *testing.T) {
	var got []dialog.Event
	m := &modelRunner{argv: draftScript(testDraftJSON), timeout: 10 * time.Second}
	if _, err := m.discuss(t.Context(), "prompt", "预览一下", nil, nil, &chatActions{}, func(ev dialog.Event) { got = append(got, ev) }, nil); err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if len(got) != 1 || got[0].Seq != 1 || got[0].Phase != dialog.PhaseDraft || got[0].Summary != "整理草稿：修复登录超时" {
		t.Fatalf("wrong draft event: %+v", got)
	}

	// Repo read tools carry only the repository-relative path.
	desk := &scopedDesk{}
	open := func(ctx context.Context) (protocol.Source, error) { return desk.IntakeSource(ctx, "demo") }
	got = nil
	m = &modelRunner{argv: []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_read","arguments":{"path":"internal/service.go"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
printf '%s' '看过了。'`}, timeout: 10 * time.Second}
	if _, err := m.discuss(t.Context(), "prompt", "看看代码", open, nil, nil, func(ev dialog.Event) { got = append(got, ev) }, nil); err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if len(got) != 1 || got[0].Phase != dialog.PhaseReadFile || got[0].Summary != "读取文件：internal/service.go" {
		t.Fatalf("wrong read event: %+v", got)
	}

	// A plain conversational round (no tool call) emits nothing.
	got = nil
	m = &modelRunner{argv: []string{"/bin/sh", "-c", `cat >/dev/null; printf '%s' "好的，明白"`}, timeout: 10 * time.Second}
	if _, err := m.discuss(t.Context(), "prompt", "好", nil, nil, nil, func(ev dialog.Event) { got = append(got, ev) }, nil); err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("plain round must not emit events: %+v", got)
	}
}

func TestDiscussHandlerStreamsNDJSONWhenNegotiated(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"projects":["demo"],"items":[]}`)
	}))
	defer upstream.Close()
	cfg := Config{Server: upstream.URL, Model: []string{issueTestToolScript(t, []issueTestTool{{name: "cv_prepare_issue", args: "{}"}, {name: "cv_draft", args: issueTestDraftJSON}}, "草稿已交给你确认。")}, ModelTimeout: 10}
	h := Handler(cfg, "private-token")

	body := `{"Scope":"secret-scope","Project":"demo","Messages":[{"Text":"预览一下"}],"NextVersion":1,"client_ref":"round-1"}`
	r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer private-token")
	r.Header.Set("Accept", "application/x-ndjson, application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "ndjson") {
		t.Fatalf("response %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	var events []dialog.Event
	var result *dialog.Response
	for line := range strings.SplitSeq(strings.TrimSpace(w.Body.String()), "\n") {
		var f dialog.Frame
		if json.Unmarshal([]byte(line), &f) != nil || (f.Event == nil) == (f.Result == nil) {
			t.Fatalf("bad frame %q", line)
		}
		switch {
		case f.Event != nil:
			events = append(events, *f.Event)
		case f.Result != nil:
			result = f.Result
		}
	}
	if len(events) != 1 || events[0].Seq != 1 || events[0].Phase != dialog.PhaseDraft {
		t.Fatalf("wrong events: %+v", events)
	}
	if result == nil || result.Draft == nil || result.Draft.Title != "修复登录超时" {
		t.Fatalf("wrong result: %+v", result)
	}

	// Without negotiation the same round stays plain JSON, byte compatible.
	r = httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer private-token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("plain response %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	var plain dialog.Response
	if json.Unmarshal(w.Body.Bytes(), &plain) != nil || plain.Draft == nil || strings.Contains(w.Body.String(), `"event"`) {
		t.Fatalf("plain body %q", w.Body.String())
	}
}

func TestDiscussHandlerStreamFailureEndsWithErrorFrame(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"projects":["demo"],"items":[]}`)
	}))
	defer upstream.Close()
	cfg := Config{Server: upstream.URL, Model: []string{writeScript(t, "boom.sh", "cat >&2; exit 7")}, ModelTimeout: 10}
	r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(`{"Scope":"s","Project":"demo","Messages":[{"Text":"hi"}],"NextVersion":1}`))
	r.Header.Set("Authorization", "Bearer private-token")
	r.Header.Set("Accept", "application/x-ndjson")
	w := httptest.NewRecorder()
	Handler(cfg, "private-token").ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("streamed headers already sent, got %d", w.Code)
	}
	var frames []dialog.Frame
	for line := range strings.SplitSeq(strings.TrimSpace(w.Body.String()), "\n") {
		var f dialog.Frame
		if json.Unmarshal([]byte(line), &f) != nil {
			t.Fatalf("bad frame %q", line)
		}
		frames = append(frames, f)
	}
	if len(frames) != 1 || frames[0].Error == "" || frames[0].Result != nil || frames[0].Event != nil {
		t.Fatalf("wrong failure frames: %+v", frames)
	}
	if strings.Contains(frames[0].Error, "private-token") || strings.ContainsAny(frames[0].Error, "\n") {
		t.Fatalf("error frame leaks or multiline: %q", frames[0].Error)
	}
}
