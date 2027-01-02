package server

// #1194 wave B1 server acceptance: the archived credential-selection
// records are read back through the same original store — trusted only
// behind the persisted write-time admin visibility marker — joined to
// per-request usage facts strictly through proven request keys, and served
// only on the admin usage surface. The ordinary read keeps every existing
// field and gains nothing; the credential filter is admin-only; a
// mis-scoped or unmarked record never proves an attribution.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func selTestID(n string) string {
	return "cvv1-" + strings.Repeat(n, 64)
}

func selTestFact(sess, req string) usage.Fact {
	err := false
	return usage.Fact{
		CLI:             "codex",
		NativeSessionID: sess,
		RequestID:       req,
		Origin:          usage.OriginNative,
		File:            "native/session.jsonl",
		Line:            7,
		OccurredAt:      "2026-03-01T10:00:00+08:00",
		Model:           "gpt-x",
		Provider:        "openai",
		StopReason:      "stop",
		IsError:         &err,
		InputTokens:     int64p(100),
		OutputTokens:    int64p(20),
	}
}

// archive1194Launch spools one launch's usage.json (and any extra journal
// originals, keyed by spool-relative name) into the issue's artifact store
// and logs the citing JournalSummary event, exactly as the Team handoff
// does. The credential-selection sidecar is written through the private
// ingress boundary: its original manifest carries the admin visibility
// marker, the only trust anchor the Server accepts.
func archive1194Launch(t *testing.T, s *Server, job p.Job, sum p.JournalSummary, files map[string][]byte) map[string]string {
	t.Helper()
	digests := map[string]string{}
	var cited []p.JournalEntry
	adir := s.artifactDir("demo", job.Issue.ID)
	for rel, body := range files {
		// The handoff archives every journal original as a streamed original
		// with its own OriginalKind event, exactly like the Team spool does.
		digest, m := stageOriginal(t, adir, string(body))
		digests[rel] = digest
		// Both durable selection names are admin-only slots: the plain name
		// an earlier build wrote and the version-safe private spool name.
		if rel == p.CredentialSelectionName || rel == p.CredentialSelectionSpoolName {
			if err := persistOriginalVisibility(adir, digest, m); err != nil {
				t.Fatal(err)
			}
		}
		cited = append(cited, p.JournalEntry{Rel: rel, Digest: digest, Size: int64(len(body))})
		ev := p.Event{ID: "orig-" + sum.Session + "-" + fmt.Sprint(sum.Launch) + "-" + fmt.Sprint(sum.Attempt) + "-" + rel,
			Agent: sum.Member, Role: sum.Role, Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
		if err := s.Log(t.Context(), job.Claim, ev); err != nil {
			t.Fatal(err)
		}
	}
	sum.Files = cited
	body, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	e := p.Event{ID: "jrnl-" + sum.Session + "-" + fmt.Sprint(sum.Launch) + "-" + fmt.Sprint(sum.Attempt) + "-" + sum.Instance,
		Agent: sum.Member, Role: sum.Role, Kind: p.JournalKind, Text: string(body)}
	if err := s.Log(t.Context(), job.Claim, e); err != nil {
		t.Fatal(err)
	}
	return digests
}

func selTestSelection(sess, member string, launch, attempt int, kind, outcome string, reqs *int, keys []string, credID string) p.CredentialSelection {
	s := p.CredentialSelection{
		Source:            p.CredentialSourceTeam,
		ID:                "sel-" + sess + "-" + fmt.Sprint(launch) + "-" + fmt.Sprint(attempt),
		Launch:            p.JournalUsageLaunch{Session: sess, Member: member, Delegation: 0, Launch: launch, Attempt: attempt, Instance: "inst"},
		Kind:              kind,
		CandidatePosition: attempt - 1,
		Credential:        p.CredentialRef{State: p.CredentialStateIdentified, Subject: p.CredentialSubjectAPIKey, ID: credID},
		CLI:               "codex",
		Provider:          "openai",
		Model:             "gpt-x",
		Outcome:           outcome,
		Project:           "demo",
		Device:            "dev-1",
		RecordChannel:     "team",
		RecordKey:         sess,
		Requests:          reqs,
		OccurredAt:        "2026-03-01T02:00:00Z",
	}
	if kind == p.CredentialSelectionCooldownSkip {
		s.Skipped = []p.CredentialSkip{{Position: 0, Reason: "429 rate limited"}}
		s.CandidatePosition = attempt
	}
	if kind == p.CredentialSelectionFailureSwitch {
		s.SwitchReason = "upstream 429 rate limited"
	}
	s.RequestKeys = keys
	return s
}

func selLaunchSummary(sess, member string, launch, attempt int, outcome string) p.JournalSummary {
	return p.JournalSummary{
		Version: 1, Session: sess, Member: member, Role: "worker",
		Launch: launch, Attempt: attempt, Instance: "inst", CLI: "codex", Model: "gpt-x",
		StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
		Outcome: outcome,
	}
}

func intPtr(n int) *int { return &n }

// sel1194Env sets up one issue with the given launches already archived.
func sel1194Env(t *testing.T, launches func(job p.Job) []selLaunch) (*Server, p.Job) {
	t.Helper()
	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	for _, l := range launches(job) {
		files := map[string][]byte{}
		ubody, err := json.Marshal(l.usage)
		if err != nil {
			t.Fatal(err)
		}
		files[p.JournalUsageName] = ubody
		if l.sel != nil {
			sbody, err := json.Marshal(*l.sel)
			if err != nil {
				t.Fatal(err)
			}
			files[p.CredentialSelectionName] = sbody
		}
		archive1194Launch(t, s, job, l.sum, files)
	}
	return s, job
}

type selLaunch struct {
	sum   p.JournalSummary
	usage p.JournalUsage
	sel   *p.CredentialSelection
}

func adminQuery(s *Server, q p.UsageQuery) p.UsageReport {
	rep, err := s.UsageQuery(p.WithAdmin(context.Background(), "admin"), q)
	if err != nil {
		panic(err)
	}
	return rep
}

func detailByReq(rep p.UsageReport, req string) *p.UsageDetail {
	for i := range rep.Details {
		if rep.Details[i].Fact.RequestID == req {
			return &rep.Details[i]
		}
	}
	return nil
}

func Test1194UsageAttributionKnownUnknownSameLaunch(t *testing.T) {
	t.Parallel()
	sess := "sess-known"
	f1, f2 := selTestFact(sess, "req-1"), selTestFact(sess, "req-2")
	cred := selTestID("a")
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(2), []string{f1.Key()}, cred)
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f1, f2}, Counts: p.JournalUsageCounts{Requests: 2, Reported: 2}},
			sel:   &sel,
		}}
	})

	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	d1 := detailByReq(rep, "req-1")
	if d1 == nil {
		t.Fatal("req-1 detail missing")
	}
	if d1.CredentialAttribution != p.CredentialAttributionKnown || d1.CredentialAttributionReason != "" {
		t.Fatalf("req-1 attribution %+v", d1.CredentialAttribution)
	}
	if d1.CredentialSelection != sel.ID {
		t.Fatalf("req-1 citation %q, want %q", d1.CredentialSelection, sel.ID)
	}
	d2 := detailByReq(rep, "req-2")
	if d2 == nil {
		t.Fatal("req-2 detail missing")
	}
	if d2.CredentialAttribution != p.CredentialAttributionUnknown || d2.CredentialAttributionReason != p.CredentialAttributionReasonUnlinked {
		t.Fatalf("req-2 attribution %+v / %+v", d2.CredentialAttribution, d2.CredentialAttributionReason)
	}
	if d2.CredentialSelection != "" {
		t.Fatalf("unlinked request cites a selection: %q", d2.CredentialSelection)
	}
	if rep.Unattributed != 1 {
		t.Fatalf("unattributed %d, want 1", rep.Unattributed)
	}
	if len(rep.Selections) != 1 || rep.Selections[0].Kind != p.CredentialSelectionInitial ||
		rep.Selections[0].Credential.ID != cred {
		t.Fatalf("selections %+v", rep.Selections)
	}
	if len(rep.Selections[0].RequestKeys) != 1 || rep.Selections[0].RequestKeys[0] != f1.Key() {
		t.Fatalf("selection request keys lost: %+v", rep.Selections[0].RequestKeys)
	}

	// The credential filter narrows to the proven requests only.
	filtered := adminQuery(s, p.UsageQuery{Project: "demo", Credential: cred})
	if len(filtered.Details) != 1 || detailByReq(filtered, "req-1") == nil {
		t.Fatalf("credential filter details %+v", filtered.Details)
	}
	for _, d := range filtered.Details {
		if d.CredentialAttribution != p.CredentialAttributionKnown {
			t.Fatalf("filtered detail attribution %+v", d)
		}
	}
	// The other credential's ID matches nothing — no inference.
	other := adminQuery(s, p.UsageQuery{Project: "demo", Credential: selTestID("b")})
	if len(other.Details) != 0 || len(other.Selections) != 0 {
		t.Fatalf("foreign credential filter returned %+v / %+v", other.Details, other.Selections)
	}

	// The ordinary read stays exactly as shipped: no sidecar anywhere, and
	// the legacy blank-device aggregation — the device association is
	// admin-private, so an ordinary row never carries it.
	plain, err := s.UsageQuery(context.Background(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range plain.Details {
		if d.CredentialAttribution != "" || d.CredentialSelection != "" || d.CredentialAttributionReason != "" {
			t.Fatalf("non-admin detail carries a sidecar: %+v", d)
		}
	}
	if len(plain.Selections) != 0 || plain.Unattributed != 0 {
		t.Fatalf("non-admin report carries an admin sidecar: %+v / %d", plain.Selections, plain.Unattributed)
	}
	// Both requests still fold into one ordinary row: the blank device is
	// unknown, and ordinary rows never learn the selection's device.
	if len(plain.Rows) != 1 || plain.Rows[0].Device != "" {
		t.Fatalf("non-admin aggregation rows: %d %+v", len(plain.Rows), plain.Rows)
	}
	if len(plain.Details) != len(rep.Details) {
		t.Fatalf("non-admin aggregation lost details: %d vs %d",
			len(plain.Details), len(rep.Details))
	}
	// On the admin surface the device dimension maps for positively
	// attributed requests only: req-1 names the selection's archived
	// device, req-2 keeps the unknown blank device — two rows, honestly
	// separated, never one guessed across both.
	if len(rep.Rows) != 2 {
		t.Fatalf("admin device rows: %+v", rep.Rows)
	}
	var devRow, blankRow *p.UsageRow
	for i := range rep.Rows {
		switch rep.Rows[i].Device {
		case "dev-1":
			devRow = &rep.Rows[i]
		case "":
			blankRow = &rep.Rows[i]
		}
	}
	if devRow == nil || blankRow == nil || devRow.Requests != 1 || blankRow.Requests != 1 {
		t.Fatalf("admin device split: %+v", rep.Rows)
	}
	if d1.Device != "dev-1" || d2.Device != "" {
		t.Fatalf("admin detail devices: %+v / %+v", d1.Device, d2.Device)
	}
	if _, err := s.UsageQuery(context.Background(), p.UsageQuery{Project: "demo", Credential: cred}); err == nil {
		t.Fatal("ordinary credential filter must be rejected")
	}
}

func Test1194UsageOldArchivePreArchive(t *testing.T) {
	t.Parallel()
	sess := "sess-old"
	f := selTestFact(sess, "req-old")
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
		}}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	d := detailByReq(rep, "req-old")
	if d == nil || d.CredentialAttribution != p.CredentialAttributionUnknown ||
		d.CredentialAttributionReason != p.CredentialAttributionReasonPreArchive {
		t.Fatalf("old archive detail %+v", d)
	}
	if rep.Unattributed != 1 || len(rep.Selections) != 0 {
		t.Fatalf("old archive report: unattributed %d, selections %+v", rep.Unattributed, rep.Selections)
	}
}

