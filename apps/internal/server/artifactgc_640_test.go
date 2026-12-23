package server

// #640 artifact retention acceptance tests: formal references keep shared
// digests permanently readable past 180/210 days, candidate formal paths
// still expire at 180, preview and execution records share one planner,
// failure diagnostics preserve originals, and restart reconciliation
// accounts actual released bytes without double counting.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func ret640Base(t *testing.T, s *Server) time.Time {
	t.Helper()
	m, ok := s.readIssueEnd("demo", "opaque")
	if !ok || m.EndedAt.IsZero() {
		t.Fatalf("no confirmed end mark: %+v ok=%v", m, ok)
	}
	return m.EndedAt
}

func ret640SaveDecision(t *testing.T, s *Server, mutate func(*decision)) {
	t.Helper()
	pr := s.projects["demo"]
	d, err := readDecision(context.Background(), pr, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	mutate(&d)
	if err := d.save(context.Background(), pr, "opaque"); err != nil {
		t.Fatal(err)
	}
}

func ret640Entry(t *testing.T, batch p.CleanupBatch, digest string) p.CleanupEntry {
	t.Helper()
	for _, e := range batch.Entries {
		if e.Target == digest {
			return e
		}
	}
	t.Fatalf("preview has no entry for %s: %+v", digest, batch.Entries)
	return p.CleanupEntry{}
}

func ret640Download(s *Server, digest string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/logs/artifact?project=demo&issue=opaque&digest="+digest, nil)
	s.downloadArtifact(rec, req)
	return rec
}

func ret640RunsTotal(runs []p.CleanupBatch) int64 {
	var total int64
	for _, r := range runs {
		total += r.ReleasedBytes
	}
	return total
}

// Formal review, delivery evidence (digest or recorded path), human
// decision, incident and user originals stay readable past 180/210 days;
// a candidate formal path with no adoption reference is still reclaimed at
// 180 days, and a digest shared by temporary and permanent references is
// never deleted.
func TestArtifact640PermanentReferencesBoundaries(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	adir := s.artifactDir("demo", "opaque")

	longBody := strings.Repeat("formal-evidence-", 80)
	reviewDigest := putArtifact(t, s, "demo", "opaque", "temporary/reviewed.png", longBody)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(reviewDigest, "temporary/reviewed.png")); err != nil {
		t.Fatal(err)
	}
	evidenceDigest := putArtifact(t, s, "demo", "opaque", "acceptance/evidence.pdf", longBody+"-evidence")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(evidenceDigest, "acceptance/evidence.pdf")); err != nil {
		t.Fatal(err)
	}
	pathDigest := putArtifact(t, s, "demo", "opaque", "delivery/bundle.zip", strings.Repeat("bundle-", 100))
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(pathDigest, "delivery/bundle.zip")); err != nil {
		t.Fatal(err)
	}
	humanDigest := putArtifact(t, s, "demo", "opaque", "screenshots/human.png", strings.Repeat("human-", 80))
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(humanDigest, "screenshots/human.png")); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "human-640", Agent: "operator", Role: "human", Kind: "reply", Text: "keep " + humanDigest}); err != nil {
		t.Fatal(err)
	}
	incidentDigest := putArtifact(t, s, "demo", "opaque", "tests/incident.log", strings.Repeat("incident-", 80))
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(incidentDigest, "tests/incident.log")); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "incident-640", Agent: "system", Role: "system", Kind: "failure", Text: "failed while reading tests/incident.log"}); err != nil {
		t.Fatal(err)
	}
	candidateDigest := putArtifact(t, s, "demo", "opaque", "delivery/candidate.pdf", strings.Repeat("candidate-", 90))
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(candidateDigest, "delivery/candidate.pdf")); err != nil {
		t.Fatal(err)
	}
	unmanagedDigest := putArtifact(t, s, "demo", "opaque", "legacy-dump.bin", strings.Repeat("legacy-", 60))
	// A shared digest: one temporary reference and one original event.
	originalData := strings.Repeat("original-body-", 70)
	originalDigest, _ := stageOriginal(t, adir, originalData)
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "orig-640", Agent: "dev", Role: "worker", Kind: p.OriginalKind, To: originalDigest, Text: p.OriginalRel(originalDigest)}); err != nil {
		t.Fatal(err)
	}
	sharedDigest := putArtifact(t, s, "demo", "opaque", "temporary/shared-original.bin", originalData)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(sharedDigest, "temporary/shared-original.bin")); err != nil {
		t.Fatal(err)
	}

	if err := s.Log(t.Context(), j.Claim, pEventArtifact(unmanagedDigest, "legacy-dump.bin")); err != nil {
		t.Fatal(err)
	}
	ret640SaveDecision(t, s, func(d *decision) {
		d.Rounds = append(d.Rounds, p.Review{
			Round: 1, Decision: "approve", Message: "object reviewed",
			Head: "head", Base: "base", Digest: "digest",
			Object: "reviewed.png", ObjectDigest: reviewDigest,
		})
		d.Delivery.Evidence = d.Delivery.Evidence + " digest=" + evidenceDigest + " path=delivery/bundle.zip"
	})

	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	// The unreferenced candidate formal is compressed at 30 days; every
	// permanent reference stays online while the temporary path expires.
	if st := s.artifactStatus("demo", "opaque", candidateDigest); st != "compressed" {
		t.Fatalf("candidate formal status at 31d: %q", st)
	}
	if st := s.artifactStatus("demo", "opaque", sharedDigest); st != "online" {
		t.Fatalf("shared temporary+original digest status at 31d: %q", st)
	}

	for _, tc := range []struct {
		name, digest, body, wantStatus string
	}{
		{"formal review", reviewDigest, longBody, "online"},
		{"delivery evidence digest", evidenceDigest, longBody + "-evidence", "online"},
		{"delivery evidence path", pathDigest, strings.Repeat("bundle-", 100), "online"},
		{"human decision", humanDigest, strings.Repeat("human-", 80), "online"},
		{"incident", incidentDigest, strings.Repeat("incident-", 80), "online"},
		{"shared temporary+original", sharedDigest, originalData, "online"},
		{"explicit pin", candidateDigest, strings.Repeat("candidate-", 90), "compressed"},
	} {
		if tc.name == "explicit pin" {
			continue
		}
		if st := s.artifactStatus("demo", "opaque", tc.digest); st != tc.wantStatus {
			t.Fatalf("%s status at 31d: %q", tc.name, st)
		}
	}
	if _, err := os.Stat(filepath.Join(adir, unmanagedDigest)); err != nil {
		t.Fatalf("unmanaged legacy digest touched: %v", err)
	}

	s.now = func() time.Time { return base.Add(180 * day) }
	s.sweepIssueArchives(context.Background())
	if st := s.artifactStatus("demo", "opaque", candidateDigest); st != "expired" {
		t.Fatalf("unreferenced candidate formal did not expire at 180d: %q", st)
	}
	for _, tc := range []struct {
		name, digest, body string
	}{
		{"formal review", reviewDigest, longBody},
		{"delivery evidence digest", evidenceDigest, longBody + "-evidence"},
		{"delivery evidence path", pathDigest, strings.Repeat("bundle-", 100)},
		{"human decision", humanDigest, strings.Repeat("human-", 80)},
		{"incident", incidentDigest, strings.Repeat("incident-", 80)},
		{"shared temporary+original", sharedDigest, originalData},
	} {
		rec := ret640Download(s, tc.digest)
		if rec.Code != 200 || rec.Body.String() != tc.body {
			t.Fatalf("%s download at 180d: %d %q", tc.name, rec.Code, rec.Body.String())
		}
	}
	// The streamed original is readable byte-exact past 210 days too, and
	// the artifact copy sharing its digest was never deleted.
	rec := ret640Download(s, originalDigest)
	if rec.Code != 200 || rec.Body.String() != originalData {
		t.Fatalf("original download at 180d: %d %q", rec.Code, rec.Body.String())
	}

	s.now = func() time.Time { return base.Add(400 * day) }
	s.sweepIssueArchives(context.Background())
	for _, tc := range []struct {
		name, digest, body string
	}{
		{"formal review", reviewDigest, longBody},
		{"delivery evidence digest", evidenceDigest, longBody + "-evidence"},
		{"delivery evidence path", pathDigest, strings.Repeat("bundle-", 100)},
		{"human decision", humanDigest, strings.Repeat("human-", 80)},
		{"incident", incidentDigest, strings.Repeat("incident-", 80)},
		{"shared temporary+original artifact", sharedDigest, originalData},
		{"streamed original", originalDigest, originalData},
	} {
		rec := ret640Download(s, tc.digest)
		if rec.Code != 200 || rec.Body.String() != tc.body {
			t.Fatalf("%s lost at 400d: %d %q", tc.name, rec.Code, rec.Body.String())
		}
	}
	if _, err := os.Stat(filepath.Join(adir, unmanagedDigest)); err != nil {
		t.Fatalf("legacy digest lost past 400 days: %v", err)
	}
	if st := s.artifactStatus("demo", "opaque", candidateDigest); st != "expired" {
		t.Fatalf("candidate formal status at 400d: %q", st)
	}
}

