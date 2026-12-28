package server

// Storage & reclaim observation (#597): the Runner posts one bounded
// StorageReport per collection to POST /api/v1/exec/storage, the Server
// keeps a bounded 7-day trend under its data dir and answers the
// authenticated read-only GET /api/storage with totals, reclaim facts,
// trend and threshold alerts. A GET never writes; unknown projects never
// appear; failures are queryable without ever touching delivery.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func storageServer(t *testing.T) (*Server, *fakeClock, http.Handler, string, p.Project) {
	t.Helper()
	s, _, project, root := setup(t, false)
	// The console login gate is enabled so view-auth assertions keep their
	// force; the exec bearer routes are unaffected by the console gate.
	s.EnableConsoleLogin()
	clock := newClock()
	s.now = clock.Now
	return s, clock, s.Handler("private", "admin", "pass", &deskProbe{}), root, project
}

// reloadServer starts a fresh Server process on the same logical clock
// as the writer, so a fixture never mixes a fake writing clock with a
// real reading clock.
func reloadServer(t *testing.T, root string, project p.Project, clock *fakeClock) http.Handler {
	t.Helper()
	f := &fixture{base: seed.base}
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal("reload:", err)
	}
	if clock != nil {
		s2.now = clock.Now
	}
	return s2.Handler("private", "admin", "pass", &deskProbe{})
}

func storagePost(h http.Handler, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/v1/exec/storage", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func storageGet(h http.Handler, user, pw string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/api/storage", nil)
	if user != "" {
		r.SetBasicAuth(user, pw)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func validStorageReport(id string) string {
	return fmt.Sprintf(`{
		"id":%q,
		"at":"2026-12-20T00:05:00Z",
		"admin_bytes":1000,
		"admin_state":"measured",
		"consecutive_failures":0,
		"entries":[
			{"label":"claim#ab12…","kind":"workspace","bytes":500,"state":"measured","age_seconds":60,"confirmed_dead":false}
		],
		"disk":{"state":"measured","total_bytes":100000000,"free_bytes":90000000,"inodes_total":100000,"inodes_free":90000}
	}`, id)
}

func TestStorageReportAuthAndValidation(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	id := nodeID("a")
	if w := storagePost(h, "", validStorageReport(id)); w.Code != 401 {
		t.Fatal("storage without a bearer must be 401:", w.Code)
	}
	if w := storagePost(h, "wrong", validStorageReport(id)); w.Code != 401 {
		t.Fatal("storage with a wrong bearer must be 401:", w.Code)
	}
	if w := storagePost(h, "private", validStorageReport(id)); w.Code != 200 {
		t.Fatal("valid storage report must be accepted:", w.Code, w.Body.String())
	}
	for _, body := range []string{
		"not json",
		`{"id":"` + id + `","extra":1}`,
		`{"id":"` + id + `"}`,
		`{"id":"ZZZZ","at":"2026-12-20T00:05:00Z","admin_bytes":1,"admin_state":"measured"}`,
		fmt.Sprintf(`{"id":%q,"at":"2026-12-20T00:05:00Z","admin_bytes":-1,"admin_state":"measured"}`, id),
		fmt.Sprintf(`{"id":%q,"at":"2026-12-20T00:05:00Z","admin_bytes":1,"admin_state":"bogus"}`, id),
		fmt.Sprintf(`{"id":%q,"at":"2026-12-20T00:05:00Z","admin_bytes":1,"admin_state":"measured","entries":[{"label":"a/b","kind":"workspace","bytes":1,"state":"measured"}]}`, id),
	} {
		if w := storagePost(h, "private", body); w.Code != 422 {
			t.Fatalf("malformed storage report %s must be 422: %d", body, w.Code)
		}
	}
}

func TestStorageViewAuthAndReportVisible(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	id := nodeID("a")
	if w := storageGet(h, "", ""); w.Code != 401 {
		t.Fatal("storage view without credentials must be 401:", w.Code)
	}
	if w := storageGet(h, "admin", "wrong"); w.Code != 401 {
		t.Fatal("storage view with wrong credentials must be 401:", w.Code)
	}
	if w := storagePost(h, "private", validStorageReport(id)); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET /api/storage must be 200:", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatal("the storage view must never be cached:", cc)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("storage view JSON:", err)
	}
	if len(v.Runners) != 1 || v.Runners[0].ID != id {
		t.Fatal("the reported runner must be visible:", w.Body.String())
	}
	if v.Runners[0].AdminBytes != 1000 || len(v.Runners[0].Workspaces) != 1 {
		t.Fatal("the report's facts must survive the round trip")
	}
	if !strings.Contains(w.Body.String(), "claim#ab12") {
		t.Fatal("workspace label missing")
	}
}

// TestStorageGetNeverWrites proves the read path is pure: a GET leaves the
// data dir byte-identical.
func TestStorageGetNeverWrites(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	if w := storagePost(h, "private", validStorageReport(nodeID("a"))); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	before := snapshotTree(t, root)
	if w := storageGet(h, "admin", "pass"); w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	if after := snapshotTree(t, root); len(before) != len(after) || fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("a GET must never write: before %d entries, after %d entries or changed content", len(before), len(after))
	}
}

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal("walk:", err)
	}
	return out
}

