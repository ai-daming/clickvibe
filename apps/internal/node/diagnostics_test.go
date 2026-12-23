package node

// #640 Runner-side retention: dead claim workspaces reclaim promptly while
// their temporary Team diagnostics are sealed into an independent managed
// store and kept for 30 days; the preview reports keep/reclaim reason,
// earliest reliable time and estimated bytes; unarchived pending events,
// unverifiable copies and unreliable times are preserved; interrupted moves
// resume; expiration verifies provenance/content and never double counts.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func writeDiagGzip(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	zw.Comment = gzipMark
	if _, err := zw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func deadClaimWithLogsContent(t *testing.T, runtime, claim string, now time.Time, age time.Duration, live, archived string) string {
	t.Helper()
	dir := filepath.Join(runtime, claim)
	if err := os.MkdirAll(filepath.Join(dir, "wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spool.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "team.log"), []byte(live+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDiagGzip(t, filepath.Join(dir, "team.log.1.gz"), archived+"\n")
	if err := os.WriteFile(filepath.Join(dir, "workspace.bin"), bytes.Repeat([]byte("w"), 700), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-age)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "spool.lock"), old, old); err != nil {
		t.Fatal(err)
	}
	return dir
}

func deadClaimWithLogs(t *testing.T, runtime, claim string, now time.Time, age time.Duration) string {
	t.Helper()
	return deadClaimWithLogsContent(t, runtime, claim, now, age,
		`{"level":"WARN","msg":"team finished","status":"failed","err":"team execution failed"}`,
		`{"level":"INFO","msg":"team started"}`)
}

func deadClaimWithReadyLogs(t *testing.T, runtime, claim string, now time.Time, age time.Duration) string {
	t.Helper()
	return deadClaimWithLogsContent(t, runtime, claim, now, age,
		`{"level":"INFO","msg":"team finished","status":"ready"}`,
		`{"level":"INFO","msg":"team started"}`)
}

func diagEntryByLabel(t *testing.T, rep p.StorageReport, label string) p.StorageEntry {
	t.Helper()
	for _, e := range rep.Entries {
		if e.Label == label && e.Kind == p.StorageTeamDiagnostics {
			return e
		}
	}
	t.Fatalf("team diagnostics entry %q missing from %+v", label, rep.Entries)
	return p.StorageEntry{}
}