// The preview lists every retained reason, reliable earliest reclaim time
// and current content bytes from the same planner; execution records
// actual released bytes, a repeated cleanup releases zero, and totals are
// not double counted across phases.
func TestArtifact640PreviewExecuteAndNoDoubleCount(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	base := ret640Base(t, s)

	tempBody := strings.Repeat("temp-body-", 120)
	tempDigest := putArtifact(t, s, "demo", "opaque", "temporary/old.png", tempBody)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(tempDigest, "temporary/old.png")); err != nil {
		t.Fatal(err)
	}
	formalBody := strings.Repeat("formal-body-", 120)
	formalDigest := putArtifact(t, s, "demo", "opaque", "delivery/candidate.bin", formalBody)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(formalDigest, "delivery/candidate.bin")); err != nil {
		t.Fatal(err)
	}
	pinnedDigest := putArtifact(t, s, "demo", "opaque", "temporary/pinned.png", "pinned-body")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(pinnedDigest, "temporary/pinned.png")); err != nil {
		t.Fatal(err)
	}
	if err := s.PinArtifact("demo", "opaque", pinnedDigest); err != nil {
		t.Fatal(err)
	}
	pendingDigest := putArtifact(t, s, "demo", "opaque", "tests/pending.log", "pending-body")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(pendingDigest, "tests/pending.log")); err != nil {
		t.Fatal(err)
	}
	if err := artifactPendingFlag(s.artifactDir("demo", "opaque"), pendingDigest, "tests/pending.log", p.RunSession(j.Claim), "ev-pending-640"); err != nil {
		t.Fatal(err)
	}
	unmanagedDigest := putArtifact(t, s, "demo", "opaque", "legacy.txt", "legacy-body")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(unmanagedDigest, "legacy.txt")); err != nil {
		t.Fatal(err)
	}

	s.now = func() time.Time { return base.Add(31 * day) }
	// Preview is read-only: it creates no records and changes nothing.
	preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.ArtifactRetentionRuns("demo", "opaque")) != 0 {
		t.Fatal("preview wrote an execution record")
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), tempDigest)); err != nil {
		t.Fatalf("preview removed the temporary original: %v", err)
	}
	eTemp := ret640Entry(t, preview, tempDigest)
	if eTemp.Reason != "temporary_expired" || !eTemp.Reclaimable || eTemp.Action != "reclaim" {
		t.Fatalf("temp preview entry: %+v", eTemp)
	}
	if eTemp.EligibleAt == nil || !eTemp.EligibleAt.Equal(base.Add(30*day)) {
		t.Fatalf("temp eligible_at: %v", eTemp.EligibleAt)
	}
	if eTemp.EstimatedBytes != int64(len(tempBody)) {
		t.Fatalf("temp estimated bytes: %d want %d", eTemp.EstimatedBytes, len(tempBody))
	}
	eFormal := ret640Entry(t, preview, formalDigest)
	if eFormal.Reason != "candidate_formal_retention" || eFormal.Reclaimable || eFormal.Action != "compress" {
		t.Fatalf("candidate formal preview entry: %+v", eFormal)
	}
	if eFormal.EligibleAt == nil || !eFormal.EligibleAt.Equal(base.Add(180*day)) {
		t.Fatalf("candidate formal eligible_at: %v", eFormal.EligibleAt)
	}
	if eFormal.EstimatedBytes != int64(len(formalBody)) {
		t.Fatalf("candidate formal estimated bytes: %d want %d", eFormal.EstimatedBytes, len(formalBody))
	}
	if e := ret640Entry(t, preview, pinnedDigest); e.Reason != "pinned" || e.EligibleAt != nil || e.Reclaimable {
		t.Fatalf("pinned preview entry: %+v", e)
	}
	if e := ret640Entry(t, preview, pendingDigest); e.Reason != "unconfirmed_pending" || e.EligibleAt != nil || e.Reclaimable {
		t.Fatalf("pending preview entry: %+v", e)
	}
	if e := ret640Entry(t, preview, unmanagedDigest); e.Reason != "unmanaged_legacy" || e.EligibleAt != nil || e.Reclaimable {
		t.Fatalf("unmanaged preview entry: %+v", e)
	}
	if preview.EstimatedBytes != int64(len(tempBody)+len(formalBody)) {
		t.Fatalf("preview batch estimated bytes: %d", preview.EstimatedBytes)
	}
	batches := s.ArtifactRetentionBatches(context.Background())
	foundBatch := false
	for _, b := range batches {
		if b.Project == "demo" && b.Issue == "opaque" {
			foundBatch = true
			if e := ret640Entry(t, b, tempDigest); e.Reason != "temporary_expired" || e.EstimatedBytes != int64(len(tempBody)) {
				t.Fatalf("global batch entry: %+v", e)
			}
		}
	}
	if !foundBatch {
		t.Fatal("ArtifactRetentionBatches missed the ended issue")
	}

	// One sweep executes the same batch: temp reclaimed and formal compressed.
	s.sweepIssueArchives(context.Background())
	runs := s.ArtifactRetentionRuns("demo", "opaque")
	if len(runs) == 0 {
		t.Fatal("no execution record written")
	}
	run := runs[len(runs)-1]
	if run.State != "completed" || run.Owner != "demo#opaque" {
		t.Fatalf("execution record: %+v", run)
	}
	if e := ret640Entry(t, run, tempDigest); e.ReleasedBytes != int64(len(tempBody)) {
		t.Fatalf("temp released bytes: %+v, want %d", e, len(tempBody))
	}
	if ret640Entry(t, run, pendingDigest).ReleasedBytes != 0 || ret640Entry(t, run, pinnedDigest).ReleasedBytes != 0 {
		t.Fatalf("protected artifact reported released bytes: %+v", run)
	}
	gzInfo, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), artifactArchive, formalDigest+".gz"))
	if err != nil {
		t.Fatalf("candidate formal compressed copy missing: %v", err)
	}
	if e := ret640Entry(t, run, formalDigest); e.EstimatedBytes != int64(len(formalBody)) || e.ReleasedBytes != int64(len(formalBody))-gzInfo.Size() {
		t.Fatalf("compression accounting: %+v gz=%d", e, gzInfo.Size())
	}
	totalAfterFirst := ret640RunsTotal(runs)

	// Repeating the execution now releases nothing and adds no bytes.
	again, err := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque")
	if err != nil {
		t.Fatalf("repeat execution: %v", err)
	}
	if again.ReleasedBytes != 0 {
		t.Fatalf("repeat execution released %d bytes", again.ReleasedBytes)
	}
	if got := ret640RunsTotal(s.ArtifactRetentionRuns("demo", "opaque")); got != totalAfterFirst {
		t.Fatalf("repeat execution changed total: %d -> %d", totalAfterFirst, got)
	}

	// At 180 days the candidate formal expires; its compressed bytes are
	// released once, and the repeated round after expiry stays at zero.
	s.now = func() time.Time { return base.Add(180 * day) }
	s.sweepIssueArchives(context.Background())
	runs = s.ArtifactRetentionRuns("demo", "opaque")
	var formalTotal int64
	for _, r := range runs {
		for _, e := range r.Entries {
			if e.Target == formalDigest {
				formalTotal += e.ReleasedBytes
			}
		}
	}
	if formalTotal != int64(len(formalBody)) {
		t.Fatalf("candidate formal released across phases = %d want %d", formalTotal, len(formalBody))
	}
	afterExpiry := ret640RunsTotal(runs)
	if st := s.artifactStatus("demo", "opaque", formalDigest); st != "expired" {
		t.Fatalf("candidate formal not expired at 180d: %q", st)
	}
	previewExpired, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if e := ret640Entry(t, previewExpired, formalDigest); e.Reason != "already_expired" || e.Reclaimable || e.EligibleAt != nil {
		t.Fatalf("expired preview entry: %+v", e)
	}
	if _, err := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque"); err != nil {
		t.Fatalf("post-expiry execution: %v", err)
	}
	if got := ret640RunsTotal(s.ArtifactRetentionRuns("demo", "opaque")); got != afterExpiry {
		t.Fatalf("post-expiry repeat changed total: %d -> %d", afterExpiry, got)
	}
}

