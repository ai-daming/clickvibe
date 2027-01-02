package node

// Heartbeat rules: the first beat is immediate, one follows every 10s, each
// attempt is bounded by 3s on its own, and every failure — an old Server's
// 404, a stuck Server — is tolerated without delaying claiming or renewal.
// Clock rules run under testing/synctest against the production constants;
// Serve rules run the real immediate first beat against httptest with
// bounded waits, without shrunken globals, logger swaps, subprocesses or
// sleep polling.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func beatConfig(capacity, poll int) Config {
	return Config{Capacity: capacity, PollSeconds: poll,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
}

func readBody(r *http.Request) []byte { b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20)); return b }

// Serve's start-up drain parks mid-delivery, then the runner is stopped:
// Serve may only return once the goroutines it started beside the claim
// loop are out of the runtime root. A sweep that faults after Serve
// returns spools its record into the runtime root, which races the caller
// reclaiming that directory (CI: TempDir RemoveAll cleanup "directory
// not empty"). So the first sweep reclaims a stale claim through a parked
// removal, the runner is stopped while the sweep still sits in it, and
// when Serve returns the sweep's fault record must already be on disk —
// proving the join.
func TestServeReturnsAfterItsBackgroundGoroutines(t *testing.T) {
	cfg := beatConfig(1, 1)
	cfg.Runtime = t.TempDir()
	cfg.GoBuildCache = filepath.Join(cfg.Runtime, "go-build")
	t.Setenv("GOCACHE", "")
	dead := filepath.Join(cfg.Runtime, strings.Repeat("ab", 24))
	if e := os.Mkdir(dead, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dead, "spool.lock"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dead, "data.bin"), []byte("x"), 0600); e != nil {
		t.Fatal(e)
	}
	past := time.Now().Add(-3 * time.Hour)
	if e := os.Chtimes(dead, past, past); e != nil {
		t.Fatal(e)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	fired := false
	cfg.removeOverride = func(path string) error {
		if !fired {
			fired = true
			close(started)
		}
		<-release
		return errors.New("injected reclaim failure")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/claim/queue", func(w http.ResponseWriter, r *http.Request) { readBody(r); w.WriteHeader(204) })
	for _, path := range []string{"/api/v1/exec/claim", "/api/v1/exec/claim/work"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { readBody(r); w.WriteHeader(204) })
	}
	mux.HandleFunc("/api/v1/exec/heartbeat", func(w http.ResponseWriter, r *http.Request) { readBody(r); w.Write([]byte("{}")) })
	srv := httptest.NewTestServer(t, mux)
	previous := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	cfg.Server = srv.URL
	cancel, serveErr := serveNode(t, cfg)
	defer cancel()
	select {
	case <-started: // the sweep is parked inside its reclaim
	case <-time.After(3 * time.Second):
		t.Fatal("the first sweep never reached the stale claim")
	}
	// Give Serve, without the join, the chance to return first: only after
	// that grace does the parked reclaim produce its fault record.
	go func() { time.Sleep(500 * time.Millisecond); close(release) }()
	stopServe(t, cancel, serveErr)
	leftover, e := os.ReadDir(cfg.Runtime)
	if e != nil {
		t.Fatal(e)
	}
	faulted := false
	for _, ent := range leftover {
		faulted = faulted || strings.HasPrefix(ent.Name(), "runner-fault-")
	}
	if !faulted {
		t.Fatal("Serve returned before the sweep goroutine it started had finished in the runtime root")
	}
}

func serveNode(t *testing.T, cfg Config) (context.CancelFunc, <-chan error) {
	t.Helper()
	if cfg.GoBuildCache == "" {
		// Keep the startup sweep in the fixture. Walking an operator's
		// shared tool cache can outlast the complete shutdown budget.
		cfg.GoBuildCache = filepath.Join(t.TempDir(), "go-build")
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- Serve(ctx, cfg, "key", "", false, nil) }()
	return cancel, serveErr
}

func stopServe(t *testing.T, cancel context.CancelFunc, serveErr <-chan error) {
	t.Helper()
	cancel()
	select {
	case e := <-serveErr:
		if e != nil && !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not stop")
	}
}

// beatHandler answers one heartbeat request: decode, require a claimless
// bearer POST, hand the snapshot to snaps, signal parked, then hold the
// attempt until release or abort.
func beatHandler(t *testing.T, snaps chan<- p.RunnerSnapshot, parked chan<- struct{}, release <-chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		err := json.Unmarshal(readBody(r), &s)
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer key" ||
			r.Header.Get("X-ClickVibe-Claim") != "" || err != nil {
			t.Errorf("heartbeat must be a claimless bearer POST: %v %v", r.Header, err)
			w.WriteHeader(401)
			return
		}
		snaps <- s
		parked <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
		w.Write([]byte("{}"))
	}
}