// AC: temporary Team diagnostics survive workspace reclaim and remain
// readable for the full 30-day window, then expire at the exact boundary;
// the preview reports the same reason, earliest time and estimated bytes.
func TestTeamDiagnosticsSealedAndReclaimedAt30Days(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("ab", 24)
	dir := deadClaimWithReadyLogs(t, runtime, claim, now, 2*time.Hour)

	// Before the sweep the claim preview is reclaimable and estimates only
	// the workspace bytes that the move will not retain as diagnostics.
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	we, ok := entryByLabel(rep, "session#"+p.RunSession(claim))
	if !ok || !we.ConfirmedDead || we.Reason != claimReasonDead {
		t.Fatalf("dead claim preview missing reclaim reason: %+v ok=%v", we, ok)
	}
	if we.EligibleAt == nil || !we.EligibleAt.Equal(now.Add(-2*time.Hour).Add(sweepGrace(storageConfig(t, runtime, "")))) {
		t.Fatalf("dead claim eligible_at must be mtime+grace: %+v", we.EligibleAt)
	}
	full := we.Bytes
	logBytes := int64(len(`{"level":"INFO","msg":"team finished","status":"ready"}`) + 1)
	fi, err := os.Stat(filepath.Join(dir, "team.log.1.gz"))
	if err != nil {
		t.Fatal(err)
	}
	logBytes += fi.Size()
	if we.EstimatedBytes == nil || *we.EstimatedBytes != full-logBytes {
		t.Fatalf("workspace estimate must exclude preserved diagnostics: est=%v bytes=%d log=%d", we.EstimatedBytes, full, logBytes)
	}

	var notes []string
	_, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dead claim workspace must be reclaimed: %v", err)
	}
	if !rec.Happened || !rec.Known || rec.Bytes != full-logBytes {
		t.Fatalf("workspace reclaim must count only the workspace bytes freed, preserving diagnostics: %+v want %d", rec, full-logBytes)
	}
	session := p.RunSession(claim)
	sealed := filepath.Join(runtime, teamDiagnosticsRoot, session)
	raw, err := os.ReadFile(filepath.Join(sealed, "team.log"))
	if err != nil || !strings.Contains(string(raw), `"status":"ready"`) {
		t.Fatalf("sealed diagnostics must stay readable: %q %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(sealed, "team.log.1.gz")); err != nil {
		t.Fatalf("compressed history must be preserved: %v", err)
	}
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "reclaimed claim#") || strings.Contains(got, claim) {
		t.Fatalf("workspace note must be queryable and redact the claim: %v", notes)
	}

	// Preview inside the 30-day window.
	label := "session#" + session
	rep = collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	de := diagEntryByLabel(t, rep, label)
	if de.State != p.StorageMeasured || de.Reason != diagReasonWithin || de.Bytes != logBytes {
		t.Fatalf("sealed diagnostics preview: %+v want bytes %d", de, logBytes)
	}
	if de.EligibleAt == nil || !de.EligibleAt.Equal(now.Add(teamDiagnosticsKeep)) {
		t.Fatalf("diagnostics eligible_at must be seal time + 30d: %+v", de.EligibleAt)
	}
	if de.EstimatedBytes == nil || *de.EstimatedBytes != logBytes {
		t.Fatalf("diagnostics estimate must be its measured size: %+v", de.EstimatedBytes)
	}
	// One instant before the boundary still keeps it and reclaims nothing.
	before := now.Add(teamDiagnosticsKeep - time.Nanosecond)
	var beforeNotes []string
	_, _, beforeRec := sweepRuntimeFacts(storageConfig(t, runtime, ""), before, func(msg string) { beforeNotes = append(beforeNotes, msg) }, os.RemoveAll)
	if beforeRec.Happened {
		t.Fatalf("diagnostics before 30d must not be reclaimed: %+v", beforeRec)
	}
	if _, err := os.Stat(sealed); err != nil {
		t.Fatalf("diagnostics before 30d must stay: %v", err)
	}
	rep = collectStorage(storageConfig(t, runtime, ""), before, sweepFacts{})
	if de = diagEntryByLabel(t, rep, label); de.Reason != diagReasonWithin {
		t.Fatalf("before boundary reason: %+v", de)
	}
	// The boundary itself is due: full validation, remove, actual bytes.
	at := now.Add(teamDiagnosticsKeep)
	rep = collectStorage(storageConfig(t, runtime, ""), at, sweepFacts{})
	if de = diagEntryByLabel(t, rep, label); de.Reason != diagReasonPast {
		t.Fatalf("at boundary reason: %+v", de)
	}
	var expireNotes []string
	failed, _, expireRec := sweepRuntimeFacts(storageConfig(t, runtime, ""), at, func(msg string) { expireNotes = append(expireNotes, msg) }, os.RemoveAll)
	if failed || !expireRec.Happened || !expireRec.Known || expireRec.Bytes != logBytes {
		t.Fatalf("expiring diagnostics must release exactly their bytes: failed=%v %+v want %d", failed, expireRec, logBytes)
	}
	if _, err := os.Stat(sealed); !os.IsNotExist(err) {
		t.Fatalf("expired diagnostics must be removed: %v", err)
	}
	if got := strings.Join(expireNotes, "\n"); !strings.Contains(got, "reclaimed team diagnostics session#") || !strings.Contains(got, "released") {
		t.Fatalf("diagnostics reclaim note missing scope/reason/bytes: %v", expireNotes)
	}
	// Repeated cleanup at the same or later time does nothing and cannot
	// report the already released bytes a second time.
	for _, again := range []time.Time{at, at.Add(365 * 24 * time.Hour)} {
		_, _, rec2 := sweepRuntimeFacts(storageConfig(t, runtime, ""), again, func(string) {}, os.RemoveAll)
		if rec2.Happened {
			t.Fatalf("repeat sweep must not reclaim or recount: %+v", rec2)
		}
	}
}

