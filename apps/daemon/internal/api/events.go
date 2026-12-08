package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	sseKeepAliveInterval = 15 * time.Second
	ssePollInterval      = 300 * time.Millisecond
	sseWriteTimeout      = 5 * time.Second
)

// cursorFromRequest resolves the stream cursor. The Last-Event-ID header
// takes precedence over the after query parameter.
func cursorFromRequest(r *http.Request) (int64, error) {
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		return parseCursor(v)
	}
	if v := r.URL.Query().Get("after"); v != "" {
		return parseCursor(v)
	}
	return 0, nil
}

func parseCursor(v string) (int64, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.Join(ErrInvalid, fmt.Errorf("bad cursor %q", v))
	}
	return n, nil
}

// handleEventsStream serves GET /api/v1/events/stream (SSE). Events carry
// persistent monotonic IDs; when the requested cursor falls outside the
// retention window the store reports resync and this handler emits a resync
// frame then closes so the client can re-pull a snapshot.
func (s *server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	_, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal_error", "streaming unsupported")
		return
	}

	after, err := cursorFromRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor must be a non-negative integer")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprint(w, "retry: 3000\n\n"); err != nil || flushSSE(controller) != nil {
		return
	}

	ctx := r.Context()
	keepAlive := time.NewTicker(sseKeepAliveInterval)
	defer keepAlive.Stop()

	for {
		events, latest, resync, err := s.store.Events(ctx, after)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			_ = controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
			_, _ = fmt.Fprint(w, ": stream error\n\n")
			_ = controller.Flush()
			return
		}

		if resync {
			_ = controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
			if _, err := fmt.Fprintf(w, "event: resync\ndata: {\"reason\":\"cursor_outside_window\",\"stream_cursor\":\"%d\"}\n\n", latest); err != nil {
				return
			}
			_ = controller.Flush()
			return
		}

		var branches map[string]string
		if len(events) > 0 {
			branches = make(map[string]string)
			_ = controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		}
		for _, ev := range events {
			if ctx.Err() != nil {
				return
			}
			ev.Payload = s.projectTaskEvent(ctx, ev, branches)
			if ctx.Err() != nil {
				return
			}
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			after = ev.ID
		}
		if len(events) > 0 {
			if err := flushSSE(controller); err != nil {
				return
			}
			if latest > after {
				continue
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-keepAlive.C:
			_ = controller.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			if err := flushSSE(controller); err != nil {
				return
			}
		case <-time.After(ssePollInterval):
		}
	}
}

// Project the current repo default onto the event's own task snapshot.
// Keep historical fields, including optional event-only fields, from the event.
func (s *server) projectTaskEvent(ctx context.Context, ev store.Event, branches map[string]string) json.RawMessage {
	if ev.Type != "task.updated" || ev.TaskID == "" {
		return ev.Payload
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(ev.Payload, &fields); err != nil {
		return ev.Payload
	}
	var id, repo string
	if json.Unmarshal(fields["id"], &id) != nil || id != ev.TaskID ||
		json.Unmarshal(fields["repo"], &repo) != nil || repo == "" {
		return ev.Payload
	}
	branch, _ := json.Marshal(s.taskDefaultBaseBranch(ctx, repo, branches))
	fields["default_base_branch"] = branch
	payload, err := json.Marshal(fields)
	if err != nil {
		return ev.Payload
	}
	return payload
}

func flushSSE(controller *http.ResponseController) error {
	if err := controller.Flush(); err != nil {
		return err
	}
	_ = controller.SetWriteDeadline(time.Time{})
	return nil
}

// writeSSEEvent emits one event frame with id/event/data fields.
func writeSSEEvent(w http.ResponseWriter, ev store.Event) error {
	payload := ev.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, payload)
	return err
}