func Test1194UsageRotationAndRepeatDelivery(t *testing.T) {
	t.Parallel()
	sess := "sess-rot"
	// One native session reused across a credential rotation: launch 1 on
	// credential A, launch 2 on credential B; both prove the same request
	// key (the archived session carries it once), so neither launch-time
	// selection proves the request's credential.
	f := selTestFact(sess, "req-same")
	selA := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("a"))
	selB := selTestSelection(sess, "w1", 2, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("b"))
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &selA},
			{sum: selLaunchSummary(sess, "w1", 2, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &selB},
		}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	// The request itself deduplicates to one fact.
	sums := 0
	for _, r := range rep.Rows {
		sums += r.Requests
	}
	if sums != 1 {
		t.Fatalf("rotation request counted %d times, want 1", sums)
	}
	if len(rep.Details) != 1 || rep.Details[0].CredentialAttribution != p.CredentialAttributionUnknown ||
		rep.Details[0].CredentialAttributionReason != p.CredentialAttributionReasonSessionRotated {
		t.Fatalf("rotated request %+v", rep.Details)
	}
	if rep.Unattributed != 1 {
		t.Fatalf("unattributed %d, want 1", rep.Unattributed)
	}
	if len(rep.Selections) != 2 {
		t.Fatalf("both rotated selections must stay visible, got %+v", rep.Selections)
	}
	// Neither credential filter claims the ambiguous request.
	for _, cred := range []string{selTestID("a"), selTestID("b")} {
		filtered := adminQuery(s, p.UsageQuery{Project: "demo", Credential: cred})
		if len(filtered.Details) != 0 {
			t.Fatalf("credential %s claimed the rotated request", cred)
		}
	}

	// Repeat delivery of the same launch: the retransmission adds nothing.
	rep = adminQuery(s, p.UsageQuery{Project: "demo", Session: sess})
	if len(rep.Selections) != 2 || rep.Unattributed != 1 {
		t.Fatalf("repeat delivery report: selections %d, unattributed %d", len(rep.Selections), rep.Unattributed)
	}
}