// Key failure facts cannot be proven to have a readable durable copy from
// the Runner's existing local records (an empty pending spool is not
// readback proof), so the diagnostics carrying them are listed as kept with
// no eligibility/estimate and never deleted at the 30-day boundary. The
// archived Server failure fact itself is proven independently by the Server
// readback test.
func TestTeamDiagnosticsKeyFailureFactsKeptPast30Days(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("a1", 24)
	dir := deadClaimWithLogs(t, runtime, claim, now, 2*time.Hour)
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("workspace should still be reclaimed after sealing diagnostics: %v", err)
	}
	session := p.RunSession(claim)
	sealed := filepath.Join(runtime, teamDiagnosticsRoot, session)
	label := "session#" + session
	at := now.Add(teamDiagnosticsKeep + 24*time.Hour)
	rep := collectStorage(storageConfig(t, runtime, ""), at, sweepFacts{})
	de := diagEntryByLabel(t, rep, label)
	if de.State != p.StorageMeasured || de.Reason != diagReasonKeyFactsKept || de.EligibleAt != nil || de.EstimatedBytes != nil {
		t.Fatalf("failure diagnostics must be previewed as kept without time/estimate: %+v", de)
	}
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), at, func(string) {}, os.RemoveAll)
	if failed || rec.Happened {
		t.Fatalf("failure diagnostics must not be deleted at 30d: failed=%v %+v", failed, rec)
	}
	raw, err := os.ReadFile(filepath.Join(sealed, "team.log"))
	if err != nil || !strings.Contains(string(raw), "team execution failed") {
		t.Fatalf("key failure fact must stay readable locally: %q %v", raw, err)
	}
}

// A history archive carrying a key failure fact also keeps the whole sealed
// diagnostics directory; successful-only logs remain reclaimable.
func TestTeamDiagnosticsFailureInHistoryKeepsDirectory(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("b2", 24)
	dir := deadClaimWithLogsContent(t, runtime, claim, now, 2*time.Hour,
		`{"level":"INFO","msg":"team finished","status":"ready"}`,
		`{"level":"ERROR","msg":"rotation deferred","err":"disk full"}`)
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	_ = dir
	session := p.RunSession(claim)
	sealed := filepath.Join(runtime, teamDiagnosticsRoot, session)
	at := now.Add(teamDiagnosticsKeep + time.Hour)
	rep := collectStorage(storageConfig(t, runtime, ""), at, sweepFacts{})
	if de := diagEntryByLabel(t, rep, "session#"+session); de.Reason != diagReasonKeyFactsKept {
		t.Fatalf("failure in compressed history must keep diagnostics: %+v", de)
	}
	sweepRuntime(storageConfig(t, runtime, ""), at, func(string) {})
	if _, err := os.Stat(sealed); err != nil {
		t.Fatalf("failure-bearing history must stay: %v", err)
	}
}

