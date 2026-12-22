package connector

import (
	"encoding/json"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Web Console home list omits issues deferred with clickvibe:ignore while
// preserving every other label and the desk's own item reads for detail and
// non-console consumers.
func TestHomeItemsHideClickvibeIgnore(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "1", Title: "普通单", Labels: []string{"clickvibe"}}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "2", Title: "暂缓单", Labels: []string{"clickvibe", "clickvibe:ignore"}}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "3", Title: "大小写暂缓", Labels: []string{"Clickvibe:Ignore"}}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "4", Title: "忽略别名", Labels: []string{"clickvibe:ignored"}}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "5", Title: "草稿", Labels: []string{"draft"}}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "6", Title: "待答", Labels: []string{"question"}}})
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "7", Title: "不修", Labels: []string{"wontfix"}}})
	desk.addItem("other", protocol.Item{Issue: protocol.Issue{ID: "8", Title: "他项目暂缓", Labels: []string{"clickvibe:ignore"}}})
	desk.addItem("other", protocol.Item{Issue: protocol.Issue{ID: "9", Title: "他项目普通", Labels: []string{"clickvibe"}}})

	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	ids := func(path string) []string {
		t.Helper()
		res, raw := c.do("GET", path, "", "", "alice")
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d body %s", path, res.StatusCode, raw)
		}
		var out struct {
			Items []protocol.Item `json:"items"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s: decode: %v", path, err)
		}
		got := make([]string, 0, len(out.Items))
		for _, it := range out.Items {
			got = append(got, it.Issue.ID)
		}
		return got
	}
	assertIDs := func(path string, want ...string) {
		t.Helper()
		got := ids(path)
		if len(got) != len(want) {
			t.Fatalf("%s: got %v, want %v", path, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: got %v, want %v", path, got, want)
			}
		}
	}
	// The unfiltered list merges projects through the desk's map storage, so
	// assert its exact ID multiset without assuming cross-project order.
	assertIDSet := func(path string, want ...string) {
		t.Helper()
		got := ids(path)
		if len(got) != len(want) {
			t.Fatalf("%s: got %v, want %v", path, got, want)
		}
		gotSorted := append([]string(nil), got...)
		wantSorted := append([]string(nil), want...)
		sort.Strings(gotSorted)
		sort.Strings(wantSorted)
		for i := range wantSorted {
			if gotSorted[i] != wantSorted[i] {
				t.Fatalf("%s: got %v, want %v", path, got, want)
			}
		}
	}

	// Both the unfiltered home list and a per-project filter hide only the
	// clickvibe:ignore rows; per-project reads keep the server's original order.
	assertIDSet("/api/items", "1", "4", "5", "6", "7", "9")
	assertIDs("/api/items?project=demo", "1", "4", "5", "6", "7")
	assertIDs("/api/items?project=other", "9")

	// Non-homepage detail reads still see the ignored issue verbatim.
	res, raw := c.do("GET", "/api/issues/discussion?project=demo&issue=2", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("ignored issue discussion: status %d body %s", res.StatusCode, raw)
	}
	var detail struct {
		Item protocol.Item `json:"item"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil || detail.Item.Issue.ID != "2" {
		t.Fatalf("ignored issue detail lost: %s %v", raw, err)
	}
}
