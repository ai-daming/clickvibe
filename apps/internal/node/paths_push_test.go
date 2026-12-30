package node

// Issue #1082 Runner-side path push/retest against a fake Server:
//
//   - an old Server's definitive 404 on heartbeat-paths falls back on the
//     same beat to the stripped #1064 routes, and never leaks the new
//     fields onto them;
//   - a received configuration's new revision asynchronously triggers one
//     real probe pass — pushed toolchain and CLI paths probed at real
//     file paths, indexed separately from the local declarations — and
//     the next beat reports PathsSupport plus the revision-echoed
//     results, with no configured path or credential anywhere in the
//     JSON report;
//   - an empty pushed list removes every remote path (the report for that
//     revision is empty) while the local declarations keep probing;
//   - an invalid pushed path reports unavailable/path-invalid at its own
//     index without stopping the beat;
//   - a resend of an equal or older revision never re-probes and never
//     overwrites a newer configuration.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// beatOnce performs one bounded heartbeat attempt on c.
func beatOnce(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), heartbeatTimeout)
	defer cancel()
	snap := capabilitySnapshot()
	snap.ID, snap.Capacity, snap.Version, snap.StartedAt = "abc", 1, "dev", time.Now()
	if err := c.sendHeartbeat(ctx, snap); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
}

// waitPathsReported polls until the probe pass for rev is published, so
// the asynchronous probe started by the downlink has really concluded.
func waitPathsReported(t *testing.T, c *Client, rev int64) []p.PathObservation {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		if res := c.pathsProbe.Load(); res != nil && res.revision == rev {
			return res.results
		}
		select {
		case <-deadline:
			t.Fatalf("the asynchronous probe for revision %d never published", rev)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// jsonQuote quotes one configured path for embedding in a response body.
func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// An old Server (no heartbeat-paths route): the definitive 404 falls back
// on the same beat to the stripped older routes, and a Runner without any
// pushed configuration never reports the new fields anywhere.
func TestPathsRoute404FallsBackStripped(t *testing.T) {
	var pathsHits, capsHits, legacyHits int
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat-paths", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		mu.Lock()
		pathsHits++
		mu.Unlock()
		http.NotFound(w, r) // old Server: definitive, nothing stored
	})
	mux.HandleFunc("/api/v1/exec/heartbeat-capabilities", func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		if err := json.Unmarshal(readBody(r), &s); err != nil {
			t.Errorf("bad capabilities fallback body: %v", err)
		}
		if s.PathsSupport != "" || s.RemotePaths != nil || s.Capabilities == nil {
			t.Errorf("capabilities fallback must carry the block without the new fields: %+v", s)
		}
		mu.Lock()
		capsHits++
		mu.Unlock()
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("/api/v1/exec/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		_ = json.Unmarshal(readBody(r), &s)
		if s.PathsSupport != "" || s.RemotePaths != nil || s.Capabilities != nil {
			t.Errorf("legacy fallback must carry neither block nor new fields: %+v", s)
		}
		mu.Lock()
		legacyHits++
		mu.Unlock()
		w.Write([]byte("{}"))
	})
	s := httptest.NewServer(mux)
	defer s.Close()
	c := NewClient(s.URL, "tok", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	beatOnce(t, c) // 404 on the paths route → stripped caps → legacy, one beat
	mu.Lock()
	defer mu.Unlock()
	// The capabilities route answered, so the legacy route is not reached
	// on this beat: the chain stops at the first route the Server serves.
	if pathsHits != 1 || capsHits != 1 || legacyHits != 0 {
		t.Fatalf("fallback chain wrong: paths=%d caps=%d legacy=%d", pathsHits, capsHits, legacyHits)
	}
}

// pathsLifecycleServer scripts the expected_paths answer per heartbeat-paths
// request and records every snapshot by route.
type pathsLifecycleServer struct {
	t      *testing.T
	answer func(n int) string
	mu     sync.Mutex
	paths  []p.RunnerSnapshot
}

func newPathsLifecycleServer(t *testing.T, answer func(n int) string) (*pathsLifecycleServer, *httptest.Server) {
	f := &pathsLifecycleServer{t: t, answer: answer}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat-paths", func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-ClickVibe-Claim") != "" {
			t.Errorf("heartbeat-paths must be a claimless bearer POST: %v", r.Header)
			w.WriteHeader(401)
			return
		}
		if err := json.Unmarshal(readBody(r), &s); err != nil {
			t.Errorf("bad heartbeat-paths body: %v", err)
		}
		f.mu.Lock()
		f.paths = append(f.paths, s)
		f.mu.Unlock()
		w.Write([]byte(f.answer(len(f.paths))))
	})
	return f, httptest.NewServer(mux)
}