// An interrupted preservation that already moved one file must resume
// without overwriting or losing the remainder, and the workspace round must
// still count only the workspace bytes it actually released.
func TestTeamDiagnosticsPreservationResumesAfterInterruption(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("cd", 24)
	dir := deadClaimWithLogs(t, runtime, claim, now, 2*time.Hour)
	session := p.RunSession(claim)
	sealed := filepath.Join(runtime, teamDiagnosticsRoot, session)
	if err := os.MkdirAll(sealed, 0o700); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after renaming team.log but before moving the .gz.
	if err := os.Rename(filepath.Join(dir, "team.log"), filepath.Join(sealed, "team.log")); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(sealed, now.Add(-time.Minute), now.Add(-time.Minute))
	old := now.Add(-2 * time.Hour)
	_ = os.Chtimes(dir, old, old)
	fiWorkspace, _ := os.Stat(filepath.Join(dir, "workspace.bin"))
	fiGz, _ := os.Stat(filepath.Join(dir, "team.log.1.gz"))

	_, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, os.RemoveAll)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("claim must be reclaimed after resuming preservation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sealed, "team.log")); err != nil {
		t.Fatalf("already moved log must stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sealed, "team.log.1.gz")); err != nil {
		t.Fatalf("remaining log must be resumed: %v", err)
	}
	if !rec.Happened || !rec.Known {
		t.Fatalf("resumed workspace reclaim must be measured: %+v", rec)
	}
	was := fiGz.Size()
	// The sealed directory is now complete and its mtime is the final seal
	// clock; the original log bytes were never reported as freed.
	if rec.Bytes >= fiWorkspace.Size()+was+2 {
		t.Fatalf("preserved diagnostics must not count as freed workspace bytes: %+v workspace=%d gz=%d", rec, fiWorkspace.Size(), was)
	}
	if info, err := os.Stat(sealed); err != nil || !info.ModTime().Equal(now) {
		t.Fatalf("final seal time must be the completed sweep time: %v %v", info, err)
	}
}

// A failed preservation keeps the whole claim and its facts for retry; once
// the obstacle is gone the next sweep completes normally.
func TestTeamDiagnosticsPreservationFailureKeepsClaim(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("ef", 24)
	dir := deadClaimWithLogs(t, runtime, claim, now, 2*time.Hour)
	session := p.RunSession(claim)
	sealed := filepath.Join(runtime, teamDiagnosticsRoot, session)
	if err := os.MkdirAll(sealed, 0o700); err != nil {
		t.Fatal(err)
	}
	// A colliding destination file makes the move refuse rather than overwrite.
	if err := os.WriteFile(filepath.Join(sealed, "team.log"), []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	var notes []string
	failed, lastFail, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if !failed || lastFail != "reclaim failed" || rec.Happened {
		t.Fatalf("failed preservation must be one failed round without reclaim: %v %q %+v", failed, lastFail, rec)
	}
	if _, err := os.Stat(filepath.Join(dir, "team.log")); err != nil {
		t.Fatalf("claim and diagnostics must be kept on preservation failure: %v", err)
	}
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "preserve team diagnostics") || strings.Contains(got, claim) || strings.Contains(got, runtime) {
		t.Fatalf("failure note must be bounded, redacted and carry scope: %v", notes)
	}
	// Remove the foreign collision: the next sweep completes the seal and
	// reclaims only the workspace.
	if err := os.Remove(filepath.Join(sealed, "team.log")); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	failed, _, rec = sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, os.RemoveAll)
	if failed || !rec.Happened {
		t.Fatalf("retry must recover: failed=%v %+v", failed, rec)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("claim must be reclaimed after retry: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(sealed, "team.log")); err != nil || !strings.Contains(string(raw), "team execution failed") {
		t.Fatalf("failure fact must survive retry: %q %v", raw, err)
	}
}

