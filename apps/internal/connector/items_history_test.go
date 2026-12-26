package connector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// historyDesk extends mockDesk with a protocol.HistoryReader capability whose
// pages and failures are scripted by cursor. Every received (project, cursor)
// pair is recorded so tests can assert opaque cursor pass-through and project
// scoping.
type historyDesk struct {
	*mockDesk
	pages      map[string]protocol.HistoryPage // keyed by cursor, "" is the first page
	failCursor string                          // cursor whose read fails
	err        error
	seen       [][2]string // recorded (project, cursor) reads
}

func (d *historyDesk) History(_ context.Context, project, cursor string) (protocol.HistoryPage, error) {
	d.seen = append(d.seen, [2]string{project, cursor})
	if cursor == d.failCursor && d.err != nil {
		return protocol.HistoryPage{}, d.err
	}
	page, ok := d.pages[cursor]
	if !ok {
		page = protocol.HistoryPage{}
	}
	return page, nil
}

func newHistoryServer(t *testing.T, d *historyDesk) (*httptest.Server, *client) {
	t.Helper()
	h, err := New(d, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, newClient(t, srv)
}

func decodeHistory(t *testing.T, raw []byte) protocol.HistoryPage {
	t.Helper()
	var page protocol.HistoryPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode history page: %v (%s)", err, raw)
	}
	return page
}

// The endpoint requires a project: a missing project is a redacted, locatable
// 400 that never falls through to an unscoped read.
func TestHistoryRequiresProject(t *testing.T) {
	_, c := newHistoryServer(t, &historyDesk{mockDesk: newMockDesk()})
	res, raw := c.do("GET", "/api/items/history", "", "", "alice")
	if res.StatusCode != 400 {
		t.Fatalf("missing project: status %d body %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "project") {
		t.Fatalf("missing project: error not locatable: %s", raw)
	}
}

// A desk without the HistoryReader capability answers with an explicit
// bounded 501, never a silent empty list.
func TestHistoryUnavailable(t *testing.T) {
	h, err := New(newMockDesk(), testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	res, raw := c.do("GET", "/api/items/history?project=demo", "", "", "alice")
	if res.StatusCode != 501 {
		t.Fatalf("no capability: status %d body %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "历史工单查询") {
		t.Fatalf("no capability: error not locatable: %s", raw)
	}
}

// The first page returns items, the opaque next_cursor, partial and reason
// verbatim; empty items serialize as [] and omitted fields stay absent.
func TestHistoryPageShape(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"": {Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "9", Title: "已交付历史单"}, Outcome: protocol.OutcomeDelivered},
				{Issue: protocol.Issue{ID: "10", Title: "仅关闭"}, Outcome: protocol.OutcomeClosed},
				{Issue: protocol.Issue{ID: "11", Title: "已取消"}, Outcome: protocol.OutcomeCancelled},
			}, NextCursor: "opaque-token-2", Partial: true, Reason: "来源仅覆盖前 100 条"},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("first page: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 3 {
		t.Fatalf("first page items: %d, want 3 (%s)", len(page.Items), raw)
	}
	if page.NextCursor != "opaque-token-2" {
		t.Fatalf("next_cursor %q, want opaque-token-2", page.NextCursor)
	}
	if !page.Partial || page.Reason != "来源仅覆盖前 100 条" {
		t.Fatalf("partial/reason lost: %+v", page)
	}
	if page.Items[0].Outcome != protocol.OutcomeDelivered ||
		page.Items[1].Outcome != protocol.OutcomeClosed ||
		page.Items[2].Outcome != protocol.OutcomeCancelled {
		t.Fatalf("outcome lost: %+v", page.Items)
	}
}

// An empty final page still serializes items as [] (never null) and omits
// next_cursor.
func TestHistoryEmptyPageArray(t *testing.T) {
	d := &historyDesk{mockDesk: newMockDesk(), pages: map[string]protocol.HistoryPage{"": {}}}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("empty page: status %d body %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("empty page items not an array: %s", raw)
	}
	if strings.Contains(string(raw), "next_cursor") {
		t.Fatalf("empty page must not carry next_cursor: %s", raw)
	}
}

// The cursor is an opaque token passed verbatim to the reader, scoped to the
// requested project.
func TestHistoryCursorPassThrough(t *testing.T) {
	d := &historyDesk{mockDesk: newMockDesk()}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&cursor=b64%2BaWQ9NDI%3D", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("cursor read: status %d body %s", res.StatusCode, raw)
	}
	if len(d.seen) != 1 || d.seen[0][0] != "demo" || d.seen[0][1] != "b64+aWQ9NDI=" {
		t.Fatalf("reader saw %v, want project demo with verbatim decoded cursor", d.seen)
	}
}

