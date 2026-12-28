package connector

// #1005 wave 2 connector-side HTTP tests: GET /api/items?runtime=omit keeps
// the original response shape with the statistics fields stripped, and
// GET /api/items/runtime serves the per-issue runtime projection with the
// same ignore boundary as GET /api/items. A legacy desk without the new
// capabilities keeps working through one full Items read; a desk with both
// capabilities serves each endpoint from its own read and reports its own
// failure.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func statsFixtureItem(project, id string, labels []string) protocol.Item {
	start := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	return protocol.Item{
		Project: project,
		Issue:   protocol.Issue{ID: id, Title: "t", Labels: labels},
		Status:  "available",
		FirstStart: &protocol.FirstStart{
			StartedAt: start, Kind: protocol.StartTeam,
			Session: protocol.RunSession(project + "/x"),
		},
		Usage: &protocol.UsageSummary{},
	}
}

func itemsAPICall(t *testing.T, srv *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	res, raw := newClient(t, srv).do("GET", path, "", "", "")
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: non-JSON body %q", path, raw)
	}
	return res.StatusCode, out
}

func itemMaps(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	items, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("no items array: %v", body)
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, it.(map[string]any))
	}
	return out
}

// Legacy desk (mockDesk implements neither new capability): runtime=omit
// strips the statistics fields but keeps the shape, the runtime projection
// is mapped from one full Items read, and the plain list is unchanged.
func TestItemsHTTPRuntimeOmitAndRuntimePathOnLegacyDesk(t *testing.T) {
	t.Parallel()
	desk := newMockDesk()
	desk.items["demo"] = []protocol.Item{
		statsFixtureItem("demo", "1", nil),
		statsFixtureItem("demo", "2", []string{"clickvibe:ignore"}),
	}
	srv := newTestServer(t, func(m *mockDesk) { m.items["demo"] = desk.items["demo"] }, "")

	code, body := itemsAPICall(t, srv, "/api/items?project=demo&runtime=omit")
	if code != 200 {
		t.Fatalf("runtime=omit status %d body %v", code, body)
	}
	items := itemMaps(t, body)
	if len(items) != 1 || items[0]["issue"].(map[string]any)["id"] != "1" {
		t.Fatalf("runtime=omit kept the wrong rows: %v", items)
	}
	raw, _ := json.Marshal(items)
	for _, key := range []string{"first_start", "start_missing", "usage"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("runtime=omit carried %s: %s", key, raw)
		}
	}

	code, body = itemsAPICall(t, srv, "/api/items/runtime?project=demo")
	if code != 200 {
		t.Fatalf("runtime status %d body %v", code, body)
	}
	rows := itemMaps(t, body)
	if len(rows) != 1 || rows[0]["project"] != "demo" || rows[0]["issue_id"] != "1" {
		t.Fatalf("runtime rows: %v", rows)
	}
	if rows[0]["first_start"] == nil || rows[0]["usage"] == nil {
		t.Fatalf("runtime row lost statistics on a legacy desk: %v", rows[0])
	}

	code, body = itemsAPICall(t, srv, "/api/items?project=demo")
	if code != 200 {
		t.Fatalf("plain list status %d body %v", code, body)
	}
	items = itemMaps(t, body)
	if len(items) != 1 || items[0]["first_start"] == nil {
		t.Fatalf("plain list lost its statistics: %v", items)
	}
}

// dualDesk offers both new capabilities: each endpoint reads its own
// projection, and the runtime endpoint's failure is its own.
type dualDesk struct {
	mockDesk
	statuses    []protocol.Item
	statusErr   error
	runtimeRows []protocol.ItemRuntime
	runtimeErr  error
}

func (d *dualDesk) ItemStatuses(context.Context, string) ([]protocol.Item, error) {
	return d.statuses, d.statusErr
}

func (d *dualDesk) ItemRuntime(context.Context, string) ([]protocol.ItemRuntime, error) {
	return d.runtimeRows, d.runtimeErr
}

func TestItemsHTTPDualDeskReadsOwnProjection(t *testing.T) {
	t.Parallel()
	desk := &dualDesk{
		mockDesk:    *newMockDesk(),
		statuses:    []protocol.Item{statsFixtureItem("demo", "1", nil), statsFixtureItem("demo", "2", []string{"clickvibe:ignore"})},
		runtimeRows: []protocol.ItemRuntime{{Project: "demo", IssueID: "1"}, {Project: "demo", IssueID: "2"}, {Project: "other", IssueID: "1"}},
	}
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	dsrv := httptest.NewServer(h)
	t.Cleanup(dsrv.Close)

	code, body := itemsAPICall(t, dsrv, "/api/items?project=demo&runtime=omit")
	if code != 200 {
		t.Fatalf("dual runtime=omit status %d body %v", code, body)
	}
	if items := itemMaps(t, body); len(items) != 1 || items[0]["issue"].(map[string]any)["id"] != "1" {
		t.Fatalf("dual runtime=omit kept the wrong rows: %v", items)
	}
	code, body = itemsAPICall(t, dsrv, "/api/items/runtime?project=demo")
	if code != 200 {
		t.Fatalf("dual runtime status %d body %v", code, body)
	}
	rows := itemMaps(t, body)
	if len(rows) != 1 || rows[0]["issue_id"] != "1" {
		t.Fatalf("dual runtime rows ignored the boundary: %v", rows)
	}

	// The runtime endpoint's own failure is reported alone and does not
	// taint the lightweight list.
	desk.runtimeErr = errors.New("archive scan failed")
	if code, _ := itemsAPICall(t, dsrv, "/api/items/runtime?project=demo"); code == 200 {
		t.Fatal("runtime endpoint swallowed its own failure")
	}
	code, body = itemsAPICall(t, dsrv, "/api/items?project=demo&runtime=omit")
	if code != 200 || len(itemMaps(t, body)) != 1 {
		t.Fatalf("lightweight list tainted by the runtime failure: %d %v", code, body)
	}
	desk.runtimeErr = nil
	desk.statusErr = errors.New("host list failed")
	if code, _ := itemsAPICall(t, dsrv, "/api/items?project=demo&runtime=omit"); code == 200 {
		t.Fatal("lightweight endpoint swallowed its own failure")
	}
}