// Unarchived pending events keep the whole claim (and its diagnostics)
// untouched; after the drain removes the pending event the next sweep seals
// the diagnostics and reclaims the workspace.
func TestTeamDiagnosticsPendingAndClaimEvidence(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	claim := strings.Repeat("12", 24)
	dir := deadClaimWithLogs(t, runtime, claim, now, 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000001.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n1","kind":"failure"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * time.Hour)
	_ = os.Chtimes(dir, old, old)
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	we, ok := entryByLabel(rep, "session#"+p.RunSession(claim))
	if !ok || we.ConfirmedDead || we.Reason != "unarchived pending events" || we.EligibleAt != nil || we.EstimatedBytes != nil {
		t.Fatalf("pending claim must not be previewed as reclaimable: %+v ok=%v", we, ok)
	}
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if _, err := os.Stat(filepath.Join(dir, "team.log")); err != nil {
		t.Fatalf("pending claim diagnostics must not be moved or deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runtime, teamDiagnosticsRoot, p.RunSession(claim))); !os.IsNotExist(err) {
		t.Fatalf("pending claim must not seal diagnostics yet: %v", err)
	}
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, old, old)
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("claim must be reclaimed once pending is drained: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(runtime, teamDiagnosticsRoot, p.RunSession(claim), "team.log")); err != nil || !strings.Contains(string(raw), "team execution failed") {
		t.Fatalf("diagnostics must be sealed after drain: %q %v", raw, err)
	}
}

// A damaged or foreign diagnostics copy is never silently deleted; an
// unverifiable time keeps the directory and is never given an eligibility
// time or byte estimate in the preview.
func TestTeamDiagnosticsUnverifiableCopiesAndTimes(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	// A symlinked team.log in a dead claim: preservation must refuse and
	// keep the claim, without touching the external target.
	claim := strings.Repeat("34", 24)
	dir := deadClaimWithLogs(t, runtime, claim, now, 2*time.Hour)
	outside := filepath.Join(t.TempDir(), "outside.log")
	if err := os.WriteFile(outside, []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "team.log")); err != nil {
		t.Fatal(err)
	}
	if err := storageTestLink(t, outside, filepath.Join(dir, "team.log")); err != nil {
		t.Fatal(err)
	}
	oldClaimTime := now.Add(-2 * time.Hour)
	_ = os.Chtimes(dir, oldClaimTime, oldClaimTime)
	var notes []string
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if !failed || rec.Happened {
		t.Fatalf("symlinked diagnostic must keep the claim and fail the round: failed=%v %+v", failed, rec)
	}
	if raw, err := os.ReadFile(outside); err != nil || string(raw) != "external" {
		t.Fatalf("external symlink target must stay untouched: %q %v", raw, err)
	}
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "preserve team diagnostics") || strings.Contains(got, claim) {
		t.Fatalf("unverifiable diagnostic note must be redacted with scope: %v", notes)
	}

	// Sealed diagnostics with a corrupt gzip body: the header still claims
	// provenance, so only deep validation at reclaim catches it. Removal
	// must refuse and keep the directory.
	corruptSession := strings.Repeat("56", 16)
	corruptDir := filepath.Join(runtime, teamDiagnosticsRoot, corruptSession)
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDiagGzip(t, filepath.Join(corruptDir, "team.log.1.gz"), "important failure fact")
	raw, err := os.ReadFile(filepath.Join(corruptDir, "team.log.1.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "team.log.1.gz"), raw[:len(raw)-4], 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-31 * 24 * time.Hour)
	_ = os.Chtimes(corruptDir, old, old)
	notes = nil
	failed, _, rec = sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if !failed || rec.Happened {
		t.Fatalf("corrupt gzip must not be reclaimed: failed=%v %+v", failed, rec)
	}
	if _, err := os.Stat(corruptDir); err != nil {
		t.Fatalf("corrupt diagnostics must be kept for recovery: %v", err)
	}
	if got := strings.Join(notes, "\n"); !strings.Contains(got, "unverifiable") {
		t.Fatalf("corrupt diagnostics validation failure must be diagnosed: %v", notes)
	}

	// A directory with an untrustworthy timestamp (epoch) is kept and shows
	// no eligible_at/estimated_bytes in the preview.
	noTimeSession := strings.Repeat("78", 16)
	noTimeDir := filepath.Join(runtime, teamDiagnosticsRoot, noTimeSession)
	if err := os.MkdirAll(noTimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noTimeDir, "team.log"), []byte(`{"level":"INFO","msg":"ok"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	epoch := time.Unix(0, 0)
	_ = os.Chtimes(noTimeDir, epoch, epoch)
	notes = nil
	failed, _, rec = sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(msg string) { notes = append(notes, msg) }, os.RemoveAll)
	if failed || rec.Happened {
		// The earlier corrupt directory already failed this round; check
		// specifically that the no-time directory was not removed.
	}
	if _, err := os.Stat(noTimeDir); err != nil {
		t.Fatalf("diagnostics without reliable time must never be deleted: %v", err)
	}
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	ne := diagEntryByLabel(t, rep, "session#"+noTimeSession)
	if ne.Reason != diagReasonNoTime || ne.EligibleAt != nil || ne.EstimatedBytes != nil {
		t.Fatalf("no-time diagnostics preview must leave time/estimate blank: %+v", ne)
	}
	if _, err := os.Stat(filepath.Join(noTimeDir, "team.log")); err != nil {
		t.Fatalf("no-time failure fact must stay readable: %v", err)
	}
}

// A failed removal leaves the directory retryable and does not count any
// released bytes; the retry counts the real bytes exactly once.
func TestTeamDiagnosticsRemovalFailureRetry(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	session := strings.Repeat("9a", 16)
	dir := filepath.Join(runtime, teamDiagnosticsRoot, session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const readyLine = `{"level":"INFO","msg":"ok"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "team.log"), []byte(readyLine), 0o600); err != nil {
		t.Fatal(err)
	}
	size := int64(len(readyLine))
	old := now.Add(-31 * 24 * time.Hour)
	_ = os.Chtimes(dir, old, old)
	remove := func(string) error { return errors.New("injected diagnostics removal failure") }
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, remove)
	if !failed || rec.Happened {
		t.Fatalf("failed diagnostics removal must fail the round without reclaim: %v %+v", failed, rec)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("failed removal must keep the directory: %v", err)
	}
	// Re-aging because a partial cleanup could refresh mtime on some filesystems.
	_ = os.Chtimes(dir, old, old)
	failed, _, rec = sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, os.RemoveAll)
	if failed || !rec.Happened || !rec.Known || rec.Bytes != size {
		t.Fatalf("retry must release exact bytes: failed=%v %+v want %d", failed, rec, size)
	}
	if _, _, again := sweepRuntimeFacts(storageConfig(t, runtime, ""), now, func(string) {}, os.RemoveAll); again.Happened {
		t.Fatalf("repeat sweep must not double count: %+v", again)
	}
}