func (f *pathsLifecycleServer) snapshots() []p.RunnerSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.RunnerSnapshot(nil), f.paths...)
}

// The full lifecycle on a fake new Server: revision 1 pushes one real
// toolchain directory and one real CLI file, revision 2 empties the list,
// revision 3 pushes an invalid path. Each revision is probed for real and
// reported under its own revision, separated from the local declaration;
// the configured path itself never appears anywhere in the JSON report.
func TestHeartbeatPathsConfigLifecycle(t *testing.T) {
	toolDir := t.TempDir()
	scriptFixture(t, toolDir+"/go", `echo "go1.99 push"`)
	cliFile := t.TempDir() + "/pi"
	scriptFixture(t, cliFile, `echo "pi 0.2 pushed"`)
	empty := t.TempDir()
	previousPATH := os.Getenv("PATH")
	t.Setenv("PATH", empty)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	defer func() { os.Setenv("PATH", previousPATH) }()

	localTool := t.TempDir()
	scriptFixture(t, localTool+"/make", `echo "make 4.4 local"`)
	cfg := probeConfig(t, []string{localTool}, nil)

	rev1 := `{"expected_paths":{"revision":1,"paths":[` +
		`{"kind":"toolchain","index":0,"path":` + jsonQuote(toolDir) + `},` +
		`{"kind":"cli","index":0,"path":` + jsonQuote(cliFile) + `}]}}`
	rev2 := `{"expected_paths":{"revision":2,"paths":[]}}`
	rev3 := `{"expected_paths":{"revision":3,"paths":[{"kind":"toolchain","index":0,"path":"relative/nope"}]}}`

	f, srv := newPathsLifecycleServer(t, nil)
	defer srv.Close()
	sawRev1, sawRev2 := false, false
	f.answer = func(int) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case !sawRev1:
			return rev1
		case !sawRev2:
			return rev2
		default:
			return rev3
		}
	}
	c := NewClient(srv.URL, "tok", "", t.TempDir())
	c.setRunner(cfg)

	// Beat 1: revision 1 arrives; the Runner declares support, reports no
	// RemotePaths yet (the probe has not concluded), and probes for real.
	beatOnce(t, c)
	first := f.snapshots()[0]
	if first.PathsSupport != p.PathPushSupportV1 || first.RemotePaths != nil {
		t.Fatalf("first beat: support=%q remote=%+v, want the marker and no not-yet-probed report", first.PathsSupport, first.RemotePaths)
	}
	results := waitPathsReported(t, c, 1)
	usable := teamSandboxUsableForTest(t)
	var toolOK, cliOK bool
	for _, o := range results {
		switch {
		case o.Kind == p.PathKindToolchain && o.Index == 0:
			// The resolved version of the real `go` fixture script, never
			// the configured directory.
			if usable && (o.State != p.ObservationAvailable || len(o.Tools) != 1 || o.Tools[0].Name != "go" || !strings.Contains(o.Tools[0].Version, "go1.99")) {
				t.Fatalf("pushed toolchain path = %+v, want available with the fixture's go version", o)
			}
			toolOK = true
		case o.Kind == p.PathKindCLI && o.Index == 0:
			if usable && (o.State != p.ObservationAvailable || len(o.Tools) != 1 || o.Tools[0].Name != p.CLIToolPi || !strings.Contains(o.Tools[0].Version, "pi 0.2")) {
				t.Fatalf("pushed cli path = %+v, want available with the fixture's pi version", o)
			}
			cliOK = true
		default:
			t.Fatalf("unexpected pushed-path observation %+v", o)
		}
	}
	if !toolOK || !cliOK {
		t.Fatalf("revision 1 probe incomplete, want both kinds: %+v", results)
	}

	// Beat 2: the completed pass rides the next beat as the revision-echoed
	// report, separated from the local declaration's own result; the JSON
	// body carries the logical results only — no configured path, no home.
	sawRev1 = true
	beatOnce(t, c)
	second := f.snapshots()[1]
	if second.PathsSupport != p.PathPushSupportV1 || second.RemotePaths == nil || second.RemotePaths.Revision != 1 {
		t.Fatalf("second beat: support=%q remote=%+v, want the revision-1 report", second.PathsSupport, second.RemotePaths)
	}
	if second.RemotePaths.Validate() != nil {
		t.Fatalf("the report must pass the wire validation: %+v", second.RemotePaths)
	}
	body, _ := json.Marshal(second)
	for _, secret := range []string{toolDir, cliFile, localTool, os.TempDir()} {
		if secret != "" && strings.Contains(string(body), secret) {
			t.Fatalf("the report leaks a configured path (%s): %s", secret, body)
		}
	}

	// Beat 3: revision 2 empties the pushed list — every remote path is
	// removed (an empty report under the new revision) and the local
	// declaration keeps probing on its own list.
	waitPathsReported(t, c, 2)
	sawRev2 = true
	beatOnce(t, c)
	third := f.snapshots()[2]
	if third.RemotePaths == nil || third.RemotePaths.Revision != 2 || len(third.RemotePaths.Results) != 0 {
		t.Fatalf("removal beat: %+v, want an empty revision-2 report", third.RemotePaths)
	}
	if err := third.RemotePaths.Validate(); err != nil {
		t.Fatalf("the empty removal report must pass the wire validation: %v (%+v)", err, third.RemotePaths)
	}

	// Beat 4: revision 3 pushes an invalid path; it reports
	// unavailable/path-invalid at its own index and the beat continues.
	waitPathsReported(t, c, 3)
	beatOnce(t, c)
	fourth := f.snapshots()[3]
	if len(fourth.RemotePaths.Results) != 1 {
		t.Fatalf("invalid-path beat: %+v, want exactly the invalid observation", fourth.RemotePaths)
	}
	o := fourth.RemotePaths.Results[0]
	if o.Kind != p.PathKindToolchain || o.Index != 0 || o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonPathInvalid {
		t.Fatalf("invalid pushed path = %+v, want unavailable/path-invalid at index 0", o)
	}
	body, _ = json.Marshal(fourth)
	if strings.Contains(string(body), "relative/nope") {
		t.Fatalf("the report echoes the configured path: %s", body)
	}

	// The local declaration's result never appears in the remote list and
	// vice versa: every report holds only (kind, index) pairs of pushed
	// entries, while the local CustomPaths observation stays in the
	// capability block the Runner assembles separately.
	if len(results) != 2 {
		t.Fatalf("the remote list must hold exactly the pushed entries: %+v", results)
	}
}

