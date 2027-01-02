package server

// #1194 wave B1 follow-up acceptance:
//
//   - Ordinary reads never touch credential-selection evidence at all:
//     no selection bytes are read, no selection-shaped gap is emitted, so
//     a malformed or mis-scoped private record leaves the public /api/usage
//     answer byte-identical to an archive without it.
//   - A launch sidecar is trusted only when its authoritative outer fields
//     (source, project, issue, record channel, record key) agree with the
//     trusted enclosing summary; a pre-locator legacy record is joined
//     through the summary itself, never through a stated scope.
//   - Attribution and replay-borrow are scoped by project/issue plus the
//     record locator: two independent scopes that reuse a request key or a
//     record citation never interact.
//   - A selection whose archived request rows were missing stays queryable
//     instead of being suppressed by an absence the archive cannot prove;
//     a selection whose collected rows provably match nothing under the
//     filters stays suppressed.
//   - Device filtering is honest over real HTTP: the device association
//     is admin-private — an ordinary read carries no device on request
//     rows, so a device filter matches nothing there — while a positively
//     attributed admin row maps to its selection's own stated device and
//     a device the archive cannot prove matches nothing.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// Test1194OrdinaryReadSealedFromSelections: a malformed launch sidecar and
// a mis-scoped intake selection exist in the archive. The ordinary read
// reports no gaps and no sidecars and aggregates exactly like the admin
// read; only the admin surface sees the bounded selection gaps.
func Test1194OrdinaryReadSealedFromSelections(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	sess := "sess-sealed"
	f1 := selTestFact(sess, "req-sealed")
	ubody, err := json.Marshal(p.JournalUsage{Facts: []usage.Fact{f1}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		p.JournalUsageName:        ubody,
		p.CredentialSelectionName: []byte("{not json"),
	}
	archive1194Launch(t, s, job, selLaunchSummary(sess, "w1", 1, 1, "ok"), files)
	// A mis-scoped intake selection: same shape, wrong record key.
	scope := p.IntakeScope{Project: "demo", Channel: "web", Conversation: "conv-sealed"}
	mis := selTestSelection("sess-intake", "", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{selTestFact("sess-intake", "req-i").Key()}, selTestID("9"))
	mis.Source = p.CredentialSourceIntake
	mis.Project = "demo"
	mis.RecordChannel, mis.RecordConversation = scope.Channel, scope.Conversation
	mis.RecordKey = "another-key"
	if err := s.ArchiveIntake(t.Context(), p.IntakeRecord{
		Scope: scope, Key: "key-sealed", Kind: "call", Time: "2026-03-01T03:00:00Z",
		Call: &p.IntakeCall{Kind: "discussion", CLI: "codex", CredentialSelection: &mis},
	}); err != nil {
		t.Fatal(err)
	}

	plain, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Gaps) != 0 {
		t.Fatalf("ordinary read disclosed selection gaps: %+v", plain.Gaps)
	}
	for _, d := range plain.Details {
		if d.CredentialAttribution != "" || d.CredentialSelection != "" {
			t.Fatalf("ordinary detail carries a sidecar: %+v", d)
		}
	}
	admin := adminQuery(s, p.UsageQuery{Project: "demo"})
	if len(admin.Gaps) == 0 {
		t.Fatal("admin read must surface the selection gaps")
	}
	if len(admin.Selections) != 0 {
		t.Fatalf("malformed selection served: %+v", admin.Selections)
	}
	if len(plain.Rows) != len(admin.Rows) || len(plain.Details) != len(admin.Details) {
		t.Fatalf("ordinary aggregation differs: %d/%d vs %d/%d",
			len(plain.Rows), len(plain.Details), len(admin.Rows), len(admin.Details))
	}

	// The same holds over real HTTP: the ordinary answer stays sealed.
	srv := httptest.NewServer(s.Handler("exec-secret", "admin", "pw", http.NotFoundHandler()))
	t.Cleanup(srv.Close)
	res, err := srv.Client().Get(srv.URL + "/api/usage?project=demo")
	if err != nil {
		t.Fatal(err)
	}
	var httpPlain p.UsageReport
	_ = json.NewDecoder(res.Body).Decode(&httpPlain)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(httpPlain.Gaps) != 0 || len(httpPlain.Selections) != 0 {
		t.Fatalf("ordinary HTTP read %d %+v", res.StatusCode, httpPlain)
	}
}

