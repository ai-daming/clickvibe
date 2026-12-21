package protocol

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// One fixed clock for the query fixtures; RFC3339Nano keeps the digits.
var (
	logT0 = time.Date(2025, 3, 1, 10, 0, 0, 0, time.UTC)
	logT1 = logT0.Add(500 * time.Millisecond)
	logT2 = logT0.Add(time.Second)
)

// logEvents is a time-ascending fixture: two runs (s1, s2), three agents,
// one profile-carrying worker event and one legacy event with a broken
// recorded clock.
func logEvents() []Event {
	return []Event{
		{ID: "a", Time: logT0.Format(time.RFC3339Nano), Agent: "lead", Role: "lead", Kind: "model_in", Session: "s1"},
		{ID: "b", Time: logT1.Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "command", Session: "s1", Profile: &Profile{ID: "prof1"}},
		{ID: "c", Time: logT2.Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "model_in", Session: "s2"},
		{ID: "bad", Time: "not-a-time", Agent: "dev", Role: "worker", Kind: "note"},
	}
}

func eventIDs(es []Event) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.ID)
	}
	return out
}

// TestParseLogQueryDefaults: no parameter filters anything and an absent
// limit is unlimited — the exact shape of every existing caller.
func TestParseLogQueryDefaults(t *testing.T) {
	q, err := ParseLogQuery(url.Values{})
	if err != nil {
		t.Fatalf("empty query must parse: %v", err)
	}
	zero := LogQuery{}
	if q != zero {
		t.Fatalf("empty query must stay zero, got %+v", q)
	}
	for _, v := range []string{"project", "issue", "profile", "kind", "agent", "session", "since", "limit"} {
		q, err = ParseLogQuery(url.Values{v: {""}})
		if err != nil || q != zero {
			t.Fatalf("empty %s must parse as absent: %+v %v", v, q, err)
		}
	}
}

// TestParseLogQueryFields: every parameter lands in the query struct and
// limit zero stays unlimited.
func TestParseLogQueryFields(t *testing.T) {
	v := url.Values{
		"project": {"demo"}, "issue": {"opaque"}, "profile": {"prof1"},
		"kind": {"model_in"}, "agent": {"dev"}, "session": {"s1"},
		"since": {logT1.Format(time.RFC3339Nano)}, "limit": {"2"},
	}
	q, err := ParseLogQuery(v)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if q.Project != "demo" || q.Issue != "opaque" || q.Profile != "prof1" ||
		q.Kind != "model_in" || q.Agent != "dev" || q.Session != "s1" {
		t.Fatalf("fields lost: %+v", q)
	}
	if !q.Since.Equal(logT1) {
		t.Fatalf("since lost: %+v", q.Since)
	}
	if q.Limit != 2 {
		t.Fatalf("limit lost: %d", q.Limit)
	}
	q, err = ParseLogQuery(url.Values{"limit": {"0"}})
	if err != nil || q.Limit != 0 {
		t.Fatalf("limit 0 is unlimited, got %d %v", q.Limit, err)
	}
}

// TestParseLogQueryRejectsInvalid: an invalid since or limit is refused,
// the diagnostic states what the parameter needs — since an RFC3339 time,
// limit a non-negative integer — and never echoes the raw input.
func TestParseLogQueryRejectsInvalid(t *testing.T) {
	for _, bad := range []string{"yesterday", "2025-13-40T00:00:00Z", "1735000000"} {
		_, err := ParseLogQuery(url.Values{"since": {bad}})
		if !errors.Is(err, errLogSince) {
			t.Fatalf("since %q must be refused, got %v", bad, err)
		}
		if err == nil {
			continue
		}
		if !strings.Contains(err.Error(), "RFC3339") {
			t.Fatalf("since diagnostic must state the RFC3339 requirement: %q", err.Error())
		}
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("diagnostic must not echo the input: %q", err.Error())
		}
	}
	for _, bad := range []string{"-1", "abc", "1.5", " 2"} {
		_, err := ParseLogQuery(url.Values{"limit": {bad}})
		if !errors.Is(err, errLogLimit) {
			t.Fatalf("limit %q must be refused, got %v", bad, err)
		}
		if err == nil {
			continue
		}
		if !strings.Contains(err.Error(), "非负整数") {
			t.Fatalf("limit diagnostic must state the non-negative integer requirement: %q", err.Error())
		}
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("diagnostic must not echo the input: %q", err.Error())
		}
	}
}

// TestLogQueryMatch: exact field matches, empty matches everything, since
// includes its boundary, and an event with a broken clock only survives
// when no since is requested.
func TestLogQueryMatch(t *testing.T) {
	es := logEvents()
	if got := eventIDs(es); !slices.Equal(got, []string{"a", "b", "c", "bad"}) {
		t.Fatalf("fixture order broken: %v", got)
	}
	cases := []struct {
		name string
		q    LogQuery
		want []string
	}{
		{"kind exact", LogQuery{Kind: "model_in"}, []string{"a", "c"}},
		{"kind exact rejects partial", LogQuery{Kind: "model"}, nil},
		{"agent exact", LogQuery{Agent: "dev"}, []string{"b", "c", "bad"}},
		{"session exact", LogQuery{Session: "s2"}, []string{"c"}},
		{"profile exact", LogQuery{Profile: "prof1"}, []string{"b"}},
		{"profile misses unprofiled", LogQuery{Profile: "nope"}, nil},
		{"since inclusive boundary", LogQuery{Since: logT1}, []string{"b", "c"}},
		{"since excludes broken clock", LogQuery{Since: logT0}, []string{"a", "b", "c"}},
		{"no since keeps broken clock", LogQuery{}, []string{"a", "b", "c", "bad"}},
		{"combined", LogQuery{Kind: "model_in", Agent: "dev"}, []string{"c"}},
	}
	for _, tc := range cases {
		var got []string
		for _, e := range es {
			if tc.q.Match(e) {
				got = append(got, e.ID)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
