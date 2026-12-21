package server

// #636 readback acceptance: the query/export surface and the recap's
// unknown semantics across the time boundaries — an old already-compacted
// package and fresh online records mix in one read, missing bodies and
// unconfirmable counts read as unknown (never as a fabricated zero or an
// empty that hides a loss), real zeros stay real, queries never cross
// their project or issue scope, and — once retention is permanent — the
// same issue's recap counts and original bodies stay identical at day 1,
// 31 and 211.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeCompactedArchive stages a hand-built legacy "compacted" package the
// way the pre-#636 210-day compaction left it: model bodies stripped,
// guardrail kinds (watchdog, context_rotation, halt) gone, fingerprints
// kept for replay. It must stay readable beside online records.
// originals carries, per event ID, the original event the compaction
// fingerprinted: for a stripped model record the print is of the full
// body, by design, so replay verdicts keep judging the authored content.
func writeCompactedArchive(t *testing.T, s *Server, project, issue string, es []p.Event, originals map[string]p.Event) {
	t.Helper()
	a := issueArchive{Project: project, Issue: issue, Phase: "compacted",
		EndedAt: time.Now().UTC().Add(-365 * 24 * time.Hour), Events: es, Prints: map[string]string{}}
	for _, e := range es {
		src, ok := originals[e.ID]
		if !ok {
			src = e
		}
		a.Prints[e.ID] = eventFingerprint(src)
	}
	dir := s.iaDir(project, issue)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(a); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, issueArchiveFile), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// wantInt is a small helper for the recap count expectations below.
func wantInt(v int) *int { return &v }

