package connector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// enrolledDesk wraps the mock with the protocol.EnrolledLister capability
// so the test can distinguish which desk read the console handler used.
type enrolledDesk struct {
	*mockDesk
	enrolled []protocol.Item
	err      error
}

func (d *enrolledDesk) EnrolledItems(_ context.Context, _ string) ([]protocol.Item, error) {
	return d.enrolled, d.err
}

// Issue #974: the console open list uses the desk's enrollment-scoped read
// when offered; a desk without the capability keeps the original unscoped
// list. List-read failures surface as errors, never as an empty result.
func TestConsoleItemsUseEnrollmentBoundary(t *testing.T) {
	t.Parallel()
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "old"}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "new"}})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	ids := func() []string {
		t.Helper()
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
		got := []string{}
		for _, it := range out.Items {
			got = append(got, it.Issue.ID)
		}
		return got
	}
	// Without the capability: the original unscoped list.
	if got := ids(); len(got) != 2 {
		t.Fatalf("unscoped list %v", got)
	}

	ed := &enrolledDesk{mockDesk: desk, enrolled: []protocol.Item{{Issue: protocol.Issue{ID: "new"}}}}
	h2, err := New(ed, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(h2)
	t.Cleanup(srv2.Close)
	c2 := newClient(t, srv2)
	res, raw := c2.do("GET", "/api/items?project=demo", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("status %d body %s", res.StatusCode, raw)
	}
	var out struct {
		Items []protocol.Item `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || out.Items[0].Issue.ID != "new" {
		t.Fatalf("enrolled list %v", out.Items)
	}

	ed.err = errors.New("desk down")
	res, raw = c2.do("GET", "/api/items?project=demo", "", "", "alice")
	if res.StatusCode == 200 {
		t.Fatalf("failure shown as success: %s", raw)
	}
}
