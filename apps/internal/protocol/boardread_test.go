package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestBoardReadRoundTrip pins the wire shape wave 1 agreed on as the
// handoff contract for the Server archive and the connector's read
// endpoint: post_ids stays a JSON array even when the read hit nothing,
// and optional fields stay omitted.
func TestBoardReadRoundTrip(t *testing.T) {
	full := BoardRead{
		ID:      "0a1b",
		Time:    "2026-01-01T00:00:00Z",
		Project: "proj",
		Issue:   "698",
		Role:    "worker",
		Agent:   "contract",
		Profile: &Profile{ID: "p1", Name: "Contract"},
		Query:   "handoff",
		Filter:  &BoardFilter{Limit: 20},
		PostIDs: []string{"post-a"},
	}
	b, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var back BoardRead
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	bb, err := json.Marshal(back)
	if err != nil {
		t.Fatal(err)
	}
	if string(bb) != string(b) {
		t.Fatalf("round trip mismatch: %s vs %s", bb, b)
	}
	if !strings.Contains(string(b), `"post_ids":["post-a"]`) {
		t.Fatalf("post_ids wire name wrong: %s", b)
	}

	empty, err := json.Marshal(BoardRead{ID: "x", Time: "t", Project: "p", Issue: "i", Role: "worker", Agent: "a", PostIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(empty), `"post_ids":[]`) {
		t.Fatalf("an empty read must keep an empty array, got: %s", empty)
	}
	for _, leaked := range []string{`"profile"`, `"query"`, `"filter"`} {
		if strings.Contains(string(empty), leaked) {
			t.Fatalf("optional field %s must be omitted on an empty read: %s", leaked, empty)
		}
	}
}

func TestValidBoardPostIDAndFilterRoundTrip(t *testing.T) {
	hex64 := strings.Repeat("a", 64)
	for _, id := range []string{"p1", hex64, strings.Repeat("z", BoardMaxIDLen), "post-中文-1"} {
		if !ValidBoardPostID(id) {
			t.Fatalf("expected valid board post id: %q", id)
		}
	}
	for _, id := range []string{
		"",
		"   ",
		"p1 ",
		" p1",
		"p 1",
		"p1\tp2",
		"p1\np2",
		"p1\rp2",
		"p1\x00p2",
		"p1\x7fp2",
		"p1\u00a0p2",
		"p1\u3000p2",
		strings.Repeat("a", BoardMaxIDLen+1),
	} {
		if ValidBoardPostID(id) {
			t.Fatalf("expected invalid board post id: %q", id)
		}
	}

	b, err := json.Marshal(BoardFilter{ID: hex64, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"id":"`+hex64+`"`) {
		t.Fatalf("missing id field: %s", b)
	}
	var back BoardFilter
	if err := json.Unmarshal(b, &back); err != nil || back.ID != hex64 || back.Limit != 20 {
		t.Fatalf("round trip mismatch: %+v %v", back, err)
	}
	empty, err := json.Marshal(BoardFilter{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), `"id"`) || strings.Contains(string(empty), `"sort"`) || strings.Contains(string(empty), `"pinned"`) {
		t.Fatalf("empty optional fields must be omitted: %s", empty)
	}

	// ValidBoardSort accepts only empty, newest, and quoted.
	for _, s := range []string{"", BoardSortNewest, BoardSortQuoted} {
		if !ValidBoardSort(s) {
			t.Fatalf("expected valid board sort: %q", s)
		}
	}
	for _, s := range []string{"hot", "oldest", "QUOTED", " quoted", "newest "} {
		if ValidBoardSort(s) {
			t.Fatalf("expected invalid board sort: %q", s)
		}
	}

	pf, err := json.Marshal(BoardFilter{Sort: BoardSortQuoted, Pinned: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var pfBack BoardFilter
	if err := json.Unmarshal(pf, &pfBack); err != nil || pfBack.Sort != BoardSortQuoted || !pfBack.Pinned || pfBack.Limit != 10 {
		t.Fatalf("sort/pinned filter round trip mismatch: %+v %v", pfBack, err)
	}

	postRaw, err := json.Marshal(Post{
		BoardRequest: BoardRequest{ID: "p1", Agent: "a", Role: "worker", Op: "post", Text: "hi"},
		Time:         "2026-01-01T00:00:00Z",
		Project:      "demo",
		QuoteCount:   3,
		Pinned:       true,
		PinnedAt:     "2026-01-02T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(postRaw), `"quote_count":3`) || !strings.Contains(string(postRaw), `"pinned":true`) || !strings.Contains(string(postRaw), `"pinned_at":"2026-01-02T00:00:00Z"`) {
		t.Fatalf("missing pin/quote metadata on post: %s", postRaw)
	}
	plainRaw, err := json.Marshal(Post{BoardRequest: BoardRequest{ID: "p2"}, Time: "t", Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, omitted := range []string{`"quote_count"`, `"pinned"`, `"pinned_at"`} {
		if strings.Contains(string(plainRaw), omitted) {
			t.Fatalf("zero metadata %s must be omitted: %s", omitted, plainRaw)
		}
	}
}