// Virtual clock against the real constants: beats at 0s/10s/20s with exact
// 10s spacing, the silent-Server attempt cut at exactly the 3s bound, the
// old Server's 404 tolerated, Serve's latest active sample and the fixed
// identity on every beat, cancellation ending the loop.
func TestHeartbeatFollowsTheContractUnderVirtualTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		var beats []p.RunnerSnapshot
		var ats []time.Time
		var held time.Duration
		c := NewClient("http://test.invalid", "tok", "", "")
		c.http.Transport = restartTransport(func(r *http.Request) (*http.Response, error) {
			var s p.RunnerSnapshot
			err := json.Unmarshal(readBody(r), &s)
			if r.Method != http.MethodPost || err != nil || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-ClickVibe-Claim") != "" ||
				(r.URL.Path != "/api/v1/exec/heartbeat-paths" && r.URL.Path != "/api/v1/exec/heartbeat-capabilities" && r.URL.Path != "/api/v1/exec/heartbeat") {
				t.Errorf("bad heartbeat request %s %s: %v", r.Method, r.URL.Path, err)
			}
			at := time.Now()
			mu.Lock()
			paths, beats, ats = append(paths, r.URL.Path), append(beats, s), append(ats, at)
			n := len(beats)
			mu.Unlock()
			w := httptest.NewRecorder()
			switch {
			case n == 1: // a silent Server: the client must cut the attempt off;
				// an unknown outcome never falls back and never rewrites
				<-r.Context().Done()
				mu.Lock()
				held = time.Since(at)
				mu.Unlock()
				return nil, r.Context().Err()
			case n == 2, n == 3: // an old Server: definitive 404 on the paths and
				// capabilities routes; each fallback carries the newer fields
				// stripped, then the legacy beat lands on the same beat
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte("no route"))
			default: // the sticky legacy fallback after the definitive answers
				w.Write([]byte("{}"))
			}
			return w.Result(), nil
		})
		var active atomic.Int64
		active.Store(1)
		base := p.RunnerSnapshot{ID: "abc", Capacity: 2, Version: "dev", StartedAt: time.Now()}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); reportLoop(ctx, c, base, &active) }()
		synctest.Wait() // the immediate first beat is out
		active.Store(3)
		for i := 0; i < 13; i++ { // past the 404, its backoff and the retry
			time.Sleep(11 * time.Second) // just past each 10s boundary
			synctest.Wait()
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the report loop ignored cancellation")
		}
		mu.Lock()
		defer mu.Unlock()
		want := []struct {
			path    string
			caps    bool
			support bool
			active  int
		}{
			{"/api/v1/exec/heartbeat-paths", true, true, 1},
			{"/api/v1/exec/heartbeat-paths", true, true, 3},         // the 404 beat
			{"/api/v1/exec/heartbeat-capabilities", true, false, 3}, // its stripped fallback
			{"/api/v1/exec/heartbeat", false, false, 3},             // then the legacy beat
		}
		for i := 0; i < 11; i++ { // both backoff windows: every beat stays legacy
			want = append(want, struct {
				path    string
				caps    bool
				support bool
				active  int
			}{"/api/v1/exec/heartbeat", false, false, 3})
		}
		// Backoff elapsed: the paths route is retried and, answered, carries
		// the support marker again — the fallback is not for the Runner's
		// whole lifetime.
		for i := 0; i < 2; i++ { // the retried paths route, answered
			want = append(want, struct {
				path    string
				caps    bool
				support bool
				active  int
			}{"/api/v1/exec/heartbeat-paths", true, true, 3})
		}
		if len(beats) != len(want) || held != heartbeatTimeout {
			t.Fatalf("requests=%d held=%v, want %d and held %v", len(beats), held, len(want), heartbeatTimeout)
		}
		for i, b := range beats {
			if paths[i] != want[i].path || (b.Capabilities != nil) != want[i].caps ||
				(b.PathsSupport == p.PathPushSupportV1) != want[i].support ||
				b.Active != want[i].active || b.ID != base.ID || b.Capacity != 2 ||
				b.Version != "dev" || !b.StartedAt.Equal(base.StartedAt) {
				t.Fatalf("request %d drifted: %s caps=%v support=%q %+v", i, paths[i], b.Capabilities != nil, b.PathsSupport, b)
			}
		}
		// Beat spacing: the two primary beats are 10s apart, the fallbacks
		// land immediately after their 404 beat, every backoff-window beat
		// follows its interval exactly, and the retry lands one interval
		// after the last legacy beat of the window.
		if ats[1].Sub(ats[0]) != heartbeatInterval || ats[2].Sub(ats[1]) < 0 ||
			ats[2].Sub(ats[1]) > time.Second || ats[3].Sub(ats[2]) < 0 ||
			ats[3].Sub(ats[2]) > time.Second || ats[4].Sub(ats[1]) != heartbeatInterval {
			t.Fatalf("spacing broken: %v", ats)
		}
		for i := 4; i < len(ats); i++ {
			if ats[i].Sub(ats[i-1]) != heartbeatInterval {
				t.Fatalf("beat %d drifted: %v", i, ats)
			}
		}
	})
}

