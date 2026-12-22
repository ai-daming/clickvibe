package server

// Ingest validation for the Runner storage report (#597): anchored
// states, strict bounds, per-kind label grammar, the anonymous cache_id
// rule, the fixed cause enum (sanitised, never free text) and the
// pass-through of the reclaim facts (freed bytes, truncation, last
// reclaim time). The cache_id itself never reaches any view.

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestStorageRejectsStateSuperstring pins the anchored state regex: the
// alternation must not let "measuredxyz" ride in as a valid state.
func TestStorageRejectsStateSuperstring(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	for _, frag := range []string{"measuredxyz", "estimatedx", "unknown-extra"} {
		body := strings.Replace(validStorageReport(nodeID("a")), `"admin_state":"measured"`, fmt.Sprintf(`"admin_state":%q`, frag), 1)
		if w := storagePost(h, "private", body); w.Code != 422 {
			t.Fatalf("state %q must be 422, got %d", frag, w.Code)
		}
	}
}

// TestStorageIngestBounds covers the strict validation: real times in
// order, a sane disk shape, bounded caps and the fixed cause enum.
func TestStorageIngestBounds(t *testing.T) {
	t.Parallel()
	_, clock, h, _, _ := storageServer(t)
	id := nodeID("a")

	post := func(body string) *httptest.ResponseRecorder { return storagePost(h, "private", body) }

	// Zero time.
	zero := strings.Replace(validStorageReport(id), `"at":"2026-12-20T00:05:00Z"`, `"at":"0001-01-01T00:00:00Z"`, 1)
	if w := post(zero); w.Code != 422 {
		t.Fatal("a zero report time must be 422:", w.Code)
	}
	// Baseline report, then an out-of-order one for the same runner.
	if w := post(validStorageReport(id)); w.Code != 200 {
		t.Fatal("baseline report must be accepted:", w.Code)
	}
	clock.Add(10 * time.Minute)
	older := strings.Replace(validStorageReport(id), `"at":"2026-12-20T00:05:00Z"`, `"at":"2026-12-20T00:04:00Z"`, 1)
	if w := post(older); w.Code != 422 {
		t.Fatal("an out-of-order report must be 422:", w.Code)
	}
	// Disk free larger than total, and inodes too.
	disk := strings.Replace(validStorageReport(id), `"free_bytes":90000000`, `"free_bytes":200000000`, 1)
	if w := post(disk); w.Code != 422 {
		t.Fatal("disk free > total must be 422:", w.Code)
	}
	inodes := strings.Replace(validStorageReport(id), `"inodes_free":90000`, `"inodes_free":200000`, 1)
	if w := post(inodes); w.Code != 422 {
		t.Fatal("inodes free > total must be 422:", w.Code)
	}
	// Negative freed bytes.
	neg := strings.Replace(validStorageReport(id), `"consecutive_failures":0`, `"consecutive_failures":0,"freed_bytes":-5`, 1)
	if w := post(neg); w.Code != 422 {
		t.Fatal("negative freed_bytes must be 422:", w.Code)
	}
	// A future last_reclaim_at is refused like any future-dated fact.
	lrFuture := strings.Replace(validStorageReport(id),
		`"consecutive_failures":0`,
		`"consecutive_failures":0,"last_reclaim_at":"2026-12-20T09:00:00Z"`, 1)
	if w := post(lrFuture); w.Code != 422 {
		t.Fatal("a far-future last_reclaim_at must be 422:", w.Code)
	}
	// Too many entries.
	many := strings.TrimSuffix(strings.Repeat(`{"label":"claim#ab12…","kind":"workspace","bytes":1,"state":"measured"},`, 129), ",")
	over := fmt.Sprintf(`{"id":%q,"at":"2026-12-20T00:05:00Z","admin_bytes":1000,"admin_state":"measured","consecutive_failures":0,"entries":[%s],"disk":{"state":"measured","total_bytes":100000000,"free_bytes":90000000,"inodes_total":100000,"inodes_free":90000}}`, id, many)
	if w := post(over); w.Code != 422 {
		t.Fatal("129 entries must be 422:", w.Code, w.Body.String())
	}
	// Runner cap: 33 distinct runners must refuse the 33rd. One runner
	// (id "a") is already stored above.
	for i := 0; i < 31; i++ {
		if w := post(validStorageReport(nodeID(fmt.Sprintf("r%d", i)))); w.Code != 200 {
			t.Fatalf("runner %d must be accepted: %d", i, w.Code)
		}
	}
	if w := post(validStorageReport(nodeID("overflow"))); w.Code != 422 {
		t.Fatal("the 33rd runner must be 422:", w.Code)
	}
}