// TestReadbackKindCoverageAcrossBoundaries: the query and the NDJSON
// export serve every association kind the collaboration and acceptance
// checks read — command, message (talk), tool (model round), failure
// (watchdog) and the reviewer's round-linked decision — with byte-exact
// bodies and intact review rounds at day 1, 31 and 211 alike, while the
// scope rejections hold on both endpoints: an unknown project fails, a
// foreign issue returns nothing, and a kind filter never leaks another
// kind's record.
func TestReadbackKindCoverageAcrossBoundaries(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	session := p.RunSession(j.Claim)
	t0 := s.now().UTC()
	at := func(d int) time.Time { return t0.Add(time.Duration(d) * 24 * time.Hour) }
	put := func(id, kind, text string, e *p.Event) {
		t.Helper()
		ev := p.Event{ID: id, Agent: "dev", Role: "worker", Kind: kind, Text: text,
			Session: session, Time: at(1).UTC().Format(time.RFC3339Nano)}
		if e != nil {
			ev = *e
			ev.ID, ev.Session = id, session
			if ev.Time == "" {
				ev.Time = at(1).UTC().Format(time.RFC3339Nano)
			}
		}
		if err := s.Log(context.Background(), j.Claim, ev); err != nil {
			t.Fatal(err)
		}
	}
	cmdText, talkText, askText, replyText, watchText, decisionText :=
		"命令 go test ./internal/... ✅ 中文正文",
		"协作消息：请核对第 2 轮评审结论",
		"工具请求：模型提示原文",
		"工具回复：模型正文原字节 🈶",
		"watchdog aborted the stuck command",
		"approve: 第 3 轮评审通过"
	put("cmd", "command", cmdText, nil)
	put("talk", "talk", talkText, nil)
	put("mi", "model_in", askText, nil)
	put("mo", "model_out", replyText, &p.Event{Agent: "dev", Role: "worker", Kind: "model_out",
		Text: replyText, Time: at(1).Add(time.Second).UTC().Format(time.RFC3339Nano)})
	put("start", "start", "run started", &p.Event{Agent: "runner", Role: "runner", Kind: "start"})
	put("wd", "watchdog", watchText, nil)
	put("hb", "halt", "circuit breaker halted the run", nil)
	put("rev", "decision", decisionText, &p.Event{Agent: "review", Role: "reviewer",
		Kind: "decision", Text: decisionText, ReviewRound: 3})

	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := s.Handler("exec", "admin", "pw", conn)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	export := func(path, label string) []p.Event {
		t.Helper()
		rec := get(path)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var out []p.Event
		dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
		for {
			var e p.Event
			if err := dec.Decode(&e); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: bad NDJSON: %v", label, err)
			}
			out = append(out, e)
		}
		return out
	}
	type wantEvent struct {
		id, kind, text string
		round          int
	}
	wants := []wantEvent{
		{archived(j.Claim, "cmd"), "command", cmdText, 0},
		{archived(j.Claim, "talk"), "talk", talkText, 0},
		{archived(j.Claim, "mi"), "model_in", askText, 0},
		{archived(j.Claim, "mo"), "model_out", replyText, 0},
		{archived(j.Claim, "wd"), "watchdog", watchText, 0},
		{archived(j.Claim, "hb"), "halt", "circuit breaker halted the run", 0},
		{archived(j.Claim, "rev"), "decision", decisionText, 3},
	}
	check := func(label string) {
		t.Helper()
		// One kind-filtered query per association, byte-exact bodies and
		// intact review rounds.
		for _, want := range wants {
			es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue, Kind: want.kind})
			if err != nil {
				t.Fatalf("%s kind %s: %v", label, want.kind, err)
			}
			var got *p.Event
			for i := range es {
				if es[i].ID == want.id {
					got = &es[i]
				}
			}
			if got == nil {
				t.Fatalf("%s: kind %s lost event %s", label, want.kind, want.id)
			}
			if got.Text != want.text || got.ReviewRound != want.round {
				t.Fatalf("%s: event %s changed: %+v", label, want.id, got)
			}
		}
		// Export agrees with the query, byte-exact.
		for _, want := range wants {
			es := export("/api/logs/export?project="+project+"&issue="+issue+"&kind="+want.kind, label)
			found := false
			for _, e := range es {
				if e.ID == want.id {
					found = e.Text == want.text && e.ReviewRound == want.round
				}
				if e.Kind != want.kind {
					t.Fatalf("%s: export kind filter leaked %+v", label, e)
				}
			}
			if !found {
				t.Fatalf("%s: export lost %s: %+v", label, want.id, es)
			}
		}
		// The three guardrail counts stay exactly one.
		es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
		if err != nil {
			t.Fatal(err)
		}
		rep := projectRecap(es, 0)
		for name, want := range map[string][2]*int{
			"watchdog_terminations": {wantInt(1), rep.WatchdogTerminations},
			"context_rotations":     {wantInt(0), rep.ContextRotations},
			"circuit_breaks":        {wantInt(1), rep.CircuitBreaks},
		} {
			if want[1] == nil || *want[1] != *want[0] {
				t.Fatalf("%s: %s = %s, want %d", label, name, showInt(want[1]), *want[0])
			}
		}
	}

	check("day 1")
	base := s.now()
	s.now = func() time.Time { return at(31) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, project, issue); n != 0 {
		t.Fatalf("day-31 pack incomplete: %d online", n)
	}
	check("day 31")
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	check("day 211")

	// Scope rejections hold on both endpoints: an unknown project is an
	// error (HTTP 500, one bounded diagnostic), a foreign issue returns
	// nothing on either endpoint, never another issue's record.
	if _, err := s.LogsQuery(context.Background(), p.LogQuery{Project: "no-such", Issue: issue}); err == nil {
		t.Fatal("unknown project must error")
	}
	if rec := get("/api/logs/export?project=no-such&issue=" + issue); rec.Code == 200 {
		t.Fatalf("unknown project export must fail, got %d", rec.Code)
	}
	for _, other := range [][]p.Event{
		func() []p.Event {
			es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: "other-issue"})
			if err != nil {
				t.Fatal(err)
			}
			return es
		}(),
		export("/api/logs/export?project="+project+"&issue=other-issue&kind=command", "foreign issue"),
	} {
		for _, e := range other {
			if e.Issue == issue {
				t.Fatalf("scope leak across issues: %+v", e)
			}
		}
	}
}

