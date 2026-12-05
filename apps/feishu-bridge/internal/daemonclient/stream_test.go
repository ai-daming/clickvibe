package daemonclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sse writes an SSE frame and flushes it immediately.
func sse(t *testing.T, w http.ResponseWriter, frame string) {
	t.Helper()
	if _, err := fmt.Fprint(w, frame); err != nil {
		t.Logf("write SSE: %v", err)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestStreamDecodesFramesSpecCompliant(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		sse(t, w, "retry: 3000\n\n") // reconnect hint: ignored by client
		sse(t, w, ": keep-alive comment\n\n")
		sse(t, w, "id: 1\nevent: task.updated\ndata: {\"id\":\"t-1\",\"revision\":3}\n\n")
		sse(t, w, "id: 2\nevent: attention.changed\ndata: {\"id\":9}\ndata: {\"extra\":true}\n\n")
		sse(t, w, ": mid-stream comment\n")
		sse(t, w, "id: 3\ndata: plain no event type\n\n")
		// Empty id value resets the id buffer (resync frames rely on this).
		sse(t, w, "id:\nevent: after-id-reset\ndata: {\"x\":1}\n\n")
		// Empty data value contributes an empty line inside one event.
		sse(t, w, "id: 4\ndata: one\ndata:\ndata: two\n\n")
	}))
	defer srv.Close()

	var got []Event
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error {
			got = append(got, ev)
			return nil
		})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("events = %d (%+v), want 5", len(got), got)
	}
	if got[0].ID != "1" || got[0].Type != "task.updated" || string(got[0].Data) != `{"id":"t-1","revision":3}` {
		t.Errorf("event 0 = %+v", got[0])
	}
	// Multi-line data is joined with \n.
	if got[1].ID != "2" || got[1].Type != "attention.changed" || string(got[1].Data) != "{\"id\":9}\n{\"extra\":true}" {
		t.Errorf("event 1 = %+v", got[1])
	}
	// Missing event field defaults to "message".
	if got[2].ID != "3" || got[2].Type != "message" || string(got[2].Data) != "plain no event type" {
		t.Errorf("event 2 = %+v", got[2])
	}
	// Empty id resets the buffer; comments never dispatch.
	if got[3].ID != "" || got[3].Type != "after-id-reset" {
		t.Errorf("event 3 = %+v", got[3])
	}
	if got[4].ID != "4" || string(got[4].Data) != "one\n\ntwo" {
		t.Errorf("event 4 = %+v", got[4])
	}
}

func TestStreamHandlesCRLFAndColonsInValues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, "id: 7\r\nevent: run.progress\r\ndata: a: b\r\n\r\n")
	}))
	defer srv.Close()

	var got []Event
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error {
			got = append(got, ev)
			return nil
		})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(got) != 1 || got[0].ID != "7" || got[0].Type != "run.progress" || got[0].Data == nil || string(got[0].Data) != "a: b" {
		t.Fatalf("events = %+v", got)
	}
}

func TestStreamSendsLastEventIDAndBearerOnReconnect(t *testing.T) {
	type headers struct{ auth, lastID, accept string }
	hdrCh := make(chan headers, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdrCh <- headers{r.Header.Get("Authorization"), r.Header.Get("Last-Event-ID"), r.Header.Get("Accept")}
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, "id: 9\ndata: {}\n\n")
	}))
	defer srv.Close()

	c := New("n", srv.URL, testToken, srv.Client())
	if err := c.Stream(context.Background(), "42", func(Event) error { return nil }); err != nil {
		t.Fatalf("Stream with cursor: %v", err)
	}
	h := <-hdrCh
	if h.lastID != "42" {
		t.Errorf("Last-Event-ID = %q, want 42", h.lastID)
	}
	if h.auth != "Bearer "+testToken {
		t.Errorf("Authorization = %q", h.auth)
	}
	if h.accept != "text/event-stream" {
		t.Errorf("Accept = %q", h.accept)
	}

	if err := c.Stream(context.Background(), "", func(Event) error { return nil }); err != nil {
		t.Fatalf("Stream without cursor: %v", err)
	}
	h = <-hdrCh
	if h.lastID != "" {
		t.Errorf("Last-Event-ID on first stream = %q, want empty", h.lastID)
	}
}

func TestStreamRejectsInvalidCursorWithoutRequest(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()

	for _, cursor := range []string{"-1", "+5", "12x", "1.0", " 7", "99999999999999999999"} {
		err := New("n", srv.URL, testToken, srv.Client()).
			Stream(context.Background(), cursor, func(Event) error { return nil })
		if !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("cursor %q: err = %v, want ErrInvalidCursor", cursor, err)
		}
	}
	if hits != 0 {
		t.Errorf("hits = %d, want 0", hits)
	}
}