func teamSandboxUsableForTest(t *testing.T) bool {
	t.Helper()
	return sandboxBoundaryUsable()
}

// A resend of an equal or older revision is a no-op: identical content
// never re-probes or overwrites; different content under the same revision
// is an authoritative replacement that withdraws and re-probes whole.
func TestPathsConfigResendNeverRewrites(t *testing.T) {
	c := NewClient("http://test.invalid", "tok", "", t.TempDir())
	rev5 := &p.ExpectedPathConfig{Revision: 5, Paths: []p.ExpectedPath{}}
	c.applyExpectedConfig(rev5)
	waitPathsReported(t, c, 5)
	guard := c.pathsProbe.Load()

	// An identical resend, and a lagging older revision: no-ops.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 5, Paths: []p.ExpectedPath{}})
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 4, Paths: []p.ExpectedPath{{Kind: p.PathKindToolchain, Index: 0, Path: "/gone"}}})
	time.Sleep(200 * time.Millisecond) // a wrongly started probe would have concluded here
	if cur := c.pathsCfg.Load(); cur != rev5 || cur.Revision != 5 || len(cur.Paths) != 0 {
		t.Fatalf("configuration drifted: %+v", c.pathsCfg.Load())
	}
	if res := c.pathsProbe.Load(); res != guard || res.revision != 5 || len(res.results) != len(waitPathsReported(t, c, 5)) {
		t.Fatalf("a stale or equal resend re-probed or overwrote the published pass: %+v", res)
	}

	// An equal revision with different paths is an authoritative
	// replacement: the old observations are withdrawn, the replacement is
	// probed for real, and the new results publish under the revision.
	replaced := &p.ExpectedPathConfig{Revision: 5, Paths: []p.ExpectedPath{{Kind: p.PathKindToolchain, Index: 0, Path: "relative/nope"}}}
	c.applyExpectedConfig(replaced)
	if cur := c.pathsCfg.Load(); cur != replaced {
		t.Fatalf("the replacement never landed: %+v", c.pathsCfg.Load())
	}
	results := waitPathsReported(t, c, 5)
	if len(results) != 1 || results[0].Reason != p.CLIReasonPathInvalid {
		t.Fatalf("the replacement probe reported %+v, want the new path's observation", results)
	}

	// And an invalid downlink is ignored whole: it never displaces the
	// current configuration.
	c.applyExpectedConfig(&p.ExpectedPathConfig{Revision: 6, Paths: nil})
	if cur := c.pathsCfg.Load(); cur != replaced {
		t.Fatalf("a malformed downlink must be ignored: %+v", c.pathsCfg.Load())
	}
}