// Test1194LaunchSidecarScopeFieldsValidated: a sidecar whose stated scope
// disagrees with the trusted summary is another record, never this
// launch's choice; a pre-locator legacy record is joined through the
// summary itself.
func Test1194LaunchSidecarScopeFieldsValidated(t *testing.T) {
	t.Parallel()
	sess := "sess-scope"
	f := selTestFact(sess, "req-scope")
	launch := func(mut func(*p.CredentialSelection)) selLaunch {
		sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("2"))
		mut(&sel)
		return selLaunch{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
			sel:   &sel,
		}
	}

	t.Run("wrong record key", func(t *testing.T) {
		s, _ := sel1194Env(t, func(p.Job) []selLaunch {
			return []selLaunch{launch(func(s *p.CredentialSelection) { s.RecordKey = "another-session" })}
		})
		rep := adminQuery(s, p.UsageQuery{Project: "demo"})
		if len(rep.Selections) != 0 {
			t.Fatalf("mis-keyed selection served: %+v", rep.Selections)
		}
		if len(rep.Gaps) == 0 {
			t.Fatal("mis-keyed selection must surface as a bounded gap")
		}
		if d := detailByReq(rep, "req-scope"); d == nil || d.CredentialAttribution != p.CredentialAttributionUnknown {
			t.Fatalf("detail %+v", d)
		}
	})
	t.Run("wrong project", func(t *testing.T) {
		s, _ := sel1194Env(t, func(p.Job) []selLaunch {
			return []selLaunch{launch(func(s *p.CredentialSelection) { s.Project = "elsewhere" })}
		})
		rep := adminQuery(s, p.UsageQuery{Project: "demo"})
		if len(rep.Selections) != 0 || len(rep.Gaps) == 0 {
			t.Fatalf("mis-projected selection: selections %+v gaps %+v", rep.Selections, rep.Gaps)
		}
	})
	t.Run("wrong source", func(t *testing.T) {
		s, _ := sel1194Env(t, func(p.Job) []selLaunch {
			return []selLaunch{launch(func(s *p.CredentialSelection) { s.Source = p.CredentialSourceIntake })}
		})
		rep := adminQuery(s, p.UsageQuery{Project: "demo"})
		if len(rep.Selections) != 0 || len(rep.Gaps) == 0 {
			t.Fatalf("cross-source sidecar: selections %+v gaps %+v", rep.Selections, rep.Gaps)
		}
	})
	t.Run("legacy pre-locator record joins through the summary", func(t *testing.T) {
		s, _ := sel1194Env(t, func(p.Job) []selLaunch {
			return []selLaunch{launch(func(s *p.CredentialSelection) {
				s.Project, s.Issue, s.RecordChannel, s.RecordKey = "", "", "", ""
			})}
		})
		rep := adminQuery(s, p.UsageQuery{Project: "demo"})
		if len(rep.Selections) != 1 {
			t.Fatalf("legacy selection dropped: %+v", rep.Selections)
		}
		got := rep.Selections[0]
		// The served locator is the enclosing summary's own provenance.
		if got.Project != "demo" || got.RecordChannel != p.CredentialSourceTeam || got.RecordKey != sess {
			t.Fatalf("legacy locator not joined: %+v", got)
		}
		if d := detailByReq(rep, "req-scope"); d == nil || d.CredentialAttribution != p.CredentialAttributionKnown {
			t.Fatalf("legacy attribution %+v", d)
		}
	})
}