// A verification failure keeps the recoverable original in place, records
// a readable failure and zero released bytes; fixing the content lets the
// next execution reclaim it once. A fresh Server reconciles an interrupted
// batch from observed disk state without double counting.
func TestArtifact640FailureAndRestartReconcile(t *testing.T) {
	t.Parallel()
	s, f, project, root := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := strings.Repeat("verify-me-", 100)
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/verify.log", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/verify.log")); err != nil {
		t.Fatal(err)
	}
	adir := s.artifactDir("demo", "opaque")
	// Tamper the stored content so verification fails when due.
	tampered := []byte("tampered-content-not-matching-digest")
	if err := os.WriteFile(filepath.Join(adir, digest), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
		t.Fatalf("failed verification removed the recoverable original: %v", err)
	}
	if _, err := os.Stat(filepath.Join(adir, artifactExpired, digest)); !os.IsNotExist(err) {
		t.Fatal("failed verification fabricated an expired tombstone")
	}
	runs := s.ArtifactRetentionRuns("demo", "opaque")
	if len(runs) == 0 {
		t.Fatal("failed execution wrote no record")
	}
	failed := runs[len(runs)-1]
	if failed.State != "failed" || failed.Failure == "" {
		t.Fatalf("failed execution record: %+v", failed)
	}
	e := ret640Entry(t, failed, digest)
	if e.Failure == "" || e.ReleasedBytes != 0 {
		t.Fatalf("failed entry: %+v", e)
	}
	// Repair the bytes: the next explicit execution succeeds once.
	if err := os.WriteFile(filepath.Join(adir, digest), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	okRun, err := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque")
	if err != nil {
		t.Fatalf("repair execution: %v", err)
	}
	if okRun.State != "completed" || ret640Entry(t, okRun, digest).ReleasedBytes != int64(len(body)) {
		t.Fatalf("repaired execution record: %+v", okRun)
	}
	if _, err := os.Stat(filepath.Join(adir, digest)); !os.IsNotExist(err) {
		t.Fatal("repaired execution did not reclaim the file")
	}
	beforeRestart := ret640RunsTotal(s.ArtifactRetentionRuns("demo", "opaque"))

	// Simulate an interrupted execution of a second digest: the batch was
	// persisted as started and the action landed, but accounting never
	// reached the record before the crash.
	body2 := strings.Repeat("interrupted-", 90)
	sum2 := sha256.Sum256([]byte(body2))
	digest2 := fmt.Sprintf("%x", sum2)
	putArtifact(t, s, "demo", "opaque", "screenshots/interrupted.png", body2)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest2, "screenshots/interrupted.png")); err != nil {
		t.Fatal(err)
	}
	startedBatch := p.CleanupBatch{
		Batch: "interrupted-batch-640", Scope: artifactCleanupScope, Owner: "demo#opaque",
		Project: "demo", Issue: "opaque", At: s.now().UTC(), State: "started",
		Entries: []p.CleanupEntry{{
			Scope: artifactCleanupScope, Owner: "demo#opaque", Target: digest2, Kind: "artifact",
			Path: "screenshots/interrupted.png", Reason: "temporary_expired", Action: "reclaim",
			Reclaimable: true, EstimatedBytes: int64(len(body2)),
		}},
		EstimatedBytes: int64(len(body2)),
	}
	if err := s.saveCleanupRun(startedBatch); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimOne(adir, filepath.Join(adir, digest2), digest2, "screenshots"); err != nil {
		t.Fatal(err)
	}

	// A restarted Server reconciles the interrupted batch from the real
	// disk state before serving.
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	runs = s2.ArtifactRetentionRuns("demo", "opaque")
	var reconciled *p.CleanupBatch
	for i := range runs {
		if runs[i].Batch == startedBatch.Batch {
			reconciled = &runs[i]
		}
	}
	if reconciled == nil {
		t.Fatal("interrupted batch disappeared after restart")
	}
	if !reconciled.Reconciled || reconciled.State != "reconciled" {
		t.Fatalf("interrupted batch not reconciled: %+v", reconciled)
	}
	if got := ret640Entry(t, *reconciled, digest2).ReleasedBytes; got != int64(len(body2)) {
		t.Fatalf("reconciled released bytes %d want %d", got, len(body2))
	}
	totalAfterRestart := ret640RunsTotal(runs)
	if totalAfterRestart != beforeRestart+int64(len(body2)) {
		t.Fatalf("restart accounting: got %d want %d", totalAfterRestart, beforeRestart+int64(len(body2)))
	}
	// A second reconciliation scan is idempotent.
	if err := s2.reconcileArtifactCleanup(); err != nil {
		t.Fatal(err)
	}
	if got := ret640RunsTotal(s2.ArtifactRetentionRuns("demo", "opaque")); got != totalAfterRestart {
		t.Fatalf("second reconcile double counted: %d -> %d", totalAfterRestart, got)
	}
}