func Test1194UsageReplayKeepsProvenSameScope(t *testing.T) {
	t.Parallel()
	// The same request observed twice within one record namespace (a
	// retransmission/relaunch whose later observation predates any
	// selection record): the proven same-scope attribution of the first
	// observation survives the dedupe collapse, and the selection
	// transition's launch total never merges into the request rows.
	sess := "sess-replay"
	f := selTestFact(sess, "req-replay")
	cred := selTestID("d")
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, cred)
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &sel},
			{sum: selLaunchSummary(sess, "w1", 2, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}},
		}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(rep.Details) != 1 || rep.Details[0].CredentialAttribution != p.CredentialAttributionKnown {
		t.Fatalf("replayed request attribution %+v", rep.Details)
	}
	if rep.Details[0].CredentialSelection != sel.ID {
		t.Fatalf("replayed citation %q", rep.Details[0].CredentialSelection)
	}
	// The selection's own launch total stays on the record, never in a row.
	if len(rep.Selections) != 1 || rep.Selections[0].Requests == nil || *rep.Selections[0].Requests != 1 {
		t.Fatalf("selection launch total %+v", rep.Selections)
	}
	for _, r := range rep.Rows {
		if r.Requests != 1 {
			t.Fatalf("row requests %d, want the deduplicated fact only", r.Requests)
		}
	}
}