func TestStreamResyncPassesHandlerThenReturnsNil(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Contract resync control frame: no id, carries the fresh cursor.
		sse(t, w, "event: resync\ndata: {\"reason\":\"cursor_outside_window\",\"stream_cursor\":\"123\"}\n\n")
		// Keep the connection hot with further events: Stream must still
		// return right after dispatching resync.
		for i := 0; ; i++ {
			sse(t, w, fmt.Sprintf("id: %d\nevent: task.updated\ndata: {}\n\n", 100+i))
			select {
			case <-r.Context().Done():
				close(done)
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()

	var got []Event
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "1", func(ev Event) error {
			got = append(got, ev)
			return nil
		})
	if err != nil {
		t.Fatalf("Stream after resync = %v, want nil so the bridge re-pulls a snapshot", err)
	}
	if len(got) != 1 || got[0].Type != "resync" || got[0].ID != "" {
		t.Fatalf("events = %+v, want exactly the id-less resync frame", got)
	}
	var payload struct {
		Reason       string `json:"reason"`
		StreamCursor string `json:"stream_cursor"`
	}
	if err := json.Unmarshal(got[0].Data, &payload); err != nil {
		t.Fatalf("resync data %s: %v", got[0].Data, err)
	}
	if payload.Reason != "cursor_outside_window" || payload.StreamCursor != "123" {
		t.Errorf("resync payload = %+v", payload)
	}
	select {
	case <-done:
		t.Log("server observed the client hang-up")
	case <-time.After(500 * time.Millisecond):
		// Client already returned; server goroutine notices on its own.
	}
}

func TestStreamEOFReturnsNil(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, "id: 1\nevent: task.updated\ndata: {}\n\n")
		sse(t, w, "id: 2\nevent: merged\ndata: {}\n\n")
	}))
	defer srv.Close()

	var ids []string
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error {
			ids = append(ids, ev.ID)
			return nil
		})
	if err != nil {
		t.Fatalf("Stream at EOF = %v, want nil", err)
	}
	if len(ids) != 2 || ids[0] != "1" || ids[1] != "2" {
		t.Errorf("ids = %v", ids)
	}
}

func TestStreamProcessesTrailingLineWithoutTerminator(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// No trailing newline before EOF: the incomplete frame is discarded
		// (EOF must never dispatch a partial frame or advance the cursor).
		fmt.Fprint(w, "id: 5\ndata: dangling")
	}))
	defer srv.Close()

	var got []Event
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error {
			got = append(got, ev)
			return nil
		})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("events = %+v, want none (incomplete frame discarded at EOF)", got)
	}
}

func TestStreamValidatesContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"surprise": true}`)
	}))
	defer srv.Close()

	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(Event) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "content type") {
		t.Fatalf("err = %v, want content type rejection", err)
	}
}

func TestStreamUnauthorizedIsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":"unauthorized","message":"missing or invalid bearer token"}}`)
	}))
	defer srv.Close()

	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(Event) error { return nil })
	errMustNotLeakToken(t, err)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || apiErr.Code != "unauthorized" {
		t.Fatalf("err = %v, want *Error 401 unauthorized", err)
	}
}

func TestStreamHandlerErrorPropagates(t *testing.T) {
	boom := errors.New("boom: notification channel down")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, "id: 1\ndata: {}\n\n")
		sse(t, w, "id: 2\ndata: {}\n\n") // must never be delivered
	}))
	defer srv.Close()

	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want wrapped handler error", err)
	}
}

func TestStreamContextCancelReturnsCtxErr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, "id: 1\ndata: {}\n\n")
		<-r.Context().Done() // hold the stream open
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(ctx, "", func(ev Event) error {
			cancel() // caller stops consuming after the first event
			return nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestStreamBoundedLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", strings.Repeat("a", maxSSELine+16))
	}))
	defer srv.Close()

	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(Event) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "line exceeds") {
		t.Fatalf("err = %v, want bounded line rejection", err)
	}
}

func TestStreamBoundedFrame(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Five 1 MiB data lines accumulate past the frame cap.
		for i := 0; i < 5; i++ {
			fmt.Fprintf(w, "data: %s\n", strings.Repeat("a", maxSSELine-8))
		}
		fmt.Fprint(w, "\n")
	}))
	defer srv.Close()

	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(Event) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "frame exceeds") {
		t.Fatalf("err = %v, want bounded frame rejection", err)
	}
}