// Reopened, active and timeless records are never reclaimed; a formal
// reference arriving after a preview stops execution; corrupt archives
// and damage give readable diagnostics and keep originals.
func TestArtifact640ProtectionStates(t *testing.T) {
	t.Parallel()
	t.Run("external reopen preserves artifacts", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		digest := putArtifact(t, s, "demo", "opaque", "temporary/reopen.png", "reopen body")
		if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/reopen.png")); err != nil {
			t.Fatal(err)
		}
		base := ret640Base(t, s)
		s.now = func() time.Time { return base.Add(31 * day) }
		f.issues[0].Closed = false // reopened on the host after closure
		s.sweepIssueArchives(context.Background())
		if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); err != nil {
			t.Fatalf("reopened issue's artifact was reclaimed: %v", err)
		}
		preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		e := ret640Entry(t, preview, digest)
		if e.Reclaimable || e.EligibleAt != nil || e.Reason == "temporary_expired" {
			t.Fatalf("reopened preview still reclaimable: %+v", e)
		}
	})

	t.Run("active issue preview is retained", func(t *testing.T) {
		s, _, _, _ := setup(t, false)
		j, err := s.Claim(context.Background())
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %v %+v", err, j)
		}
		body := "active body"
		sum := sha256.Sum256([]byte(body))
		digest := fmt.Sprintf("%x", sum)
		putArtifact(t, s, "demo", "opaque", "temporary/active.png", body)
		if err := s.Log(context.Background(), j.Claim, pEventArtifact(digest, "temporary/active.png")); err != nil {
			t.Fatal(err)
		}
		preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		e := ret640Entry(t, preview, digest)
		if e.Reclaimable || e.EligibleAt != nil || (e.Reason != "issue_active" && e.Reason != "issue_not_terminal") {
			t.Fatalf("active preview entry: %+v", e)
		}
		found := false
		for _, b := range s.ArtifactRetentionBatches(context.Background()) {
			if b.Project == "demo" && b.Issue == "opaque" {
				found = true
				if got := ret640Entry(t, b, digest); got.Reclaimable || got.EligibleAt != nil {
					t.Fatalf("active global batch entry reclaimable: %+v", got)
				}
			}
		}
		if !found {
			t.Fatal("ArtifactRetentionBatches missed the active issue's artifacts")
		}
	})

	t.Run("legacy timeless mark stays protected", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		digest := putArtifact(t, s, "demo", "opaque", "temporary/timeless.png", "timeless body")
		if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/timeless.png")); err != nil {
			t.Fatal(err)
		}
		m, _ := s.readIssueEnd("demo", "opaque")
		m.EndedAt = time.Time{}
		if err := s.atomicWrite(s.endmarkPath("demo", "opaque"), m); err != nil {
			t.Fatal(err)
		}
		base := s.now()
		s.now = func() time.Time { return base.Add(400 * day) }
		preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		e := ret640Entry(t, preview, digest)
		if e.Reason != "end_time_unknown" || e.Reclaimable || e.EligibleAt != nil {
			t.Fatalf("timeless preview entry: %+v", e)
		}
		s.sweepIssueArchives(context.Background())
		if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); err != nil {
			t.Fatalf("timeless mark reclaimed artifact: %v", err)
		}
	})

	t.Run("formal reference after preview stops execution", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		digest := putArtifact(t, s, "demo", "opaque", "temporary/late-ref.png", "late reference body")
		if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/late-ref.png")); err != nil {
			t.Fatal(err)
		}
		base := ret640Base(t, s)
		s.now = func() time.Time { return base.Add(31 * day) }
		preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		if !ret640Entry(t, preview, digest).Reclaimable {
			t.Fatalf("precondition preview not reclaimable: %+v", preview)
		}
		ret640SaveDecision(t, s, func(d *decision) {
			d.Rounds = append(d.Rounds, p.Review{Round: 1, Decision: "approve", Message: "late", Object: "x", ObjectDigest: digest})
		})
		run, err := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatalf("execute after formal reference: %v", err)
		}
		if run.ReleasedBytes != 0 || ret640Entry(t, run, digest).Reason != "formal_review" {
			t.Fatalf("late formal reference not honored: %+v", run)
		}
		if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); err != nil {
			t.Fatalf("late formal reference artifact lost: %v", err)
		}
	})

	t.Run("invalid pending directory blocks with diagnostic", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		digest := putArtifact(t, s, "demo", "opaque", "temporary/pending.png", "pending damage body")
		if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/pending.png")); err != nil {
			t.Fatal(err)
		}
		adir := s.artifactDir("demo", "opaque")
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(adir, artifactPending)); err != nil {
			t.Fatal(err)
		}
		base := ret640Base(t, s)
		s.now = func() time.Time { return base.Add(31 * day) }
		preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		e := ret640Entry(t, preview, digest)
		if e.Reason != "protection_unreadable" || e.Failure == "" || e.Reclaimable {
			t.Fatalf("damaged pending preview: %+v", e)
		}
		if err := s.Log(t.Context(), j.Claim, p.Event{ID: "noop", Agent: "w", Role: "worker", Kind: "note", Text: "keep"}); err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return base.Add(32 * day) }
		runsBefore := len(s.ArtifactRetentionRuns("demo", "opaque"))
		s.sweepIssueArchives(context.Background())
		if _, err := os.Stat(filepath.Join(adir, digest)); err != nil {
			t.Fatalf("damaged pending directory lost artifact: %v", err)
		}
		runs := s.ArtifactRetentionRuns("demo", "opaque")
		if len(runs) > runsBefore {
			last := runs[len(runs)-1]
			if last.State != "failed" || last.Failure == "" || last.ReleasedBytes != 0 {
				t.Fatalf("damaged pending execution record: %+v", last)
			}
		}
	})

	t.Run("corrupt archive preview is readable and sweep keeps files", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		digest := putArtifact(t, s, "demo", "opaque", "delivery/corrupt-check.bin", strings.Repeat("archive-", 80))
		if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "delivery/corrupt-check.bin")); err != nil {
			t.Fatal(err)
		}
		base := ret640Base(t, s)
		s.now = func() time.Time { return base.Add(31 * day) }
		s.sweepIssueArchives(context.Background())
		pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
		if err := os.WriteFile(pack, []byte("not an archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		preview, err := s.ArtifactRetentionPreview(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		if preview.Failure == "" {
			t.Fatalf("corrupt archive preview has no diagnostic: %+v", preview)
		}
		s.now = func() time.Time { return base.Add(181 * day) }
		s.sweepIssueArchives(context.Background())
		if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), artifactArchive, digest+".gz")); err != nil {
			t.Fatalf("corrupt issue archive sweep deleted compressed artifact: %v", err)
		}
	})
}

