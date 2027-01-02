package server

// #1194 round-2 authorization regression: the download gate must classify
// the protected selection original by its own archived bytes, not only by
// the citing journal summary — an orphan/in-flight or aged-out original
// (summary absent, out of the summary scan's index) is still admin-only,
// in every byte representation, while ordinary artifacts stay readable.
// And per-request attribution never lets different sources/scopes
// contaminate each other, never turns a same-credential replay into a
// false rotation, and a proven same-scope attribution survives a later
// higher-ranked unclaimed duplicate.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// gate1194Server exposes the download route over real HTTP with an
// ordinary (no BasicAuth) and an admin caller.
func gate1194Server(t *testing.T, s *Server) func(path string, admin bool) (*http.Response, []byte) {
	t.Helper()
	srv := httptest.NewServer(s.Handler("exec-secret", "admin", "pw", http.NotFoundHandler()))
	t.Cleanup(srv.Close)
	client := srv.Client()
	return func(path string, admin bool) (*http.Response, []byte) {
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if admin {
			req.SetBasicAuth("admin", "pw")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}
}

func download1194Path(project, issue, digest string) string {
	return "/api/logs/artifact?project=" + project + "&issue=" + issue + "&digest=" + digest
}

// stage1194Orphan archives one streamed original (manifest + segments and
// its OriginalKind event) without any journal summary citing it — the
// orphan/in-flight state the summary scan cannot see.
func stage1194Orphan(t *testing.T, s *Server, job p.Job, body []byte) string {
	t.Helper()
	adir := s.artifactDir("demo", job.Issue.ID)
	digest, _ := stageOriginal(t, adir, string(body))
	ev := p.Event{ID: "orig-orphan-" + digest[:12], Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
	if err := s.Log(t.Context(), job.Claim, ev); err != nil {
		t.Fatal(err)
	}
	return digest
}

func Test1194DownloadGateContentBackstopOrphanOriginal(t *testing.T) {
	t.Parallel()
	sess := "sess-orphan"
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, nil, nil, selTestID("o"))
	sbody, err := json.Marshal(sel)
	if err != nil {
		t.Fatal(err)
	}
	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	digest := stage1194Orphan(t, s, job, sbody)
	get := gate1194Server(t, s)

	// No journal summary cites this digest: the summary scan answers no,
	// and the artifact's own bytes are the only classification left. An
	// ordinary caller gets the missing-artifact answer; the admin gets the
	// exact original.
	res, b := get(download1194Path("demo", job.Issue.ID, digest), false)
	if res.StatusCode != http.StatusNotFound || bytes.Contains(b, []byte(sel.ID)) {
		t.Fatalf("ordinary orphan selection download: %d %q", res.StatusCode, b)
	}
	res, b = get(download1194Path("demo", job.Issue.ID, digest), true)
	if res.StatusCode != http.StatusOK || !bytes.Equal(b, sbody) {
		t.Fatalf("admin orphan selection download: %d", res.StatusCode)
	}
}

func Test1194DownloadGateContentBackstopCompressedOriginal(t *testing.T) {
	t.Parallel()
	sess := "sess-gz"
	sel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, nil, nil, selTestID("g"))
	sbody, err := json.Marshal(sel)
	if err != nil {
		t.Fatal(err)
	}
	other := []byte(`{"plain":"ordinary artifact bytes, not a selection record"}`)
	plainDigest := fmt.Sprintf("%x", sha256.Sum256(other))
	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", job.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		digest string
		body   []byte
	}{{fmt.Sprintf("%x", sha256.Sum256(sbody)), sbody}, {plainDigest, other}} {
		if err := os.WriteFile(filepath.Join(adir, pair.digest), pair.body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.compressOne(adir, pair.digest); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(adir, plainDigest)); !os.IsNotExist(err) {
		t.Fatalf("ordinary artifact not compressed: %v", err)
	}
	get := gate1194Server(t, s)

	// The selection original survives only in its compressed form, with no
	// citing summary: still admin-only, and the ordinary artifact in the
	// very same archive stays readable.
	selDigest := fmt.Sprintf("%x", sha256.Sum256(sbody))
	res, b := get(download1194Path("demo", job.Issue.ID, selDigest), false)
	if res.StatusCode != http.StatusNotFound || bytes.Contains(b, []byte(sel.ID)) {
		t.Fatalf("ordinary compressed selection download: %d %q", res.StatusCode, b)
	}
	res, b = get(download1194Path("demo", job.Issue.ID, selDigest), true)
	if res.StatusCode != http.StatusOK || !bytes.Equal(b, sbody) {
		t.Fatalf("admin compressed selection download: %d", res.StatusCode)
	}
	res, b = get(download1194Path("demo", job.Issue.ID, plainDigest), false)
	if res.StatusCode != http.StatusOK || !bytes.Equal(b, other) {
		t.Fatalf("ordinary compressed artifact download: %d %q", res.StatusCode, b)
	}
}