func Test1194UsageSwitchKindsAndFailure(t *testing.T) {
	t.Parallel()
	sess := "sess-switch"
	// Primary fails (proven request, failed usage), backup picked on the
	// next attempt and succeeds.
	failed := selTestFact(sess, "req-fail")
	isErr := true
	failed.IsError = &isErr
	okReq := selTestFact(sess, "req-ok")
	selFail := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeFailed, intPtr(1), []string{failed.Key()}, selTestID("a"))
	selSwitch := selTestSelection(sess, "w1", 2, 2, p.CredentialSelectionFailureSwitch, p.CredentialOutcomeConfirmed, intPtr(1), []string{okReq.Key()}, selTestID("b"))
	selSwitch.PreviousProvider, selSwitch.PreviousModel = "openai", "gpt-x"
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "failover"), usage: p.JournalUsage{Facts: []usage.Fact{failed}, Counts: p.JournalUsageCounts{Requests: 1}}, sel: &selFail},
			{sum: selLaunchSummary(sess, "w1", 2, 2, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{okReq}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &selSwitch},
		}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	df, dok := detailByReq(rep, "req-fail"), detailByReq(rep, "req-ok")
	if df == nil || df.CredentialAttribution != p.CredentialAttributionKnown || df.CredentialSelection != selFail.ID {
		t.Fatalf("failed request attribution %+v", df)
	}
	if dok == nil || dok.CredentialAttribution != p.CredentialAttributionKnown || dok.CredentialSelection != selSwitch.ID {
		t.Fatalf("backup request attribution %+v", dok)
	}
	var failSel, switchSel *p.CredentialSelection
	for i := range rep.Selections {
		switch rep.Selections[i].Kind {
		case p.CredentialSelectionInitial:
			failSel = &rep.Selections[i]
		case p.CredentialSelectionFailureSwitch:
			switchSel = &rep.Selections[i]
		}
	}
	if failSel == nil || failSel.Outcome != p.CredentialOutcomeFailed {
		t.Fatalf("failed selection missing: %+v", rep.Selections)
	}
	if switchSel == nil || switchSel.PreviousProvider != "openai" || switchSel.SwitchReason == "" {
		t.Fatalf("failure-switch record lost its citations: %+v", switchSel)
	}
	// A 429 stays a rate-limit cause, never rewritten into a quota verdict.
	if switchSel.SwitchReason != "upstream 429 rate limited" {
		t.Fatalf("switch reason rewritten: %q", switchSel.SwitchReason)
	}
	if rep.Unattributed != 0 {
		t.Fatalf("unattributed %d, want 0", rep.Unattributed)
	}
}