// The prompt report: a received revision is probed asynchronously, and the
// completed pass asks for an immediate beat — the revision-echoed report
// lands without waiting the full heartbeat interval.
func TestReportLoopReportsProbedRevisionPromptly(t *testing.T) {
	var mu sync.Mutex
	var snaps []p.RunnerSnapshot
	cfg := &p.ExpectedPathConfig{Revision: 7, Paths: []p.ExpectedPath{
		{Kind: p.PathKindToolchain, Index: 0, Path: "relative/nope"}, // invalid: the probe concludes immediately
	}}
	body, _ := json.Marshal(p.HeartbeatPathsResponse{ExpectedPaths: cfg})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat-paths", func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		_ = json.Unmarshal(readBody(r), &s)
		mu.Lock()
		snaps = append(snaps, s)
		n := len(snaps)
		mu.Unlock()
		if n == 1 {
			w.Write(body)
			return
		}
		w.Write([]byte("{}"))
	})
	s := httptest.NewServer(mux)
	defer s.Close()
	c := NewClient(s.URL, "tok", "", t.TempDir())
	c.setRunner(probeConfig(t, nil, nil))
	began := time.Now()
	var active atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		reportLoop(ctx, c, p.RunnerSnapshot{ID: "abc", Capacity: 1, Version: "dev", StartedAt: time.Now()}, &active)
	}()

	deadline := time.After(8 * time.Second)
	var reported *p.RemotePathReport
	for reported == nil {
		mu.Lock()
		for i := range snaps {
			if r := snaps[i].RemotePaths; r != nil && r.Revision == 7 {
				reported = r
			}
		}
		mu.Unlock()
		if reported != nil {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("the probed revision was never reported promptly; beats=%d", len(snaps))
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the report loop ignored cancellation")
	}
	if len(reported.Results) != 1 || reported.Results[0].State != p.ObservationUnavailable ||
		reported.Results[0].Reason != p.CLIReasonPathInvalid {
		t.Fatalf("prompt report = %+v, want the invalid path's observation", reported)
	}
	if elapsed := time.Since(began); elapsed > heartbeatInterval {
		t.Fatalf("the report waited %v, not one prompt beat", elapsed)
	}
}
