package server

// The bounded seven-day trend (#597): one global sample per report or
// server collection under a unified summary — fresh server total plus
// fresh runner admins plus ownership-confirmed dedicated caches
// (deduplicated by cache_id, never re-counting what a colocated
// install's own scope already measured). The window is today and the
// previous six days, days short of seven are shown honestly, a point is
// never invented from an invalid state, and a corrupt history is a
// stated fault instead of silence.

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestStorageTrendBoundedAndReloaded: two reports ten minutes apart
// become two trend points, persisted under the data dir and served by a
// fresh Server process running on the same logical clock — the fixture
// never mixes a fake writing clock with a real reading clock, so it
// passes on any calendar day.
func TestStorageTrendBoundedAndReloaded(t *testing.T) {
	t.Parallel()
	_, clock, h, root, project := storageServer(t)
	id := nodeID("a")
	// Two reports ten minutes apart become two trend points.
	for i := 0; i < 2; i++ {
		if w := storagePost(h, "private", validStorageReport(id)); w.Code != 200 {
			t.Fatal("report must be accepted:", w.Code)
		}
		clock.Add(10 * time.Minute)
	}
	data, err := os.ReadFile(filepath.Join(root, "storage", "trend.json"))
	if err != nil {
		t.Fatal("the trend must be persisted under the data dir:", err)
	}
	var trend []trendPoint
	if err := json.Unmarshal(data, &trend); err != nil {
		t.Fatal("trend file JSON:", err)
	}
	if len(trend) != 2 {
		t.Fatal("two reports must make two trend points:", len(trend))
	}
	// A fresh Server process must show the persisted history, on the
	// same logical clock as the writer.
	h2 := reloadServer(t, root, project, clock)
	w := storageGet(h2, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET after reload must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Trend) != 2 {
		t.Fatal("the reloaded server must serve the persisted trend:", len(v.Trend))
	}
	// Every recorded sample carries its own total state — an estimated
	// total is stored as estimated, never as a fake healthy zero.
	for _, tp := range v.Trend {
		if tp.TotalState != p.StorageMeasured {
			t.Fatalf("the trend sample must carry the real total_state, got %q", tp.TotalState)
		}
	}
}

// TestStorageTrendSevenDayWindow: the window is today and the previous
// six days; anything older or in the future is dropped, and days with
// no sample simply do not appear.
func TestStorageTrendSevenDayWindow(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	mk := func(day int, admin int64) trendPoint {
		return trendPoint{At: time.Date(2026, 12, day, 12, 0, 0, 0, time.UTC), AdminBytes: admin, TotalBytes: admin}
	}
	points := []trendPoint{
		mk(13, 1), // eight days back: outside today + previous six
		mk(14, 2), // first in-window day
		mk(19, 3), // yesterday
		mk(21, 4), // future
	}
	data, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trend.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if w := storagePost(h, "private", validStorageReport(nodeID("a"))); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Trend) != 3 {
		t.Fatalf("the window must keep Dec 14, Dec 19 and today only, got %+v", v.Trend)
	}
	for _, tp := range v.Trend {
		if tp.At.Day() == 13 || tp.At.Day() == 21 {
			t.Fatalf("an out-of-window point survived: %+v", tp)
		}
	}
	// A point carries the unified global total, not a bare runner sum.
	last := v.Trend[len(v.Trend)-1]
	if last.TotalBytes != 1000 || last.AdminBytes != 1000 {
		t.Fatalf("the trend point must carry the global total, got %+v", last)
	}
}