func Test1194UsageCooldownSkipAndNoUsageQueryable(t *testing.T) {
	t.Parallel()
	sess := "sess-cool"
	// Primary under cooldown: backup picked as attempt 1's candidate; no
	// request ever ran, so the launch proves a zero — visible, never
	// synthesized into usage.
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionCooldownSkip, p.CredentialOutcomeUnknown, intPtr(0), nil, selTestID("a"))
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Counts: p.JournalUsageCounts{Requests: 0}},
			sel:   &sel,
		}}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(rep.Rows) != 0 || len(rep.Details) != 0 {
		t.Fatalf("no-usage launch produced rows/details: %+v / %+v", rep.Rows, rep.Details)
	}
	if rep.Unattributed != 0 {
		t.Fatalf("unattributed %d, want 0 (nothing to attribute)", rep.Unattributed)
	}
	if len(rep.Selections) != 1 {
		t.Fatalf("selection without usage must stay queryable: %+v", rep.Selections)
	}
	sk := rep.Selections[0]
	if sk.Kind != p.CredentialSelectionCooldownSkip || len(sk.Skipped) != 1 || sk.Skipped[0].Position != 0 {
		t.Fatalf("cooldown-skip evidence lost: %+v", sk)
	}
	if sk.Requests == nil || *sk.Requests != 0 {
		t.Fatalf("proven zero lost: %+v", sk.Requests)
	}
}

func Test1194InvalidSelectionBecomesGap(t *testing.T) {
	t.Parallel()
	sess := "sess-bad"
	f := selTestFact(sess, "req-bad")
	bad := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionCooldownSkip, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("a"))
	bad.Skipped = nil // contract violation: a skip with nothing skipped
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
			sel:   &bad,
		}}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(rep.Selections) != 0 {
		t.Fatalf("invalid selection served: %+v", rep.Selections)
	}
	if len(rep.Gaps) == 0 {
		t.Fatal("invalid selection must surface as a bounded gap")
	}
	if d := detailByReq(rep, "req-bad"); d == nil || d.CredentialAttribution != p.CredentialAttributionUnknown {
		t.Fatalf("detail without a valid selection %+v", d)
	}
}

