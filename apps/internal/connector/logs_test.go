package connector

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// logsFixture is a time-ascending event list across two runs, three agents
// and one profile, exercising every shared filter parameter.
func logsFixture() []protocol.Event {
	t0 := time.Date(2025, 3, 1, 10, 0, 0, 123000000, time.UTC)
	return []protocol.Event{
		{Project: "demo", ID: "a", Time: t0.Format(time.RFC3339Nano), Agent: "lead", Role: "lead", Kind: "model_in", Session: "s1"},
		{Project: "demo", ID: "b", Time: t0.Add(time.Second).Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "command", Session: "s1"},
		{Project: "demo", ID: "c", Time: t0.Add(2 * time.Second).Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "model_in", Session: "s2", Profile: &protocol.Profile{ID: "prof1"}},
		{Project: "demo", ID: "d", Time: t0.Add(3 * time.Second).Format(time.RFC3339Nano), Agent: "review", Role: "reviewer", Kind: "note", Session: "s2"},
	}
}

func logsServer(t *testing.T, mutate func(*mockDesk)) (*httptest.Server, *client) {
	t.Helper()
	srv := newTestServer(t, func(d *mockDesk) {
		d.events = logsFixture()
		if mutate != nil {
			mutate(d)
		}
	}, "")
	return srv, newClient(t, srv)
}

type logEventsResponse struct {
	Events []protocol.Event `json:"events"`
}

func getEvents(t *testing.T, c *client, query string) logEventsResponse {
	t.Helper()
	res, raw := c.do("GET", "/api/logs?"+query, "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("logs %s: status %d body %s", query, res.StatusCode, raw)
	}
	var out logEventsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("logs %s: decode %v: %s", query, err, raw)
	}
	return out
}

func eventIDsOf(es []protocol.Event) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.ID)
	}
	return out
}

func wantIDs(t *testing.T, got logEventsResponse, want ...string) {
	t.Helper()
	if !slices.Equal(eventIDsOf(got.Events), want) {
		t.Fatalf("got %v want %v", eventIDsOf(got.Events), want)
	}
}

// TestLogsSharedFilter: /api/logs filters by kind, agent, session, since
// and limit — exact matches, since inclusive, limit keeping the newest
// entries in ascending order, and combinations composing. No parameter
// keeps the unfiltered read every existing caller relies on.
func TestLogsSharedFilter(t *testing.T) {
	t.Parallel()
	_, c := logsServer(t, nil)
	since := time.Date(2025, 3, 1, 10, 0, 2, 123000000, time.UTC) // exactly event c

	wantIDs(t, getEvents(t, c, "project=demo&issue="), "a", "b", "c", "d")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&kind=model_in"), "a", "c")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&agent=dev"), "b", "c")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&session=s2"), "c", "d")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&since="+since.Format(time.RFC3339Nano)), "c", "d")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&limit=2"), "c", "d")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&limit=1"), "d")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&limit=0"), "a", "b", "c", "d")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&kind=model_in&agent=dev"), "c")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&kind=model_in&limit=1"), "c")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&profile=prof1"), "c")
	wantIDs(t, getEvents(t, c, "project=demo&issue=&profile=prof1&kind=model_in&limit=5"), "c")
}

// TestLogsInvalidFilterParams: an invalid since or limit is a clear 400 on
// both log endpoints, and the diagnostic never echoes the raw input.
func TestLogsInvalidFilterParams(t *testing.T) {
	t.Parallel()
	_, c := logsServer(t, nil)
	for _, endpoint := range []string{"/api/logs", "/api/logs/export"} {
		for query, leaked := range map[string]string{
			"since=yesterday": "yesterday",
			"limit=-1":        "-1",
			"limit=abc":       "abc",
		} {
			res, raw := c.do("GET", endpoint+"?project=demo&issue=&"+query, "", "", "alice")
			if res.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s %s must be a 400, got %d body %s", endpoint, query, res.StatusCode, raw)
			}
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("%s %s diagnostic must not echo the input: %s", endpoint, query, raw)
			}
		}
	}
}

// TestLogsExportFilteredNDJSON: the export streams exactly the filtered
// selection as NDJSON and stays an attachment.
func TestLogsExportFilteredNDJSON(t *testing.T) {
	t.Parallel()
	_, c := logsServer(t, nil)
	res, raw := c.do("GET", "/api/logs/export?project=demo&issue=&kind=model_in&limit=1", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("export status %d body %s", res.StatusCode, raw)
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("export must be an attachment, got %q", cd)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "application/x-ndjson") {
		t.Fatalf("export content type %q", ct)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("export must carry exactly the newest matching event, got %d lines: %s", len(lines), raw)
	}
	var e protocol.Event
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatalf("export line must be NDJSON: %v", err)
	}
	if e.ID != "c" {
		t.Fatalf("export kept %q, want the newest matching event c", e.ID)
	}
}
