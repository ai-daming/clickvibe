package server

// Issue #1082 Server-side coverage of the per-Runner custom-path
// configuration: the admin GET/PUT entries (full replacement), the dedicated
// "heartbeat-paths" exec operation, the revision-matched retest wait, and
// every failure diagnostic. The fixture is literal HTTP payloads — no Runner
// process, no CLI probe — and the retest wait is shrunk through the
// injectable s.pathProbeWait / s.pathProbePoll instead of real timeouts.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pathTestServer wires a test Server with the retest wait shrunk to real
// milliseconds, so failure paths conclude quickly instead of waiting for the
// production window.
func pathTestServer(t *testing.T) (*Server, *fakeClock, http.Handler) {
	t.Helper()
	s, _, _, _ := setup(t, false)
	clock := newClock()
	s.now = clock.Now
	s.pathProbeWait = 400 * time.Millisecond
	s.pathProbePoll = 5 * time.Millisecond
	h := s.Handler("exec-secret", "admin", "pass", &deskProbe{})
	return s, clock, h
}

func pathExecPost(t *testing.T, h http.Handler, op, id string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", execPath+op, strings.NewReader(string(raw)))
	r.Header.Set("Authorization", "Bearer exec-secret")
	if id != "" {
		r.Header.Set("X-ClickVibe-Runner-ID", id)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func pathAdminRequest(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func pathPut(t *testing.T, h http.Handler, id, body string) *httptest.ResponseRecorder {
	return pathAdminRequest(t, h, "PUT", "/api/runners/paths/"+id, body)
}

func pathPutAsync(t *testing.T, h http.Handler, id, body string) <-chan RunnerPathWriteResult {
	t.Helper()
	done := make(chan RunnerPathWriteResult, 1)
	go func() {
		w := pathPut(t, h, id, body)
		var res RunnerPathWriteResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Errorf("PUT %s: %v (%s)", id, err, w.Body.String())
			return
		}
		done <- res
	}()
	return done
}

// pathSavedRevision waits until the save has committed a revision and hands
// it to the concurrently running report poster.
func pathSavedRevision(t *testing.T, s *Server, id string) int64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cfg, _, err := s.GetRunnerPaths(id)
		if err == nil && cfg.Revision > 0 {
			return cfg.Revision
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("save never committed a revision")
	return 0
}

// pathHeartbeat makes the Runner known and online, declaring path support.
func pathHeartbeat(t *testing.T, h http.Handler, id, started string) *httptest.ResponseRecorder {
	t.Helper()
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: mustTime(t, started), PathsSupport: p.PathPushSupportV1}
	return pathExecPost(t, h, "heartbeat", "", snap)
}

func pathReport(t *testing.T, rev int64, obs ...p.PathObservation) p.RemotePathReport {
	t.Helper()
	return p.RemotePathReport{Revision: rev, Results: obs}
}

func decodeHeartbeatPathsResponse(t *testing.T, w *httptest.ResponseRecorder) p.HeartbeatPathsResponse {
	t.Helper()
	var resp p.HeartbeatPathsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("heartbeat-paths response: %v (%s)", err, w.Body.String())
	}
	return resp
}