func writeReclaimFact(t *testing.T, root, name, project, at string, failures int) {
	t.Helper()
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{%q:{"at":%q,"freed_bytes":12345,"reclaimable_bytes":null,"consecutive_failures":%d,"reason":"ok"}}`, project, at, failures)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestStorageViewReclaimFactsFilteredAndStale(t *testing.T) {
	t.Parallel()
	_, clock, h, root, _ := storageServer(t)
	project := "demo"
	now := clock.Now()
	fresh := now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)
	old := now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)
	writeReclaimFact(t, root, "git.json", project, fresh, 0)
	// #598: deploy.json is one top-level fact object, ten days old.
	if err := os.MkdirAll(filepath.Join(root, "storage"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "storage", "deploy.json"), []byte(fmt.Sprintf(
		`{"at":%q,"freed_bytes":12345,"reclaimable_bytes":null,"consecutive_failures":0,"reason":"ok"}`, old)), 0600); err != nil {
		t.Fatal(err)
	}

	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "escaped") {
		t.Fatal("an unknown project key must never reach the view:", body)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	gf, ok := v.Git[project]
	if !ok || gf.FreedBytes == nil || *gf.FreedBytes != 12345 || gf.Stale {
		t.Fatal("fresh git fact must be visible and not stale:", body)
	}
	if v.Deploy == nil || !v.Deploy.Stale {
		t.Fatal("a ten-day-old deploy fact must be marked stale:", body)
	}
}

func TestStorageAlertThresholds(t *testing.T) {
	t.Parallel()
	base := func() string {
		return validStorageReport(nodeID("a"))
	}
	alertKinds := func(t *testing.T, h http.Handler) map[string]bool {
		t.Helper()
		w := storageGet(h, "admin", "pass")
		if w.Code != 200 {
			t.Fatal("GET must be 200:", w.Code)
		}
		var v storageView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		kinds := map[string]bool{}
		for _, a := range v.Alerts {
			kinds[a.Kind] = true
		}
		return kinds
	}

	t.Run("workspace over 5GiB alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"bytes":500`, fmt.Sprintf(`"bytes":%d`, 5<<30+1), 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["workspace"] {
			t.Fatal("a workspace over 5 GiB must alert")
		}
	})
	t.Run("workspace at exactly 5GiB does not alert", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"bytes":500`, fmt.Sprintf(`"bytes":%d`, 5<<30), 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if alertKinds(t, h)["workspace"] {
			t.Fatal("exactly 5 GiB is not over the threshold")
		}
	})
	t.Run("build cache over 10GiB alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"entries":[`,
			fmt.Sprintf(`"entries":[{"label":"go build cache","kind":"go_build_cache","bytes":%d,"state":"measured"},`, 10<<30+1), 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["build_cache"] {
			t.Fatal("a build cache over 10 GiB must alert")
		}
	})
	t.Run("admin total over 30GiB alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"admin_bytes":1000`, fmt.Sprintf(`"admin_bytes":%d`, 30<<30+1), 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["admin_total"] {
			t.Fatal("an admin dir over 30 GiB must alert")
		}
	})
	t.Run("confirmed dead residue over 2h alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"age_seconds":60,"confirmed_dead":false`, `"age_seconds":7201,"confirmed_dead":true`, 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["dead_residue"] {
			t.Fatal("confirmed dead residue over 2h must alert")
		}
	})
	t.Run("dead residue within 2h or active does not alert", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		for _, frag := range []string{
			`"age_seconds":7199,"confirmed_dead":true`,
			`"age_seconds":7201,"confirmed_dead":false`,
		} {
			rep := strings.Replace(base(), `"age_seconds":60,"confirmed_dead":false`, frag, 1)
			if w := storagePost(h, "private", rep); w.Code != 200 {
				t.Fatal("report:", w.Code)
			}
			if alertKinds(t, h)["dead_residue"] {
				t.Fatalf("fragment %s must not alert dead_residue", frag)
			}
		}
	})
	t.Run("three consecutive reclaim failures alert", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"consecutive_failures":0`, `"consecutive_failures":3`, 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["reclaim_failures"] {
			t.Fatal("three consecutive reclaim failures must alert")
		}
	})
	t.Run("disk over 80 percent alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"free_bytes":90000000`, `"free_bytes":19999999`, 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["disk"] {
			t.Fatal("disk usage over 80%% must alert")
		}
	})
	t.Run("inode over 80 percent alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		rep := strings.Replace(base(), `"inodes_free":90000`, `"inodes_free":19999`, 1)
		if w := storagePost(h, "private", rep); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if !alertKinds(t, h)["disk"] {
			t.Fatal("inode usage over 80%% must alert")
		}
	})
	t.Run("healthy report has no alerts", func(t *testing.T) {
		_, _, h, _, _ := storageServer(t)
		if w := storagePost(h, "private", base()); w.Code != 200 {
			t.Fatal("report:", w.Code)
		}
		if kinds := alertKinds(t, h); len(kinds) != 0 {
			t.Fatal("a healthy report must produce no alerts:", kinds)
		}
	})
}

