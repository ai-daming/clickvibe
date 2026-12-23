package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func timelineView(t *testing.T, h http.Handler) storageView {
	t.Helper()
	res := storageGet(h, "admin", "pass")
	var view storageView
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &view) != nil {
		t.Fatalf("storage GET: %d %s", res.Code, res.Body.String())
	}
	return view
}

func TestStorageTimelineBudgetAndGroups(t *testing.T) {
	t.Parallel()
	s, clock, handler, root, project := storageServer(t)
	group := storageScopeRef{Source: "server", Project: project.Name}
	collect := func(bytes int64) {
		s.setServerStorage(&serverStorageScope{
			At: clock.Now(), State: p.StorageMeasured, TotalBytes: bytes, LocalLogAllocatedBytes: &bytes,
			Inventory: &storageInventoryView{At: clock.Now(), Groups: []storageInventoryGroup{
				{Scope: group, Kind: storageKindIssueArchive, AllocatedBytes: &bytes},
			}},
		})
		s.recordStorageTrend()
	}
	const gib = 1 << 30
	collect(42 * gib)
	v := timelineView(t, handler)
	if v.LogBudget == nil || v.LogBudget.Growth.Days7.BytesPerDay != nil {
		t.Fatalf("single sample: %+v", v.LogBudget)
	}
	clock.Add(23 * 24 * time.Hour)
	collect(60 * gib)
	clock.Add(6 * 24 * time.Hour)
	collect(72 * gib)
	v = timelineView(t, handler)
	if g := v.LogBudget.Growth; g.Days7.MeasuredDays != 2 || *g.Days7.BytesPerDay != 2*gib ||
		g.Days30.MeasuredDays != 3 || *g.Days30.BytesPerDay != 30*float64(gib)/29 {
		t.Fatalf("budget growth: %+v", g)
	}
	if g := v.Inventory.Groups[0].Growth; g == nil || g.Days7.BytesPerDay == nil || *g.Days7.BytesPerDay != 2*gib {
		t.Fatalf("group growth: %+v", g)
	}
	if v.LogBudget.ProjectedLimitAt == nil || !timelineHasAlert(v, "log_budget") {
		t.Fatalf("projected warning missing: %+v", v.LogBudget)
	}
	clock.Add(storageStaleAfter + time.Minute)
	v = timelineView(t, reloadServer(t, root, project, clock))
	if v.LogBudget.AllocatedBytes != nil || v.LogBudget.ProjectedLimitAt != nil ||
		v.LogBudget.Growth.Days30.MeasuredDays != 3 || timelineHasAlert(v, "log_budget") {
		t.Fatalf("persisted history and unknown current reading: %+v", v.LogBudget)
	}
	v = timelineView(t, handler)
	if !v.Inventory.Stale || v.LogBudget.AllocatedBytes != nil || !timelineHasFailure(v, storageFailureCollectionStale) {
		t.Fatalf("stale inventory: %+v", v)
	}
}

func timelineHasAlert(v storageView, kind string) bool {
	for _, a := range v.Alerts {
		if a.Kind == kind && a.Scope != nil && a.Scope.Source == "server" {
			return true
		}
	}
	return false
}

func timelineHasFailure(v storageView, kind string) bool {
	for _, f := range v.Failures {
		if f.Kind == kind {
			return true
		}
	}
	return false
}

func timelineHasHistory(v storageView, kind, outcome string) bool {
	if v.History != nil {
		for _, e := range v.History.Events {
			if e.Kind == kind && e.Outcome == outcome {
				return true
			}
		}
	}
	return false
}