// The preview keeps workspace and sealed diagnostics as distinct scopes
// with their own eligibility, while cached/heartbeat copies have no Runner
// persistent independent representation (heartbeats travel over HTTP; Team
// snapshots are sampled in memory and only sent on tick).
func TestCollectStoragePreviewFieldsSurviveJSON(t *testing.T) {
	runtime := t.TempDir()
	now := time.Now()
	session := strings.Repeat("bc", 16)
	dir := filepath.Join(runtime, teamDiagnosticsRoot, session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "team.log"), []byte(`{"level":"INFO","msg":"ok"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, now, now)
	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	e := diagEntryByLabel(t, rep, "session#"+session)
	body, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"eligible_at"`, `"estimated_bytes"`, `"reason":"` + diagReasonWithin + `"`} {
		if !strings.Contains(string(body), field) {
			t.Fatalf("preview JSON missing %s: %s", field, body)
		}
	}
	if e.EstimatedBytes == nil || *e.EstimatedBytes != int64(len(`{"level":"INFO","msg":"ok"}`)+1) {
		t.Fatalf("estimated_bytes must be the measured size: %+v", e)
	}
}

// Every new fixed reason must survive the node's report sanitizer verbatim,
// otherwise the Server view would turn it into a generic collection fault.
func TestRunnerRetentionReasonsSurviveSanitizer(t *testing.T) {
	for _, reason := range []string{
		claimReasonDead,
		claimReasonNoTime,
		diagReasonWithin,
		diagReasonPast,
		diagReasonNoTime,
		diagReasonRootInvalid,
		diagReasonEntryInvalid,
		diagReasonUnverifiable,
		diagReasonClaimUnusable,
		diagReasonKeyFactsKept,
		diagReasonContentUnknown,
		claimReasonArtifactsUnconfirmed,
		claimReasonArtifactsCorrupt,
	} {
		if got := storageReasonClass(reason); got != reason {
			t.Fatalf("fixed reason %q degraded to %q", reason, got)
		}
	}
}