// ret640StaleStarted persists a write-ahead record that stayed "started"
// because the process died (or the record write failed) before the
// outcome could be saved — the exact leftover the F1 double counting
// was reproduced from.
func ret640StaleStarted(t *testing.T, s *Server, batch string, digest string, rel string, size int64) {
	t.Helper()
	run := p.CleanupBatch{
		Batch: batch, Scope: artifactCleanupScope, Owner: "demo#opaque",
		Project: "demo", Issue: "opaque", At: s.now().UTC(), State: "started",
		Entries: []p.CleanupEntry{{
			Scope: artifactCleanupScope, Owner: "demo#opaque", Target: digest, Kind: "artifact",
			Path: rel, Reason: "temporary_expired", Action: "reclaim",
			Reclaimable: true, EstimatedBytes: size,
		}},
		EstimatedBytes: size,
	}
	if err := s.saveCleanupRun(run); err != nil {
		t.Fatal(err)
	}
}

// F1 regression: a started record left over by an interrupted round whose
// outcome was never recorded must be settled serially, under the same
// locks, before any later batch advances — the later batch then attributes
// the actual release once, and a restart never recounts it.
func TestArtifact640StaleStartedSettledBeforeAdvance(t *testing.T) {
	t.Parallel()
	s, f, project, root := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := strings.Repeat("stale-started-", 40)
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/stale.log", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/stale.log")); err != nil {
		t.Fatal(err)
	}
	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	// The interrupted round: the started record is on disk, the action
	// failed before any byte moved and the failure never reached the
	// record — the recoverable original is still in place.
	ret640StaleStarted(t, s, "stale-batch-640", digest, "temporary/stale.log", int64(len(body)))

	// A later batch advances in the same process: it must settle the
	// stale record first (release 0, the original is still on disk) and
	// then attribute the actual reclamation to itself alone.
	run, err := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque")
	if err != nil {
		t.Fatalf("advance over stale started record: %v", err)
	}
	if run.State != "completed" || ret640Entry(t, run, digest).ReleasedBytes != int64(len(body)) {
		t.Fatalf("advancing batch record: %+v", run)
	}
	runs := s.ArtifactRetentionRuns("demo", "opaque")
	var stale *p.CleanupBatch
	for i := range runs {
		if runs[i].Batch == "stale-batch-640" {
			stale = &runs[i]
		}
	}
	if stale == nil || !stale.Reconciled || ret640Entry(t, *stale, digest).ReleasedBytes != 0 {
		t.Fatalf("stale started record not settled to zero before advance: %+v", stale)
	}
	if got := ret640RunsTotal(runs); got != int64(len(body)) {
		t.Fatalf("total after advance: got %d want %d", got, len(body))
	}

	// A restart reconciles only real interruptions; the settled stale
	// record is never recounted.
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ret640RunsTotal(s2.ArtifactRetentionRuns("demo", "opaque")); got != int64(len(body)) {
		t.Fatalf("restart recounted a settled release: got %d want %d", got, len(body))
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); !os.IsNotExist(err) {
		t.Fatal("advancing batch did not reclaim the expired original")
	}
}