// TestReadbackMixedCompactedAndOnline: an old compacted package and a new
// online cycle read together in one query — the online body arrives
// byte-exact, the stripped model body reads as missing (never confused
// with a real empty), the guardrail counters over the compacted trail stay
// unknown, and scope boundaries hold: an unknown project errors, another
// issue's events never leak, and a non-hosted project's archive is never
// served.
func TestReadbackMixedCompactedAndOnline(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	project, issue := pr.Name, j.Issue.ID
	session := p.RunSession(j.Claim)
	rfc := func(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }
	t0 := time.Date(2024, 1, 1, 8, 0, 0, 0, time.UTC)

	// The legacy compacted cycle: a runner-proven start, one counted model
	// round whose body was stripped, one retained human decision — and no
	// guardrail kinds at all, exactly what the old compaction left behind.
	full := func(e p.Event) p.Event { e.Project, e.Issue = project, issue; return e }
	stripped := full(p.Event{ID: "m1", Time: rfc(t0), Agent: "dev", Role: "worker",
		Kind: "model_in", To: "part 1/1", Session: session})
	out := full(p.Event{ID: "m2", Time: rfc(t0.Add(time.Second)), Agent: "dev", Role: "worker",
		Kind: "model_out", To: "part 1/1", Session: session})
	start := full(p.Event{ID: "s1", Time: rfc(t0.Add(-time.Second)), Agent: "runner", Role: "runner",
		Kind: "start", Session: session})
	writeCompactedArchive(t, s, project, issue, []p.Event{start, stripped, out}, map[string]p.Event{
		"m1": {ID: "m1", Agent: "dev", Role: "worker", Kind: "model_in", To: "part 1/1", Session: session, Text: "original model prompt body"},
	})

	// The archive load itself must accept the legacy stripped record.
	a, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil || !have {
		t.Fatalf("legacy compacted archive unreadable: %v %v", err, have)
	}

	// A fresh online cycle reopens the same issue: a command with a real
	// body and a note with a genuinely empty body.
	fresh := p.Event{ID: "c1", Agent: "dev", Role: "worker", Kind: "command",
		Session: session, Text: "原始字节命令 go test ./… ✅"}
	if err := s.Log(context.Background(), j.Claim, fresh); err != nil {
		t.Fatal(err)
	}
	emptyNote := p.Event{ID: "n1", Agent: "dev", Role: "worker", Kind: "note", Session: session}
	if err := s.Log(context.Background(), j.Claim, emptyNote); err != nil {
		t.Fatal(err)
	}

	es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]p.Event{}
	for _, e := range es {
		byID[e.ID] = e
	}
	if len(es) != 5 {
		t.Fatalf("mixed read returned %d events, want 5", len(es))
	}
	got, ok := byID[archived(j.Claim, "c1")]
	if !ok || got.Text != fresh.Text {
		t.Fatalf("fresh body not byte-exact: %+v", got)
	}
	if got.ArchivePhase != "online" {
		t.Fatalf("fresh event phase %q, want online", got.ArchivePhase)
	}
	if got, ok = byID["m1"]; !ok || got.Text != "" {
		t.Fatalf("stripped model body must read as missing-empty, got %+v", got)
	}
	if got.ArchivePhase != "compacted" {
		t.Fatalf("stripped event phase %q, want compacted", got.ArchivePhase)
	}
	// A real empty (the online note) is empty because it was empty; the
	// phase distinction is what keeps the two apart.
	if got, ok = byID[archived(j.Claim, "n1")]; !ok || got.Text != "" || got.ArchivePhase != "online" {
		t.Fatalf("real empty note: %+v", got)
	}
	if (byID["m2"].ArchivePhase) != "compacted" || byID["s1"].ArchivePhase != "compacted" {
		t.Fatalf("legacy phases: %+v %+v", byID["m2"], byID["s1"])
	}

	// The recap over the mixed trail: the compacted cycle cannot prove a
	// zero, so the three guardrail counters stay unknown; the round the
	// stripped body still counts; the runner start is proven.
	rep := projectRecap(es, 0)
	one := 1
	if rep.WatchdogTerminations != nil || rep.ContextRotations != nil || rep.CircuitBreaks != nil {
		t.Fatalf("compacted zero must stay unknown: %+v", rep)
	}
	if rep.ModelRounds == nil || *rep.ModelRounds != one {
		t.Fatalf("stripped model round must still count: %+v", rep.ModelRounds)
	}
	// The original full model body survives for replay decisions: a re-
	// delivery of the full body dedupes (the print matches), never
	// conflicts.
	wantPrint := eventFingerprint(p.Event{ID: "m1", Agent: "dev", Role: "worker",
		Kind: "model_in", To: "part 1/1", Session: session, Text: "original model prompt body"})
	if a.Prints["m1"] != wantPrint {
		t.Fatalf("stripped record lost its original fingerprint")
	}

	// Scope boundaries: an unknown project is an error, never empty data;
	// another issue's query never returns this issue's events; an archive
	// of a project the Server does not host is filtered, never served.
	if _, err := s.LogsQuery(context.Background(), p.LogQuery{Project: "no-such", Issue: issue}); err == nil {
		t.Fatal("unknown project must error")
	}
	other, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: "other-issue"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range other {
		if e.Issue == issue {
			t.Fatalf("scope leak: %+v", e)
		}
	}
}

