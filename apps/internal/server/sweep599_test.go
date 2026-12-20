package server

// #599 follow-up round: a re-delivered issue opens a new retention
// cycle — the old compacted summary and every original fingerprint stay,
// the new cycle's increments re-earn their own 30-day online window and
// 180-day detailed compressed keep, and each delivery's summary binds
// its own cycle. Expired tombstones are validated, never trusted by
// existence alone; an already expired or copy-less digest never wakes
// the sweep or the host; formal digests recorded only under temporary
// paths keep their formal retention to the very end of the compressed
// copy; and a planted link, a special file or an unreadable protection
// directory conservatively refuses the reclaim and keeps every original.

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// One issue delivered twice: the second confirmed end opens a fresh
// cycle. The old compacted state must not absorb the new cycle's
// details, both summaries must stay queryable with their own cycle
// times, and a replay of an old stripped event still dedupes.
func TestIssueArchiveRedeliveryCycle(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ctx := context.Background()
	j, _ := finishIssue(t, s, f)
	mark, ok := s.readIssueEnd("demo", "opaque")
	if !ok || mark.EndedAt.IsZero() {
		t.Fatalf("no end mark after delivery: %+v", mark)
	}
	base := mark.EndedAt
	logEvent(t, s, j.Claim, "e1", "done", "first result", seed.head)
	logEvent(t, s, j.Claim, "e2", "talk", "first command detail")
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(ctx)
	s.now = func() time.Time { return base.Add(211 * day) }
	s.sweepIssueArchives(ctx)

	sums, err := s.LogsQuery(ctx, p.LogQuery{Project: "demo", Issue: "opaque", Kind: "summary"})
	if err != nil || len(sums) != 1 {
		t.Fatalf("first cycle summary: %d %v", len(sums), err)
	}
	firstID, firstTime := sums[0].ID, sums[0].Time

	// Second confirmed delivery: a new cycle begins.
	end2 := base.Add(220 * day)
	s.markIssueEnd("demo", "opaque", end2)
	logEvent(t, s, j.Claim, "e3", "done", "second result", seed.head)
	logEvent(t, s, j.Claim, "e4", "talk", "second command detail")

	// Inside the new cycle's 30-day window: nothing packs.
	s.now = func() time.Time { return end2.Add(10 * day) }
	s.sweepIssueArchives(ctx)
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 2 {
		t.Fatalf("new cycle details left the online window early: %d", n)
	}

	// New cycle day 31: the increments pack with full detail — the old
	// compacted phase must not strip them.
	s.now = func() time.Time { return end2.Add(31 * day) }
	s.sweepIssueArchives(ctx)
	a, have, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || !have {
		t.Fatalf("archive after new cycle pack: %v", err)
	}
	if a.Phase != "compressed" {
		t.Fatalf("new cycle kept the old compacted phase: %q", a.Phase)
	}
	found := false
	for _, e := range a.Events {
		if e.ID == hash("issue", "opaque", "e4") || strings.Contains(e.Text, "second command detail") {
			found = true
		}
	}
	if !found {
		t.Fatalf("new cycle lost its own command detail: %+v", a.Events)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" {
		t.Fatalf("status after new cycle pack: %+v", st)
	}
	logs, err := s.Logs(ctx, "demo", "opaque")
	if err != nil || !strings.Contains(strings.Join(eventTexts(logs), "/"), "second command detail") {
		t.Fatalf("query lost the new cycle detail: %v", err)
	}

	// New cycle day 211: compaction runs again for the new cycle only.
	// Both summaries stay, each bound to its own delivery.
	s.now = func() time.Time { return end2.Add(211 * day) }
	s.sweepIssueArchives(ctx)
	sums, err = s.LogsQuery(ctx, p.LogQuery{Project: "demo", Issue: "opaque", Kind: "summary"})
	if err != nil || len(sums) != 2 {
		t.Fatalf("two delivery summaries: %d %v", len(sums), err)
	}
	t1, err := time.Parse(time.RFC3339Nano, firstTime)
	if err != nil {
		t.Fatal(err)
	}
	if !t1.Equal(base.UTC()) {
		t.Fatalf("first summary time %s is not its own cycle end %s", firstTime, base.UTC())
	}
	seenNew := false
	for _, sum := range sums {
		st, perr := time.Parse(time.RFC3339Nano, sum.Time)
		if perr != nil {
			t.Fatal(perr)
		}
		if st.Equal(end2.UTC()) {
			seenNew = true
			if sum.ID == firstID {
				t.Fatalf("second delivery reused the first summary ID: %s", firstID)
			}
		}
	}
	if !seenNew {
		t.Fatalf("no summary bound to the second cycle end %s: %+v", end2.UTC(), sums)
	}
	// A replay of the old stripped talk and of the first result dedupes;
	// neither resurrects online.
	logEvent(t, s, j.Claim, "e1", "done", "first result", seed.head)
	logEvent(t, s, j.Claim, "e2", "talk", "first command detail")
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("old replay landed online after compaction: %d", n)
	}
	_ = f
	_ = j
	_ = firstID
}