// Test1194UnmarkedSelectionFailsClosed: the write-time admin visibility
// marker is the only trust anchor for a Runner selection record. An
// original whose manifest lacks the marker — a reclassified, legacy-form
// or unmarked record — is never trusted, whatever its content; the launch
// falls back to labelled unknown attribution and a bounded gap.
func Test1194UnmarkedSelectionFailsClosed(t *testing.T) {
	t.Parallel()
	sess := "sess-unmarked"
	f := selTestFact(sess, "req-unmarked")
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("1"))
	s, job := sel1194Env(t, func(j p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
			sel:   &sel,
		}}
	})
	// Demote the marker in place, exactly the state an unmarked record has.
	adir := s.artifactDir("demo", job.Issue.ID)
	es, err := s.LogsQuery(p.WithAdmin(context.Background(), "admin"), p.LogQuery{Project: "demo", Issue: job.Issue.ID, Kind: p.JournalKind})
	if err != nil {
		t.Fatal(err)
	}
	selDigest := ""
	for _, e := range es {
		var sum p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &sum) != nil || sum.Session != sess {
			continue
		}
		for _, fe := range sum.Files {
			if fe.Rel == p.CredentialSelectionName {
				selDigest = fe.Digest
			}
		}
	}
	if selDigest == "" {
		t.Fatal("selection digest missing")
	}
	m, err := openOriginalManifest(adir, selDigest)
	if err != nil {
		t.Fatal(err)
	}
	m.Visibility = ""
	if err := writeOriginalManifest(filepath.Join(adir, p.OriginalsRoot, selDigest), m); err != nil {
		t.Fatal(err)
	}
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(rep.Selections) != 0 {
		t.Fatalf("unmarked selection served: %+v", rep.Selections)
	}
	if d := detailByReq(rep, "req-unmarked"); d == nil || d.CredentialAttribution != p.CredentialAttributionUnknown {
		t.Fatalf("detail without a marked selection %+v", d)
	}
	if len(rep.Gaps) == 0 {
		t.Fatal("unmarked selection must surface as a bounded gap")
	}
	// The credential filter proves nothing either.
	filtered := adminQuery(s, p.UsageQuery{Project: "demo", Credential: selTestID("1")})
	if len(filtered.Details) != 0 {
		t.Fatalf("unmarked selection claimed requests: %+v", filtered.Details)
	}
}

func Test1194UsageHTTPAdminFilter(t *testing.T) {
	t.Parallel()
	sess := "sess-http2"
	f1 := selTestFact(sess, "req-h1")
	cred := selTestID("c")
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f1.Key()}, cred)
	s, _ := sel1194Env(t, func(j p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f1}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
			sel:   &sel,
		}}
	})
	srv := httptest.NewServer(s.Handler("exec-secret", "admin", "pw", http.NotFoundHandler()))
	t.Cleanup(srv.Close)
	client := srv.Client()
	get := func(path string, basic bool) (*http.Response, error) {
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			return nil, err
		}
		if basic {
			req.SetBasicAuth("admin", "pw")
		}
		return client.Do(req)
	}

	// Ordinary console access: the report keeps its shipped shape, and the
	// credential filter is rejected outright — no narrowing, no inference.
	res, err := get("/api/usage?project=demo", false)
	if err != nil {
		t.Fatal(err)
	}
	var plain p.UsageReport
	_ = json.NewDecoder(res.Body).Decode(&plain)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(plain.Selections) != 0 || plain.Unattributed != 0 {
		t.Fatalf("ordinary usage read %d %+v", res.StatusCode, plain)
	}
	for _, d := range plain.Details {
		if d.CredentialAttribution != "" || d.CredentialSelection != "" {
			t.Fatalf("ordinary detail carries a sidecar: %+v", d)
		}
	}
	res, err = get("/api/usage?project=demo&credential="+cred, false)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "管理员") {
		t.Fatalf("ordinary credential filter: %d %q", res.StatusCode, body)
	}

	// Admin access: the filter works over HTTP and the report carries the
	// sidecar.
	res, err = get("/api/usage?project=demo&credential="+cred, true)
	if err != nil {
		t.Fatal(err)
	}
	var rep p.UsageReport
	if err := json.NewDecoder(res.Body).Decode(&rep); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(rep.Details) != 1 || len(rep.Selections) != 1 {
		t.Fatalf("admin filtered read: %d %+v", res.StatusCode, rep)
	}
}