// Test1194AttributionScopedAcrossProjects: two independent intake scopes
// reuse the same channel/conversation/record key and even the same record
// citation, but name different projects. Each scope's request attributes
// to its own selection only — no cross-scope rotation, no borrowed
// credential, no citation collision.
func Test1194AttributionScopedAcrossProjects(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	f1 := selTestFact("sess-a", "req-1")
	f2 := selTestFact("sess-b", "req-2")
	scopes := []p.IntakeScope{
		{Project: "demo", Channel: "web", Conversation: "conv-shared"},
		{Project: "other", Channel: "web", Conversation: "conv-shared"},
	}
	keys := []string{"k1", "k1"} // same record key, different projects
	creds := []string{selTestID("1"), selTestID("2")}
	sels := make([]p.CredentialSelection, 2)
	for i := range scopes {
		reqs := 1
		if i == 0 {
			reqs = 2 // scope one's record claims both request keys
		}
		sel := selTestSelection("sess-scope", "", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(reqs), nil, creds[i])
		sel.Source = p.CredentialSourceIntake
		sel.ID = "sel-shared-citation" // deliberately the same citation in both scopes
		sel.Project = scopes[i].Project
		sel.RecordChannel, sel.RecordConversation, sel.RecordKey = scopes[i].Channel, scopes[i].Conversation, keys[i]
		if i == 0 {
			// Scope one's record claims both requests — under the old
			// channel/conv/key namespace this rotated scope two's request.
			sel.RequestKeys = []string{f1.Key(), f2.Key()}
		} else {
			sel.RequestKeys = []string{f2.Key()}
		}
		sels[i] = sel
		if err := s.ArchiveIntake(t.Context(), p.IntakeRecord{
			Scope: scopes[i], Key: keys[i], Kind: "call", Time: "2026-03-01T03:00:00Z",
			Call: &p.IntakeCall{
				Kind: "discussion", CLI: "codex", CredentialSelection: &sels[i],
				Facts: []usage.Fact{f1, f2}[i : i+1],
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i, project := range []string{"demo", "other"} {
		rep := adminQuery(s, p.UsageQuery{Project: project})
		if len(rep.Details) != 1 {
			t.Fatalf("%s details %+v", project, rep.Details)
		}
		d := rep.Details[0]
		if d.CredentialAttribution != p.CredentialAttributionKnown {
			t.Fatalf("%s attribution %+v — cross-scope claims must not rotate", project, d)
		}
		if d.CredentialSelection != "sel-shared-citation" || d.Fact.RequestID != []string{"req-1", "req-2"}[i] {
			t.Fatalf("%s detail %+v", project, d)
		}
		// The other scope's credential claims nothing here.
		other := adminQuery(s, p.UsageQuery{Project: project, Credential: creds[1-i]})
		if len(other.Details) != 0 || len(other.Selections) != 0 {
			t.Fatalf("%s foreign credential filter: %+v / %+v", project, other.Details, other.Selections)
		}
	}
}

// Test1194MissingRequestRowsStayQueryable: a launch with a proven positive
// count whose usage original is unparseable contributes no request rows —
// its selection stays queryable instead of being suppressed by an absence
// the archive cannot prove; a selection whose collected rows provably
// match nothing under a date filter stays suppressed.
func Test1194MissingRequestRowsStayQueryable(t *testing.T) {
	t.Parallel()
	sess := "sess-missing"
	f := selTestFact(sess, "req-present")
	selOK := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("m"))
	selLost := selTestSelection("sess-lost", "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeUnknown, intPtr(2), nil, selTestID("n"))
	s, job := sel1194Env(t, func(p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "ok"),
				usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
				sel:   &selOK},
			{sum: selLaunchSummary("sess-lost", "w1", 1, 1, "ok"),
				usage: p.JournalUsage{Counts: p.JournalUsageCounts{Requests: 2}},
				sel:   &selLost},
		}
	})
	// Corrupt the second launch's usage original in place: the same
	// digest now decodes to nothing, exactly the "separately archived
	// request rows missing" state.
	adir := s.artifactDir("demo", job.Issue.ID)
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: job.Issue.ID, Kind: p.JournalKind})
	if err != nil {
		t.Fatal(err)
	}
	lostDigest := ""
	for _, e := range es {
		var sum p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &sum) != nil || sum.Session != "sess-lost" {
			continue
		}
		for _, fe := range sum.Files {
			if fe.Rel == p.JournalUsageName {
				lostDigest = fe.Digest
			}
		}
	}
	if lostDigest == "" {
		t.Fatal("lost launch usage digest missing")
	}
	if err := os.WriteFile(filepath.Join(adir, p.OriginalsRoot, lostDigest, p.OriginalSegmentFile(0)), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The full query: both selections stay visible.
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	ids := map[string]bool{}
	for i := range rep.Selections {
		ids[rep.Selections[i].ID] = true
	}
	if !ids[selOK.ID] || !ids[selLost.ID] {
		t.Fatalf("selections %+v", rep.Selections)
	}
	// A date the collected requests provably fall outside: the launch with
	// collected (but unmatched) rows is suppressed; the one with no
	// collected rows stays queryable.
	filtered := adminQuery(s, p.UsageQuery{Project: "demo", Date: "2026-03-02"})
	ids = map[string]bool{}
	for i := range filtered.Selections {
		ids[filtered.Selections[i].ID] = true
	}
	if ids[selOK.ID] {
		t.Fatalf("selection with provably unmatched rows suppressed: %+v", filtered.Selections)
	}
	if !ids[selLost.ID] {
		t.Fatalf("selection with missing request rows suppressed: %+v", filtered.Selections)
	}
	// No request rows are guessed for the unreadable launch.
	for _, r := range rep.Rows {
		if r.Project != "demo" {
			t.Fatalf("row %+v", r)
		}
	}
	if len(rep.Details) != 1 || rep.Details[0].Fact.RequestID != "req-present" {
		t.Fatalf("details %+v", rep.Details)
	}
}