func TestStorageTimelineFailedHistoryWrite(t *testing.T) {
	t.Parallel()
	s, clock, handler, root, project := storageServer(t)
	block := filepath.Join(root, storageHistoryDirName)
	if err := os.WriteFile(block, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	e := storageHistoryEvent{At: clock.Now(), Scope: storageScopeRef{Source: "server"}, Kind: storageHistoryProcessFault, Outcome: "failed"}
	if s.recordStorageEvent("process", e) {
		t.Fatal("blocked history write reported success")
	}
	v := timelineView(t, handler)
	if !timelineHasFailure(v, storageFailureWriteFailed) || !timelineHasFailure(v, storageFailureHistoryRead) ||
		timelineHasHistory(v, e.Kind, e.Outcome) {
		t.Fatalf("blocked history write: %+v %+v", v.Failures, v.History)
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if !s.recordStorageEvent("process", e) {
		t.Fatal("history write did not recover")
	}
	v = timelineView(t, reloadServer(t, root, project, clock))
	if !timelineHasHistory(v, e.Kind, e.Outcome) {
		t.Fatalf("restarted history: %+v", v.History)
	}
}

func TestStorageTimelinePressureProtectsAuditEvidence(t *testing.T) {
	t.Parallel()
	s, clock, handler, root, project := storageServer(t)
	issue := "timeline-audit"
	archive := s.logdir(project.Name, issue)
	prior := s.PreserveAudit(t.Context(), auditTestEvent("timeline-original", "pressure-original"))
	if prior.Outcome != p.AuditArchived {
		t.Fatalf("original: %+v", prior)
	}
	originalPath := filepath.Join(s.logdir(project.Name, "timeline-original"), prior.EventID+".json")
	original, err := os.ReadFile(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	logs := int64(101 << 30)
	s.setServerStorage(&serverStorageScope{
		At: clock.Now(), State: p.StorageMeasured, TotalBytes: logs, LocalLogAllocatedBytes: &logs,
		Failures: []storageFailureView{{At: clock.Now(), Scope: storageScopeRef{Source: "server", Project: project.Name},
			Kind: storageFailurePermissionDenied, Reason: "读取权限不足"}},
	})
	s.recordStorageTrend()
	s.storageHistoryMu.Lock()
	s.storageHistoryState.disk = storageDiskFailures(clock.Now(), storageScopeRef{Source: "server"}, p.StorageDisk{
		State: p.StorageMeasured, TotalBytes: 1000, FreeBytes: 10, InodesTotal: 10, InodesFree: 1,
	})
	s.storageHistoryMu.Unlock()
	underPressure := timelineView(t, handler)
	for _, kind := range []string{storageFailureDiskPressure, storageFailureInodePressure, storageFailurePermissionDenied} {
		if !timelineHasFailure(underPressure, kind) {
			t.Fatalf("missing %s: %+v", kind, underPressure.Failures)
		}
	}
	if !timelineHasAlert(underPressure, "log_budget") {
		t.Fatal("budget pressure warning missing")
	}
	accepted := s.PreserveAudit(t.Context(), auditTestEvent(issue, "pressure-accepted"))
	if accepted.Outcome != p.AuditArchived {
		t.Fatalf("pressure incorrectly stopped archival: %+v", accepted)
	}
	pendingIssue := "timeline-pending"
	blocker := s.logdir(project.Name, pendingIssue)
	blockArchiveDir(t, blocker)
	pending := s.PreserveAudit(t.Context(), auditTestEvent(pendingIssue, "pressure-pending"))
	if pending.Outcome != p.AuditPreservedPending {
		t.Fatalf("pending: %+v", pending)
	}
	spoolBackup, err := os.ReadFile(s.auditSpoolPath(pending.EventID))
	if err != nil {
		t.Fatal(err)
	}
	h := timelineView(t, handler)
	if !timelineHasHistory(h, storageHistoryArchiveGap, "pending") || !timelineHasFailure(h, storageFailureWriteFailed) ||
		timelineHasHistory(h, storageHistorySupplement, "completed") {
		t.Fatalf("pending projection: %+v %+v", h.Failures, h.History)
	}
	assertBytes := func(path string, before []byte) {
		t.Helper()
		after, err := os.ReadFile(path)
		if err != nil || string(after) != string(before) {
			t.Fatalf("GET changed evidence at %s: %v", filepath.Base(path), err)
		}
	}
	assertBytes(s.auditSpoolPath(pending.EventID), spoolBackup)
	assertBytes(originalPath, original)
	if _, err := os.Stat(filepath.Join(archive, accepted.EventID+".json")); err != nil {
		t.Fatalf("evidence written under pressure missing: %v", err)
	}
	clock.Add(time.Minute)
	unblockArchiveDir(t, blocker)
	if result := s.RecoverAuditPreservation(t.Context()); !result.Complete || result.Pending != 0 {
		t.Fatalf("recover: %+v", result)
	}
	if after := timelineView(t, reloadServer(t, root, project, clock)); !timelineHasHistory(after, storageHistorySupplement, "completed") {
		t.Fatalf("supplement not durable: %+v", after.History)
	}
	assertBytes(originalPath, original)
	if _, err := os.Stat(filepath.Join(blocker, pending.EventID+".json")); err != nil {
		t.Fatalf("supplement missing: %v", err)
	}
}

func TestStorageTimelineProcessFactsAcrossRestart(t *testing.T) {
	t.Parallel()
	s, clock, handler, root, project := storageServer(t)
	s.beginStorageProcess("v1.2.0", storageProcessConfig{Board: false, Listen: hash("private-internal-a")})
	clock.Add(time.Minute)
	restarted, err := New(root, []p.Project{project}, map[string]p.Host{project.Name: &fixture{base: seed.base}}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = clock.Now
	finish := restarted.beginStorageProcess("v1.3.0", storageProcessConfig{Board: true, Listen: hash("private-internal-b")})
	v := timelineView(t, handler)
	if !timelineHasHistory(v, storageHistoryProcessFault, "interrupted") ||
		!timelineHasHistory(v, storageHistoryRecovery, "completed") || !timelineHasHistory(v, storageHistoryConfigChange, "completed") {
		t.Fatalf("restart history: %+v", v.History)
	}
	versions := map[string]bool{}
	for _, e := range v.History.Events {
		if e.Kind == storageHistoryVersionChange {
			versions[e.Version] = true
		}
	}
	if !versions["v1.2.0"] || !versions["v1.3.0"] {
		t.Fatalf("effective versions: %v", versions)
	}
	finish(nil)
	clock.Add(time.Minute)
	restarted.beginStorageProcess("v1.3.0", storageProcessConfig{Board: true, Listen: hash("private-internal-b")})(nil)
	after := timelineView(t, handler)
	if len(after.History.Events) != len(v.History.Events) {
		t.Fatalf("clean restart with identical configuration added a fault or change: %+v", after.History)
	}
	if strings.Contains(storageGet(handler, "admin", "pass").Body.String(), "private-internal") {
		t.Fatal("configuration values leaked to the storage API")
	}
}

func TestStorageTimelineReclaimLongHistory(t *testing.T) {
	t.Parallel()
	s, clock, handler, root, project := storageServer(t)
	released := int64(4096)
	confirmed := p.CleanupBatch{
		Batch: "verified-reclaim", Scope: copyCleanupScope, At: clock.Now(), State: "completed",
		ReleasedBytes: 120, ReleasedAllocatedBytes: &released,
	}
	if err := s.saveCopyCleanupRun(confirmed); err != nil {
		t.Fatal(err)
	}
	// A restart also imports an authoritative record written before the
	// history hook succeeded.
	v := timelineView(t, reloadServer(t, root, project, clock))
	if !timelineHasHistory(v, storageHistoryReclaim, "completed") {
		t.Fatalf("persisted original run not imported: %+v", v.History)
	}
	s.recordStorageReclaim(confirmed)
	for i := range 65 {
		clock.Add(time.Minute)
		run := p.CleanupBatch{Batch: fmt.Sprintf("later-%d", i), Scope: copyCleanupScope, At: clock.Now(), State: "completed"}
		if err := s.saveCopyCleanupRun(run); err != nil {
			t.Fatal(err)
		}
		s.recordStorageReclaim(run)
	}
	run := p.CleanupBatch{Batch: "interrupted-reclaim", Scope: copyCleanupScope, At: clock.Now(), State: "started"}
	if s.recordStorageReclaim(run) {
		t.Fatal("an unfinished run must not qualify for eviction")
	}
	s.recordStorageReclaimWriteFailure(run)
	current := timelineView(t, handler)
	if !timelineHasFailure(current, storageFailureReclaimFailed) || timelineHasHistory(current, storageHistoryReclaim, "interrupted") {
		t.Fatalf("unconfirmed reclamation: %+v %+v", current.Failures, current.History)
	}
	run.State, run.Reconciled = "reconciled", true
	zero := int64(0)
	run.ReleasedAllocatedBytes = &zero
	if !s.recordStorageReclaim(run) || !s.recordStorageReclaim(run) {
		t.Fatal("verified interrupted batch must qualify for rotation, including an exact replay")
	}
	v = timelineView(t, handler)
	if timelineHasFailure(v, storageFailureReclaimFailed) || !timelineHasHistory(v, storageHistoryReclaim, "interrupted") ||
		!timelineHasHistory(v, storageHistoryRecovery, "completed") {
		t.Fatalf("reconciled reclamation: %+v %+v", v.Failures, v.History)
	}
	for _, run := range v.Retention.Runs {
		if run.Batch == confirmed.Batch {
			t.Fatal("fixture did not rotate the short run records")
		}
	}
	count := 0
	for _, e := range v.History.Events {
		if e.CleanupBatch == confirmed.Batch {
			count++
			if !strings.Contains(e.Detail, "4096 字节") {
				t.Fatalf("long history lost verified physical bytes: %+v", e)
			}
		}
	}
	if count != 1 {
		t.Fatalf("long history returned %d copies of original batch", count)
	}
}