func Test1194DownloadGateOrdinaryArtifactStillReadable(t *testing.T) {
	t.Parallel()
	plain := bytes.Repeat([]byte("ordinary log line\n"), 4096)
	plainDigest := fmt.Sprintf("%x", sha256.Sum256(plain))
	s, f, _, _ := setup(t, false)
	job, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", job.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, plainDigest), plain, 0o600); err != nil {
		t.Fatal(err)
	}
	get := gate1194Server(t, s)
	res, b := get(download1194Path("demo", job.Issue.ID, plainDigest), false)
	if res.StatusCode != http.StatusOK || !bytes.Equal(b, plain) {
		t.Fatalf("ordinary online artifact download: %d", res.StatusCode)
	}
}

// Test1194AttributionSameCredentialReplayNotRotation: the same native
// session re-recorded under a later attempt with the SAME credential — a
// replay/retransmission of one record's choice — stays known, never
// becomes a false session-rotated verdict.
func Test1194AttributionSameCredentialReplayNotRotation(t *testing.T) {
	t.Parallel()
	sess := "sess-replay"
	f := selTestFact(sess, "req-replay")
	cred := selTestID("same")
	sel1 := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, cred)
	sel2 := selTestSelection(sess, "w1", 1, 2, p.CredentialSelectionFailureSwitch, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, cred)
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &sel1},
			{sum: selLaunchSummary(sess, "w1", 1, 2, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &sel2},
		}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	d := detailByReq(rep, "req-replay")
	if d == nil {
		t.Fatal("replayed request detail missing")
	}
	if d.CredentialAttribution != p.CredentialAttributionKnown || d.CredentialAttributionReason != "" || d.CredentialSelection != sel1.ID {
		t.Fatalf("same-credential replay attribution %+v / cite %q", d.CredentialAttribution, d.CredentialSelection)
	}
}

// Test1194AttributionRotationStillDetected: the mirror case with a
// different credential IS a rotation and stays unknown/rotated, and the
// dedupe replay never overwrites that negative evidence with a borrowed
// known.
func Test1194AttributionRotationStillDetected(t *testing.T) {
	t.Parallel()
	sess := "sess-rot"
	f := selTestFact(sess, "req-rot")
	sel1 := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("old"))
	sel2 := selTestSelection(sess, "w1", 1, 2, p.CredentialSelectionFailureSwitch, p.CredentialOutcomeConfirmed, intPtr(1), []string{f.Key()}, selTestID("new"))
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &sel1},
			{sum: selLaunchSummary(sess, "w1", 1, 2, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{f}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &sel2},
		}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	d := detailByReq(rep, "req-rot")
	if d == nil {
		t.Fatal("rotated request detail missing")
	}
	if d.CredentialAttribution != p.CredentialAttributionUnknown || d.CredentialAttributionReason != p.CredentialAttributionReasonSessionRotated {
		t.Fatalf("rotation attribution %+v / %+v", d.CredentialAttribution, d.CredentialAttributionReason)
	}
}

// Test1194AttributionCrossSourceNoContamination: an Intake selection and
// a Team selection live in different record namespaces; a request key they
// happen to share attributes each entry only through its own namespace —
// the team entry whose own selection does not cite the key stays unlinked,
// never borrowed-rotated by the intake claim, and the intake entry stays
// known.
func Test1194AttributionCrossSourceNoContamination(t *testing.T) {
	t.Parallel()
	sess := "sess-cross"
	// Same CLI + native session + RequestID: one shared usage.Fact.Key().
	fShared := selTestFact(sess, "req-shared")
	fOther := selTestFact(sess, "req-other")
	teamSel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(2), []string{fOther.Key()}, selTestID("t"))
	intakeSel := selTestSelection(sess, "", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{fShared.Key()}, selTestID("i"))
	intakeSel.Source = p.CredentialSourceIntake
	intakeSel.RecordChannel, intakeSel.RecordConversation, intakeSel.RecordKey = "web", "conv-cross", "key-cross"
	teamEntry := usageEntry{UsageDetail: p.UsageDetail{RecordChannel: "team", RecordKey: sess, Fact: fShared}, sel: &teamSel, cite: teamSel.ID}
	intakeEntry := usageEntry{UsageDetail: p.UsageDetail{RecordChannel: "web", RecordConversation: "conv-cross", RecordKey: "key-cross", Fact: fShared}, sel: &intakeSel, cite: intakeSel.ID}
	out := attributeUsage([]usageEntry{teamEntry, intakeEntry})
	if out[0].attrState != p.CredentialAttributionUnknown || out[0].attrReason != p.CredentialAttributionReasonUnlinked {
		t.Fatalf("team entry contaminated by the intake claim: %+v / %+v", out[0].attrState, out[0].attrReason)
	}
	if out[1].attrState != p.CredentialAttributionKnown {
		t.Fatalf("intake entry lost its proven attribution: %+v / %+v", out[1].attrState, out[1].attrReason)
	}
}