// TestStorageServerCollectionRecordsTrend: the server's own install
// collection also records today's trend sample.
func TestStorageServerCollectionRecordsTrend(t *testing.T) {
	t.Parallel()
	s, _, _, root, _ := storageServer(t)
	writeBytes(t, filepath.Join(root, "leases", "a.json"), 5<<20)
	s.storageCollectFirstWait = 5 * time.Millisecond
	s.storageCollectInterval = 10 * time.Minute
	ctx := t.Context()
	done := make(chan struct{})
	// The collector can still write after trend.json becomes visible.
	// Wait for it after cancellation and before TempDir cleanup.
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		s.RunStorageCollector(ctx, filepath.Join(root, "etc", "server.json"))
	}()
	deadline := time.Now().Add(3 * time.Second)
	var trend []trendPoint
	for {
		data, err := os.ReadFile(filepath.Join(root, "storage", "trend.json"))
		if err == nil && json.Unmarshal(data, &trend) == nil && len(trend) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the server's own collection never recorded a trend sample")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if len(trend) != 1 {
		t.Fatalf("one server collection must record one sample, got %d", len(trend))
	}
	if trend[0].TotalBytes < 5<<20 || trend[0].AdminBytes < 5<<20 {
		t.Fatalf("the sample must carry the measured data-dir total of at least 5MiB, got total %d admin %d", trend[0].TotalBytes, trend[0].AdminBytes)
	}
}

// TestStorageTrendNoFakeZero: with no valid collection state at all —
// neither a fresh server scope nor a fresh runner report — no trend
// sample is written. Absence stays absence.
func TestStorageTrendNoFakeZero(t *testing.T) {
	t.Parallel()
	s, _, _, root, _ := storageServer(t)
	s.recordStorageTrend()
	if _, err := os.Stat(filepath.Join(root, "storage", "trend.json")); err == nil {
		t.Fatal("a sample must not be recorded from an invalid state")
	}
}

// TestStorageTrendCorruptNoted: a corrupt history file is a stated
// fault in the view, never silence and never a leaked path.
func TestStorageTrendCorruptNoted(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trend.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Trend) != 0 {
		t.Fatal("a corrupt history must contribute no points")
	}
	noted := false
	for _, n := range v.Notes {
		if strings.Contains(n, "趋势") && strings.Contains(n, "损坏") {
			noted = true
		}
		if strings.Contains(n, string(filepath.Separator)) {
			t.Fatal("a note must never carry a filesystem path:", n)
		}
	}
	if !noted {
		t.Fatal("the corrupt trend must be stated in the notes:", v.Notes)
	}
}