// Reconnect replay: the caller stores the last seen event id and passes it
// back; the mock daemon only replays events after that id.
func TestStreamReplayAfterReconnectWithLastEventID(t *testing.T) {
	type storedEvent struct {
		id    int64
		frame string
	}
	var mu sync.Mutex
	log := []storedEvent{
		{1, "id: 1\nevent: task.updated\ndata: {\"rev\":1}\n\n"},
		{2, "id: 2\nevent: attention.changed\ndata: {\"id\":9}\n\n"},
		{3, "id: 3\nevent: run.progress\ndata: {\"run_id\":11}\n\n"},
		{4, "id: 4\nevent: merged\ndata: {}\n\n"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var after int64
		if v := r.Header.Get("Last-Event-ID"); v != "" {
			fmt.Sscan(v, &after)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, ev := range log {
			if ev.id > after {
				sse(t, w, ev.frame)
			}
		}
		// Close: EOF ends the stream cleanly, reconnect is the caller's job.
	}))
	defer srv.Close()

	c := New("n", srv.URL, testToken, srv.Client())
	ctx := context.Background()

	var first []Event
	if err := c.Stream(ctx, "", func(ev Event) error {
		first = append(first, ev)
		return nil
	}); err != nil {
		t.Fatalf("first stream: %v", err)
	}
	if len(first) != 4 {
		t.Fatalf("first stream events = %d, want 4", len(first))
	}

	// Simulate a restart: replay from the last persisted cursor.
	var second []Event
	if err := c.Stream(ctx, first[len(first)-1].ID, func(ev Event) error {
		second = append(second, ev)
		return nil
	}); err != nil {
		t.Fatalf("replayed stream: %v", err)
	}
	if len(second) != 0 {
		t.Errorf("replayed stream events = %+v, want none (already seen)", second)
	}

	// A cursor further back replays exactly the missing suffix.
	var third []Event
	if err := c.Stream(ctx, "2", func(ev Event) error {
		third = append(third, ev)
		return nil
	}); err != nil {
		t.Fatalf("third stream: %v", err)
	}
	if len(third) != 2 || third[0].ID != "3" || third[1].ID != "4" {
		t.Errorf("third stream events = %+v, want ids 3,4", third)
	}
}

func TestStreamProgressPayloadDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, `id: 11
event: run.progress
data: {"run_id":11,"task_id":"t-1","parent_run_id":null,"role":"worker","type":"file_edit","action":"edit main.go","ts":"2025-01-02T03:04:05Z","elapsed_ms":4200,"tokens_in":100,"tokens_out":50}

`)
	}))
	defer srv.Close()

	var progress Progress
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error {
			if ev.Type != "run.progress" {
				t.Errorf("type = %q, want run.progress", ev.Type)
				return nil
			}
			return json.Unmarshal(ev.Data, &progress)
		})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if progress.RunID != 11 || progress.TaskID != "t-1" || progress.Role != "worker" || progress.ElapsedMS != 4200 {
		t.Errorf("progress = %+v", progress)
	}
	if progress.Type != "file_edit" || progress.Action != "edit main.go" || progress.TokensIn != 100 || progress.TokensOut != 50 {
		t.Errorf("progress detail = %+v", progress)
	}
}

func TestStreamRunPayloadsDecodeActorIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, `id: 1
event: run.started
data: {"run_id":11,"task_id":"t-1","role":"worker","actor_id":"w-1","attempt":2,"label":"组件接入","started_at":"2025-01-02T03:04:05Z"}

`)
		sse(t, w, `id: 2
event: run.progress
data: {"run_id":11,"task_id":"t-1","parent_run_id":null,"role":"worker","actor_id":"w-1","attempt":2,"type":"bash","action":"go test ./...","elapsed_ms":4200}

`)
		sse(t, w, `id: 3
event: run.finished
data: {"run_id":11,"task_id":"t-1","role":"worker","status":"failed","actor_id":"w-1","attempt":2,"result_summary":"boom"}

`)
		// Legacy daemon frames omit both fields and must decode unchanged.
		sse(t, w, `id: 4
event: run.progress
data: {"run_id":12,"task_id":"t-1","role":"worker","type":"turn","elapsed_ms":1}

`)
	}))
	defer srv.Close()

	var progress Progress
	var lifecycle RunLifecycle
	var legacy Progress
	err := New("n", srv.URL, testToken, srv.Client()).
		Stream(context.Background(), "", func(ev Event) error {
			switch ev.ID {
			case "1", "3":
				return json.Unmarshal(ev.Data, &lifecycle)
			case "2":
				return json.Unmarshal(ev.Data, &progress)
			case "4":
				return json.Unmarshal(ev.Data, &legacy)
			}
			return nil
		})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if lifecycle.ActorID != "w-1" || lifecycle.Attempt != 2 || lifecycle.Label != "组件接入" || lifecycle.Status != "failed" {
		t.Errorf("run lifecycle actor decode = %+v", lifecycle)
	}
	if progress.ActorID != "w-1" || progress.Attempt != 2 || progress.Action != "go test ./..." {
		t.Errorf("run progress actor decode = %+v", progress)
	}
	if legacy.ActorID != "" || legacy.Attempt != 0 {
		t.Errorf("legacy frame must decode without actor identity: %+v", legacy)
	}
}

func TestStreamHasNoGlobalDurationTimeout(t *testing.T) {
	orig := defaultJSONTimeout
	defaultJSONTimeout = 10 * time.Millisecond
	t.Cleanup(func() { defaultJSONTimeout = orig })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse(t, w, "id: 1\ndata: {}\n\n")
		time.Sleep(80 * time.Millisecond) // far beyond the JSON deadline
		sse(t, w, "id: 2\ndata: {}\n\n")
	}))
	defer srv.Close()

	var ids []string
	err := New("n", srv.URL, testToken, nil). // default client, no injected timeout
							Stream(context.Background(), "", func(ev Event) error {
			ids = append(ids, ev.ID)
			return nil
		})
	if err != nil {
		t.Fatalf("Stream = %v, want nil (streams have no duration timeout)", err)
	}
	if len(ids) != 2 {
		t.Errorf("ids = %v, want both events across the JSON deadline window", ids)
	}
}