func TestStorageStaleRunnerMarked(t *testing.T) {
	t.Parallel()
	_, clock, h, _, _ := storageServer(t)
	if w := storagePost(h, "private", validStorageReport(nodeID("a"))); w.Code != 200 {
		t.Fatal("report:", w.Code)
	}
	clock.Add(40 * time.Minute)
	w := storageGet(h, "admin", "pass")
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if !v.Runners[0].Stale {
		t.Fatal("a silent runner's storage facts must be marked stale")
	}
}

// The alert details must render numbers faithfully: the previous
// zero-stripping formatter turned 30 GiB into "3 GiB" and 100% into
// "1%", inventing alerts that named the wrong threshold. Capacity and
// percent alerts speak natural Chinese: 实测 …，超过 ….
func TestStorageAlertDetailFaithfulNumbers(t *testing.T) {
	t.Parallel()
	if got := fmtGiB(30 << 30); got != "30 GiB" {
		t.Fatal("fmtGiB(30 GiB):", got)
	}
	if got := fmtGiB(0); got != "0 GiB" {
		t.Fatal("fmtGiB(0):", got)
	}
	if got := fmtGiB(35 << 30); got != "35 GiB" {
		t.Fatal("fmtGiB(35 GiB):", got)
	}
	if got := fmtPct(100); got != "100%" {
		t.Fatal("fmtPct(100):", got)
	}
	if got := fmtPct(85.5); got != "85.5%" {
		t.Fatal("fmtPct(85.5):", got)
	}
	if got := fmtPct(80); got != "80%" {
		t.Fatal("fmtPct(80):", got)
	}
	if got := fmtPct(80.0000001); !strings.HasPrefix(got, "80.000000") {
		t.Fatal("fmtPct barely over 80 must keep the difference:", got)
	}

	find := func(t *testing.T, alerts []storageAlert, kind string) string {
		t.Helper()
		for _, a := range alerts {
			if a.Kind == kind {
				return a.Detail
			}
		}
		t.Fatalf("no %s alert among %+v", kind, alerts)
		return ""
	}
	now := time.Now()

	// 35 GiB measured total over the 30 GiB admin threshold.
	alerts := storageAlerts(nil, storageSummary{TotalBytes: 35 << 30, TotalState: p.StorageMeasured}, nil, nil, nil, now)
	if d := find(t, alerts, "admin_total"); d != "实测 35 GiB，超过 30 GiB" {
		t.Fatal("admin_total detail:", d)
	}

	// 11 GiB measured build cache over the 10 GiB threshold.
	r := runnerStorageView{ID: "aaaa", Disk: p.StorageDisk{State: p.StorageUnknown},
		BuildCache: &p.StorageEntry{Label: storageCacheLabel, Kind: p.StorageGoBuildCache,
			Bytes: 11 << 30, State: p.StorageMeasured}}
	alerts = storageAlerts([]runnerStorageView{r}, storageSummary{}, nil, nil, nil, now)
	if d := find(t, alerts, "build_cache"); d != "实测 11 GiB，超过 10 GiB" {
		t.Fatal("build_cache detail:", d)
	}

	// 5 GiB + 1 byte workspace: the tiny excess must be visible, never
	// collapsed into the threshold itself.
	r.Workspaces = []p.StorageEntry{{Label: "session#" + strings.Repeat("ab", 16),
		Kind: p.StorageWorkspace, Bytes: 5<<30 + 1, State: p.StorageMeasured}}
	alerts = storageAlerts([]runnerStorageView{r}, storageSummary{}, nil, nil, nil, now)
	d := find(t, alerts, "workspace")
	if !strings.HasPrefix(d, "实测 5.000000000") || !strings.Contains(d, "超过 5 GiB") {
		t.Fatal("workspace detail must keep the exact excess:", d)
	}

	// 100% full disk: "100%", never "1%".
	r2 := runnerStorageView{ID: "bbbb", Disk: p.StorageDisk{State: p.StorageMeasured,
		TotalBytes: 200, FreeBytes: 0, InodesTotal: 10, InodesFree: 10}}
	alerts = storageAlerts([]runnerStorageView{r2}, storageSummary{}, nil, nil, nil, now)
	if d := find(t, alerts, "disk"); !strings.Contains(d, "实测 100%，超过 80%") {
		t.Fatal("disk 100% detail:", d)
	}

	// 85.5% used inodes: one decimal, faithful.
	r3 := runnerStorageView{ID: "cccc", Disk: p.StorageDisk{State: p.StorageMeasured,
		TotalBytes: 100, FreeBytes: 100, InodesTotal: 200, InodesFree: 29}}
	alerts = storageAlerts([]runnerStorageView{r3}, storageSummary{}, nil, nil, nil, now)
	if d := find(t, alerts, "disk"); !strings.Contains(d, "实测 85.5%，超过 80%") {
		t.Fatal("inode 85.5% detail:", d)
	}
}
