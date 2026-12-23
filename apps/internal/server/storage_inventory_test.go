package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestStorageInventoryPhysicalAttribution(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := storageServer(t)
	project, issue := "demo", "83"
	path := filepath.Join(s.logdir(project, issue), "one.json")
	writeBytes(t, path, 0)
	data, err := json.Marshal(p.Event{Project: project, Issue: issue, ID: "one", Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	blocks := expectedAllocated(t, path)
	history := filepath.Join(s.root, "storage-history")
	if err := os.MkdirAll(history, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(history, "mirror")); err != nil {
		t.Fatal(err)
	}
	scope := s.collectDetailedStorage(t.Context(), "")
	if scope.Inventory == nil || !scope.Inventory.At.Equal(scope.At) || scope.LocalLogAllocatedBytes == nil || *scope.LocalLogAllocatedBytes != blocks {
		t.Fatalf("snapshot budget and time: %+v", scope)
	}
	for _, e := range scope.Inventory.Entries {
		if e.Kind == storageKindOnlineEvents && e.Scope.Issue == issue {
			if e.Scope.Project != project || e.StoredBytes == nil || *e.StoredBytes != int64(len(data)) ||
				e.LogicalBytes == nil || *e.LogicalBytes != int64(len(data)) || e.AllocatedBytes == nil || *e.AllocatedBytes != blocks {
				t.Fatalf("wrong issue accounting: %+v", e)
			}
			return
		}
	}
	t.Fatalf("issue detail missing: %+v", scope.Inventory.Entries)
}

func TestStorageInventoryPermissionLeavesBudgetUnknown(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := storageServer(t)
	dir := filepath.Join(s.root, "storage-history")
	want := storageFailurePermissionDenied
	if os.Geteuid() == 0 {
		// Root can read a mode-000 directory, but the collector still
		// refuses to leave its managed root through a symlink.
		if err := os.Symlink(t.TempDir(), dir); err != nil {
			t.Fatal(err)
		}
		want = storageFailureCollectionFailed
	} else {
		writeBytes(t, filepath.Join(dir, "evidence"), 1)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	}
	scope := s.collectDetailedStorage(t.Context(), "")
	if scope.LocalLogAllocatedBytes != nil {
		t.Fatal("incomplete budget became a measurement")
	}
	for _, failure := range scope.Failures {
		if failure.Kind == want && failure.Scope.Source == "server" && !strings.Contains(failure.Reason, s.root) {
			return
		}
	}
	t.Fatalf("missing safe diagnostic: %+v", scope.Failures)
}

func TestRetentionAllocatedSharedFileAndVerificationFailure(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	base := ret640Base(t, s)
	body := strings.Repeat("shared", 500)
	rel := "temporary/shared.log"
	digest := putArtifact(t, s, "demo", "opaque", rel, body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, rel)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.artifactDir("demo", "opaque"), digest)
	other := filepath.Join(t.TempDir(), "keeper")
	if err := os.Link(path, other); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(31 * day) }
	original, _ := stageOriginal(t, s.artifactDir("demo", "opaque"), "permanent user original")
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "meter-protected", Agent: "meter", Role: "worker", Kind: p.OriginalKind, To: original, Text: p.OriginalRel(original)}); err != nil {
		t.Fatal(err)
	}
	exclusiveRel := "temporary/exclusive.log"
	exclusive := putArtifact(t, s, "demo", "opaque", exclusiveRel, strings.Repeat("exclusive", 700))
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(exclusive, exclusiveRel)); err != nil {
		t.Fatal(err)
	}
	exclusivePath := filepath.Join(s.artifactDir("demo", "opaque"), exclusive)
	exclusiveBlocks := expectedAllocated(t, exclusivePath)
	pendingRel := "temporary/pending.log"
	pending := putArtifact(t, s, "demo", "opaque", pendingRel, "pending handoff")
	if err := artifactPendingFlag(s.artifactDir("demo", "opaque"), pending, pendingRel, p.RunSession(j.Claim), "pending"); err != nil {
		t.Fatal(err)
	}
	preview, err := s.ArtifactRetentionPreview(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if e := ret640Entry(t, preview, digest); !e.Reclaimable || e.EstimatedAllocatedBytes == nil || *e.EstimatedAllocatedBytes != 0 {
		t.Fatalf("shared preview: %+v", e)
	}
	if e := ret640Entry(t, preview, exclusive); !e.Reclaimable || e.EstimatedAllocatedBytes == nil || *e.EstimatedAllocatedBytes != exclusiveBlocks {
		t.Fatalf("exclusive preview: %+v", e)
	}
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	run, err := s.ExecuteArtifactCleanup(t.Context(), "demo", "opaque")
	if err == nil || run.State != "failed" {
		t.Fatalf("cleanup should fail: %+v %v", run, err)
	}
	if e := ret640Entry(t, run, digest); e.ReleasedAllocatedBytes == nil || *e.ReleasedAllocatedBytes != 0 {
		t.Fatalf("failed verification release: %+v", e)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	run, err = s.ExecuteArtifactCleanup(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if e := ret640Entry(t, run, digest); e.ReleasedAllocatedBytes == nil || *e.ReleasedAllocatedBytes != 0 {
		t.Fatalf("shared unlink release: %+v", e)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != body {
		t.Fatalf("shared keeper: %q %v", got, err)
	}
	var released int64
	for _, batch := range s.ArtifactRetentionRuns("demo", "opaque") {
		for _, entry := range batch.Entries {
			if entry.Target == exclusive && entry.ReleasedAllocatedBytes != nil {
				released += *entry.ReleasedAllocatedBytes
			}
		}
	}
	if released != exclusiveBlocks {
		t.Fatalf("exclusive allocation released across both batches: %d, want %d", released, exclusiveBlocks)
	}
	adir := s.artifactDir("demo", "opaque")
	for _, keep := range []string{filepath.Join(adir, p.OriginalsRoot, original, p.OriginalManifestName), filepath.Join(adir, pending)} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("protected content: %v", err)
		}
	}
}

func TestStorageInventoryArchiveNativeAndSupplement(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := storageServer(t)
	project, issue := "demo", "84"
	body := strings.Repeat("session transcript\n", 6000)
	adir := s.artifactDir(project, issue)
	digest := stageCompressedOriginal(t, adir, body, len(body)/2)
	summary, err := json.Marshal(p.JournalSummary{Files: []p.JournalEntry{{Rel: "native/session.jsonl", Digest: digest, Size: int64(len(body))}}})
	if err != nil {
		t.Fatal(err)
	}
	event := p.Event{Project: project, Issue: issue, ID: "session", Kind: p.JournalKind, Text: string(summary)}
	a := issueArchive{
		Project: project, Issue: issue, Phase: "compressed", Events: []p.Event{event},
		Prints: map[string]string{event.ID: eventFingerprint(event)},
	}
	dir := s.iaDir(project, issue)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.saveArchive(dir, a); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(dir, issueArchiveFile)
	f, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var serialized bytes.Buffer
	if _, err := serialized.ReadFrom(z); err != nil {
		t.Fatal(err)
	}
	if err := s.atomicWrite(s.auditSpoolPath("pending"), preservedAudit{Event: p.Event{Project: project, Issue: issue, ID: "pending"}}); err != nil {
		t.Fatal(err)
	}
	state := s.collectDetailedStorage(t.Context(), "")
	var foundArchive, foundNative, foundPending bool
	for _, e := range state.Inventory.Entries {
		if e.Scope.Project != project || e.Scope.Issue != issue {
			continue
		}
		switch e.Kind {
		case storageKindIssueArchive:
			foundArchive = e.LogicalBytes != nil && *e.LogicalBytes == int64(serialized.Len()) && e.AllocatedBytes != nil && *e.AllocatedBytes == expectedAllocated(t, archivePath)
		case storageKindNativeSessions:
			foundNative = e.LogicalBytes != nil && e.StoredBytes != nil && *e.LogicalBytes > *e.StoredBytes && *e.LogicalBytes >= int64(len(body)) && e.Retention == storageRetentionPermanent
		case storageKindSystemEvidence:
			foundPending = e.PendingSupplement != nil && *e.PendingSupplement == 1
		}
	}
	if !foundArchive || !foundNative || !foundPending {
		t.Fatalf("archive=%v native=%v pending=%v inventory=%+v", foundArchive, foundNative, foundPending, state.Inventory)
	}
}

func TestStorageInventoryNestedProjectsAndLocalCache(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := storageServer(t)
	base := filepath.Join(s.root, "install")
	runtime := filepath.Join(base, "runtime")
	cfg := filepath.Join(base, "etc", "runner.json")
	writeBytes(t, cfg, 0)
	content, err := json.Marshal(map[string]string{"runtime": runtime})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, content, 0600); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(runtime, "outer")
	nested := filepath.Join(outer, "nested")
	s.projects["outer"] = p.Project{Name: "outer", Path: outer}
	s.projects["nested"] = p.Project{Name: "nested", Path: nested}
	nestedFile := filepath.Join(nested, "small")
	outerFile := filepath.Join(outer, "large")
	cacheFile := filepath.Join(runtime, "repos", "cache")
	writeBytes(t, nestedFile, 25)
	writeBytes(t, outerFile, 64000)
	writeBytes(t, cacheFile, 35)
	if err := os.Link(nestedFile, filepath.Join(outer, "shared")); err != nil {
		t.Fatal(err)
	}
	snapshot := s.collectDetailedStorage(t.Context(), base)
	want := map[string]int64{"outer": expectedAllocated(t, outerFile), "nested": expectedAllocated(t, nestedFile), "cache": expectedAllocated(t, cacheFile)}
	for _, group := range snapshot.Inventory.Groups {
		key := group.Scope.Project
		if group.Kind == storageKindCache {
			key = "cache"
		}
		if n, ok := want[key]; ok {
			if group.AllocatedBytes == nil || *group.AllocatedBytes != n {
				t.Fatalf("group %q allocation %+v, want %d", key, group, n)
			}
			delete(want, key)
		}
	}
	if len(want) != 0 || snapshot.LocalLogAllocatedBytes == nil || *snapshot.LocalLogAllocatedBytes != 0 {
		t.Fatalf("missing groups %v or invalid budget %+v", want, snapshot.LocalLogAllocatedBytes)
	}
}