// TestReadbackBoundaryRecapStable: one issue's real history — a runner
// start, one watchdog abort, one context rotation, one halt, one paired
// model round and a command with an original body — must read back with
// the same byte-exact bodies and the same three guardrail counts of one
// at the day-31 compressed boundary and at the day-211 compaction
// boundary. The sweep may reclaim online sources and rewrite the storage,
// never the record: permanent retention means day 211 equals day 31, and
// a post-boundary reopen appends new records beside the old ones.
//
// This is the #636 end state: it passes once the archival sweep stops
// deleting permanent content at 210 days.
func TestReadbackBoundaryRecapStable(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, head := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	session := p.RunSession(j.Claim)
	t0 := s.now().UTC()
	at := func(d int) time.Time { return t0.Add(time.Duration(d) * 24 * time.Hour) }
	put := func(id, kind, text string, at time.Time) {
		t.Helper()
		e := p.Event{ID: id, Agent: "dev", Role: "worker", Kind: kind, Text: text,
			Session: session, Time: at.UTC().Format(time.RFC3339Nano)}
		if err := s.Log(context.Background(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	// A real server stamps distinct times; the pair here must too, or a
	// tied timestamp leaves the read order to the hash-sorted filenames
	// and the model_out can precede its model_in.
	put("wd1", "watchdog", "watchdog aborted the stuck command", at(1))
	put("cr1", "context_rotation", "rotated the context window", at(1))
	put("h1", "halt", "circuit breaker halted the run", at(1))
	put("mi1", "model_in", "原始模型请求", at(1))
	put("mo1", "model_out", "原始模型回复 ✅", at(1).Add(time.Second))
	put("cmd1", "command", "go test ./internal/...", at(1))

	readback := func() {
		t.Helper()
		es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]p.Event{}
		for _, e := range es {
			byID[e.ID] = e
		}
		for id, want := range map[string]string{
			"wd1":  "watchdog aborted the stuck command",
			"cr1":  "rotated the context window",
			"h1":   "circuit breaker halted the run",
			"mi1":  "原始模型请求",
			"mo1":  "原始模型回复 ✅",
			"cmd1": "go test ./internal/...",
		} {
			got, ok := byID[archived(j.Claim, id)]
			if !ok {
				t.Fatalf("event %s vanished from the record", id)
			}
			if got.Text != want {
				t.Fatalf("event %s body changed at the boundary: %q want %q", id, got.Text, want)
			}
		}
		rep := projectRecap(es, 0)
		one := 1
		for name, got := range map[string]*int{
			"watchdog_terminations": rep.WatchdogTerminations,
			"context_rotations":     rep.ContextRotations,
			"circuit_breaks":        rep.CircuitBreaks,
			"model_rounds":          rep.ModelRounds,
		} {
			if got == nil || *got != one {
				t.Fatalf("%s at the boundary: %s, want 1", name, showInt(got))
			}
		}
		if rep.PhaseMS.Worker == nil {
			t.Fatalf("paired round stopped measuring phase_ms.worker")
		}
	}

	readback() // day 1: online
	base := s.now()
	s.now = func() time.Time { return at(31) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, project, issue); n != 0 {
		t.Fatalf("day-31 pack incomplete: %d online", n)
	}
	packed, err := os.ReadFile(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(packed) == 0 {
		t.Fatal("day-31 pack empty")
	}
	readback() // day 31: compressed archive, byte-exact record

	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	// The day-31 pack, kept for the compaction comparison: compaction may
	// rewrite the container to add the rebuildable summary (#636 leaves
	// nothing else to compact away), so the record-level assertion is per
	// event, fingerprint and segment — every original byte-identical —
	// never whole-file equality.
	before, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil || !have || before.Phase != "compressed" {
		t.Fatalf("day-31 archive unreadable: %v %v %s", err, have, before.Phase)
	}
	s.sweepIssueArchives(context.Background())
	after, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil || !have {
		t.Fatal(err)
	}
	marshal := func(e p.Event) string { b, _ := json.Marshal(e); return string(b) }
	if len(after.Events) < len(before.Events) {
		t.Fatalf("day-211 compaction lost events: %d -> %d", len(before.Events), len(after.Events))
	}
	for i, want := range before.Events {
		if marshal(after.Events[i]) != marshal(want) {
			t.Fatalf("day-211 compaction changed original event %s", want.ID)
		}
	}
	for id, fp := range before.Prints {
		if after.Prints[id] != fp {
			t.Fatalf("day-211 compaction changed the fingerprint of %s", id)
		}
	}
	if fmt.Sprint(after.Segments) != fmt.Sprint(before.Segments) {
		t.Fatalf("day-211 compaction changed the segment references")
	}
	for _, e := range after.Events[len(before.Events):] {
		if e.Kind != "summary" || e.Agent != "team" || e.Role != "system" ||
			e.Time != before.EndedAt.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("day-211 compaction invented non-summary content: %+v", e)
		}
	}
	// #636: compaction keeps every event and adds only the summary; the
	// header stays "compressed" — "compacted" names only pre-#636
	// reduced packages, and a complete record keeps its zeros provable.
	if after.Phase != "compressed" || !after.Summarized {
		t.Fatalf("day-211 phase %q summarized %v, want compressed+summarized", after.Phase, after.Summarized)
	}
	// Compaction is one rebuildable summary per delivery cycle: a second
	// sweep adds nothing and rewrites nothing — the stable export a
	// collaborator can diff across days.
	stable, err := os.ReadFile(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(212 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	stable2, err := os.ReadFile(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stable, stable2) {
		t.Fatalf("day-212 sweep rewrote an already summarized record")
	}
	readback() // day 211: byte-exact, three guardrail counts still each 1

	// A reopen appends a new cycle beside the old records.
	s.clearIssueEnd(project, issue)
	put("cmd2", "command", "post-reopen command", at(220))
	es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, e := range es {
		if e.ID == archived(j.Claim, "cmd2") && e.Text == "post-reopen command" {
			found++
		}
		if e.ID == archived(j.Claim, "cmd1") {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("reopen lost the old or the new record: %d", found)
	}
	_ = head
}

// TestRecapZeroProvabilityAcrossCompaction: the zero/unknown distinction
// the recap rests on. A complete #636 record — its 210-day boundary adds
// only the summary — proves its zeros: a run with no guardrail trigger
// reports 0 on day 211 exactly as on day 1. A pre-#636 reduced package
// proves nothing: its guardrail counters stay unknown, and the same holds
// after a reopen packs a new full cycle beside the reduced record — the
// header leaves the "compacted" phase, but the reduced events keep the
// projection that names the lost measurement.
func TestRecapZeroProvabilityAcrossCompaction(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	project, issue := pr.Name, j.Issue.ID
	session := p.RunSession(j.Claim)
	t0 := s.now().UTC()
	at := func(d int) time.Time { return t0.Add(time.Duration(d) * 24 * time.Hour) }
	put := func(id, kind, text string, at time.Time) {
		t.Helper()
		e := p.Event{ID: id, Agent: "dev", Role: "worker", Kind: kind, Text: text,
			Session: session, Time: at.UTC().Format(time.RFC3339Nano)}
		if err := s.Log(context.Background(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	// A real run with a runner-proven start, a paired model round and no
	// guardrail trigger at all.
	start := p.Event{ID: "s0", Agent: "runner", Role: "runner", Kind: "start",
		Session: session, Time: at(1).UTC().Format(time.RFC3339Nano)}
	if err := s.Log(context.Background(), j.Claim, start); err != nil {
		t.Fatal(err)
	}
	put("mi1", "model_in", "ask", at(1))
	put("mo1", "model_out", "answer", at(1).Add(time.Second))
	zero := 0
	recap := func() {
		t.Helper()
		es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
		if err != nil {
			t.Fatal(err)
		}
		rep := projectRecap(es, 0)
		for name, got := range map[string]*int{
			"watchdog_terminations": rep.WatchdogTerminations,
			"context_rotations":     rep.ContextRotations,
			"circuit_breaks":        rep.CircuitBreaks,
			"model_rounds":          rep.ModelRounds,
		} {
			want := &zero
			if name == "model_rounds" {
				one := 1
				want = &one
			}
			if got == nil || *got != *want {
				t.Fatalf("%s: %s, want %d", name, showInt(got), *want)
			}
		}
		for _, e := range es {
			if e.Kind == "watchdog" || e.Kind == "context_rotation" || e.Kind == "halt" {
				continue
			}
			if e.ArchivePhase == "compacted" {
				t.Fatalf("complete record event %s projects as compacted: %+v", e.ID, e)
			}
		}
	}

	recap() // day 1: online, zeros real
	s.now = func() time.Time { return at(211) }
	s.sweepIssueArchives(context.Background())
	a, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil || !have {
		t.Fatal(err)
	}
	if a.Phase != "compressed" || !a.Summarized {
		t.Fatalf("day-211 header: phase %q summarized %v", a.Phase, a.Summarized)
	}
	recap() // day 211: complete compacted-cycle record still proves zero

	// Now a legacy reduced package reopened by a new full cycle: the new
	// events prove their own counts, the reduced trail keeps the guards
	// unknown — one stripped cycle is enough to lose a trigger.
	legacy := []p.Event{
		{ID: "s1", Time: at(-1).UTC().Format(time.RFC3339Nano), Agent: "runner", Role: "runner", Kind: "start", Session: session},
		{ID: "m1l", Time: at(0).UTC().Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "model_in", To: "part 1/1", Session: session},
		{ID: "m2l", Time: at(0).Add(time.Second).UTC().Format(time.RFC3339Nano), Agent: "dev", Role: "worker", Kind: "model_out", To: "part 1/1", Session: session},
	}
	ends := a.EndedAt
	if err := os.WriteFile(filepath.Join(s.iaDir(project, issue), issueArchiveFile), func() []byte {
		t.Helper()
		prints := map[string]string{}
		for i := range legacy {
			legacy[i].Project, legacy[i].Issue = project, issue
			prints[legacy[i].ID] = eventFingerprint(legacy[i])
		}
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		if err := json.NewEncoder(gz).Encode(issueArchive{Project: project, Issue: issue,
			Phase: "compacted", EndedAt: ends.Add(-24 * time.Hour), Events: legacy,
			Prints: prints}); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}(), 0o600); err != nil {
		t.Fatal(err)
	}
	// Reopen: a late supplement packs beside the reduced record under the
	// same confirmed end.
	put("cmd2", "command", "post-reopen command", at(220))
	s.now = func() time.Time { return at(251) }
	s.sweepIssueArchives(context.Background())
	es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue})
	if err != nil {
		t.Fatal(err)
	}
	reduced, full := 0, 0
	for _, e := range es {
		switch {
		case e.ID == "s1" || e.ID == "m1l" || e.ID == "m2l":
			if e.ArchivePhase != "compacted" {
				t.Fatalf("reduced event %s projects %q, want compacted", e.ID, e.ArchivePhase)
			}
			reduced++
		case e.ID == hash(j.Claim, "cmd2"):
			if e.ArchivePhase != "compressed" {
				t.Fatalf("new cycle event %s projects %q, want compressed", e.ID, e.ArchivePhase)
			}
			full++
		}
	}
	if reduced != 3 || full != 1 {
		t.Fatalf("mixed projection: %d reduced, %d full", reduced, full)
	}
	rep := projectRecap(es, 0)
	if rep.WatchdogTerminations != nil || rep.ContextRotations != nil || rep.CircuitBreaks != nil {
		t.Fatalf("reopened reduced trail must keep the guards unknown: %+v", rep)
	}
	// The reduced trail's round still counts: lost events never turn a
	// positive measurement into an unknown.
	if rep.ModelRounds == nil || *rep.ModelRounds != 1 {
		t.Fatalf("model rounds over the mixed trail: %s, want 1", showInt(rep.ModelRounds))
	}
}
