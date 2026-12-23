package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// replyDesk wraps a mockDesk whose Act can fail with wrapped reply-guard
// sentinels exactly the way the Server's reply verification reports them.
type replyDesk struct {
	*mockDesk
	actErr error
}

func (d *replyDesk) Act(_ context.Context, a p.Action) error {
	if d.actErr != nil {
		return d.actErr
	}
	return d.mockDesk.Act(context.Background(), a)
}

// Engine.Act maps the reply-guard sentinels to their distinct statuses with
// the redacted cause, and every other desk failure keeps the usual
// operation error; the /api/actions surface carries all three.
func TestActReplyGuardStatuses(t *testing.T) {
	secretErr := func(sentinel error) error {
		return fmt.Errorf("reply check failed for s3cret: %w", sentinel)
	}
	cases := []struct {
		name   string
		actErr error
		status int
		phase  string
	}{
		{"conflict", secretErr(p.ErrReplyConflict), 409, "答复"},
		{"unknown", secretErr(p.ErrReplyUnknown), 503, "答复"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &replyDesk{mockDesk: newMockDesk()}
			d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
			e := mustEngine(t, d.mockDesk, nil, t.TempDir())
			e.desk = d
			d.actErr = tc.actErr
			h := Handler{eng: e}
			req := httptest.NewRequest("POST", "/api/actions", strings.NewReader(
				`{"project":"demo","issue":"541","action":"reply","text":"保持说明不变"}`))
			rec := httptest.NewRecorder()
			h.actions(rec, req, "alice")
			if rec.Code != tc.status {
				t.Fatalf("%s must map to %d, got %d: %s", tc.name, tc.status, rec.Code, rec.Body.String())
			}
			body := strings.TrimSpace(rec.Body.String())
			if !strings.Contains(body, tc.phase) || strings.Contains(body, "s3cret") || strings.Contains(body, "\n") {
				t.Fatalf("the failure must name the phase and stay redacted: %s", body)
			}
			if !strings.Contains(body, "[已脱敏]") {
				t.Fatalf("the cause must be redacted: %s", body)
			}
		})
	}
	// Any other desk failure keeps the plain operation error mapping.
	t.Run("other", func(t *testing.T) {
		d := &replyDesk{mockDesk: newMockDesk()}
		d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
		e := mustEngine(t, d.mockDesk, nil, t.TempDir())
		e.desk = d
		d.actErr = errors.New("desk unavailable with s3cret\nsecond line")
		h := Handler{eng: e}
		req := httptest.NewRequest("POST", "/api/actions", strings.NewReader(
			`{"project":"demo","issue":"541","action":"reply","text":"保持说明不变"}`))
		rec := httptest.NewRecorder()
		h.actions(rec, req, "alice")
		body := strings.TrimSpace(rec.Body.String())
		if rec.Code != 500 || strings.Contains(body, "答复") || strings.Contains(body, "s3cret") || strings.Contains(body, "\n") {
			t.Fatalf("an unrelated failure must keep its own mapping: %d %s", rec.Code, body)
		}
	})
}