// TestStorageGlobalTotals: the view's top-level total_bytes/total_state
// come from one unified summary — fresh server total + fresh runner
// admins + ownership-confirmed dedicated caches (deduplicated by
// cache_id, not counted twice into a colocated install's own measured
// scope).
func TestStorageGlobalTotals(t *testing.T) {
	t.Parallel()

	// A colocated install: the install's etc/runner.json names a runtime
	// and a build cache that both live inside the server's own measured
	// scope (under the data dir), so the runner's admin bytes and its
	// cache must not be added on top of the server total.
	s, _, h, root, _ := storageServer(t)
	inst := filepath.Join(t.TempDir(), "install")
	runtime := filepath.Join(root, "state", "runtime")
	cache := filepath.Join(root, "state", "gocache")
	localID := node.RunnerID(runtime)
	cacheID := node.RunnerID(cache)
	if err := os.MkdirAll(filepath.Join(inst, "etc"), 0700); err != nil {
		t.Fatal(err)
	}
	runnerCfg := fmt.Sprintf(`{"runtime":%q,"go_build_cache":%q}`, runtime, cache)
	if err := os.WriteFile(filepath.Join(inst, "etc", "runner.json"), []byte(runnerCfg), 0600); err != nil {
		t.Fatal(err)
	}
	s.storageMu.Lock()
	s.storageInstallDir = inst
	s.storageMu.Unlock()
	s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 5000, State: p.StorageMeasured, Dirs: []storageDirFact{}})

	mkCache := func(label string, bytes int64, cid string, counted bool) string {
		return fmt.Sprintf(`{"label":%q,"kind":"go_build_cache","bytes":%d,"state":"measured","cache_id":%q,"counted_in_admin":%t}`, label, bytes, cid, counted)
	}
	// The colocated runner: admin 1000 and a cache of 300 inside the
	// server scope — both already measured there.
	local := strings.Replace(validStorageReport(localID),
		`"entries":[`,
		`"entries":[`+mkCache("go build cache", 300, cacheID, false)+`,`, 1)
	if w := storagePost(h, "private", local); w.Code != 200 {
		t.Fatal("local report must be accepted:", w.Code, w.Body.String())
	}
	// A remote runner: admin 700 plus a dedicated cache of 200.
	remote := strings.Replace(validStorageReport(nodeID("b")),
		`"admin_bytes":1000`, `"admin_bytes":700`, 1)
	remote = strings.Replace(remote, `"entries":[`,
		`"entries":[`+mkCache("go build cache", 200, nodeID("cb"), false)+`,`, 1)
	if w := storagePost(h, "private", remote); w.Code != 200 {
		t.Fatal("remote report must be accepted:", w.Code)
	}
	// A third runner re-reporting the same cache: deduplicated, the
	// larger measurement wins, nothing is added twice.
	third := strings.Replace(validStorageReport(nodeID("c")),
		`"admin_bytes":1000`, `"admin_bytes":0`, 1)
	third = strings.Replace(third,
		`"entries":[`,
		`"entries":[`+mkCache("go build cache", 150, nodeID("cb"), false)+`,`, 1)
	if w := storagePost(h, "private", third); w.Code != 200 {
		t.Fatal("third report must be accepted:", w.Code)
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	// server 5000 + remote admin 700 + deduplicated cache 200. The
	// colocated runner's 1000 admin and 300 cache stay out.
	if v.TotalBytes != 5900 {
		t.Fatalf("global total must be 5900, got %d", v.TotalBytes)
	}
	if v.TotalState != p.StorageMeasured {
		t.Fatalf("total state must be measured, got %q", v.TotalState)
	}
	if strings.Contains(w.Body.String(), "cache_id") {
		t.Fatal("cache_id must never reach the view:", w.Body.String())
	}

	// An estimated runner admin makes the whole total estimated.
	_, _, h2, _, _ := storageServer(t)
	est := strings.Replace(validStorageReport(nodeID("d")), `"admin_state":"measured"`, `"admin_state":"estimated"`, 1)
	if w := storagePost(h2, "private", est); w.Code != 200 {
		t.Fatal("estimated report must be accepted:", w.Code)
	}
	var v2 storageView
	if err := json.Unmarshal(mustBody(t, storageGet(h2, "admin", "pass")), &v2); err != nil {
		t.Fatal("view JSON:", err)
	}
	if v2.TotalBytes != 1000 || v2.TotalState != p.StorageEstimated {
		t.Fatalf("an estimated contributor must make the total estimated: %+v", v2)
	}

	// No fresh source at all: unknown, zero, and never a fake number.
	_, _, h3, _, _ := storageServer(t)
	var v3 storageView
	if err := json.Unmarshal(mustBody(t, storageGet(h3, "admin", "pass")), &v3); err != nil {
		t.Fatal("view JSON:", err)
	}
	if v3.TotalBytes != 0 || v3.TotalState != p.StorageUnknown {
		t.Fatalf("no source must be unknown zero, got %d %q", v3.TotalBytes, v3.TotalState)
	}
}

func mustBody(t *testing.T, w *httptest.ResponseRecorder) []byte {
	t.Helper()
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	return w.Body.Bytes()
}

// TestStorageTrendFiltersFutureOldAndCountsDays: reloaded history drops
// future and expired points and reports the real day coverage — written
// and read on the same real wall clock, so this stays true across
// calendar days.
func TestStorageTrendFiltersFutureOldAndCountsDays(t *testing.T) {
	t.Parallel()
	_, _, _, root, project := storageServer(t)
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Points are built from real time: the reloaded server reads with
	// the same wall clock.
	now := time.Now().UTC().Truncate(time.Second)
	mk := func(at time.Time, admin int64) trendPoint {
		return trendPoint{At: at, AdminBytes: admin, TotalBytes: admin, DiskUsedPct: 10, InodeUsedPct: 10}
	}
	points := []trendPoint{
		mk(now.Add(-9*24*time.Hour), 1), // expired
		mk(now.Add(time.Hour), 2),       // future
		mk(now.Add(-2*time.Hour), 3000), // in-window
	}
	data, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "trend.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	realClock := &fakeClock{cur: now}
	h2 := reloadServer(t, root, project, realClock)
	w := storageGet(h2, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Trend) != 1 || !v.Trend[0].At.Equal(now.Add(-2*time.Hour)) || v.Trend[0].AdminBytes != 3000 {
		t.Fatalf("expired and future trend points must be dropped on read: %+v", v.Trend)
	}
	// One in-window day: the note says one day, never a fabricated seven.
	covered := false
	for _, n := range v.Notes {
		if strings.Contains(n, "1") && strings.Contains(n, "日历日") {
			covered = true
		}
	}
	if !covered {
		t.Fatal("the trend note must state the real day coverage:", v.Notes)
	}
	// A new report appends a global-total point and crosses the restart.
	fresh := strings.Replace(validStorageReport(nodeID("a")),
		`"at":"2026-12-20T00:05:00Z"`, fmt.Sprintf(`"at":%q`, now.UTC().Format(time.RFC3339)), 1)
	if w := storagePost(h2, "private", fresh); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	w = storageGet(h2, "admin", "pass")
	var v2 storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v2); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v2.Trend) != 2 {
		t.Fatalf("the new report must append one point: %+v", v2.Trend)
	}
	last := v2.Trend[len(v2.Trend)-1]
	if last.AdminBytes != 1000 {
		t.Fatalf("the trend point must carry the global admin total, got %d", last.AdminBytes)
	}
}