// An expired tombstone is validated, never trusted by existence: a
// valid record answers 410, a corrupt or foreign marker answers a
// distinct failure and is never served as expired.
func TestArtifactExpiredTombstoneValidation(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ctx := context.Background()
	j, _ := finishIssue(t, s, f)
	body := "temp body"
	digest := putArtifact(t, s, "demo", "opaque", "temporary/shot.png", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/shot.png")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(ctx)
	adir := s.artifactDir("demo", "opaque")
	if st := s.artifactStatus("demo", "opaque", digest); st != "expired" {
		t.Fatalf("expired status: %q", st)
	}
	rec := httptest.NewRecorder()
	s.serveArtifact(rec, httptest.NewRequest("GET", "/a", nil), "demo", "opaque", digest)
	if rec.Code != 410 {
		t.Fatalf("valid tombstone: %d", rec.Code)
	}

	// Corrupt the marker: never expired, never silently 404 or 410.
	if err := os.WriteFile(filepath.Join(adir, artifactExpired, digest), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st == "expired" {
		t.Fatal("corrupt marker served as expired")
	}
	rec = httptest.NewRecorder()
	s.serveArtifact(rec, httptest.NewRequest("GET", "/a", nil), "demo", "opaque", digest)
	if rec.Code == 410 || rec.Code == 404 {
		t.Fatalf("corrupt marker answered %d, want a distinct diagnostic", rec.Code)
	}

	// A marker naming another digest is just as invalid.
	if err := os.WriteFile(filepath.Join(adir, artifactExpired, digest), []byte(`{"digest":"`+strings.Repeat("a", 64)+`","at":"2024-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st == "expired" {
		t.Fatal("foreign marker served as expired")
	}
	rec = httptest.NewRecorder()
	s.serveArtifact(rec, httptest.NewRequest("GET", "/a", nil), "demo", "opaque", digest)
	if rec.Code == 410 {
		t.Fatalf("foreign marker answered 410")
	}

	// A marker without a time is invalid too.
	if err := os.WriteFile(filepath.Join(adir, artifactExpired, digest), []byte(`{"digest":"`+digest+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := s.artifactStatus("demo", "opaque", digest); st == "expired" {
		t.Fatal("timeless marker served as expired")
	}
	_ = f
}

// An already expired digest and a compressed formal inside its window
// never wake the sweep; a formal digest recorded only under a temporary
// path keeps its formal retention — its compressed copy really expires
// at 180 days instead of surviving forever under the temporary category.
func TestArtifactWorkPossibleSkipsExpiredAndElevatesFormal(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ctx := context.Background()
	j, _ := finishIssue(t, s, f)
	temp := putArtifact(t, s, "demo", "opaque", "temporary/old.png", "old shot")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(temp, "temporary/old.png")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(ctx)
	adir := s.artifactDir("demo", "opaque")
	if st := s.artifactStatus("demo", "opaque", temp); st != "expired" {
		t.Fatalf("temp not expired: %q", st)
	}
	m := endMark{Project: "demo", Issue: "opaque", EndedAt: base}
	refs := map[string][]string{temp: {"temporary/old.png"}}
	for i := 0; i < 3; i++ {
		if s.artifactWorkPossible(m, refs, nil) {
			t.Fatalf("expired digest woke the sweep, round %d", i)
		}
	}

	// A review-confirmed object digest recorded only under a temporary
	// path is formal for its whole life, category included.
	formal := putArtifact(t, s, "demo", "opaque", "temporary/proof.png", "review proof")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(formal, "temporary/proof.png")); err != nil {
		t.Fatal(err)
	}
	d := decision{Rounds: []p.Review{{Round: 1, Decision: "approve", ObjectDigest: formal}}}
	dPtr := &d
	refs[formal] = []string{"temporary/proof.png"}
	mref := map[string][]string{formal: {"temporary/proof.png"}}
	s.now = func() time.Time { return base.Add(40 * day) }
	if !s.artifactWorkPossible(m, mref, dPtr) {
		t.Fatal("formal-extra compress due not reported as work")
	}
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimArtifacts(ctx, m, &a, &d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, formal+".gz")); err != nil {
		t.Fatalf("formal-extra not compressed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, formal)); !os.IsNotExist(err) {
		t.Fatalf("formal-extra original kept after compression: %v", err)
	}
	s.now = func() time.Time { return base.Add(100 * day) }
	if s.artifactWorkPossible(m, mref, dPtr) {
		t.Fatal("compressed formal-extra inside its window woke the sweep")
	}
	s.now = func() time.Time { return base.Add(181 * day) }
	if !s.artifactWorkPossible(m, mref, dPtr) {
		t.Fatal("formal-extra at full retention not reported as work")
	}
	if err := s.reclaimArtifacts(ctx, m, &a, &d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactArchive, formal+".gz")); !os.IsNotExist(err) {
		t.Fatalf("formal-extra compressed copy never expired: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", formal); st != "expired" {
		t.Fatalf("formal-extra status: %q", st)
	}
	// A delivery evidence naming an exact digest promotes it the same way.
	ev := strings.Repeat("c", 64)
	d2 := decision{Delivery: &delivery{Evidence: "verified " + ev + " ok"}}
	extra := confirmedFormalDigests(&d2)
	if !extra[ev] {
		t.Fatal("delivery evidence digest not promoted to formal")
	}
	_ = f
	_ = j
}

// A planted link or a special file on the reflock, a pending directory
// that is not a real directory and an unreadable pending directory all
// conservatively refuse the reclaim and keep every original; an
// unreadable keeps marker counts as kept, never as unmarked.
func TestArtifactReflockAndParentLinkRefused(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ctx := context.Background()
	j, _ := finishIssue(t, s, f)
	body := "protect me"
	digest := putArtifact(t, s, "demo", "opaque", "temporary/keep.png", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/keep.png")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	m := endMark{Project: "demo", Issue: "opaque", EndedAt: base}
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	adir := s.artifactDir("demo", "opaque")
	s.now = func() time.Time { return base.Add(31 * day) }
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// The reflock is a symlink: refuse, keep the original.
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(adir, artifactReflock)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(adir, artifactReflock)); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimArtifacts(ctx, m, &a, nil); err == nil {
		t.Fatal("symlinked reflock did not refuse the reclaim")
	}
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatalf("original lost behind a symlinked reflock: %v", err)
	}
	if err := os.Remove(filepath.Join(adir, artifactReflock)); err != nil {
		t.Fatal(err)
	}

	// The pending directory is a symlink to an empty directory: the
	// pending check must refuse, never read through the link and never
	// treat the digest as unprotected.
	pend := filepath.Join(t.TempDir(), "empty-pending")
	if err := os.MkdirAll(pend, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pend, filepath.Join(adir, artifactPending)); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(31 * day) }
	if err := s.reclaimArtifacts(ctx, m, &a, nil); err == nil {
		t.Fatal("symlinked pending directory did not refuse the reclaim")
	}
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatalf("original lost behind a symlinked pending directory: %v", err)
	}
	if err := os.Remove(filepath.Join(adir, artifactPending)); err != nil {
		t.Fatal(err)
	}

	// An unreadable pending directory is protection failure, never
	// "unmarked": the original stays.
	if err := os.MkdirAll(filepath.Join(adir, artifactPending), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(adir, artifactPending), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimArtifacts(ctx, m, &a, nil); err == nil {
		t.Fatal("unreadable pending directory did not refuse the reclaim")
	}
	if err := os.Chmod(filepath.Join(adir, artifactPending), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatalf("original lost behind an unreadable pending directory: %v", err)
	}

	// A keeps directory that is a symlink counts conservatively as kept.
	if err := os.Symlink(pend, filepath.Join(adir, artifactKeeps)); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimArtifacts(ctx, m, &a, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatalf("digest reclaimed behind a symlinked keeps directory: %v", err)
	}
	if err := os.Remove(filepath.Join(adir, artifactKeeps)); err != nil {
		t.Fatal(err)
	}
	_ = f
	_ = j
}
