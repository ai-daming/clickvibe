package server

// #1005 wave 2 joint HTTP acceptance: the two agreed paths served through
// the real connector entry over a real Server. While a history-style event
// scan holds the archive lock (the #995 stall), the lightweight
// /api/items?runtime=omit read still returns the newest statuses —
// including an open human-recovery item — while the full list and the
// /api/items/runtime statistics read wait and complete with their stats
// once the scan releases. Each endpoint reports its own desk-stage failure
// and the ignore boundary matches GET /api/items.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// itemsHTTPFixture wires the production console stack (Server gate in front
// of the real connector over the real Server) the way consoleGateFixture
// does, and leaves one open human-recovery item (#995 family): started,
// then finished with needs_input so it waits on a human decision.
func itemsHTTPFixture(t *testing.T) (*Server, http.Handler, p.Job) {
	t.Helper()
	s, h, _ := consoleGateFixture(t, false, nil)
	j, _ := ready(t, s)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	itemTeamStart(t, s, j.Claim, j.Issue.ID, base)
	if err := s.Finish(context.Background(), j.Claim, p.Result{Status: "needs_input", Summary: "Reviewer 超时，等待人工恢复"}); err != nil {
		t.Fatalf("finish needs_input: %v", err)
	}
	return s, h, j
}

func getItems(t *testing.T, h http.Handler, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.ServeHTTP(w, req); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("request %s stalled past 20s", path)
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: non-JSON body %q", path, w.Body.String())
	}
	return w.Code, out
}

// While the archive lock is held, the lightweight read answers with the
// newest status facts (the open human-recovery item included, statistics
// absent); the full list and the runtime projection complete once the scan
// releases and carry the statistics then.
func TestItemsHTTPUnderArchiveScanLock(t *testing.T) {
	t.Parallel()
	s, h, j := itemsHTTPFixture(t)

	s.archive.Lock()
	release := make(chan struct{})
	go func() { <-release; s.archive.Unlock() }()

	// The lightweight path must not wait on the scan.
	code, body := getItems(t, h, "/api/items?project=demo&runtime=omit")
	if code != 200 {
		t.Fatalf("runtime=omit status %d body %v", code, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("runtime=omit items: %v", body)
	}
	light, _ := items[0].(map[string]any)
	if light["status"] != "needs_input" || !strings.Contains(light["detail"].(string), "等待人工恢复") {
		t.Fatalf("lightweight item lost the open human-recovery state: %v", light)
	}
	raw, _ := json.Marshal(light)
	for _, key := range []string{"first_start", "start_missing", "usage"} {
		if strings.Contains(string(raw), `"`+key+`"`) {
			t.Fatalf("runtime=omit carried %s: %s", key, raw)
		}
	}
	close(release)

	// After the scan releases, both statistics reads complete.
	code, body = getItems(t, h, "/api/items/runtime?project=demo")
	if code != 200 {
		t.Fatalf("runtime status %d body %v", code, body)
	}
	rows, _ := body["items"].([]any)
	if len(rows) != 1 {
		t.Fatalf("runtime rows: %v", body)
	}
	row, _ := rows[0].(map[string]any)
	if row["project"] != "demo" || row["issue_id"] != j.Issue.ID {
		t.Fatalf("runtime row identity: %v", row)
	}
	if row["first_start"] == nil || row["usage"] == nil {
		t.Fatalf("runtime row missing statistics after the scan released: %v", row)
	}
	if _, ok := row["start_missing"]; ok {
		t.Fatalf("runtime row reported a missing start despite a proven one: %v", row)
	}
	code, body = getItems(t, h, "/api/items?project=demo")
	if code != 200 {
		t.Fatalf("full items status %d body %v", code, body)
	}
	items, _ = body["items"].([]any)
	full, _ := items[0].(map[string]any)
	if full["status"] != "needs_input" || full["first_start"] == nil || full["usage"] == nil {
		t.Fatalf("full list lost status or statistics: %v", full)
	}
}

// A corrupt issue archive never blocks the lightweight read and never
// erases the verified facts of the runtime projection: the usage summary
// reports the bounded archive gap, the endpoint answers 200, and the
// lightweight path stays clean.
func TestItemsHTTPRuntimeKeepsGapBesideVerifiedFacts(t *testing.T) {
	t.Parallel()
	s, h, j := itemsHTTPFixture(t)
	corruptIssueArchive(t, s, "demo", j.Issue.ID)

	code, body := getItems(t, h, "/api/items/runtime?project=demo")
	if code != 200 {
		t.Fatalf("runtime status %d body %v", code, body)
	}
	raw, _ := json.Marshal(body["items"])
	usage, ok := extractUsage(t, raw)
	if !ok {
		t.Fatalf("runtime row carried no usage: %s", raw)
	}
	gaps, _ := usage["gaps"].([]any)
	if len(gaps) == 0 {
		t.Fatalf("corrupt archive left no usage gap: %s", raw)
	}
	code, body = getItems(t, h, "/api/items?project=demo&runtime=omit")
	if code != 200 {
		t.Fatalf("runtime=omit status %d over a corrupt archive: %v", code, body)
	}
}

func extractUsage(t *testing.T, raw []byte) (map[string]any, bool) {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("runtime rows parse: %v %s", err, raw)
	}
	u, ok := rows[0]["usage"].(map[string]any)
	return u, ok
}

// Unknown projects keep the Items contract on both new paths, and each
// endpoint reports its own desk-stage failure independently.
func TestItemsHTTPScopeAndFailureIsolation(t *testing.T) {
	t.Parallel()
	_, h, _ := consoleGateFixture(t, false, nil)
	for _, path := range []string{
		"/api/items?project=nonsense",
		"/api/items?project=nonsense&runtime=omit",
		"/api/items/runtime?project=nonsense",
	} {
		code, body := getItems(t, h, path)
		if code == 200 {
			t.Fatalf("%s accepted an unknown project: %v", path, body)
		}
	}
	// The known-project endpoints still answer after the refusals.
	if code, body := getItems(t, h, "/api/items?project=demo&runtime=omit"); code != 200 {
		t.Fatalf("known project after refusals: %d %v", code, body)
	}
}