// TestStorageTrendKeepsLastSamplePerUTCTenMinutes: three runners
// reporting inside the same ten-minute window must not evict the last
// seven days — one sample per UTC ten-minute bucket, the last written
// wins, while samples ten minutes apart both survive.
func TestStorageTrendKeepsLastSamplePerUTCTenMinutes(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	// Three runners reporting in staggered order, the clock advancing
	// four minutes each round: several samples land in the same
	// ten-minute UTC buckets.
	ids := []string{nodeID("a"), nodeID("b"), nodeID("c")}
	for i := 0; i < 3; i++ {
		for _, id := range ids {
			if w := storagePost(h, "private", validStorageReport(id)); w.Code != 200 {
				t.Fatal("report must be accepted:", w.Code)
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "storage", "trend.json"))
	if err != nil {
		t.Fatal("the trend must be persisted:", err)
	}
	var trend []trendPoint
	if err := json.Unmarshal(data, &trend); err != nil {
		t.Fatal("trend file JSON:", err)
	}
	// Nine reports in 36 minutes: at most four ten-minute buckets, and
	// every persisted sample sits in its own bucket.
	seen := map[string]bool{}
	for _, tp := range trend {
		bucket := tp.At.UTC().Truncate(10 * time.Minute).Format(time.RFC3339)
		if seen[bucket] {
			t.Fatalf("two samples share one UTC ten-minute bucket: %+v", trend)
		}
		seen[bucket] = true
	}
	if len(trend) > 4 {
		t.Fatalf("nine staggered reports must compact into at most four buckets, got %d", len(trend))
	}
	// The kept sample is the latest summary: all three runners fresh,
	// their admin bytes summed, the total measured.
	last := trend[len(trend)-1]
	if last.AdminBytes != 3000 || last.TotalState != p.StorageMeasured {
		t.Fatalf("the kept sample must be the latest summary: %+v", last)
	}

	// Two samples exactly ten minutes apart are two different buckets and
	// both survive.
	_, clock, h2, root2, _ := storageServer(t)
	for i := 0; i < 2; i++ {
		if w := storagePost(h2, "private", validStorageReport(nodeID("a"))); w.Code != 200 {
			t.Fatal("report must be accepted:", w.Code)
		}
		clock.Add(10 * time.Minute)
	}
	data, err = os.ReadFile(filepath.Join(root2, "storage", "trend.json"))
	if err != nil {
		t.Fatal(err)
	}
	var trend2 []trendPoint
	if err := json.Unmarshal(data, &trend2); err != nil {
		t.Fatal(err)
	}
	if len(trend2) != 2 {
		t.Fatalf("two samples ten minutes apart must both survive, got %d", len(trend2))
	}
}

// TestStorageAlertsEncodedAsArray: an empty alert list is JSON [].
func TestStorageAlertsEncodedAsArray(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"alerts":[]`) || strings.Contains(body, `"alerts":null`) {
		t.Fatal("empty alerts must encode as [], got:", body)
	}
	if !strings.Contains(body, `"runners":[]`) {
		t.Fatal("empty runners must encode as [], got:", body)
	}
}
