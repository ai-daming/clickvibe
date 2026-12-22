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