// Test1194DedupeReplaySameScopeOnly: the dedupe winner keeps its own
// record namespace. A proven attribution from another source's entry is
// never lent across the shared request key, while a same-scope proven
// member still replays onto a pre-archive winner.
func Test1194DedupeReplaySameScopeOnly(t *testing.T) {
	t.Parallel()
	sess := "sess-replay-scope"
	fShared := selTestFact(sess, "req-shared")
	fOld := selTestFact(sess, "req-survive")
	fOld.Origin = usage.OriginStream
	fNew := selTestFact(sess, "req-survive")
	fNew.Origin = usage.OriginNative
	intakeSel := selTestSelection(sess, "", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{fShared.Key()}, selTestID("i"))
	intakeSel.Source = p.CredentialSourceIntake
	intakeSel.RecordChannel, intakeSel.RecordConversation, intakeSel.RecordKey = "web", "conv-x", "key-x"
	teamSel := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{fOld.Key()}, selTestID("p"))
	// The proven intake observation ranks lower; the team pre-archive
	// observation is the higher-ranked winner.
	fSharedIntake := fShared
	fSharedIntake.Origin = usage.OriginStream
	cross := []usageEntry{
		{UsageDetail: p.UsageDetail{RecordChannel: "web", RecordConversation: "conv-x", RecordKey: "key-x", Fact: fSharedIntake}, sel: &intakeSel, cite: intakeSel.ID, attrState: p.CredentialAttributionKnown},
		{UsageDetail: p.UsageDetail{RecordChannel: "team", RecordKey: sess, Fact: fShared}, attrState: p.CredentialAttributionUnknown, attrReason: p.CredentialAttributionReasonPreArchive},
	}
	out := dedupeUsage(cross)
	if len(out) != 1 || out[0].attrState != p.CredentialAttributionUnknown {
		t.Fatalf("cross-source replay leaked an attribution: %+v %+v/%+v", out, out[0].attrState, out[0].attrReason)
	}
	sameScope := []usageEntry{
		{UsageDetail: p.UsageDetail{RecordChannel: "team", RecordKey: sess, Fact: fOld}, sel: &teamSel, cite: teamSel.ID, attrState: p.CredentialAttributionKnown},
		{UsageDetail: p.UsageDetail{RecordChannel: "team", RecordKey: sess, Fact: fNew}, attrState: p.CredentialAttributionUnknown, attrReason: p.CredentialAttributionReasonPreArchive},
	}
	out = dedupeUsage(sameScope)
	if len(out) != 1 || out[0].attrState != p.CredentialAttributionKnown || out[0].cite != teamSel.ID || out[0].Fact.Origin != usage.OriginNative {
		t.Fatalf("same-scope proven attribution did not survive the higher-ranked winner: %+v %+v/%+v cite %q", out, out[0].attrState, out[0].attrReason, out[0].cite)
	}
}

func Test1194AttributionProvenSurvivesHigherRankedUnclaimedDuplicate(t *testing.T) {
	t.Parallel()
	sess := "sess-survive"
	// Same request observed twice: the old launch proves it (stream
	// origin, selection cites it); the later, higher-ranked native
	// observation predates any selection record — unclaimed. The dedupe
	// winner is the native observation, and the proven same-scope
	// attribution survives it.
	fOld := selTestFact(sess, "req-dup")
	fOld.Origin = usage.OriginStream
	fNew := selTestFact(sess, "req-dup")
	fNew.Origin = usage.OriginNative
	sel1 := selTestSelection(sess, "w1", 1, 1, p.CredentialSelectionInitial, p.CredentialOutcomeConfirmed, intPtr(1), []string{fOld.Key()}, selTestID("p"))
	s, _ := sel1194Env(t, func(job p.Job) []selLaunch {
		return []selLaunch{
			{sum: selLaunchSummary(sess, "w1", 1, 1, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{fOld}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}, sel: &sel1},
			{sum: selLaunchSummary(sess, "w1", 1, 2, "ok"), usage: p.JournalUsage{Facts: []usage.Fact{fNew}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}}},
		}
	})
	rep := adminQuery(s, p.UsageQuery{Project: "demo"})
	d := detailByReq(rep, "req-dup")
	if d == nil {
		t.Fatal("deduped request detail missing")
	}
	if d.CredentialAttribution != p.CredentialAttributionKnown || d.CredentialSelection != sel1.ID {
		t.Fatalf("proven attribution lost to the unclaimed winner: %+v / %q", d.CredentialAttribution, d.CredentialSelection)
	}
	if d.Fact.Origin != usage.OriginNative {
		t.Fatalf("dedupe winner context changed: %q", d.Fact.Origin)
	}
}
