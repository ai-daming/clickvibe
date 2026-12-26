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

// Issue #974: GET /api/items is a shared read — Workspace passes it to
// TodoPage and the conversation todos, OpsOverview and the dependency graph
// call it too — so the handler passes every row through unchanged,
// including rows the project list will hide via the server-computed
// pre_enrollment annotation. List-read failures surface as errors, never as
// an empty result.
func TestConsoleItemsKeepSharedPayloadWithAnnotation(t *testing.T) {
	t.Parallel()
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "old"}, PreEnrollment: true})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "new"}})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	res, raw := c.do("GET", "/api/items?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, raw)
	}
	var out struct {
		Items []protocol.Item `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", raw)
	}
	if len(out.Items) != 2 {
		t.Fatalf("shared consumers keep every row: %s", raw)
	}
	if !out.Items[0].PreEnrollment || out.Items[1].PreEnrollment {
		t.Fatalf("annotation %v", out.Items)
	}
	// The annotation is visible on the wire for the Web list to filter.
	if want := `"pre_enrollment":true`; !strings.Contains(string(raw), want) {
		t.Fatalf("wire payload misses %s: %s", want, raw)
	}

	// Failure path: a desk list failure stays a diagnosable error.
	failing := &failingDesk{mockDesk: desk, err: errors.New("desk down")}
	h2, err := New(failing, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(h2)
	t.Cleanup(srv2.Close)
	c2 := newClient(t, srv2)
	res, raw = c2.do("GET", "/api/items?project=demo", "", "", "alice")
	if res.StatusCode == 200 {
		t.Fatalf("failure shown as success: %s", raw)
	}
}

type failingDesk struct {
	*mockDesk
	err error
}

func (d *failingDesk) Items(_ context.Context, _ string) ([]protocol.Item, error) {
	return nil, d.err
}
