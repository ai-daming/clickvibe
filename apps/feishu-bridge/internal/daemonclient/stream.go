package daemonclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// SSE parser limits. A malicious or runaway daemon must not be able to grow
// memory without bound: single lines and whole event frames are capped.
const (
	maxSSELine  = 1 << 20 // 1 MiB per SSE line
	maxSSEFrame = 4 << 20 // 4 MiB per event frame (all data lines)
)

// Stream subscribes to GET /api/v1/events/stream, invoking handle for every
// decoded event. Behaviour per the daemon contract:
//
//   - cursor, when non-empty, must be a non-negative int64 decimal string and
//     is sent as the Last-Event-ID header (subsequent/reconnect streams);
//   - the stream stays hot until ctx is done or the server closes it (EOF
//     returns nil); reconnect / replay is the caller's responsibility — this
//     client never stores or updates the cursor;
//   - the parser handles comments (: ...), blank-line dispatch, multi-line
//     data fields (joined with \n) and re-syncs cleanly after frames without
//     an id (e.g. the resync control frame);
//   - a resync event is passed to the handler, then Stream returns nil so the
//     bridge can pull a fresh snapshot; no feature-specific routing happens
//     here;
//   - handler errors abort the stream and are returned;
//   - response content type is validated (must be text/event-stream) and
//     line/frame sizes are bounded.
//
// No duration-based timeout is applied to the stream; only the caller's ctx.
func (c *Client) Stream(ctx context.Context, cursor string, handle func(Event) error) error {
	if handle == nil {
		return fmt.Errorf("daemonclient: node %q: nil event handler", c.nodeID)
	}
	if cursor != "" && !validCursor(cursor) {
		return fmt.Errorf("%w: %q", ErrInvalidCursor, cursor)
	}

	req, err := c.newRequest(ctx, http.MethodGet, eventsStreamPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if cursor != "" {
		req.Header.Set("Last-Event-ID", cursor)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("daemonclient: node %q: stream connect: %w", c.nodeID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return c.decodeErrorResponse(resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !isEventStreamContentType(ct) {
		return fmt.Errorf("daemonclient: node %q: unexpected stream content type %q", c.nodeID, ct)
	}
	return readSSE(ctx, resp.Body, handle, c.nodeID)
}

// readSSE parses an SSE body per the WHATWG server-sent events algorithm.
// The id buffer persists across events (spec); data and event-type buffers
// reset after each dispatch. A frame still pending at EOF (data without a
// terminating blank line) is DISCARDED: EOF never dispatches a partial frame
// or advances the id (cursor) buffer.
func readSSE(ctx context.Context, r io.Reader, handle func(Event) error, nodeID string) error {
	br := bufio.NewReader(r)
	lr := &boundedLineReader{br: br, limit: maxSSELine}

	var (
		data      []byte
		eventType string
		id        string
	)

	// dispatch flushes the pending frame: on blank lines. A frame pending at
	// EOF is discarded, never dispatched.
	// It reports done=true after a resync frame was handled, so the bridge
	// can pull a fresh snapshot (GET /tasks) and resubscribe.
	dispatch := func() (bool, error) {
		if len(data) == 0 {
			eventType = ""
			return false, nil
		}
		ev := Event{ID: id, Data: json.RawMessage(bytes.Clone(data))}
		if eventType == "" {
			ev.Type = "message"
		} else {
			ev.Type = eventType
		}
		data, eventType = nil, ""
		isResync := ev.Type == "resync"
		if err := handle(ev); err != nil {
			return false, fmt.Errorf("daemonclient: handle %s event id=%s: %w", ev.Type, ev.ID, err)
		}
		return isResync, nil
	}

	for {
		line, err := lr.next()
		if err != nil && err != io.EOF {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("daemonclient: node %q: read SSE: %w", nodeID, err)
		}
		if err == io.EOF && len(line) == 0 && len(data) == 0 {
			return nil // clean end, nothing pending
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		done := false
		switch {
		case len(line) == 0:
			// Blank line: dispatch the pending frame (if data was only
			// comments, this just resets the event type buffer).
			var derr error
			done, derr = dispatch()
			if derr != nil {
				return derr
			}
		case line[0] != ':':
			// Comment lines (leading ':') carry no state and are skipped.
			name, value, _ := bytes.Cut(line, []byte{':'})
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:] // spec: strip a single leading space
			}
			switch string(name) {
			case "data":
				if len(data) > 0 {
					data = append(data, '\n')
				}
				if len(data)+len(value) > maxSSEFrame {
					return fmt.Errorf("daemonclient: SSE frame exceeds %d bytes", maxSSEFrame)
				}
				data = append(data, value...)
			case "event":
				eventType = string(value)
			case "id":
				// Spec: values containing NULL are ignored; the empty value
				// resets the id buffer (resync frames carry no id).
				if bytes.IndexByte(value, 0) < 0 {
					id = string(value)
				}
			case "retry":
				// Reconnect hint; the bridge owns its own retry policy.
			default:
				// Unknown fields are ignored for forward compatibility.
			}
		}

		if done {
			return nil
		}
		if err == io.EOF {
			// A frame pending at EOF is discarded: only a terminating blank
			// line completes a frame, so EOF can never advance the cursor
			// (id buffer) past a partially written event.
			return nil
		}
	}
}

// boundedLineReader yields SSE lines terminated by \n, \r\n or \r, enforcing
// a maximum line length to prevent runaway memory growth.
type boundedLineReader struct {
	br    *bufio.Reader
	limit int
}

// next returns the next line without its terminator. At a clean EOF with no
// pending bytes it returns (nil, io.EOF); a final unterminated line is
// returned as (line, io.EOF) so it is processed before the stream ends.
func (lr *boundedLineReader) next() ([]byte, error) {
	var line []byte
	for {
		b, err := lr.br.ReadByte()
		if err != nil {
			if err == io.EOF && len(line) > 0 {
				return line, io.EOF
			}
			return nil, err
		}
		switch b {
		case '\n':
			return line, nil
		case '\r':
			// \r\n and bare \r both terminate the line.
			if nb, perr := lr.br.ReadByte(); perr == nil {
				if nb != '\n' {
					lr.br.UnreadByte()
				}
			} else if perr != io.EOF {
				return nil, perr
			}
			return line, nil
		}
		line = append(line, b)
		if len(line) > lr.limit {
			return nil, fmt.Errorf("daemonclient: SSE line exceeds %d bytes", lr.limit)
		}
	}
}
