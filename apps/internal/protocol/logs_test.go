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

// TestParseLogQueryExtensions: additive parameters land in their fields,
// page=1 is the explicit index first-page marker, and old request forms
// (including limit alone) stay on the legacy read path.
func TestParseLogQueryExtensions(t *testing.T) {
	cursor := EncodeLogCursor(LogCursor{
		Snapshot: "snap-1", Through: logT2, Filter: "f1",
		At: logT1.UTC().Format(time.RFC3339Nano), Project: "demo", Issue: "opaque", ID: "b",
	})
	q, err := ParseLogQuery(url.Values{
		"project": {"demo"}, "issue": {"opaque"}, "page": {"1"},
		"limit": {"2"}, "until": {logT2.Format(time.RFC3339Nano)},
		"call": {"call-1"}, "provider": {"zhipu"}, "model": {"glm-5"},
		"result": {"ok"}, "pr": {"42"}, "commit": {"abc123"}, "candidate": {"def456"},
		"q": {"needle"}, "cursor": {cursor},
	})
	if err != nil {
		t.Fatalf("parse extensions: %v", err)
	}
	if q.Page != 1 || q.Limit != 2 || !q.Until.Equal(logT2) || q.Cursor != cursor ||
		q.Call != "call-1" || q.Provider != "zhipu" || q.Model != "glm-5" ||
		q.Result != "ok" || q.PR != "42" || q.Commit != "abc123" ||
		q.Candidate != "def456" || q.Text != "needle" {
		t.Fatalf("extension fields lost: %+v", q)
	}
	if !q.UsesIndex() {
		t.Fatal("explicit page/cursor/new filters must select the index path")
	}
	for _, raw := range []url.Values{
		{},
		{"project": {"demo"}, "issue": {"opaque"}, "limit": {"2"}},
		{"project": {"demo"}, "kind": {"command"}, "since": {logT0.Format(time.RFC3339Nano)}},
	} {
		q, err := ParseLogQuery(raw)
		if err != nil || q.UsesIndex() {
			t.Fatalf("old request form %v must stay legacy: %+v %v", raw, q, err)
		}
	}
	for _, raw := range []url.Values{
		{"page": {"1"}}, {"cursor": {cursor}}, {"until": {logT2.Format(time.RFC3339Nano)}},
		{"call": {"c"}}, {"provider": {"p"}}, {"model": {"m"}}, {"result": {"r"}},
		{"pr": {"1"}}, {"commit": {"abc"}}, {"candidate": {"abc"}},
		{"project": {"demo"}, "q": {"needle"}},
	} {
		q, err := ParseLogQuery(raw)
		if err != nil || !q.UsesIndex() {
			t.Fatalf("new index form %v must select index: %+v %v", raw, q, err)
		}
	}
}

// TestParseLogQueryExtensionRejects: bad new parameters fail with a
// bounded diagnostic that never echoes the raw input.
func TestParseLogQueryExtensionRejects(t *testing.T) {
	badCursor := "not-a-cursor"
	cases := []struct {
		name string
		vals url.Values
		want error
		leak string
	}{
		{"bad until", url.Values{"until": {"tomorrow"}}, errLogUntil, "tomorrow"},
		{"until before since", url.Values{
			"since": {logT1.Format(time.RFC3339Nano)}, "until": {logT0.Format(time.RFC3339Nano)},
		}, errLogRange, logT1.Format(time.RFC3339Nano)},
		{"bad page", url.Values{"page": {"2"}}, errLogPage, "2"},
		{"bad cursor", url.Values{"cursor": {badCursor}}, ErrLogCursor, badCursor},
		{"unscoped search", url.Values{"q": {"secret-needle"}}, errLogSearchScope, "secret-needle"},
	}
	for _, tc := range cases {
		_, err := ParseLogQuery(tc.vals)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v want %v", tc.name, err, tc.want)
		}
		if strings.Contains(err.Error(), tc.leak) {
			t.Fatalf("%s diagnostic echoed raw input: %q", tc.name, err.Error())
		}
	}
}