// A full runner beats immediately and still polls the queue.
func TestServeFullRunnerBeatsAndPollsOnlyQueue(t *testing.T) {
	cfg := beatConfig(1, 1)
	cfg.Runtime = t.TempDir()
	held, e := Lock(teamPath(cfg, p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: "1"}, Claim: "held"}))
	if e != nil {
		t.Fatal(e)
	}
	defer held.Close()
	var claims atomic.Int32
	queue := make(chan struct{}, 4)
	beats := make(chan struct{}, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/claim/queue", func(w http.ResponseWriter, r *http.Request) { readBody(r); queue <- struct{}{}; w.WriteHeader(204) })
	for _, path := range []string{"/api/v1/exec/claim", "/api/v1/exec/claim/work"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { readBody(r); claims.Add(1); w.WriteHeader(204) })
	}
	mux.HandleFunc("/api/v1/exec/heartbeat", func(w http.ResponseWriter, r *http.Request) { readBody(r); beats <- struct{}{}; w.Write([]byte("{}")) })
	srv := httptest.NewTestServer(t, mux)
	previous := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	cfg.Server = srv.URL
	cancel, serveErr := serveNode(t, cfg)
	defer cancel()
	select {
	case <-beats:
	case <-time.After(3 * time.Second):
		t.Fatal("no first heartbeat from a full runner")
	}
	select {
	case <-queue:
	case <-time.After(3 * time.Second):
		t.Fatal("full runner did not poll the queue")
	}
	if n := claims.Load(); n != 0 {
		t.Fatalf("a full runner requested team work %d times", n)
	}
	stopServe(t, cancel, serveErr)
}

// A claim stuck in a very long poll never hides the runner: the beat goes
// out anyway and exactly one pull was started.
func TestServeLongPollStillReports(t *testing.T) {
	cfg := beatConfig(1, 3600)
	cfg.Runtime = t.TempDir()
	beats := make(chan struct{}, 4)
	release := make(chan struct{})
	pulled := make(chan struct{})
	var claims atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/claim", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		if claims.Add(1) == 1 {
			close(pulled)
		}
		<-release
	})
	mux.HandleFunc("/api/v1/exec/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		beats <- struct{}{}
		w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(release) // free the parked pull before srv.Close
	cfg.Server = srv.URL
	cancel, serveErr := serveNode(t, cfg)
	defer cancel()
	select {
	case <-beats:
	case <-time.After(3 * time.Second):
		t.Fatal("no heartbeat during a long poll")
	}
	select {
	case <-pulled:
	case <-time.After(3 * time.Second):
		t.Fatal("no first claim during a long poll")
	}
	stopServe(t, cancel, serveErr)
	if n := claims.Load(); n != 1 {
		t.Fatalf("the long poll made %d pulls, want exactly the first", n)
	}
}