// The clickvibe:ignore boundary matches GET /api/items but is applied inside
// the page: the continuation cursor survives untouched so paging keeps its
// place across filtered rows.
func TestHistoryHideIgnoreKeepsCursor(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"": {Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "1", Title: "普通历史单"}},
				{Issue: protocol.Issue{ID: "2", Title: "暂缓单", Labels: []string{"clickvibe:ignore"}}},
			}, NextCursor: "keep-me"},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("filtered page: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "1" {
		t.Fatalf("filtered items: %+v", page.Items)
	}
	if page.NextCursor != "keep-me" {
		t.Fatalf("next_cursor lost under ignore filter: %+v", page)
	}
}

// A failed continuation is an explicit redacted JSON error that keeps the
// loaded records client-side: it is never reported as an empty or complete
// page, and the old GET /api/items route keeps its original shape.
func TestHistoryContinuationFailureAndOldRoute(t *testing.T) {
	d := &historyDesk{
		mockDesk:   newMockDesk(),
		pages:      map[string]protocol.HistoryPage{"": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "1"}}}, NextCursor: "broken"}},
		failCursor: "broken",
		err:        context.DeadlineExceeded,
	}
	_, c := newHistoryServer(t, d)

	res, raw := c.do("GET", "/api/items?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("old route changed: status %d body %s", res.StatusCode, raw)
	}
	var old struct {
		Items []protocol.Item `json:"items"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatalf("old route decode: %v", err)
	}

	res, raw = c.do("GET", "/api/items/history?project=demo&cursor=broken", "", "", "alice")
	if res.StatusCode == 200 {
		t.Fatalf("failed continuation must not answer 200: %s", raw)
	}
	if res.StatusCode != 500 {
		t.Fatalf("failed continuation: status %d body %s", res.StatusCode, raw)
	}
	var fail struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &fail); err != nil || fail.Error == "" {
		t.Fatalf("failed continuation must carry a redacted error: %s (%v)", raw, err)
	}
	if strings.Contains(fail.Error, "secret") {
		t.Fatalf("failed continuation leaked detail: %s", fail.Error)
	}
	// The diagnostic locates both the history request and the project; the
	// opaque cursor never appears in it.
	if !strings.Contains(fail.Error, "history:project=demo") {
		t.Fatalf("failed continuation not locatable to project: %s", fail.Error)
	}
	if strings.Contains(fail.Error, "broken") {
		t.Fatalf("failed continuation must not record the cursor: %s", fail.Error)
	}
}

// The capability-missing diagnostic also locates the requested project.
func TestHistoryUnavailableLocatesProject(t *testing.T) {
	h, err := New(newMockDesk(), testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	res, raw := c.do("GET", "/api/items/history?project=demo&cursor=opaque", "", "", "alice")
	if res.StatusCode != 501 {
		t.Fatalf("no capability: status %d body %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "history:project=demo") {
		t.Fatalf("no capability: error not locatable to project: %s", raw)
	}
	if strings.Contains(string(raw), "opaque") {
		t.Fatalf("no capability must not record the cursor: %s", raw)
	}
}

// The outcome filter accepts the three existing terminal states and narrows
// the current page to matching items; the source cursor and the partial
// notes survive untouched (#977).
func TestHistoryOutcomeFilter(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"": {Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "9", Title: "已交付"}, Outcome: protocol.OutcomeDelivered},
				{Issue: protocol.Issue{ID: "10", Title: "仅关闭"}, Outcome: protocol.OutcomeClosed},
				{Issue: protocol.Issue{ID: "11", Title: "已取消"}, Outcome: protocol.OutcomeCancelled},
			}, NextCursor: "opaque-2", Partial: true, Reason: "来源仅覆盖前 100 条"},
		},
	}
	_, c := newHistoryServer(t, d)
	for _, tc := range []struct {
		outcome string
		wantID  string
	}{
		{"delivered", "9"},
		{"closed", "10"},
		{"cancelled", "11"},
	} {
		res, raw := c.do("GET", "/api/items/history?project=demo&outcome="+tc.outcome, "", "", "alice")
		if res.StatusCode != 200 {
			t.Fatalf("outcome %s: status %d body %s", tc.outcome, res.StatusCode, raw)
		}
		page := decodeHistory(t, raw)
		if len(page.Items) != 1 || page.Items[0].Issue.ID != tc.wantID {
			t.Fatalf("outcome %s: items %+v, want only %s", tc.outcome, page.Items, tc.wantID)
		}
		if page.NextCursor != "opaque-2" || !page.Partial {
			t.Fatalf("outcome %s: cursor/partial lost: %+v", tc.outcome, page)
		}
	}
}

// Omitted, empty and blank outcome values keep the unfiltered compatibility
// shape: every terminal state on the page is returned unchanged.
func TestHistoryOutcomeEmptyKeepsAll(t *testing.T) {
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
	for _, q := range []string{"", "&outcome=", "&outcome=%20"} {
		res, raw := c.do("GET", "/api/items/history?project=demo"+q, "", "", "alice")
		if res.StatusCode != 200 {
			t.Fatalf("query %q: status %d body %s", q, res.StatusCode, raw)
		}
		if page := decodeHistory(t, raw); len(page.Items) != 2 {
			t.Fatalf("query %q: items %+v, want both", q, page.Items)
		}
	}
}

// Any other non-empty outcome value is a redacted, locatable 400; the
// reader is never called.
func TestHistoryOutcomeRejectsUnknown(t *testing.T) {
	d := &historyDesk{mockDesk: newMockDesk()}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=merged", "", "", "alice")
	if res.StatusCode != 400 {
		t.Fatalf("unknown outcome: status %d body %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "outcome") || !strings.Contains(string(raw), "history:project=demo") {
		t.Fatalf("unknown outcome error not locatable: %s", raw)
	}
	if len(d.seen) != 0 {
		t.Fatalf("reader called on invalid outcome: %v", d.seen)
	}
}

// With an outcome filter set, a page without a visible match is not the
// answer: the scan follows the source cursor and returns the first page
// whose visible rows contain the requested outcome, keeping the source
// order and the source's own continuation cursor (#977).
func TestHistoryOutcomeScanFindsLaterPage(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "10"}, Outcome: protocol.OutcomeClosed}}, NextCursor: "page-2"},
			"page-2": {Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "11"}, Outcome: protocol.OutcomeCancelled},
				{Issue: protocol.Issue{ID: "12", Title: "找到的已交付"}, Outcome: protocol.OutcomeDelivered},
			}, NextCursor: "page-3"},
			"page-3": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "13"}, Outcome: protocol.OutcomeDelivered}}},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("scan: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "12" || page.Items[0].Outcome != protocol.OutcomeDelivered {
		t.Fatalf("scan items: %+v (%s)", page.Items, raw)
	}
	if page.NextCursor != "page-3" {
		t.Fatalf("scan next_cursor %q, want the hit page's own cursor page-3", page.NextCursor)
	}
	if len(d.seen) != 2 || d.seen[0][1] != "" || d.seen[1][1] != "page-2" {
		t.Fatalf("reader saw %v, want first page then page-2 only", d.seen)
	}
	if !strings.Contains(string(raw), `"items":`) || strings.Contains(string(raw), "null") {
		t.Fatalf("scan items not an array: %s", raw)
	}
}

// A filtered scan that reaches the end without any visible match answers an
// empty array and no continuation cursor — never an unbounded walk.
func TestHistoryOutcomeScanExhausts(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"":       {Items: []protocol.Item{{Issue: protocol.Issue{ID: "10"}, Outcome: protocol.OutcomeClosed}}, NextCursor: "page-2"},
			"page-2": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "11"}, Outcome: protocol.OutcomeCancelled}}},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("exhausted scan: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 0 || page.NextCursor != "" || page.Partial {
		t.Fatalf("exhausted scan: %+v (%s)", page, raw)
	}
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("exhausted scan items not an empty array: %s", raw)
	}
	if len(d.seen) != 2 || d.seen[1][1] != "page-2" {
		t.Fatalf("reader saw %v, want both pages then stop", d.seen)
	}
}

// A source cursor that comes back a second time cannot advance the scan:
// the request answers an explicit error instead of spinning forever.
func TestHistoryOutcomeScanCursorLoop(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"":     {NextCursor: "loop"},
			"loop": {NextCursor: "loop"},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode == 200 {
		t.Fatalf("cursor loop must not answer 200: %s", raw)
	}
	if !strings.Contains(string(raw), "history:project=demo") {
		t.Fatalf("cursor loop error not locatable: %s", raw)
	}
	if len(d.seen) != 2 {
		t.Fatalf("reader saw %v, want the scan to stop after two reads", d.seen)
	}
}

// An ignored item never reads as a scan hit: the scan skips the ignored
// row and keeps following the cursor until a visible match or exhaustion.
func TestHistoryOutcomeScanSkipsIgnored(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"": {Items: []protocol.Item{
				{Issue: protocol.Issue{ID: "20", Title: "已交付但被忽略", Labels: []string{"clickvibe:ignore"}}, Outcome: protocol.OutcomeDelivered},
			}, NextCursor: "page-2"},
			"page-2": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "21", Title: "可见的已交付"}, Outcome: protocol.OutcomeDelivered}}},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("ignored scan: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "21" {
		t.Fatalf("ignored scan items: %+v (%s)", page.Items, raw)
	}
	if len(d.seen) != 2 || d.seen[1][1] != "page-2" {
		t.Fatalf("reader saw %v, want the ignored page skipped as a non-hit", d.seen)
	}
}

// Partial coverage notes from skipped pages stay attached to the scanned
// answer: a hit found after a partial page still reports the partial note,
// because unverifiable rows may have held matches.
func TestHistoryOutcomeScanKeepsPartialNote(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"":       {Items: []protocol.Item{{Issue: protocol.Issue{ID: "10"}, Outcome: protocol.OutcomeClosed}}, NextCursor: "page-2", Partial: true, Reason: "来源仅覆盖前 100 条"},
			"page-2": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "12"}, Outcome: protocol.OutcomeDelivered}}, Partial: true, Reason: "1 条决策记录不可读"},
		},
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("partial scan: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "12" {
		t.Fatalf("partial scan items: %+v (%s)", page.Items, raw)
	}
	if !page.Partial || !strings.Contains(page.Reason, "来源仅覆盖前 100 条") {
		t.Fatalf("partial note lost under scan: %+v", page)
	}
}

// A scan that fails mid-way answers the error alone; the caller keeps its
// loaded records client-side and can retry the same original cursor, which
// replays the scan and continues correctly.
func TestHistoryOutcomeScanFailureAndRetrySameCursor(t *testing.T) {
	d := &historyDesk{
		mockDesk: newMockDesk(),
		pages: map[string]protocol.HistoryPage{
			"":       {Items: []protocol.Item{{Issue: protocol.Issue{ID: "10"}, Outcome: protocol.OutcomeClosed}}, NextCursor: "page-2"},
			"page-2": {Items: []protocol.Item{{Issue: protocol.Issue{ID: "12", Title: "重试后找到"}, Outcome: protocol.OutcomeDelivered}}},
		},
		failCursor: "page-2",
		err:        context.DeadlineExceeded,
	}
	_, c := newHistoryServer(t, d)
	res, raw := c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode == 200 {
		t.Fatalf("failed scan must not answer 200: %s", raw)
	}
	var fail struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &fail); err != nil || !strings.Contains(fail.Error, "history:project=demo") {
		t.Fatalf("failed scan not locatable: %s (%v)", raw, err)
	}
	// The client retries the same original request: the scan replays from
	// the same cursor and now finds the match.
	d.err = nil
	res, raw = c.do("GET", "/api/items/history?project=demo&outcome=delivered", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("retried scan: status %d body %s", res.StatusCode, raw)
	}
	page := decodeHistory(t, raw)
	if len(page.Items) != 1 || page.Items[0].Issue.ID != "12" {
		t.Fatalf("retried scan items: %+v (%s)", page.Items, raw)
	}
}

// A cancelled request context stops the scan with the context's own error
// instead of one more read.
func TestHistoryOutcomeScanContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader := &cancelScanDesk{cancel: cancel}
	if _, err := scanHistoryOutcome(ctx, reader, "demo", "", protocol.OutcomeDelivered); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: err %v, want context.Canceled", err)
	}
}

// cancelScanDesk answers one non-matching page with a cursor, cancels the
// test context, and records every read so the test can assert the scan
// stops before another read.
type cancelScanDesk struct {
	cancel context.CancelFunc
	reads  int
}

func (d *cancelScanDesk) History(_ context.Context, _, _ string) (protocol.HistoryPage, error) {
	d.reads++
	d.cancel()
	return protocol.HistoryPage{Items: []protocol.Item{{Issue: protocol.Issue{ID: "10"}, Outcome: protocol.OutcomeClosed}}, NextCursor: "next"}, nil
}