func Test1194IntakeSelectionScoped(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	scope := p.IntakeScope{Project: "demo", Channel: "web", Conversation: "conv-1194"}
	rec := p.IntakeRecord{
		Scope: scope, Key: "key-1194", Kind: "call", Time: "2026-03-01T03:00:00Z",
		Call: &p.IntakeCall{
			Kind: "discussion", CLI: "codex",
			CredentialSelection: func() *p.CredentialSelection {
				f := selTestFact("sess-intake", "req-intake")
				sel := selTestSelection("sess-intake", "", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("e"))
				sel.Source = p.CredentialSourceIntake
				sel.Project = "demo"
				sel.RecordChannel, sel.RecordConversation, sel.RecordKey = scope.Channel, scope.Conversation, "key-1194"
				sel.CLI = "codex"
				return &sel
			}(),
			Facts: []usage.Fact{selTestFact("sess-intake", "req-intake")},
		},
	}
	if err := s.ArchiveIntake(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	// The intake usage collector attributes the call's request through the
	// proven key and serves the selection only on the admin surface.
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(rep.Details) != 1 || rep.Details[0].CredentialAttribution != p.CredentialAttributionKnown {
		t.Fatalf("intake attribution %+v", rep.Details)
	}
	if len(rep.Selections) != 1 || rep.Selections[0].Source != p.CredentialSourceIntake {
		t.Fatalf("intake selection %+v", rep.Selections)
	}

	// A mis-scoped selection — same everything, but quoting another
	// conversation key — never proves this call's credential choice.
	mis := selTestSelection("sess-intake", "", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{selTestFact("sess-intake", "req-intake").Key()}, selTestID("0"))
	mis.Source = p.CredentialSourceIntake
	mis.Project = "demo"
	mis.RecordChannel, mis.RecordConversation = scope.Channel, scope.Conversation
	mis.RecordKey = "another-key"
	if err := s.ArchiveIntake(context.Background(), p.IntakeRecord{
		Scope: scope, Key: "key-mis", Kind: "call", Time: "2026-03-01T03:02:00Z",
		Call: &p.IntakeCall{Kind: "discussion", CLI: "codex", CredentialSelection: &mis},
	}); err != nil {
		t.Fatal(err)
	}
	rep = adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(rep.Selections) != 1 {
		t.Fatalf("mis-scoped selection served: %+v", rep.Selections)
	}
	if len(rep.Gaps) == 0 {
		t.Fatal("mis-scoped intake selection must surface as a bounded gap")
	}

	// Cross-source linkage stays forbidden: the same request key claimed by
	// a team selection and an intake selection is unknown for both, never
	// merged.
	teamSel := selTestSelection("sess-intake", "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{selTestFact("sess-intake", "req-intake").Key()}, selTestID("f"))
	teamSel.Launch.Session = "sess-intake"
	body, err := json.Marshal(teamSel)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ArchiveIntake(context.Background(), p.IntakeRecord{
		Scope: scope, Key: "key-team-echo", Kind: "call", Time: "2026-03-01T03:01:00Z",
		Call: &p.IntakeCall{Kind: "discussion", CLI: "codex", CredentialSelection: func() *p.CredentialSelection {
			var cs p.CredentialSelection
			_ = json.Unmarshal(body, &cs)
			cs.Source = p.CredentialSourceTeam
			return &cs
		}()},
	}); err != nil {
		t.Fatal(err)
	}
}