// TestStorageCauseEnumSanitised: causes are mapped onto the fixed cause
// enum. A real Runner report whose diagnostic carries separators (a path,
// a URL) must not fail the whole collection, and the raw text must never
// reach the view — the fixed safe fallback is shown instead.
func TestStorageCauseEnumSanitised(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	raws := []string{
		"open /Users/secret/runtime/x: boom",
		"walk failed: https://host/x",
		"statfs /private/var/db failed",
		"48hex6789abcdef0123456789abcdef0123456789abcdef0123",
	}
	for i, raw := range raws {
		id := nodeID(fmt.Sprintf("c%d", i))
		body := strings.Replace(validStorageReport(id),
			`"consecutive_failures":0`,
			fmt.Sprintf(`"consecutive_failures":1,"last_failure":%q`, raw), 1)
		if w := storagePost(h, "private", body); w.Code != 200 {
			t.Fatalf("a real report with an unmapped cause must be accepted (id %d): %d %s", i, w.Code, w.Body.String())
		}
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	vb := w.Body.String()
	for _, raw := range raws {
		if strings.Contains(vb, raw) {
			t.Fatal("unmapped cause text leaked into the view:", raw)
		}
		if strings.Contains(vb, "secret") || strings.Contains(vb, "https://") || strings.Contains(vb, "/private/") {
			t.Fatal("raw path, host or credential text leaked into the view")
		}
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	// Each unmapped cause shows its fixed safe category: walk and statfs
	// faults are collection faults, never reclaim failures, and any other
	// unmapped text is the fixed collection-failed category.
	want := map[string]string{
		nodeID("c0"): "collection failed",
		nodeID("c1"): "walk failed",
		nodeID("c2"): "statfs failed",
		nodeID("c3"): "collection failed",
	}
	for _, r := range v.Runners {
		if r.ConsecutiveFailures >= 1 && r.LastFailure != want[r.ID] {
			t.Fatalf("cause must show its fixed safe category, got %q for %q", r.LastFailure, r.ID)
		}
	}
	// Known enum causes pass through unchanged.
	id := nodeID("known")
	body := strings.Replace(validStorageReport(id),
		`"consecutive_failures":0`,
		`"consecutive_failures":2,"last_failure":"reclaim failed: lock held"`, 1)
	if w := storagePost(h, "private", body); w.Code != 200 {
		t.Fatal("a known cause phrase must be accepted:", w.Code, w.Body.String())
	}
	w = storageGet(h, "admin", "pass")
	var v2 storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v2); err != nil {
		t.Fatal("view JSON:", err)
	}
	for _, r := range v2.Runners {
		if r.ID == id && r.LastFailure != "reclaim failed: lock held" {
			t.Fatalf("a known cause must pass through unchanged, got %q", r.LastFailure)
		}
	}
}

// TestStorageLabelsAndCacheID pins the per-kind label grammar and the
// anonymous cache_id rule: workspace labels are claim or session marks,
// the build cache label is fixed, and a cache_id is either empty or a
// real runner-shaped id. Anything else is refused.
func TestStorageLabelsAndCacheID(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	rep := func(label, kind, cacheID string) string {
		entry := fmt.Sprintf(`{"label":%q,"kind":%q,"bytes":10,"state":"measured"`, label, kind)
		if cacheID != "" {
			entry += fmt.Sprintf(`,"cache_id":%q,"counted_in_admin":true`, cacheID)
		}
		entry += "}"
		return strings.Replace(validStorageReport(nodeID("l")), `"entries":[`,
			`"entries":[`+entry+`,`, 1)
	}
	session := "session#" + strings.Repeat("ab", 16)
	ok := []string{
		rep("claim#ab12…", "workspace", ""),
		rep(session, "workspace", ""),
		rep("go build cache", "go_build_cache", nodeID("cache")),
		rep("runtime other", "runtime_other", ""),
	}
	for i, body := range ok {
		if w := storagePost(h, "private", body); w.Code != 200 {
			t.Fatalf("label case %d must be accepted: %d %s", i, w.Code, w.Body.String())
		}
	}
	bad := []string{
		rep("claim#zz12…", "workspace", ""),                       // not hex
		rep("claim#ab12", "workspace", ""),                        // missing ellipsis
		rep("go build cache-x", "go_build_cache", ""),             // fixed label only
		rep("my cache", "go_build_cache", ""),                     // fixed label only
		rep("tmp misc", "runtime_other", ""),                      // fixed label only
		rep("tmp misc", "runtime_other", "nothex"),                // cache_id must be runner-shaped
		rep("tmp misc", "runtime_other", strings.Repeat("a", 48)), // 48 hex is not a runner id
	}
	for i, body := range bad {
		if w := storagePost(h, "private", body); w.Code != 422 {
			t.Fatalf("label case %d must be 422: %d %s", i, w.Code, w.Body.String())
		}
	}
}

// TestStorageReclaimFactsPassthrough: the view really carries freed
// bytes, truncation and the last reclaim time, and never echoes the
// cache_id.
func TestStorageReclaimFactsPassthrough(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	id := nodeID("a")
	body := strings.Replace(validStorageReport(id),
		`"consecutive_failures":0`,
		`"consecutive_failures":0,"freed_bytes":4321,"truncated":true,"last_reclaim_at":"2026-12-20T00:04:00Z"`, 1)
	body = strings.Replace(body, `"entries":[`,
		`"entries":[{"label":"go build cache","kind":"go_build_cache","bytes":20,"state":"measured","cache_id":"`+id+`","counted_in_admin":true},`, 1)
	if w := storagePost(h, "private", body); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code, w.Body.String())
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Runners) != 1 {
		t.Fatal("one runner expected:", w.Body.String())
	}
	r := v.Runners[0]
	if r.FreedBytes == nil || *r.FreedBytes != 4321 {
		t.Fatalf("freed_bytes must pass through: %+v", r)
	}
	if !r.Truncated {
		t.Fatal("truncated must pass through")
	}
	if r.LastReclaimAt == nil || !r.LastReclaimAt.Equal(time.Date(2026, 12, 20, 0, 4, 0, 0, time.UTC)) {
		t.Fatalf("last_reclaim_at must pass through: %+v", r.LastReclaimAt)
	}
	if strings.Contains(w.Body.String(), id+`"`+`,`) && strings.Contains(w.Body.String(), "cache_id") {
		t.Fatal("the cache_id must never be echoed back:", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"cache_id"`) {
		t.Fatal("cache_id must not appear anywhere in the view:", w.Body.String())
	}
}

// TestStorageRetentionPreviewFieldsPassthrough: the Runner's preview
// fields (reliable earliest reclaim time and estimated bytes) and its
// team_diagnostics kind pass through validation and the view unchanged,
// fixed retention reasons are not remapped to a collection fault, and
// malformed times/bytes/labels are refused.
func TestStorageRetentionPreviewFieldsPassthrough(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	id := nodeID("a")
	session := "session#" + strings.Repeat("ab", 16)
	entries := fmt.Sprintf(`[
		{"label":"claim#ab12…","kind":"workspace","bytes":500,"state":"measured","age_seconds":60,"confirmed_dead":true,"reason":"confirmed dead claim: workspace reclaimable","eligible_at":"2026-12-20T00:06:00Z","estimated_bytes":500},
		{"label":%q,"kind":"team_diagnostics","bytes":80,"state":"measured","age_seconds":120,"confirmed_dead":false,"reason":"temporary team diagnostics past retention","eligible_at":"2026-12-20T00:04:00Z","estimated_bytes":80},
		{"label":"runtime other","kind":"runtime_other","bytes":10,"state":"measured","age_seconds":0,"confirmed_dead":false,"reason":"temporary team diagnostics have no reliable time"}
	]`, session)
	body := strings.Replace(validStorageReport(id), `"entries":[
			{"label":"claim#ab12…","kind":"workspace","bytes":500,"state":"measured","age_seconds":60,"confirmed_dead":false}
		]`, `"entries":`+entries, 1)
	if w := storagePost(h, "private", body); w.Code != 200 {
		t.Fatalf("report with preview fields must be accepted: %d %s", w.Code, w.Body.String())
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Runners) != 1 {
		t.Fatalf("one runner expected: %s", w.Body.String())
	}
	r := v.Runners[0]
	if len(r.Workspaces) != 1 {
		t.Fatalf("workspace missing: %+v", r.Workspaces)
	}
	ws := r.Workspaces[0]
	if ws.EligibleAt == nil || !ws.EligibleAt.Equal(time.Date(2026, 12, 20, 0, 6, 0, 0, time.UTC)) {
		t.Fatalf("workspace eligible_at must pass through: %+v", ws)
	}
	if ws.EstimatedBytes == nil || *ws.EstimatedBytes != 500 {
		t.Fatalf("workspace estimated_bytes must pass through: %+v", ws)
	}
	if ws.Reason != "confirmed dead claim: workspace reclaimable" {
		t.Fatalf("workspace fixed reason must not be remapped: %q", ws.Reason)
	}
	foundDiag := false
	for _, e := range r.Other {
		if e.Kind == p.StorageTeamDiagnostics {
			foundDiag = true
			if e.Label != session {
				t.Fatalf("team diagnostics label changed: %q", e.Label)
			}
			if e.EligibleAt == nil || !e.EligibleAt.Equal(time.Date(2026, 12, 20, 0, 4, 0, 0, time.UTC)) {
				t.Fatalf("team diagnostics eligible_at must pass through: %+v", e)
			}
			if e.EstimatedBytes == nil || *e.EstimatedBytes != 80 {
				t.Fatalf("team diagnostics estimated_bytes must pass through: %+v", e)
			}
			if e.Reason != "temporary team diagnostics past retention" {
				t.Fatalf("team diagnostics fixed reason must not be remapped: %q", e.Reason)
			}
		}
	}
	if !foundDiag {
		t.Fatalf("team_diagnostics entry missing from other: %+v", r.Other)
	}

	bad := []string{
		// Zero eligible time is not a reliable time.
		strings.Replace(entries, `"eligible_at":"2026-12-20T00:06:00Z"`, `"eligible_at":"0001-01-01T00:00:00Z"`, 1),
		// Negative estimated bytes.
		strings.Replace(entries, `"estimated_bytes":500`, `"estimated_bytes":-1`, 1),
		// team_diagnostics uses the session-mark label grammar only.
		strings.Replace(entries, session, `"claim#ab12…"`, 1),
	}
	for i, es := range bad {
		body := strings.Replace(validStorageReport(nodeID(fmt.Sprintf("bad%d", i))), `"entries":[
			{"label":"claim#ab12…","kind":"workspace","bytes":500,"state":"measured","age_seconds":60,"confirmed_dead":false}
		]`, `"entries":`+es, 1)
		if w := storagePost(h, "private", body); w.Code != 422 {
			t.Fatalf("malformed preview case %d must be 422: %d %s", i, w.Code, w.Body.String())
		}
	}
}

func TestStorageFreshnessUsesServerReceipt(t *testing.T) {
	t.Parallel()
	_, clock, h, _, _ := storageServer(t)
	for index, source := range []string{"2026-12-19T12:00:00-08:00", "2026-12-20T12:00:00+08:00"} {
		id := nodeID(fmt.Sprintf("skew%d", index))
		body := strings.Replace(validStorageReport(id), "2026-12-20T00:05:00Z", source, 1)
		if w := storagePost(h, "private", body); w.Code != 200 {
			t.Fatalf("clock-skewed report: %d %s", w.Code, w.Body.String())
		}
	}
	fresh := storageGet(h, "admin", "pass")
	if strings.Count(fresh.Body.String(), `"stale":false`) < 2 {
		t.Fatalf("both reports must be fresh at receipt: %s", fresh.Body.String())
	}
	clock.Add(storageStaleAfter + time.Second)
	stale := storageGet(h, "admin", "pass")
	if strings.Count(stale.Body.String(), `"stale":true`) < 2 {
		t.Fatalf("both reports must age by the Server clock: %s", stale.Body.String())
	}
}