// Legacy records formed before serialized settlement — a started batch
// whose content a later batch already reclaimed and accounted — must
// reconcile to the actual release, never the estimated estimate again.
func TestArtifact640RestartReconcileHonorsLaterAttribution(t *testing.T) {
	t.Parallel()
	s, f, project, root := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := strings.Repeat("legacy-order-", 40)
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/legacy.log", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/legacy.log")); err != nil {
		t.Fatal(err)
	}
	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	// The on-disk end state of the old defect: stale started batch, then
	// a later batch that reclaimed the same content and counted it.
	ret640StaleStarted(t, s, "legacy-stale-640", digest, "temporary/legacy.log", int64(len(body)))
	later := p.CleanupBatch{
		Batch: "legacy-later-640", Scope: artifactCleanupScope, Owner: "demo#opaque",
		Project: "demo", Issue: "opaque", At: s.now().UTC(), State: "completed", Reconciled: true,
		Entries: []p.CleanupEntry{{
			Scope: artifactCleanupScope, Owner: "demo#opaque", Target: digest, Kind: "artifact",
			Path: "temporary/legacy.log", Reason: "temporary_expired", Action: "",
			ReleasedBytes: int64(len(body)),
		}},
		ReleasedBytes: int64(len(body)),
	}
	if err := s.saveCleanupRun(later); err != nil {
		t.Fatal(err)
	}
	if err := s.reclaimOne(s.artifactDir("demo", "opaque"), filepath.Join(s.artifactDir("demo", "opaque"), digest), digest, "temporary"); err != nil {
		t.Fatal(err)
	}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	runs := s2.ArtifactRetentionRuns("demo", "opaque")
	var stale *p.CleanupBatch
	for i := range runs {
		if runs[i].Batch == "legacy-stale-640" {
			stale = &runs[i]
		}
	}
	if stale == nil || !stale.Reconciled {
		t.Fatalf("legacy stale record not reconciled: %+v", stale)
	}
	if got := ret640Entry(t, *stale, digest).ReleasedBytes; got != 0 {
		t.Fatalf("restart recounted a release already attributed by a later batch: %+v", stale)
	}
	if got := ret640RunsTotal(runs); got != int64(len(body)) {
		t.Fatalf("total after restart: got %d want %d", got, len(body))
	}
}