// TestRunnerPathsAdminRoundTripAndFullReplacement1082 covers the admin
// entry: a write adds both kinds in one call, the GET answers the stored
// configuration, and a second write replaces the whole set (add and delete
// in the same call) with a strictly increasing revision.
func TestRunnerPathsAdminRoundTripAndFullReplacement1082(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-admin-roundtrip")

	// A never-configured Runner reads as an empty fact, not an error.
	if w := pathAdminRequest(t, h, "GET", "/api/runners/paths/"+id, ""); w.Code != http.StatusOK {
		t.Fatalf("initial GET: %d %s", w.Code, w.Body.String())
	}

	w := pathPut(t, h, id, `{"paths":[
		{"kind":"toolchain","path":"/opt/custom/bin"},
		{"kind":"cli","path":"~/tools/pi/bin"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("first PUT: %d %s", w.Code, w.Body.String())
	}
	var first RunnerPathWriteResult
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Revision <= 0 || first.Status != pathStatusOffline || first.Diagnostic == "" || len(first.Results) != 0 {
		t.Fatalf("first save must be an explicit offline fact: %+v", first)
	}

	// The stored configuration keeps the input order and per-kind indexes.
	cfg, _, err := s.GetRunnerPaths(id)
	if err != nil || cfg.Revision != first.Revision || len(cfg.Paths) != 2 ||
		cfg.Paths[0].Kind != p.PathKindToolchain || cfg.Paths[0].Index != 0 ||
		cfg.Paths[1].Kind != p.PathKindCLI || cfg.Paths[1].Index != 0 {
		t.Fatalf("stored configuration: %+v %+v", cfg, err)
	}

	// Full replacement: the toolchain path is deleted and a new cli path is
	// added in the same call, under a strictly increasing revision.
	w = pathPut(t, h, id, `{"paths":[{"kind":"cli","path":"/usr/local/bin"}]}`)
	var second RunnerPathWriteResult
	if err := json.Unmarshal(w.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Revision != first.Revision+1 || second.Status != pathStatusOffline {
		t.Fatalf("replacement save: %+v then %+v", first, second)
	}
	cfg, _, err = s.GetRunnerPaths(id)
	if err != nil || len(cfg.Paths) != 1 || cfg.Paths[0].Path != "/usr/local/bin" || cfg.Paths[0].Kind != p.PathKindCLI {
		t.Fatalf("replacement must be authoritative: %+v %+v", cfg, err)
	}
}

// TestRunnerPathsOfflinePersistenceAndDownlink1082 proves the offline save
// path: the configuration commits for an unknown/offline Runner with an
// explicit offline diagnostic, survives, and is delivered verbatim on the
// Runner's first heartbeat-paths contact after it comes online.
func TestRunnerPathsOfflinePersistenceAndDownlink1082(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-offline-downlink")

	w := pathPut(t, h, id, `{"paths":[{"kind":"toolchain","path":"/opt/jdk/bin"}]}`)
	var res RunnerPathWriteResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || res.Status != pathStatusOffline || res.Diagnostic == "" || len(res.Results) != 0 {
		t.Fatalf("offline save must diagnose, never fake a probe: %d %+v", w.Code, res)
	}
	// The durable file really holds the configuration: a restart (a fresh
	// process reading the same root) restores it.
	raw, err := os.ReadFile(s.runnerPathsPath())
	if err != nil {
		t.Fatal(err)
	}
	var disk runnerPathsFile
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Revision != res.Revision || len(disk.Runners[id].Paths) != 1 || disk.Runners[id].Paths[0].Path != "/opt/jdk/bin" {
		t.Fatalf("durable file lost the configuration: %s", raw)
	}

	// The Runner comes online and asks on its first path heartbeat: the
	// persisted configuration arrives as the authoritative downlink.
	if w := pathHeartbeat(t, h, id, "2026-12-20T00:00:00Z"); w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
	}
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: mustTime(t, "2026-12-20T00:00:00Z"), PathsSupport: p.PathPushSupportV1}
	resp := decodeHeartbeatPathsResponse(t, pathExecPost(t, h, "heartbeat-paths", id, snap))
	if resp.ExpectedPaths == nil || resp.ExpectedPaths.Revision != res.Revision || len(resp.ExpectedPaths.Paths) != 1 || resp.ExpectedPaths.Paths[0].Path != "/opt/jdk/bin" {
		t.Fatalf("downlink lost the persisted configuration: %+v", resp)
	}

	// The Runner confirms probing under that revision: the next beat answers
	// no update, the field omitted.
	report := pathReport(t, res.Revision, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable})
	snap.RemotePaths = &report
	resp = decodeHeartbeatPathsResponse(t, pathExecPost(t, h, "heartbeat-paths", id, snap))
	if resp.ExpectedPaths != nil {
		t.Fatalf("confirmed revision must answer no update: %+v", resp)
	}
}

// TestRunnerPathsRetestWaitProbed1082 covers the happy retest wait: the save
// blocks until the Runner's report matches the saved revision completely and
// then answers probed with the exact observations.
func TestRunnerPathsRetestWaitProbed1082(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-retest-probed")
	if w := pathHeartbeat(t, h, id, "2026-12-20T00:00:00Z"); w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
	}

	done := pathPutAsync(t, h, id, `{"paths":[{"kind":"toolchain","path":"/opt/bin"},{"kind":"cli","path":"/cli/bin"}]}`)
	rev := pathSavedRevision(t, s, id)

	// The Runner probes both pushed paths and reports under the saved
	// revision through the real exec route.
	report := pathReport(t, rev,
		p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable, Tools: []p.PathTool{{Name: "java", Version: "21"}}},
		p.PathObservation{Kind: p.PathKindCLI, Index: 0, State: p.ObservationUnavailable, Reason: p.CLIReasonPathInvalid},
	)
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: mustTime(t, "2026-12-20T00:00:00Z"), PathsSupport: p.PathPushSupportV1, RemotePaths: &report}
	if w := pathExecPost(t, h, "heartbeat-paths", id, snap); w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	res := <-done
	if res.Status != pathStatusProbed || res.Diagnostic != "" || len(res.Results) != 2 {
		t.Fatalf("probed save: %+v", res)
	}
	if res.Results[0].Kind != p.PathKindToolchain || res.Results[1].Reason != p.CLIReasonPathInvalid {
		t.Fatalf("results must be the report's observations: %+v", res.Results)
	}
}

// TestRunnerPathsWaitTimeoutAndIncompleteReport1082 covers both timeout
// diagnostics: a report that omits one expected index, and one that never
// arrives at all. Neither ever answers probed — an omitted result is not a
// pass.
func TestRunnerPathsWaitTimeoutAndIncompleteReport1082(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-retest-incomplete")
	if w := pathHeartbeat(t, h, id, "2026-12-20T00:00:00Z"); w.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", w.Code, w.Body.String())
	}

	done := pathPutAsync(t, h, id, `{"paths":[{"kind":"toolchain","path":"/opt/bin"},{"kind":"cli","path":"/cli/bin"}]}`)
	rev := pathSavedRevision(t, s, id)

	// The Runner reports under the right revision but omits the cli index.
	report := pathReport(t, rev, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable})
	snap := p.RunnerSnapshot{ID: id, Version: "dev", Capacity: 1, StartedAt: mustTime(t, "2026-12-20T00:00:00Z"), PathsSupport: p.PathPushSupportV1, RemotePaths: &report}
	if w := pathExecPost(t, h, "heartbeat-paths", id, snap); w.Code != http.StatusOK {
		t.Fatalf("incomplete report: %d %s", w.Code, w.Body.String())
	}
	res := <-done
	if res.Status != pathStatusTimeout || res.Diagnostic == "" || len(res.Results) != 0 {
		t.Fatalf("incomplete report must time out with a diagnostic, never pass: %+v", res)
	}

	// A later save with no report at all times out with the plain diagnostic.
	w := pathPut(t, h, id, `{"paths":[{"kind":"toolchain","path":"/opt/bin2"}]}`)
	var res2 RunnerPathWriteResult
	if err := json.Unmarshal(w.Body.Bytes(), &res2); err != nil {
		t.Fatal(err)
	}
	if res2.Status != pathStatusTimeout || res2.Diagnostic == "" || res2.Revision != rev+1 {
		t.Fatalf("plain timeout save: %+v", res2)
	}
}

// TestRunnerPathsInvalidPathRefused1082: an invalid path is refused before
// storage and never reaches a Runner downlink.
func TestRunnerPathsInvalidPathRefused1082(t *testing.T) {
	t.Parallel()
	s, _, h := pathTestServer(t)
	id := nodeID("paths-invalid-refused")
	for _, body := range []string{
		`{"paths":[{"kind":"bogus","path":"/opt/bin"}]}`,
		`{"paths":[{"kind":"toolchain","path":""}]}`,
		`{"paths":[{"kind":"toolchain","path":"` + strings.Repeat("x", 600) + `"}]}`,
	} {
		if w := pathPut(t, h, id, body); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid path must be refused: %d %s (%s)", w.Code, w.Body.String(), body)
		}
	}
	// Nothing was stored and no revision was consumed.
	cfg, _, err := s.GetRunnerPaths(id)
	if err != nil || cfg.Revision != 0 || len(cfg.Paths) != 0 {
		t.Fatalf("refused saves must not persist: %+v %+v", cfg, err)
	}
}

// TestRunnerPathsAdminRequired1082: both reads and writes need the verified
// admin stamp; an open-console visitor is refused with 401.
func TestRunnerPathsAdminRequired1082(t *testing.T) {
	t.Parallel()
	_, _, h := pathTestServer(t)
	id := nodeID("paths-admin-gate")
	r := httptest.NewRequest("GET", "/api/runners/paths/"+id, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("visitor read: %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest("PUT", "/api/runners/paths/"+id, strings.NewReader(`{"paths":[]}`))
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("visitor write: %d %s", w.Code, w.Body.String())
	}
}

// TestRunnerPathsReportValidationAndIsolation1082 covers the uplink guards:
// header/body id cross-check, marker-less reports refused, credentials
// refused, stale-revision and foreign-runner reports never satisfy a save,
// and the legacy heartbeat routes keep not receiving remote paths (and the
// status view never shows them).
func TestRunnerPathsReportValidationAndIsolation1082(t *testing.T) {
	t.Parallel()
	s, clock, h := pathTestServer(t)
	a := nodeID("paths-isolation-a")
	b := nodeID("paths-isolation-b")
	// A first offline save (before any heartbeat) lifts the revision counter,
	// so the stale-revision probe below stays a positive revision.
	if w := pathPut(t, h, a, `{"paths":[]}`); w.Code != http.StatusOK {
		t.Fatalf("pre save: %d %s", w.Code, w.Body.String())
	}
	for _, id := range []string{a, b} {
		if w := pathHeartbeat(t, h, id, "2026-12-20T00:00:00Z"); w.Code != http.StatusOK {
			t.Fatalf("heartbeat %s: %d %s", id, w.Code, w.Body.String())
		}
	}

	base := func() p.RunnerSnapshot {
		return p.RunnerSnapshot{ID: a, Version: "dev", Capacity: 1, StartedAt: mustTime(t, "2026-12-20T00:00:00Z"), PathsSupport: p.PathPushSupportV1}
	}

	// Header and body id must be the same runner.
	if w := pathExecPost(t, h, "heartbeat-paths", b, base()); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("header/body mismatch: %d %s", w.Code, w.Body.String())
	}
	// Results without the support marker are refused.
	noMarker := base()
	noMarker.PathsSupport = ""
	noMarker.RemotePaths = func() *p.RemotePathReport {
		r := pathReport(t, 1, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable})
		return &r
	}()
	if w := pathExecPost(t, h, "heartbeat-paths", a, noMarker); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("report without marker: %d %s", w.Code, w.Body.String())
	}
	// A result carrying the exec credential is refused.
	cred := base()
	cred.RemotePaths = func() *p.RemotePathReport {
		r := pathReport(t, 1, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable, Tools: []p.PathTool{{Name: "x", Version: "1.0-exec-secret"}}})
		return &r
	}()
	if w := pathExecPost(t, h, "heartbeat-paths", a, cred); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("credential in results: %d %s", w.Code, w.Body.String())
	}

	// Save on A; the supporting Runner stays silent, so the save concludes
	// with the timeout diagnostic.
	done := pathPutAsync(t, h, a, `{"paths":[{"kind":"toolchain","path":"/opt/bin"}]}`)
	rev := pathSavedRevision(t, s, a)
	res := <-done
	if res.Status != pathStatusTimeout || res.Diagnostic == "" {
		t.Fatalf("silent runner save: %+v", res)
	}

	// A stale-revision report on A is never a current result: the Runner
	// keeps receiving the downlink.
	stale := base()
	stale.RemotePaths = func() *p.RemotePathReport {
		r := pathReport(t, rev-1, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable})
		return &r
	}()
	resp := decodeHeartbeatPathsResponse(t, pathExecPost(t, h, "heartbeat-paths", a, stale))
	if resp.ExpectedPaths == nil || resp.ExpectedPaths.Revision != rev {
		t.Fatalf("stale report must re-receive the downlink: %+v", resp)
	}
	// A foreign runner's current-revision report never bleeds into A's view.
	foreign := base()
	foreign.ID = b
	foreign.RemotePaths = func() *p.RemotePathReport {
		r := pathReport(t, rev, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable})
		return &r
	}()
	if w := pathExecPost(t, h, "heartbeat-paths", b, foreign); w.Code != http.StatusOK {
		t.Fatalf("foreign report: %d %s", w.Code, w.Body.String())
	}
	// A's own stale report (revision rev-1) is the only one stored under A;
	// the foreign runner's current-revision report never leaks in.
	if _, repA, err := s.GetRunnerPaths(a); err != nil || repA == nil || repA.Report.Revision != rev-1 {
		t.Fatalf("foreign report leaked into A: %v", repA)
	}

	// The legacy heartbeat routes keep not receiving remote paths: a full
	// snapshot posted there stores neither marker nor report, and GET
	// /api/status never shows the path contract fields.
	legacy := base()
	legacy.RemotePaths = func() *p.RemotePathReport {
		r := pathReport(t, rev, p.PathObservation{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable})
		return &r
	}()
	for _, op := range []string{"heartbeat", "heartbeat-capabilities"} {
		if w := pathExecPost(t, h, op, "", legacy); w.Code != http.StatusOK {
			t.Fatalf("legacy %s with path fields: %d %s", op, w.Code, w.Body.String())
		}
	}
	if _, repA, err := s.GetRunnerPaths(a); err != nil || repA == nil || repA.Report.Revision != rev-1 {
		t.Fatalf("legacy route stored a remote report: %v", repA)
	}
	r := httptest.NewRequest("GET", "/api/status", nil)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), "remote_paths") {
		t.Fatalf("status view must never carry remote path results: %s", w.Body.String())
	}
	clock.Add(runnerOfflineAfter)
}