// A heartbeat parked on a stuck Server delays neither the claim nor the
// renewal, and the first beat still reports the true, pre-claim occupancy:
// the claim lands while the beat is parked — answering with a job whose
// team lock the test holds, so no subprocess starts — and an independent
// client renews on the same Server.
func TestServeStuckHeartbeatDoesNotDelayClaimOrRenewal(t *testing.T) {
	cfg := beatConfig(2, 1)
	cfg.Runtime = t.TempDir()
	held, e := Lock(teamPath(cfg, p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: "1"}, Claim: "held"}))
	if e != nil {
		t.Fatal(e)
	}
	defer held.Close()
	snaps := make(chan p.RunnerSnapshot, 4)
	parked, claimed, release := make(chan struct{}, 1), make(chan time.Time, 1), make(chan struct{})
	var claims, ticks atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat", beatHandler(t, snaps, parked, release))
	mux.HandleFunc("/api/v1/exec/claim", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		if claims.Add(1) != 1 {
			w.WriteHeader(204)
			return
		}
		select { // answer only once the beat is parked
		case <-parked:
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			t.Error("the first heartbeat never parked")
			w.WriteHeader(204)
			return
		}
		claimed <- time.Now()
		_ = json.NewEncoder(w).Encode(p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: "1"}, Claim: "held"})
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		readBody(r)
		if r.Header.Get("Authorization") != "Bearer renew" || r.Header.Get("X-ClickVibe-Claim") != "renew" {
			t.Error("renewal must carry its own claim credential")
			w.WriteHeader(401)
			return
		}
		ticks.Add(1)
		w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(release) // free the parked beat before srv.Close
	cfg.Server = srv.URL
	began := time.Now()
	cancel, serveErr := serveNode(t, cfg)
	defer cancel()
	select {
	case at := <-claimed:
		if d := at.Sub(began); d > 2*time.Second {
			t.Fatalf("the claim waited %v while the heartbeat was parked", d)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no claim while the heartbeat was parked")
	}
	select {
	case s := <-snaps: // the parked beat's snapshot: the true first report
		if s.ID != RunnerID(cfg.Runtime) || s.ID == RunnerID(t.TempDir()) ||
			!regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(s.ID) || s.Capacity != 2 || s.Active != 1 ||
			s.Version != runnerVersion() || s.StartedAt.IsZero() || time.Since(s.StartedAt) > 5*time.Second {
			t.Fatalf("first beat: id %q, active %d of %d, started_at %v, version %q",
				s.ID, s.Active, s.Capacity, s.StartedAt, s.Version)
		}
	case <-time.After(time.Second):
		t.Fatal("the parked beat delivered no snapshot")
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rcancel()
	if err := NewClient(srv.URL, "renew", "renew", cfg.Runtime).tick(rctx); err != nil {
		t.Fatalf("renewal while the heartbeat is parked: %v", err)
	}
	if n := ticks.Load(); n != 1 {
		t.Fatalf("ticks = %d, want the one renewal", n)
	}
	stopServe(t, cancel, serveErr)
}

func TestRunnerIdentityReacquiresBeforeRetryingAnUndispatchedWrite(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		label := "resumes"
		if revoke {
			label = "revoked"
		}
		t.Run(label, func(t *testing.T) {
			cfg := beatConfig(1, 1)
			cfg.Runtime = t.TempDir()
			cfg.Name = "Mac 研发"
			var writes, ticks atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch op := strings.TrimPrefix(r.URL.Path, "/api/v1/exec/"); op {
				case p.ClaimAny, "tick", "heartbeat-capabilities":
					if op == "heartbeat-capabilities" { // liveness, no claim identity required
						_, _ = w.Write([]byte("{}"))
						return
					}
					if r.Header.Get("X-ClickVibe-Runner-ID") != RunnerID(cfg.Runtime) || r.Header.Get("X-ClickVibe-Runner-Name") != cfg.Name {
						t.Errorf("%s missing Runner identity: %v", op, r.Header)
					}
					if op == p.ClaimAny {
						_ = json.NewEncoder(w).Encode(p.Job{Claim: "lease"})
						return
					}
					ticks.Add(1)
					if revoke {
						w.WriteHeader(http.StatusConflict)
						return
					}
				case "comment":
					if writes.Add(1) == 1 {
						w.Header().Set("X-ClickVibe-Lease-Expired", "1")
						w.WriteHeader(http.StatusConflict)
						return
					}
					if ticks.Load() != 1 {
						t.Error("retried the write before reacquiring")
					}
				default:
					t.Errorf("unexpected request %q", op)
				}
				_, _ = w.Write([]byte("{}"))
			}))
			defer srv.Close()
			cfg.Server = srv.URL
			poller := NewClient(cfg.Server, "private", "", cfg.Runtime)
			poller.setRunner(cfg)
			job, err := poller.claim(t.Context(), p.ClaimAny)
			if err != nil || job.Claim == "" {
				t.Fatal(job, err)
			}
			client := NewClient(cfg.Server, "private", job.Claim, cfg.Runtime)
			client.setRunner(cfg)
			err = client.Comment(t.Context(), p.Comment{Role: "lead", Text: "progress"})
			if !revoke && (err != nil || writes.Load() != 2) {
				t.Fatalf("recovery err=%v, write attempts=%d", err, writes.Load())
			}
			if revoke && (!errors.Is(err, ErrRevoked) || writes.Load() != 1) {
				t.Fatalf("revoked claim err=%v, write attempts=%d", err, writes.Load())
			}
		})
	}
}

func TestRunnerNameDefaultsToHostname(t *testing.T) {
	cfg := beatConfig(1, 1)
	cfg.Server, cfg.Runtime = "http://127.0.0.1", t.TempDir()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil || cfg.Name != p.RunnerName(host) {
		t.Fatalf("default Runner name %q, hostname %q, err %v", cfg.Name, host, err)
	}
}
