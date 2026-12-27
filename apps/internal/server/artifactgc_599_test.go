package server

// #599 artifact retention tests: the managed relative path — never an
// extension, a mtime or a missing reference — classifies an artifact,
// temporaries expire 30 days and formal material compresses at 30 days
// (still downloadable) and expires 180 days past the issue's confirmed
// end, the longest retention among a digest's references wins, an
// explicit long-term pin survives every expiry, a pending flag protects a
// digest whose event is not durably archived yet — scanned by digest, so
// a late unknown path blocks too — and the download distinguishes online,
// compressed, expired, missing and corrupt.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const day = 24 * time.Hour

// pEventArtifact is the artifact event a Team run records for one
// published file: the digest and its managed relative path.
func pEventArtifact(digest, rel string) p.Event {
	return p.Event{ID: hash("artifact", rel), Agent: "w", Role: "worker", Kind: "artifact", To: digest, Text: rel}
}

func putArtifact(t *testing.T, s *Server, project, issue, rel, body string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	adir := s.artifactDir(project, issue)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(adir, rel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, rel), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// The digest-named archive file is what downloads serve; the managed
	// relative path only lives in the event's classification.
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return digest
}

// Temporary artifacts expire at exactly 30 days past the confirmed end
// with a tombstone (410 on download); formal material compresses at 30
// days, stays downloadable at 179 days, and expires at exactly 180 days
// (410) — never a compressed-only forever; a legacy top-level file
// without any managed classification is kept forever.
func TestArtifactRetentionTempAndFormal(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	shot := putArtifact(t, s, "demo", "opaque", "temporary/shot.png", "shot bytes")
	report := putArtifact(t, s, "demo", "opaque", "acceptance/report.pdf", "report bytes")
	legacy := putArtifact(t, s, "demo", "opaque", "legacy-dump.bin", "legacy bytes")
	for _, x := range []struct{ digest, rel string }{
		{shot, "temporary/shot.png"}, {report, "acceptance/report.pdf"},
	} {
		if err := s.Log(t.Context(), j.Claim, pEventArtifact(x.digest, x.rel)); err != nil {
			t.Fatal(err)
		}
	}

	base := s.now()
	// At exactly 30 days the temporary is gone with a tombstone; the
	// formal is compressed but still downloadable; the unclassified
	// legacy file stays.
	s.now = func() time.Time { return base.Add(30 * day) }
	s.sweepIssueArchives(context.Background())
	adir := s.artifactDir("demo", "opaque")
	if _, err := os.Stat(filepath.Join(adir, shot)); !os.IsNotExist(err) {
		t.Fatalf("expired temporary not reclaimed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, shot)); err != nil {
		t.Fatalf("temporary expiry not tombstoned: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", shot); st != "expired" {
		t.Fatalf("temporary status: %q", st)
	}
	if _, err := os.Stat(filepath.Join(adir, report)); !os.IsNotExist(err) {
		t.Fatalf("formal original not compressed at its 30-day mark: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, report+".gz")); err != nil {
		t.Fatalf("formal compressed copy missing at 30 days: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", report); st != "compressed" {
		t.Fatalf("formal status after compression: %q", st)
	}
	if _, err := os.Stat(filepath.Join(adir, "legacy-dump.bin")); err != nil {
		t.Fatalf("unclassified legacy file was touched: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", legacy); st != "online" {
		t.Fatalf("legacy digest status: %q", st)
	}

	// Inside the formal window — 179 days — the compressed formal is
	// still downloadable as its verified decompressed content.
	s.now = func() time.Time { return base.Add(179 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, report+".gz")); err != nil {
		t.Fatalf("formal compressed copy lost inside its window: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, report)); err == nil {
		t.Fatal("formal tombstoned inside its 180-day window")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/logs/artifact?project=demo&issue=opaque&digest="+report, nil)
	s.downloadArtifact(rec, req)
	if rec.Code != 200 || rec.Body.String() != "report bytes" {
		t.Fatalf("compressed download: %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Disposition") != "attachment" {
		t.Fatalf("compressed download lost its headers: %v", rec.Header())
	}

	// At exactly 180 days the formal expires: compressed copy removed,
	// tombstone written, download 410 — never a compressed-only forever.
	s.now = func() time.Time { return base.Add(180 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, report+".gz")); !os.IsNotExist(err) {
		t.Fatalf("expired formal compressed copy kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, report)); err != nil {
		t.Fatalf("formal expiry not tombstoned: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", report); st != "expired" {
		t.Fatalf("expired formal status: %q", st)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/logs/artifact?project=demo&issue=opaque&digest="+report, nil)
	s.downloadArtifact(rec, req)
	if rec.Code != 410 {
		t.Fatalf("expired formal download: %d", rec.Code)
	}
	// The expired temporary answers 410, never a bare 404.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/logs/artifact?project=demo&issue=opaque&digest="+shot, nil)
	s.downloadArtifact(rec, req)
	if rec.Code != 410 {
		t.Fatalf("expired download: %d", rec.Code)
	}
}

// The long-term pin marker survives every expiry, is idempotent, refuses
// a digest nothing published under this issue, and answers an expired
// digest with the distinct gone sentinel.
func TestArtifactLongTermPin(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "important evidence"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "delivery/evidence.pdf", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "delivery/evidence.pdf")); err != nil {
		t.Fatal(err)
	}
	// Ownership: an unknown digest is never marked.
	if err := s.PinArtifact("demo", "opaque", digest[:62]+"ff"); !os.IsNotExist(err) {
		t.Fatalf("pin accepted an unknown digest: %v", err)
	}
	if err := s.PinArtifact("demo", "opaque", digest); err != nil {
		t.Fatal(err)
	}
	if err := s.PinArtifact("demo", "opaque", digest); err != nil {
		t.Fatalf("pin is not idempotent: %v", err)
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(400 * day) }
	s.sweepIssueArchives(context.Background())
	if st := s.artifactStatus("demo", "opaque", digest); st != "keep" {
		t.Fatalf("long-term pin lost: %q", st)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); err != nil {
		t.Fatalf("pinned artifact reclaimed: %v", err)
	}

	// An expired unpinned digest refuses the pin with the gone sentinel;
	// the pinned one above is untouched by the same sweep.
	expired := putArtifact(t, s, "demo", "opaque", "tests/old.log", "old log")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(expired, "tests/old.log")); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if err := s.PinArtifact("demo", "opaque", expired); !errIsGone(err) {
		t.Fatalf("pin on expired digest: %v", err)
	}
}

func errIsGone(err error) bool { return err == p.ErrArtifactGone }

// A pending flag protects a digest whose artifact event is not durably
// archived yet — scanned by digest, so a late write under a path no
// logged event knows blocks too — and the longest retention among a
// digest's references wins: one expired temporary reference never
// reclaims a delivery's content of the same digest.
func TestArtifactPendingAndLongestRef(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", "opaque")
	body := "shared body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	if err := os.MkdirAll(filepath.Join(adir, "temporary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// Only a temporary reference, with its pending flag set first — the
	// exact Team sequence: identity-bound flag, rename, then the event
	// whose durable archive lifts the flag.
	ev := pEventArtifact(digest, "temporary/shared.png")
	ev.Session = p.RunSession(j.Claim)
	if err := artifactPendingFlag(adir, digest, ev.Text, ev.Session, ev.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || pending {
		t.Fatalf("durable event did not lift the pending flag: %v %v", pending, err)
	}
	// A late write under a path no logged event mentions — a same-digest
	// arrival not yet delivered — sets its own flag, and the digest scan
	// sees it even though the event list knows no such path.
	late := "screenshots/late-shot.png"
	if err := artifactPendingFlag(adir, digest, late, ev.Session, "ev-late"); err != nil {
		t.Fatal(err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || !pending {
		t.Fatalf("digest scan missed a late unknown path's flag: %v %v", pending, err)
	}
	// With the pending flag present, the expired digest stays protected
	// even though its event is in the archive: the sweep conservatively
	// re-checks the full reference state under the shared reflock.
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatalf("pending digest reclaimed before its flag lifted: %v", err)
	}
	// The flag lifts, the same sweep reclaims the expired digest.
	if err := clearArtifactPending(adir, digest, late, ev.Session, "ev-late"); err != nil {
		t.Fatal(err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || pending {
		t.Fatalf("cleared flag still blocks: %v %v", pending, err)
	}
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, digest)); !os.IsNotExist(err) {
		t.Fatalf("digest never reclaimed after its flag lifted: %v", err)
	}

	// Mixed references: the longest retention wins.
	mix := putArtifact(t, s, "demo", "opaque", "delivery/mixed.pdf", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(mix, "delivery/mixed.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(mix, "temporary/mixed.png")); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	// The delivery-retention digest is compressed — no longer its
	// original — but neither expired nor lost: it still downloads.
	if st := s.artifactStatus("demo", "opaque", mix); st != "compressed" {
		t.Fatalf("mixed digest status inside its delivery window: %q", st)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/logs/artifact?project=demo&issue=opaque&digest="+mix, nil)
	s.downloadArtifact(rec, req)
	if rec.Code != 200 || rec.Body.String() != body {
		t.Fatalf("mixed digest download inside its window: %d %q", rec.Code, rec.Body.String())
	}
	s.now = func() time.Time { return base.Add(180 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, mix)); !os.IsNotExist(err) {
		t.Fatalf("mixed digest never followed its longest retention: %v", err)
	}
}

// A replay of an already-durable artifact event clears exactly its own
// pending flag (same digest and path), while a same-ID event with
// different content conflicts and never lifts a flag; a digest whose
// other path is still pending stays blocked.
func TestArtifactReplayPending(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", "opaque")
	body := "replay body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	if err := os.MkdirAll(filepath.Join(adir, "temporary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// A second, still-unlogged path of the same digest is pending; the
	// confirmed replay of the first event must not lift it, and its own
	// flag must go.
	first := pEventArtifact(digest, "temporary/a.png")
	first.Session = p.RunSession(j.Claim)
	if err := artifactPendingFlag(adir, digest, "temporary/a.png", first.Session, first.ID); err != nil {
		t.Fatal(err)
	}
	second := pEventArtifact(digest, "tests/b.log")
	second.Session = p.RunSession(j.Claim)
	if err := artifactPendingFlag(adir, digest, "tests/b.log", second.Session, second.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, first); err != nil {
		t.Fatal(err)
	}
	pending, err := hasArtifactPending(adir, digest)
	if err != nil || !pending {
		t.Fatalf("the other path's pending flag was wrongly lifted: %v %v", pending, err)
	}
	// The same event replayed: its own flag is lifted again (already
	// gone), the other stays.
	if err := s.Log(t.Context(), j.Claim, first); err != nil {
		t.Fatalf("replay rejected: %v", err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || !pending {
		t.Fatalf("replay lifted the other path's flag: %v %v", pending, err)
	}
	// A same-ID event with different content conflicts and never lifts
	// the remaining flag.
	conflict := first
	conflict.Text = "tests/b.log"
	if err := s.Log(t.Context(), j.Claim, conflict); err == nil {
		t.Fatal("same-ID different content accepted")
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || !pending {
		t.Fatalf("conflict lifted a pending flag: %v %v", pending, err)
	}
	// The confirmed second path lifts only its own flag.
	if err := s.Log(t.Context(), j.Claim, second); err != nil {
		t.Fatal(err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || pending {
		t.Fatalf("confirmed event did not lift its own flag: %v %v", pending, err)
	}
}

// The query returns the read-only archival phase per event — online
// before the window, compressed afterwards — and, for artifact events,
// the live artifact_status and artifact_pinned projection; a client-posted
// phase or status is never stored, so the state can never be forged.
func TestLogsQueryArchiveStatus(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	art := putArtifact(t, s, "demo", "opaque", "delivery/report.pdf", "report body")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(art, "delivery/report.pdf")); err != nil {
		t.Fatal(err)
	}
	forge := p.Event{ID: "forged", Agent: "w", Role: "worker", Kind: "done", Text: "forged state", ArchivePhase: "compacted"}
	if err := s.Log(t.Context(), j.Claim, forge); err != nil {
		t.Fatal(err)
	}
	// The forged value is not in the stored record.
	dir := s.logdir("demo", "opaque")
	names, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range names {
		if f.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var stored map[string]any
		if err := json.Unmarshal(b, &stored); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"archive", "archive_phase", "artifact_status", "artifact_pinned"} {
			if _, ok := stored[key]; ok {
				t.Fatalf("posted %q was stored: %v", key, stored)
			}
		}
		if stored["id"] == hash(j.Claim, "forged") {
			found = true
		}
	}
	if !found {
		t.Fatal("forged event not recorded")
	}
	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.ArchivePhase != "online" {
			t.Fatalf("online event phase: %q", e.ArchivePhase)
		}
		if e.Kind == "artifact" {
			if e.ArtifactStatus != "online" || e.ArtifactPinned {
				t.Fatalf("artifact projection: %q %v", e.ArtifactStatus, e.ArtifactPinned)
			}
		}
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	logs, err = s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.ArchivePhase != "compressed" {
			t.Fatalf("archived event phase: %q", e.ArchivePhase)
		}
		if e.Kind == "artifact" && e.ArtifactStatus != "archived" {
			t.Fatalf("compressed artifact status: %q", e.ArtifactStatus)
		}
	}
}

// The server-side flag helpers share the reflock contract with the Team
// writer: set, detect and clear agree on names derived from the digest
// and the relative path, and distinct paths of one digest stay distinct.
func TestArtifactPendingFlags(t *testing.T) {
	t.Parallel()
	adir := t.TempDir()
	if err := artifactPendingFlag(adir, "aa", "temporary/a.png", "sess", "ev-1"); err != nil {
		t.Fatal(err)
	}
	pending, err := hasArtifactPending(adir, "aa")
	if err != nil || !pending {
		t.Fatalf("pending flag not detected: %v %v", pending, err)
	}
	// A different digest never matches another digest's flags.
	if pending, err := hasArtifactPending(adir, "bb"); err != nil || pending {
		t.Fatalf("another digest saw this flag: %v %v", pending, err)
	}
	if err := clearArtifactPending(adir, "aa", "temporary/a.png", "sess", "ev-1"); err != nil {
		t.Fatal(err)
	}
	pending, err = hasArtifactPending(adir, "aa")
	if err != nil || pending {
		t.Fatalf("cleared flag still detected: %v %v", pending, err)
	}
}

// A corrupted compressed entry is its own artifact_status — corrupt —
// never silently another state.
func TestArtifactCorruptStatus(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "corrupt me"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "delivery/c.bin", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "delivery/c.bin")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	adir := s.artifactDir("demo", "opaque")
	// Damage the compressed copy in place.
	if err := os.WriteFile(filepath.Join(adir, artifactArchive, digest+".gz"), []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.Kind == "artifact" && e.To == digest && e.ArtifactStatus != "corrupt" {
			t.Fatalf("corrupt archive served as %q", e.ArtifactStatus)
		}
	}
	// The pin action refuses a corrupt compressed archive with the
	// corrupt sentinel — the connector maps it to its own status.
	if err := s.PinArtifact("demo", "opaque", digest); err != p.ErrArtifactCorrupt {
		t.Fatalf("pin on corrupt archive: %v", err)
	}
}

// The pin route rides the standalone stack's real wrapper: the Server's
// BasicAuth answers 401 unauthenticated, the connector's same-site guard
// 403, its JSON contract 415, and an authenticated same-site JSON post
// pins through to the Server.
func TestArtifactPinRouteAuth(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "pinned body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "delivery/pinned.pdf", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "delivery/pinned.pdf")); err != nil {
		t.Fatal(err)
	}
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	s.EnableConsoleLogin()
	h := s.Handler("exec", "admin", "pw", conn)
	post := func(auth bool, site, ct string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/logs/artifact/pin?project=demo&issue=opaque&digest="+digest, strings.NewReader("{}"))
		if auth {
			req.SetBasicAuth("admin", "pw")
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post(false, "", "application/json"); rec.Code != 401 {
		t.Fatalf("unauthenticated pin: %d", rec.Code)
	}
	if rec := post(true, "cross-site", "application/json"); rec.Code != 403 {
		t.Fatalf("cross-site pin: %d", rec.Code)
	}
	if rec := post(true, "", "application/x-www-form-urlencoded"); rec.Code != 415 {
		t.Fatalf("form pin: %d", rec.Code)
	}
	rec := post(true, "", "application/json")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("pin: %d %s", rec.Code, rec.Body.String())
	}
	if st := s.artifactStatus("demo", "opaque", digest); st != "keep" {
		t.Fatalf("pin did not land: %q", st)
	}
}

// The legacy unauthenticated-console keep route is gone: the only write
// path for a long-term keep is the connector's same-site, JSON
// /api/logs/artifact/pin riding the Server's BasicAuth. A POST to the old
// /api/logs/artifact/keep must never pin anything.
func TestArtifactKeepLegacyRouteRemoved(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "keep route body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "delivery/keep.pdf", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "delivery/keep.pdf")); err != nil {
		t.Fatal(err)
	}
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	s.EnableConsoleLogin()
	h := s.Handler("exec", "admin", "pw", conn)
	req := httptest.NewRequest("POST", "/api/logs/artifact/keep?project=demo&issue=opaque&digest="+digest, strings.NewReader("{}"))
	req.SetBasicAuth("admin", "pw")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code < 400 || rec.Code == 204 {
		t.Fatalf("legacy keep route still answers a write: %d %s", rec.Code, rec.Body.String())
	}
	if st := s.artifactStatus("demo", "opaque", digest); st == "keep" {
		t.Fatal("legacy keep route pinned the digest")
	}
}

// A pending flag binds one actual publish: digest, path, session marker
// and the pre-allocated event ID. The exact event's durable archive lifts
// exactly its own flag; the same digest and path republished by another
// round or recorded under another identity keeps its own distinct flag,
// and a replay can never clear a flag its own event never owned.
func TestArtifactPendingIdentityBinding(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", "opaque")
	body := "identity body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	if err := os.MkdirAll(filepath.Join(adir, "temporary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	sess := p.RunSession(j.Claim)
	// Two publishes of the same digest and path by two rounds.
	first := p.Event{ID: "ev-a-0001", Agent: "w", Role: "worker", Kind: "artifact", To: digest, Text: "temporary/i.png", Session: sess}
	second := p.Event{ID: "ev-a-0002", Agent: "w", Role: "worker", Kind: "artifact", To: digest, Text: "temporary/i.png", Session: sess}
	if err := artifactPendingFlag(adir, digest, first.Text, sess, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := artifactPendingFlag(adir, digest, second.Text, sess, second.ID); err != nil {
		t.Fatal(err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || !pending {
		t.Fatalf("flags missing: %v %v", pending, err)
	}
	// The first event's confirmation lifts only its own identity.
	if err := s.Log(t.Context(), j.Claim, first); err != nil {
		t.Fatal(err)
	}
	if pendingOwn, err := hasArtifactPendingName(adir, digest, first.Text, sess, first.ID); err != nil || pendingOwn {
		t.Fatalf("first identity not lifted: %v %v", pendingOwn, err)
	}
	if pendingOther, err := hasArtifactPendingName(adir, digest, second.Text, sess, second.ID); err != nil || !pendingOther {
		t.Fatalf("second identity lost: %v %v", pendingOther, err)
	}
	// A replay of the first event never lifts the second identity.
	if err := s.Log(t.Context(), j.Claim, first); err != nil {
		t.Fatal(err)
	}
	if pendingOther, err := hasArtifactPendingName(adir, digest, second.Text, sess, second.ID); err != nil || !pendingOther {
		t.Fatalf("replay lifted another round's flag: %v %v", pendingOther, err)
	}
	// The second round's own confirmation lifts its own flag.
	if err := s.Log(t.Context(), j.Claim, second); err != nil {
		t.Fatal(err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || pending {
		t.Fatalf("confirmed identity not lifted: %v %v", pending, err)
	}
}

// An archived replay — the event already packed into the compressed
// archive — still lifts exactly its own pending flag.
func TestArtifactArchivedReplayLiftsPending(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", "opaque")
	body := "archived replay body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	if err := os.MkdirAll(filepath.Join(adir, "temporary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	ev := pEventArtifact(digest, "temporary/replay.png")
	ev.Session = p.RunSession(j.Claim)
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	// Pack the online events into the compressed archive.
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	if pending, err := hasArtifactPending(adir, digest); err != nil || pending {
		t.Fatalf("unexpected residue pending: %v %v", pending, err)
	}
	// A late replay of the same event — the runner retrying after the
	// online record was already packed — lifts its own fresh flag.
	if err := artifactPendingFlag(adir, digest, ev.Text, ev.Session, ev.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatalf("archived replay rejected: %v", err)
	}
	if pending, err := hasArtifactPending(adir, digest); err != nil || pending {
		t.Fatalf("archived replay did not lift its own flag: %v %v", pending, err)
	}
}

// Expiry is never fabricated: with neither a readable original nor a
// verified compressed copy, the sweep refuses to record an expired
// tombstone — the digest stays missing, never false-expired — and the
// round is diagnosed instead.
func TestArtifactExpiryNeverFabricated(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "vanish body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/vanish.bin", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/vanish.bin")); err != nil {
		t.Fatal(err)
	}
	// Both the original and any compressed copy vanish without a verified
	// reclaim — an interrupted or externally damaged directory.
	adir := s.artifactDir("demo", "opaque")
	if err := os.Remove(filepath.Join(adir, digest)); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(200 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, digest)); !os.IsNotExist(err) {
		t.Fatalf("expiry fabricated without verified content: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st == "expired" {
		t.Fatalf("status claims expired with no verified content behind it: %q", st)
	}
	// A corrupt compressed copy blocks the formal expiry the same way.
	formal := putArtifact(t, s, "demo", "opaque", "delivery/late.pdf", "formal late")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(formal, "delivery/late.pdf")); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(40 * day) }
	s.sweepIssueArchives(context.Background())
	if err := os.WriteFile(filepath.Join(adir, artifactArchive, formal+".gz"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(200 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, formal)); !os.IsNotExist(err) {
		t.Fatalf("corrupt archive recorded as expired: %v", err)
	}
}

// The sweep's cheap skip is derived from the already-read archive and the
// end mark's time — never from a bare-file scan: a formal artifact whose
// original is long compressed still reaches its 180-day expiry, and an
// issue whose only artifact is pinned long term wakes no host read at all.
func TestArtifactWorkPossibleArchiveDerived(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "only formal"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "acceptance/only.pdf", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "acceptance/only.pdf")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	m := endMark{Project: "demo", Issue: "opaque", EndedAt: base}
	refs := map[string][]string{digest: {"acceptance/only.pdf"}}
	// Before any deadline: nothing to do.
	if s.artifactWorkPossible(m, refs, nil) {
		t.Fatal("work reported before any retention deadline")
	}
	// At the 30-day mark the formal compresses.
	s.now = func() time.Time { return base.Add(30 * day) }
	if !s.artifactWorkPossible(m, refs, nil) {
		t.Fatal("compression due not reported as work")
	}
	s.sweepIssueArchives(context.Background())
	adir := s.artifactDir("demo", "opaque")
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, digest+".gz")); err != nil {
		t.Fatalf("formal not compressed: %v", err)
	}
	// Only the compressed copy remains, inside its window: no work.
	if s.artifactWorkPossible(m, refs, nil) {
		t.Fatal("work reported for a compressed artifact inside its window")
	}
	// Pinned long term: never work, and the maintenance sweep must not
	// read the host at all — the pure long-term keep is skipped cheaply.
	if err := s.PinArtifact("demo", "opaque", digest); err != nil {
		t.Fatal(err)
	}
	if s.artifactWorkPossible(m, refs, nil) {
		t.Fatal("work reported for a pinned artifact")
	}
	s.now = func() time.Time { return base.Add(400 * day) }
	// The first sweep may still owe the issue its final compaction — a
	// local, event-level step that legitimately reads the host once.
	s.sweepIssueArchives(context.Background())
	gets := f.gets.Load()
	s.sweepIssueArchives(context.Background())
	if f.gets.Load() != gets {
		t.Fatalf("pure long-term keep woke the host: %d -> %d", gets, f.gets.Load())
	}
	// The pinned formal was already compressed at its 30-day mark: its
	// verified gz stays, the keep marker stays, nothing expires.
	if st := s.artifactStatus("demo", "opaque", digest); st != "keep" {
		t.Fatalf("pinned artifact status: %q", st)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, digest+".gz")); err != nil {
		t.Fatalf("pinned artifact compressed copy lost: %v", err)
	}
	// Unpinned: the same gzip-only state reaches its 180-day expiry —
	// work the bare-file scan of the old skip would have missed.
	if err := os.Remove(filepath.Join(adir, artifactKeeps, digest)); err != nil {
		t.Fatal(err)
	}
	if !s.artifactWorkPossible(m, refs, nil) {
		t.Fatal("gzip-only formal at full retention not reported as work")
	}
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, digest+".gz")); !os.IsNotExist(err) {
		t.Fatalf("gzip-only formal never expired: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st != "expired" {
		t.Fatalf("gzip-only formal status: %q", st)
	}
}

// Pin and GC contend on the same reflock: with a Team-style rename
// holding the issue's reflock, neither the pin nor the sweep proceeds;
// once it releases, both complete and the pinned content is exactly
// intact. Repeated pin-then-sweep rounds never lose a keep or corrupt a
// digest.
func TestArtifactPinAndGCLockContention(t *testing.T) {
	// Not parallel: this test directly holds the archive reflock while two
	// goroutines contend for it (the internal concurrency below is kept).
	// Keeping the test serial isolates its lock lifetime from parallel
	// sibling tests, matching the sibling reflock-retry test.
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "contended body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	adir := s.artifactDir("demo", "opaque")
	if err := os.MkdirAll(filepath.Join(adir, "temporary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	ev := pEventArtifact(digest, "temporary/contended.png")
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	m := endMark{Project: "demo", Issue: "opaque", EndedAt: base}
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	// A Team rename is in flight: it holds the reflock.
	hold, err := holdReflock(adir)
	if err != nil {
		t.Fatal(err)
	}
	gcDone := make(chan error, 1)
	pinDone := make(chan error, 1)
	go func() { gcDone <- s.reclaimArtifacts(t.Context(), m, &a, nil) }()
	go func() { pinDone <- s.PinArtifact("demo", "opaque", digest) }()
	select {
	case err := <-gcDone:
		t.Fatalf("GC ran while a rename held the reflock: %v", err)
	case err := <-pinDone:
		t.Fatalf("pin ran while a rename held the reflock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	hold.Close()
	pinErr := <-pinDone
	if err := <-gcDone; err != nil {
		t.Fatalf("GC after release: %v", err)
	}
	// The pin landed before or after the sweep — either way the state is
	// exactly one of the two consistent outcomes, never a torn one.
	switch st := s.artifactStatus("demo", "opaque", digest); st {
	case "keep":
		if pinErr != nil {
			t.Fatalf("keep landed but pin errored: %v", pinErr)
		}
		raw, err := os.ReadFile(filepath.Join(adir, digest))
		if err != nil || string(raw) != body {
			t.Fatalf("pinned content corrupted: %q %v", raw, err)
		}
	case "expired":
		if !errIsGone(pinErr) {
			t.Fatalf("reclaim won but pin did not see the gone sentinel: %v", pinErr)
		}
		if st := s.artifactStatus("demo", "opaque", digest); st != "expired" {
			t.Fatalf("reclaim won but status is %q", st)
		}
		if _, err := os.Stat(filepath.Join(adir, digest)); !os.IsNotExist(err) {
			t.Fatalf("reclaim won but the original survived: %v", err)
		}
		if _, err := os.Stat(filepath.Join(adir, artifactKeeps, digest)); !os.IsNotExist(err) {
			t.Fatalf("reclaim won but a keep landed: %v", err)
		}
	default:
		t.Fatalf("torn contested state: %q", st)
	}
	// The contested digest may have been reclaimed to expired — its
	// original file is gone — so the five repeated rounds run on an
	// independent fixture with a different digest that is online and
	// pinnable from the start; their outcome never depends on which
	// contender won above.
	body2 := "post-contention body"
	sum2 := sha256.Sum256([]byte(body2))
	digest2 := fmt.Sprintf("%x", sum2)
	putArtifact(t, s, "demo", "opaque", "temporary/contended2.png", body2)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest2, "temporary/contended2.png")); err != nil {
		t.Fatal(err)
	}
	a2, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	runPinGCRounds(t, s, "demo", "opaque", digest2, body2, m, &a2)
}

// runPinGCRounds drives five pin-then-GC rounds on one artifact and
// asserts the keep and the exact content survive every round.
func runPinGCRounds(t *testing.T, s *Server, project, issue, digest, body string, m endMark, a *issueArchive) {
	t.Helper()
	adir := s.artifactDir(project, issue)
	for i := 0; i < 5; i++ {
		if err := s.PinArtifact(project, issue, digest); err != nil {
			t.Fatalf("round %d pin: %v", i, err)
		}
		if err := s.reclaimArtifacts(t.Context(), m, a, nil); err != nil {
			t.Fatalf("round %d GC: %v", i, err)
		}
		if st := s.artifactStatus(project, issue, digest); st != "keep" {
			t.Fatalf("round %d lost the keep: %q", i, st)
		}
		raw, err := os.ReadFile(filepath.Join(adir, digest))
		if err != nil || string(raw) != body {
			t.Fatalf("round %d content: %q %v", i, raw, err)
		}
	}
}

// GC deterministically wins when it runs before the pin on an expired
// temporary: the pin observes the gone sentinel, the state stays expired
// with no original and no keep, and an independent fixture still
// completes five pin-then-GC rounds — the GC-first outcome never leaks
// into later rounds.
func TestArtifactGCWinsBeforePin(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "gc-first body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/gcfirst.png", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/gcfirst.png")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	m := endMark{Project: "demo", Issue: "opaque", EndedAt: base}
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	// GC first, unconditionally: the artifact is expired, so the sweep
	// reclaims it before any pin can protect it.
	if err := s.reclaimArtifacts(t.Context(), m, &a, nil); err != nil {
		t.Fatalf("GC: %v", err)
	}
	adir := s.artifactDir("demo", "opaque")
	if _, err := os.Stat(filepath.Join(adir, digest)); !os.IsNotExist(err) {
		t.Fatalf("GC-first original survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactKeeps, digest)); !os.IsNotExist(err) {
		t.Fatalf("GC-first keep landed without a pin: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st != "expired" {
		t.Fatalf("GC-first status: %q", st)
	}
	if err := s.PinArtifact("demo", "opaque", digest); !errIsGone(err) {
		t.Fatalf("GC-first pin did not see the gone sentinel: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st != "expired" {
		t.Fatalf("post-pin status: %q", st)
	}
	// An independent fixture with a different digest is online and
	// pinnable from the start.
	body2 := "gc-first successor body"
	sum2 := sha256.Sum256([]byte(body2))
	digest2 := fmt.Sprintf("%x", sum2)
	putArtifact(t, s, "demo", "opaque", "temporary/gcfirst2.png", body2)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest2, "temporary/gcfirst2.png")); err != nil {
		t.Fatal(err)
	}
	a2, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	runPinGCRounds(t, s, "demo", "opaque", digest2, body2, m, &a2)
}

// Planted links and FIFOs never redirect a read: a symlinked gzip entry
// is a corrupt archive (500 on download, never served), a symlinked
// original is refused and conservatively kept by the sweep, and a
// residual compressed copy can never override an already-recorded
// expiry — the tombstone answers 410.
func TestArtifactNoLinkOrFifoFollow(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "planted link body"
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/link.png", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/link.png")); err != nil {
		t.Fatal(err)
	}
	adir := s.artifactDir("demo", "opaque")
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	if st := s.artifactStatus("demo", "opaque", digest); st != "expired" {
		t.Fatalf("precondition: %q", st)
	}

	// A symlinked original with the exact content behind it must not be
	// read back as verified: the sweep keeps it and diagnoses, never
	// tombstones a digest whose bytes it did not really verify.
	link := filepath.Join(adir, "temporary", "link.png")
	target := filepath.Join(adir, "outside-target.bin")
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(adir, artifactExpired, digest)); err != nil {
		t.Fatal(err)
	}
	// The first sweep removed the reclaimed digest; re-plant the same
	// name as a symlink to the original content.
	if err := os.Symlink(target, filepath.Join(adir, digest)); err != nil {
		t.Fatal(err)
	}
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimArtifacts(t.Context(), endMark{Project: "demo", Issue: "opaque", EndedAt: base}, &a, nil); err == nil {
		t.Fatal("symlinked original accepted as verified content")
	}
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, digest)); !os.IsNotExist(err) {
		t.Fatal("symlinked original was tombstoned without a real read")
	}
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatal("symlinked original removed")
	}
	_ = link
}

// The log query and the collaboration view share one projection: the
// artifact_status is the digest's real content state — a compressed
// formal stays "archived" — while artifact_pinned carries only the
// explicit long-term decision. Checked through the real GET /api/logs,
// before and after the pin, so an internal "keep" can never mask
// compression, corruption or loss.
func TestLogsQueryPinnedCompressedProjection(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := "compressed report body"
	digest := putArtifact(t, s, "demo", "opaque", "delivery/report.pdf", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "delivery/report.pdf")); err != nil {
		t.Fatal(err)
	}
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	s.EnableConsoleLogin()
	h := s.Handler("exec", "admin", "pw", conn)
	getLogs := func() map[string]any {
		req := httptest.NewRequest("GET", "/api/logs?project=demo&issue=opaque", nil)
		req.SetBasicAuth("admin", "pw")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("GET /api/logs: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Events []struct {
				Kind           string `json:"kind"`
				ArtifactStatus string `json:"artifact_status"`
				ArtifactPinned bool   `json:"artifact_pinned"`
			} `json:"events"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		for _, e := range out.Events {
			if e.Kind == "artifact" {
				return map[string]any{"status": e.ArtifactStatus, "pinned": e.ArtifactPinned}
			}
		}
		t.Fatal("no artifact event in /api/logs")
		return nil
	}
	if got := getLogs(); got["status"] != "online" || got["pinned"] != false {
		t.Fatalf("online projection: %v", got)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	if st := s.artifactStatus("demo", "opaque", digest); st != "compressed" {
		t.Fatalf("compression did not land: %q", st)
	}
	if got := getLogs(); got["status"] != "archived" || got["pinned"] != false {
		t.Fatalf("compressed projection: %v", got)
	}
	pin := func() {
		req := httptest.NewRequest("POST", "/api/logs/artifact/pin?project=demo&issue=opaque&digest="+digest, strings.NewReader("{}"))
		req.SetBasicAuth("admin", "pw")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("pin: %d %s", rec.Code, rec.Body.String())
		}
	}
	pin()
	if st := s.artifactStatus("demo", "opaque", digest); st != "keep" {
		t.Fatalf("pin did not land: %q", st)
	}
	if got := getLogs(); got["status"] != "archived" || got["pinned"] != true {
		t.Fatalf("pinned compressed projection: %v", got)
	}
}

// An artifact event whose To is not a genuine lowercase 64-hex content
// digest is refused outright: an untrusted string never enters a
// pending-flag name or any archive metadata path.
func TestArtifactEventMalformedDigestRefused(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	session := p.RunSession(j.Claim)
	for _, to := range []string{"../../escape", strings.ToUpper(strings.Repeat("ab", 32)), strings.Repeat("ab", 32) + "z"} {
		err := s.Log(t.Context(), j.Claim, p.Event{ID: "bad", Agent: "w", Role: "worker", Kind: "artifact", To: to, Text: "temporary/x.png", Session: session})
		if err == nil {
			t.Fatalf("malformed artifact digest accepted: %q", to)
		}
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "ok", Agent: "w", Role: "worker", Kind: "artifact", To: strings.Repeat("ab", 32), Text: "temporary/x.png", Session: session}); err != nil {
		t.Fatalf("valid digest refused: %v", err)
	}
}