// TestLogQueryMatchExtensions: new identifier filters match explicit
// fields only (with the narrow legacy Audit fallbacks), missing fields
// never match a filter asking for one, until is inclusive, and a query
// without the filter still sees old events.
func TestLogQueryMatchExtensions(t *testing.T) {
	base := logEvents()
	base = append(base,
		Event{ID: "e1", Time: logT1.Format(time.RFC3339Nano), Call: "call-1", Provider: "zhipu", Model: "glm-5", Result: "ok", PR: "42", Candidate: "cand1", Commits: []string{"abc", "def"}},
		Event{ID: "e2", Time: logT2.Format(time.RFC3339Nano), Audit: &Audit{RequestID: "call-1", Outcome: "ok"}},
	)
	cases := []struct {
		name string
		q    LogQuery
		want []string
	}{
		{"call explicit", LogQuery{Call: "call-1"}, []string{"e1", "e2"}},
		{"call explicit overrides audit fallback", LogQuery{Call: "other"}, nil},
		{"provider exact", LogQuery{Provider: "zhipu"}, []string{"e1"}},
		{"model exact", LogQuery{Model: "glm-5"}, []string{"e1"}},
		{"result explicit + legacy outcome", LogQuery{Result: "ok"}, []string{"e1", "e2"}},
		{"pr exact", LogQuery{PR: "42"}, []string{"e1"}},
		{"candidate exact", LogQuery{Candidate: "cand1"}, []string{"e1"}},
		{"commit candidate or delivered", LogQuery{Commit: "abc"}, []string{"e1"}},
		{"commit candidate head", LogQuery{Commit: "cand1"}, []string{"e1"}},
		{"until inclusive", LogQuery{Until: logT1}, []string{"a", "b", "e1"}},
		{"until excludes broken clock", LogQuery{Until: logT2}, []string{"a", "b", "c", "e1", "e2"}},
		{"no filter keeps broken clock", LogQuery{}, []string{"a", "b", "c", "bad", "e1", "e2"}},
	}
	for _, tc := range cases {
		var got []string
		for _, e := range base {
			if tc.q.Match(e) {
				got = append(got, e.ID)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// TestLogCursorRoundTrip: the opaque cursor is URL-safe, enforces the
// pinned snapshot/key fields, and fails damaged tokens without echoing.
func TestLogCursorRoundTrip(t *testing.T) {
	c := LogCursor{
		Snapshot: "snap-1", Through: logT2, Filter: "filter-hash",
		At: logT1.UTC().Format(time.RFC3339Nano), Project: "demo", Issue: "opaque", ID: "b",
	}
	raw := EncodeLogCursor(c)
	if raw == "" || strings.ContainsAny(raw, "+/=") {
		t.Fatalf("cursor is not opaque URL-safe base64url: %q", raw)
	}
	got, err := DecodeLogCursor(raw)
	if err != nil {
		t.Fatalf("decode round trip: %v", err)
	}
	if got.V != 1 || got.Snapshot != c.Snapshot || !got.Through.Equal(c.Through) ||
		got.Filter != c.Filter || got.ID != c.ID || !got.Key().Equal(LogKey{At: logT1, Project: "demo", Issue: "opaque", ID: "b"}) {
		t.Fatalf("cursor round trip changed facts: %+v", got)
	}
	for _, bad := range []string{"", "%%%", "abc", EncodeLogCursor(LogCursor{At: "x", Snapshot: "s", ID: "i"}),
		EncodeLogCursor(LogCursor{At: logT0.Format(time.RFC3339Nano), Snapshot: "", ID: "i"})} {
		if _, err := DecodeLogCursor(bad); !errors.Is(err, ErrLogCursor) || strings.Contains(err.Error(), bad) && bad != "" {
			t.Fatalf("bad cursor %q: %v", bad, err)
		}
	}
}

// TestLogKeyOrder: time ties are broken by project, issue and event ID
// deterministically, and invalid clocks sort as zero without vanishing.
func TestLogKeyOrder(t *testing.T) {
	at := logT1.UTC().Format(time.RFC3339Nano)
	es := []Event{
		{Project: "p", Issue: "i", ID: "b", Time: at},
		{Project: "p", Issue: "i", ID: "a", Time: at},
		{Project: "p", Issue: "j", ID: "a", Time: at},
		{Project: "q", Issue: "a", ID: "a", Time: at},
		{Project: "p", Issue: "i", ID: "z", Time: "broken"},
	}
	slices.SortFunc(es, func(a, b Event) int {
		ka, kb := LogEventKey(a), LogEventKey(b)
		if ka.Before(kb) {
			return -1
		}
		if kb.Before(ka) {
			return 1
		}
		return 0
	})
	var got []string
	for _, e := range es {
		got = append(got, e.ID+"@"+e.Project+e.Issue)
	}
	want := []string{"z@pi", "a@pi", "b@pi", "a@pj", "a@qa"}
	if !slices.Equal(got, want) {
		t.Fatalf("order: got %v want %v", got, want)
	}
}

// TestLogManifestDedupesOriginals: a digest referenced by two events is
// listed once with both event IDs, and attachment download entries are
// generated for the shared authenticated artifact route.
func TestLogManifestDedupesOriginals(t *testing.T) {
	digest := strings.Repeat("a", 64)
	e1 := Event{Project: "demo", Issue: "opaque", ID: "e1", Time: logT0.Format(time.RFC3339Nano), Kind: "artifact", To: digest, Text: "delivery/a.txt"}
	e2 := Event{Project: "demo", Issue: "opaque", ID: "e2", Time: logT1.Format(time.RFC3339Nano), Kind: "artifact", To: digest, Text: "delivery/a.txt"}
	m := LogManifestFromEvents([]Event{e1, e2})
	if m.Coverage != nil || !m.Complete || len(m.Events) != 2 {
		t.Fatalf("legacy manifest shape: %+v", m)
	}
	if len(m.Originals) != 1 {
		t.Fatalf("digest must be deduplicated: %+v", m.Originals)
	}
	o := m.Originals[0]
	if o.Digest != digest || !slices.Equal(o.EventIDs, []string{"e1", "e2"}) ||
		o.DownloadURL != "/api/logs/artifact?digest="+digest+"&issue=opaque&project=demo" {
		t.Fatalf("manifest original: %+v", o)
	}
	page := LogPage{Events: []LogItem{{Event: e1, Attachments: []LogAttachment{{Digest: digest}}}}, Coverage: LogCoverage{Snapshot: "s"}, Complete: false, Incomplete: []LogGap{{Scope: "index", Reason: "lag"}}}
	pm := LogManifestFromPage(page)
	if pm.Coverage == nil || pm.Coverage.Snapshot != "s" || pm.Complete || len(pm.Incomplete) != 1 || len(pm.Originals) != 1 {
		t.Fatalf("page manifest: %+v", pm)
	}
}
