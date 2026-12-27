package connector

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #978: the production /api/items/history?outcome=delivered entry
// routes to the Server-wide delivered ordering when the desk offers the
// narrow DeliveredHistoryReader capability, and keeps the #977 source-order
// scan — for delivered as well as the other outcomes — when it does not.

// deliveredDesk extends mockDesk with both history capabilities, recording
// which one the handler used and with which (project, cursor).
type deliveredDesk struct {
	*mockDesk
	history    *historyDesk
	page       protocol.HistoryPage
	err        error
	seen       [][2]string // recorded (project, cursor) reads
	callsDeliv int
	callsScan  int
}

func (d *deliveredDesk) DeliveredHistory(_ context.Context, project, cursor string) (protocol.HistoryPage, error) {
	d.callsDeliv++
	d.seen = append(d.seen, [2]string{project, cursor})
	if d.err != nil {
		return protocol.HistoryPage{}, d.err
	}
	return d.page, nil
}

func (d *deliveredDesk) History(ctx context.Context, project, cursor string) (protocol.HistoryPage, error) {
	d.callsScan++
	return d.history.History(ctx, project, cursor)
}

func newDeliveredServer(t *testing.T, d *deliveredDesk) (*httptest.Server, *client) {
	t.Helper()
	h, err := New(d, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, newClient(t, srv)
}

// With the capability present, outcome=delivered goes straight to the
// Server's global delivered view: project and cursor pass through opaque,
// the page — items, next_cursor, partial, reason — returns verbatim, and
// no per-page scan runs.
func TestHistoryDeliveredRoutesToServerOrdering(t *testing.T) {
	d := &deliveredDesk{
		mockDesk: newMockDesk(),
		history:  &historyDesk{mockDesk: newMockDesk()},
		page: protocol.HistoryPage{
			Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "1", Title: "最新交付"}, Outcome: protocol.OutcomeDelivered},
			},
			NextCursor: "keyset-tok",
			Reason:     "历史来源读取中断：page lost",
			Partial:    true,
		},
	}
	_, c := newDeliveredServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered&cursor=callers-token", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("delivered routing: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "1" || page.NextCursor != "keyset-tok" || !page.Partial || !strings.Contains(page.Reason, "page lost") {
		t.Fatalf("delivered page not verbatim: %+v (%s)", page, raw)
	}
	if d.callsDeliv != 1 || d.callsScan != 0 {
		t.Fatalf("capability routing: delivered=%d scan=%d", d.callsDeliv, d.callsScan)
	}
	if len(d.seen) != 1 || d.seen[0] != [2]string{"demo", "callers-token"} {
		t.Fatalf("project/cursor passthrough: %v", d.seen)
	}
}

// A desk with only the #977 HistoryReader capability keeps the source-order
// scan for delivered requests; the other outcomes never touch the delivered
// capability.
func TestHistoryDeliveredFallbackAndOtherOutcomes(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"": {Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "9"}, Outcome: protocol.OutcomeDelivered},
				{Issue: protocol.Issue{ID: "10"}, Outcome: protocol.OutcomeClosed},
			}},
		},
	}
	_, c := newHistoryServer(t, d)
	// Without the capability the delivered request keeps the #977 scan.
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("delivered fallback: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "9" {
		t.Fatalf("delivered fallback page: %+v (%s)", page, raw)
	}
	if len(d.seen) == 0 || d.seen[0] != [2]string{"demo", ""} {
		t.Fatalf("delivered scan did not run: %v", d.seen)
	}
	// closed and cancelled stay on the plain reader path, never the
	// delivered capability.
	for _, o := range []string{"closed", "cancelled"} {
		if res, raw := c.do("GET", "/api/items/history?project=demo&outcome="+o, "", "", "alice"); res.StatusCode != 200 {
			t.Fatalf("outcome %s: status %d body %s", o, res.StatusCode, raw)
		}
	}
}

// A delivered-view failure surfaces the desk's error through the same
// locatable contract as the other history failures.
func TestHistoryDeliveredError(t *testing.T) {
	d := &deliveredDesk{
		mockDesk: newMockDesk(),
		history:  &historyDesk{mockDesk: newMockDesk()},
		err:      errors.New("delivered read lost"),
	}
	_, c := newDeliveredServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 500 || !strings.Contains(string(raw), "delivered read lost") || !strings.Contains(string(raw), "history:project=demo") {
		t.Fatalf("delivered error: status %d body %s", res.StatusCode, raw)
	}
}