// A real interruption — the action landed but no outcome was ever
// recorded — is still counted, at the next execution entry under the
// same locks, exactly once.
func TestArtifact640RealInterruptionCountedAtEntry(t *testing.T) {
	t.Parallel()
	s, f, project, root := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := strings.Repeat("real-interrupt-", 40)
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/interrupted.log", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/interrupted.log")); err != nil {
		t.Fatal(err)
	}
	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	ret640StaleStarted(t, s, "real-interrupt-640", digest, "temporary/interrupted.log", int64(len(body)))
	// The crash window: the action landed, the record write never did.
	if err := s.reclaimOne(s.artifactDir("demo", "opaque"), filepath.Join(s.artifactDir("demo", "opaque"), digest), digest, "temporary"); err != nil {
		t.Fatal(err)
	}
	// The next execution entry settles the interrupted batch first and
	// counts its actual release once.
	run, err := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque")
	if err != nil {
		t.Fatalf("advance over real interruption: %v", err)
	}
	_ = run
	runs := s.ArtifactRetentionRuns("demo", "opaque")
	var interrupted *p.CleanupBatch
	for i := range runs {
		if runs[i].Batch == "real-interrupt-640" {
			interrupted = &runs[i]
		}
	}
	if interrupted == nil || !interrupted.Reconciled || ret640Entry(t, *interrupted, digest).ReleasedBytes != int64(len(body)) {
		t.Fatalf("real interruption not counted exactly once at entry: %+v", interrupted)
	}
	if got := ret640RunsTotal(runs); got != int64(len(body)) {
		t.Fatalf("total after entry settlement: got %d want %d", got, len(body))
	}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ret640RunsTotal(s2.ArtifactRetentionRuns("demo", "opaque")); got != int64(len(body)) {
		t.Fatalf("restart recounted an entry-settled interruption: got %d want %d", got, len(body))
	}
}