func TestCopyRetentionAllocatedUsesVerifiedReplacement(t *testing.T) {
	t.Parallel()
	s, clock, _, root, _ := storageServer(t)
	now := clock.Now()
	points := make([]trendPoint, 400)
	for i := range points {
		points[i] = trendPoint{At: now.Add(-15*24*time.Hour - time.Duration(i)*time.Hour), TotalBytes: int64(i)}
	}
	points = append(points, trendPoint{At: now, TotalBytes: 3})
	path := writeTrendPoints(t, root, points)
	before := expectedAllocated(t, path)
	batch, ok := s.CopyRetentionPreview(now)
	if !ok || batch.EstimatedAllocatedBytes == nil || *batch.EstimatedAllocatedBytes <= 0 {
		t.Fatalf("copy preview: %+v", batch)
	}
	if err := s.sweepCopyRetention(now); err != nil {
		t.Fatal(err)
	}
	after := expectedAllocated(t, path)
	runs, corrupt := s.CopyRetentionRuns()
	if corrupt || len(runs) != 1 || runs[0].ReleasedAllocatedBytes == nil || *runs[0].ReleasedAllocatedBytes != before-after || before <= after {
		t.Fatalf("copy release: %+v corrupt=%v before=%d after=%d", runs, corrupt, before, after)
	}
}

