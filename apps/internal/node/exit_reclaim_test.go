package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const hexAlphabet = "0123456789abcdef"

func hexClaim(prefix string) string {
	claim := prefix
	for len(claim) < 48 {
		claim += hexAlphabet
	}
	return claim[:48]
}

func newClaimDir(t *testing.T, runtime, claim string) string {
	t.Helper()
	dir := filepath.Join(runtime, claim)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := Lock(filepath.Join(dir, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	return dir
}

// exitConfig builds a Config with the diagnostics client the same way
// Serve installs it, so the exit path's diagnostics checks run exactly
// as they do in the product.
func exitConfig(server, runtime string) Config {
	c := Config{Server: server, Runtime: runtime}
	client := NewClient(server, "tok", "", runtime)
	client.setRunner(c)
	c.diagnostics = client
	return c
}

// TestExitReclaimRemovesOwnClaimImmediately: after a normal exit the
// claim's own reclaim removes the workspace right away — no 30-minute
// grace wait — while a concurrent live claim and an unrelated stale
// claim stay untouched.
func TestExitReclaimRemovesOwnClaimImmediately(t *testing.T) {
	runtime := t.TempDir()
	myClaim := hexClaim("abcd")
	mine := newClaimDir(t, runtime, myClaim)
	other := newClaimDir(t, runtime, hexClaim("beef")) // another live team, lock held
	otherLock, err := Lock(filepath.Join(other, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer otherLock.Close()
	stale := newClaimDir(t, runtime, hexClaim("feed")) // still inside the sweep grace window

	// The claim directory must exist before the reclaim, so a pass is not
	// vacuous: a wrong claim or path would otherwise skip all work silently.
	if fi, err := os.Lstat(mine); err != nil || !fi.IsDir() {
		t.Fatalf("the claim directory must exist before the exit reclaim: %v", err)
	}
	c := exitConfig("http://reclaim.invalid", runtime)
	before := time.Now()
	reclaimOwnClaim(c, myClaim)
	if time.Since(before) > 10*time.Second {
		t.Fatalf("the exit reclaim must not wait for the grace period")
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatalf("the finished claim must be reclaimed immediately, stat err: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("a concurrent live claim must survive the exit reclaim: %v", err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("a claim inside the grace window is the sweep's business, not the exit path's: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runtime, mine, "spool.lock")); !os.IsNotExist(err) {
		t.Fatalf("the spool lock must go with the workspace: %v", err)
	}
}

// TestExitReclaimKeepsUnconfirmedArchive: the failure contract — when the
// archive is not confirmed (a simulated upload outage leaves a local
// artifact without its receipt), the exit reclaim keeps the whole task
// directory and its originals, and the same reclaim succeeds once the
// receipt is confirmed after recovery.
func TestExitReclaimKeepsUnconfirmedArchive(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("1111")
	dir := newClaimDir(t, runtime, claim)
	art := filepath.Join(dir, "artifacts", "out.txt")
	if err := os.MkdirAll(filepath.Dir(art), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(art, []byte("delivery evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	c := exitConfig("http://reclaim.invalid", runtime)
	reclaimOwnClaim(c, claim)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("an unconfirmed archive must keep the whole task directory and its originals: %v", err)
	}
	if _, err := os.Stat(art); err != nil {
		t.Fatalf("the original artifact must survive the failed confirmation: %v", err)
	}
	// Recovery: the Server accepted the upload, so the receipt lands; the
	// same reclaim path (or the next sweep) then frees the directory.
	digest, err := fileDigest(art)
	if err != nil {
		t.Fatal(err)
	}
	if err := confirmArtifactUpload(dir, digest); err != nil {
		t.Fatal(err)
	}
	reclaimOwnClaim(c, claim)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("after archive confirmation the claim must be reclaimed: %v", err)
	}
}

// TestExitReclaimKeepsClaimWithPendingEvents: unarchived pending log
// events keep the claim for the drain even on the exit path.
func TestExitReclaimKeepsClaimWithPendingEvents(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("2222")
	dir := newClaimDir(t, runtime, claim)
	ev := p.Event{ID: "pending-1", Kind: "log", Session: p.RunSession(claim)}
	if err := store(filepath.Join(dir, "pending-0001.json"), ev); err != nil {
		t.Fatal(err)
	}
	c := exitConfig("http://reclaim.invalid", runtime)
	reclaimOwnClaim(c, claim)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unarchived pending events must keep the claim: %v", err)
	}
}

const (
	envParentRuntime = "CV_TEST_PARENT_RUNTIME"
	envParentClaim   = "CV_TEST_PARENT_CLAIM"
	envParentMode    = "CV_TEST_PARENT_MODE"
)

// TestResidentNormalExitReclaimsOwnClaim: through the real resident entry
// points — a parent Runner (Serve, resident mode) launching the hidden
// team process exactly as start does, and observing cmd.Wait succeed —
// a team that finishes normally has its claim reclaimed by the parent
// right away, without the sweep's grace wait, while a concurrently live
// claim's workspace is untouched.
func TestResidentNormalExitReclaimsOwnClaim(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("cafe")
	// A concurrently live claim must survive the parent's exit reclaim.
	witness := newClaimDir(t, runtime, hexClaim("d00d"))
	witnessLock, err := Lock(filepath.Join(witness, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer witnessLock.Close()
	// The hidden team finishes at once: the continue file already exists.
	if e := os.WriteFile(filepath.Join(runtime, "continue"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	out, err := runResidentParent(t, runtime, claim, "normal")
	if err != nil {
		t.Fatalf("resident parent failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		t.Fatalf("the claim must be reclaimed right after the resident team's normal exit, stat err: %v", err)
	}
	if _, err := os.Stat(witness); err != nil {
		t.Fatalf("a concurrent live claim must survive the parent's exit reclaim: %v", err)
	}
}

// TestResidentAbnormalExitKeepsClaim: a resident team that exits with a
// failure keeps its claim for the periodic sweep — the parent must not
// reclaim on cmd.Wait error — and the original recovery then recycles it.
func TestResidentAbnormalExitKeepsClaim(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("bad0")
	out, err := runResidentParent(t, runtime, claim, "fail")
	if err != nil {
		t.Fatalf("resident parent failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(runtime, claim)); err != nil {
		t.Fatalf("an abnormal team exit must keep the claim for the sweep: %v", err)
	}
	// The original recovery: an aged sweep recycles the failed team's
	// directory once its events are archived.
	ageDir(t, filepath.Join(runtime, claim), 2*time.Second)
	sweepRuntime(Config{Server: "http://unused", Runtime: runtime, SweepAfterSeconds: 1}, time.Now(), func(string) {})
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		t.Fatalf("the sweep must recycle the failed team's directory: %v", err)
	}
}

// runResidentParent spawns the test executable running
// TestResidentParentBody: a real resident Serve that launches the hidden
// team process (the same binary's `team` mode) and observes its exit.
func runResidentParent(t *testing.T, runtime, claim, mode string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestResidentParentBody$", "-test.v")
	cmd.Env = append(os.Environ(),
		envParentRuntime+"="+runtime,
		envParentClaim+"="+claim,
		envParentMode+"="+mode,
		// The hidden team finishes at once and never fails on its own.
		"CV_TEST_TEAM_QUIET=1")
	if mode == "fail" {
		cmd.Env = append(cmd.Env, "CV_TEST_TEAM_FAIL=1")
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.Bytes(), err
}

// TestResidentParentBody runs inside the parent process: a real resident
// Serve over a live Server stub; the hidden team process is the same
// executable's `team` mode, exactly as start launches it.
func TestResidentParentBody(t *testing.T) {
	runtime := os.Getenv(envParentRuntime)
	if runtime == "" {
		return
	}
	residentParentBody(t, runtime, os.Getenv(envParentClaim), os.Getenv(envParentMode))
}

func residentParentBody(t *testing.T, runtime, claim, mode string) {
	t.Helper()
	proj := t.TempDir()
	if e := os.Mkdir(filepath.Join(proj, ".git"), 0700); e != nil {
		t.Fatal(e)
	}
	j := p.Job{Claim: claim, Issue: p.Issue{ID: "1"}, Project: p.Project{Name: "demo", Path: proj}}
	var claims atomic.Int32
	done := make(chan struct{}, 1)
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/claim":
			if claims.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(j)
				return
			}
			w.WriteHeader(204)
			return
		case "/api/v1/exec/event":
			var ev p.Event
			_ = json.NewDecoder(r.Body).Decode(&ev)
			if ev.ID == "node.start" {
				// The hidden team process really started: it took the
				// claim and opened its own execution.
				started <- struct{}{}
			}
			w.Write([]byte("{}"))
			return
		case "/api/v1/exec/result":
			// The team itself posted its terminal result: the real team
			// ran to its end, whatever the status.
			done <- struct{}{}
			w.Write([]byte("{}"))
			return
		case "/api/v1/exec/board":
			w.Write([]byte("[]"))
			return
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	// Capture the parent's own slog so the test can wait for the exact
	// cmd.Wait outcome signal instead of a fixed sleep: the parent logs
	// "team exit" at WARN when Wait failed and at INFO when it succeeded.
	logPath := filepath.Join(runtime, "parent-slog.log")
	logFile, e := os.Create(logPath)
	if e != nil {
		t.Fatal(e)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logFile, nil)))
	defer logFile.Close()
	// The resident Serve uses the default sweep grace: only the observed
	// normal exit may bypass it, nothing here shortens it.
	c := Config{Server: srv.URL, Runtime: runtime, Capacity: 1, PollSeconds: 1,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
	path := filepath.Join(runtime, "runner.json")
	if err := store(path, c); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	serve := make(chan error, 1)
	go func() { serve <- Serve(ctx, c, "secret", path, false, nil) }()
	// Signal 1: the hidden team posted node.start — it really started
	// and took over its claim.
	select {
	case <-started:
	case e := <-serve:
		t.Fatalf("serve exited before the team started: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatal("the resident team never started its claim")
	}
	// Signal 2: the team posted its terminal result — it really ran to
	// its end (normally or with the injected failure).
	select {
	case <-done:
	case e := <-serve:
		t.Fatalf("serve exited before the team finished: %v", e)
	case <-time.After(10 * time.Second):
		t.Fatal("the team never posted its terminal result")
	}
	claimDir := filepath.Join(runtime, claim)
	if mode == "fail" {
		// Signal 3: the parent itself logged the WARN "team exit" —
		// cmd.Wait failed and the parent chose to keep the claim for the
		// periodic sweep. Only after this positive signal must the claim
		// still be there; no fixed sleep guesses at the parent's timing.
		waitTeamExitLog(t, logPath, "WARN")
		if _, e := os.Stat(claimDir); e != nil {
			t.Fatalf("an abnormal team exit must keep the claim: %v", e)
		}
	} else {
		// Signal 3: the parent logged the INFO "team exit" — it observed
		// cmd.Wait succeed — and then reclaimed the claim right away; the
		// directory disappears without any grace wait.
		waitTeamExitLog(t, logPath, "INFO")
		for limit := time.Now().Add(10 * time.Second); ; {
			if _, e := os.Stat(claimDir); os.IsNotExist(e) {
				break
			}
			if time.Now().After(limit) {
				t.Fatal("the claim was not reclaimed after the resident team's normal exit")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	if e := <-serve; e != nil && !errors.Is(e, context.Canceled) && !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("serve failed: %v", e)
	}
}

// waitTeamExitLog waits for the parent process's slog record of the
// team's cmd.Wait outcome: a WARN "team exit" (Wait failed) or an INFO
// "team exit" (Wait succeeded). It fails the test on the bounded timeout.
func waitTeamExitLog(t *testing.T, logPath, level string) {
	t.Helper()
	marker := "msg=\"team exit\""
	for limit := time.Now().Add(10 * time.Second); time.Now().Before(limit); {
		b, e := os.ReadFile(logPath)
		if e == nil && bytes.Contains(b, []byte("level="+level)) && bytes.Contains(b, []byte(marker)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the parent never logged the %s \"team exit\" record; log:\n%s", level, logContent(t, logPath))
}

func logContent(t *testing.T, path string) string {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil {
		return fmt.Sprintf("(unreadable: %v)", e)
	}
	return string(b)
}

// TestExitReclaimRefusesSymlinkedClaim: a claim-named entry in the
// runtime that is a symlink instead of a real directory is foreign state
// — the exit path must refuse it and never follow the link to reclamation
// actions against its target, even when the target itself looks like a
// fully finished claim that the sweep would reclaim.
func TestExitReclaimRefusesSymlinkedClaim(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("9999")
	// The link target is a finished claim tree: released spool lock and
	// nothing pending, so reclaimClaimOnce would remove it if followed.
	target := newClaimDir(t, t.TempDir(), claim)
	if err := os.Symlink(target, filepath.Join(runtime, claim)); err != nil {
		t.Fatal(err)
	}
	reclaimOwnClaim(exitConfig("http://reclaim.invalid", runtime), claim)
	// The link itself must survive untouched: a buggy follow would act on
	// the target, so checking the target alone is not enough.
	fi, err := os.Lstat(filepath.Join(runtime, claim))
	if err != nil {
		t.Fatalf("a refused symlinked claim entry must stay in place: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the refused entry must still be the original symlink, got mode %v", fi.Mode())
	}
	if link, err := os.Readlink(filepath.Join(runtime, claim)); err != nil || link != target {
		t.Fatalf("the refused symlink must still point at its original target %q: link %q, err %v", target, link, err)
	}
	if _, err := os.Stat(filepath.Join(target, "spool.lock")); err != nil {
		t.Fatalf("a symlinked claim entry must be refused, never followed to its target: %v", err)
	}
}

// TestOnceNormalExitReclaimsOwnClaim: the one-shot runner entry point —
// Serve with once — claims, runs normally, and reclaims its own claim
// before returning; nothing waits for the sweep grace.
func TestOnceNormalExitReclaimsOwnClaim(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("7777")
	// The run callback must actually execute on the claimed directory, so
	// the reclaim after it is not vacuous.
	ran := false
	sawDir := false
	c := Config{Server: "http://unused", Runtime: runtime, Capacity: 1,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
	j := p.Job{Claim: claim, Project: p.Project{Name: "once", Path: t.TempDir()}, Issue: p.Issue{ID: "1"}}
	claimCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/claim" {
			claimCalls++
			if claimCalls == 1 {
				_ = json.NewEncoder(w).Encode(j)
				return
			}
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c.Server = srv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Serve(ctx, c, "tok", "unused-config-path", true, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		ran = true
		if dir != filepath.Join(runtime, claim) {
			t.Errorf("the callback must run on the claimed directory %q, got %q", filepath.Join(runtime, claim), dir)
		}
		// At callback time the claim workspace and its spool lock still
		// exist; the reclaim happens only after the run returns cleanly.
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Errorf("the claim workspace must exist while the run executes: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "spool.lock")); err != nil {
			t.Errorf("the claim's spool lock must exist while the run executes: %v", err)
		}
		sawDir = true
		return p.Result{Status: "no_changes"}, nil
	})
	if !ran || !sawDir {
		t.Fatal("the run callback never executed; the reclaim check is vacuous")
	}
	if err != nil {
		t.Fatalf("the once run must finish cleanly: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		t.Fatalf("the once run's claim must be reclaimed on normal exit without the grace wait, stat err: %v", err)
	}
}