// When a previous started record cannot be settled safely — its history
// is unreadable — no related cleanup action may advance: the original
// stays in place and a readable diagnostic is returned.
func TestArtifact640UnsettleableRecordBlocksAdvance(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body := strings.Repeat("blocked-advance-", 40)
	sum := sha256.Sum256([]byte(body))
	digest := fmt.Sprintf("%x", sum)
	putArtifact(t, s, "demo", "opaque", "temporary/blocked.log", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/blocked.log")); err != nil {
		t.Fatal(err)
	}
	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	ret640StaleStarted(t, s, "blocked-640", digest, "temporary/blocked.log", int64(len(body)))
	// Fault injection: the execution history is unreadable, so the stale
	// started record cannot be settled safely.
	histPath := s.cleanupHistoryPath("demo", "opaque")
	good, err := os.ReadFile(histPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(histPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, execErr := s.ExecuteArtifactCleanup(context.Background(), "demo", "opaque")
	if execErr == nil {
		t.Fatal("execution advanced over an unsettleable record")
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); err != nil {
		t.Fatalf("blocked execution touched the original: %v", err)
	}
	// The periodic sweep refuses the same way and keeps the original.
	if err := os.WriteFile(histPath, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(histPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", "opaque"), digest)); err != nil {
		t.Fatalf("blocked sweep touched the original: %v", err)
	}
}