func expectedAllocated(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Blocks * 512
}

func TestCleanupHistoryRotationRequiresDurableEvidence(t *testing.T) {
	t.Parallel()
	runs := []p.CleanupBatch{{Batch: "old", State: "completed"}, {Batch: "recovering", State: "started"}}
	newRun := p.CleanupBatch{Batch: "new", State: "started"}
	var seen []string
	writable := false
	preserve := func(run p.CleanupBatch) bool {
		seen = append(seen, run.Batch)
		return writable
	}
	if _, err := upsertCleanupHistory(runs, newRun, 2, preserve); err == nil || runs[0].Batch != "old" {
		t.Fatalf("failed handoff rotated a record: %+v %v", runs, err)
	}
	var err error
	runs, err = upsertCleanupHistory(runs, p.CleanupBatch{Batch: "recovering", State: "reconciled"}, 2, preserve)
	if err != nil || len(seen) != 1 || runs[1].State != "reconciled" {
		t.Fatalf("recovery was blocked by rotation: %+v %v", runs, err)
	}
	writable = true
	runs, err = upsertCleanupHistory(runs, newRun, 2, preserve)
	if err != nil || len(runs) != 2 || runs[0].Batch != "recovering" || runs[1].Batch != "new" || strings.Join(seen, ",") != "old,old" {
		t.Fatalf("acknowledged handoff failed to rotate oldest: %+v %v %+v", runs, err, seen)
	}
}

func TestCopyRetentionHistoryRotationProtectsOriginal(t *testing.T) {
	t.Parallel()
	s, clock, _, root, _ := storageServer(t)
	now := clock.Now()
	old := []trendPoint{{At: now.Add(-30 * day), TotalBytes: 50}}
	path := writeTrendPoints(t, root, old)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ensureCopyCleanupDir(); err != nil {
		t.Fatal(err)
	}
	hist := copyCleanupHistory{}
	for i := range copyCleanupMaxRun {
		hist.Runs = append(hist.Runs, p.CleanupBatch{
			Batch: fmt.Sprintf("old-%03d", i), At: now.Add(-time.Duration(i+1) * time.Hour),
			State: "completed", Scope: copyCleanupScope, Owner: copyCleanupOwner,
		})
	}
	if err := s.saveCopyCleanupHistory(hist); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(root, "storage-history")
	writeBytes(t, blocker, 1)
	if err := s.sweepCopyRetention(now); err == nil || !strings.Contains(err.Error(), "oldest batch could not be preserved") {
		t.Fatalf("rotation under history write failure: %v", err)
	}
	live, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(live, original) {
		t.Fatalf("live history changed before a durable record: %v", err)
	}
	still, err := s.loadCopyCleanupHistory()
	if err != nil || len(still.Runs) != copyCleanupMaxRun || still.Runs[0].Batch != hist.Runs[0].Batch {
		t.Fatalf("oldest history lost: %+v %v", still, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepCopyRetention(now); err != nil {
		t.Fatal(err)
	}
	current, err := s.loadCopyCleanupHistory()
	if err != nil || len(current.Runs) != copyCleanupMaxRun || current.Runs[0].Batch != hist.Runs[1].Batch ||
		current.Runs[len(current.Runs)-1].State != "completed" || !s.readCopyTrendDisk().usable {
		t.Fatalf("recovery did not complete the cleanup: %+v %v", current, err)
	}
}