// Test1194DeviceFilterOverHTTP: the device filter is honest over real
// HTTP. An ordinary read carries no device association at all: no request
// row ever matches a device filter there, and no gap or sidecar discloses
// anything. On the admin surface a positively attributed request maps to
// its selection record's own archived device, so the device filter matches
// exactly those rows; a device the archive cannot prove matches nothing.
// No historical device is guessed.
func Test1194DeviceFilterOverHTTP(t *testing.T) {
	t.Parallel()
	sess := "sess-device"
	f := selTestFact(sess, "req-device")
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("d"))
	s, _ := sel1194Env(t, func(p.Job) []selLaunch {
		return []selLaunch{{
			sum:   selLaunchSummary(sess, "w1", 1, 1, "ok"),
			usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}},
			sel:   &sel,
		}}
	})
	srv := httptest.NewServer(s.Handler("exec-secret", "admin", "pw", http.NotFoundHandler()))
	t.Cleanup(srv.Close)
	get := func(path string, basic bool) (int, p.UsageReport) {
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if basic {
			req.SetBasicAuth("admin", "pw")
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var rep p.UsageReport
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if err := json.Unmarshal(body, &rep); err != nil {
			t.Fatalf("%s: %d %s", path, res.StatusCode, body)
		}
		return res.StatusCode, rep
	}

	// Unfiltered ordinary read: rows present, and no row carries a device.
	code, plain := get("/api/usage?project=demo", false)
	if code != http.StatusOK || len(plain.Rows) != 1 || plain.Rows[0].Device != "" {
		t.Fatalf("ordinary read %d %+v", code, plain)
	}
	// Device-filtered ordinary read: the device association is
	// admin-private, so no ordinary row matches — and no gap or sidecar
	// discloses anything.
	code, plain = get("/api/usage?project=demo&device=dev-1", false)
	if code != http.StatusOK || len(plain.Rows) != 0 || len(plain.Details) != 0 ||
		len(plain.Selections) != 0 || len(plain.Gaps) != 0 {
		t.Fatalf("ordinary device read %d %+v", code, plain)
	}
	// The admin surface maps the positively attributed request to its
	// selection's archived device: the device filter matches that row and
	// detail exactly, and the sidecar follows the same device.
	code, admin := get("/api/usage?project=demo&device=dev-1", true)
	if code != http.StatusOK || len(admin.Rows) != 1 || admin.Rows[0].Device != "dev-1" ||
		len(admin.Details) != 1 || admin.Details[0].Device != "dev-1" ||
		admin.Details[0].CredentialAttribution != p.CredentialAttributionKnown ||
		len(admin.Selections) != 1 || admin.Selections[0].Device != "dev-1" {
		t.Fatalf("admin device read %d %+v", code, admin)
	}
	code, admin = get("/api/usage?project=demo&device=dev-2", true)
	if code != http.StatusOK || len(admin.Rows) != 0 || len(admin.Details) != 0 ||
		len(admin.Selections) != 0 {
		t.Fatalf("admin foreign device read %d %+v", code, admin)
	}
	// The device filter never invents an unfiltered row elsewhere.
	if len(admin.Rows) != 0 {
		t.Fatalf("foreign device leaked rows: %+v", admin.Rows)
	}
}
