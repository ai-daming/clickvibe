package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

// TestExitReclaimRemovesOwnClaimImmediately: after a normal exit the
// claim's own reclaim removes the workspace right away — no 30-minute
// grace wait — while a concurrent live claim and an unrelated stale
// claim stay untouched.
func TestExitReclaimRemovesOwnClaimImmediately(t *testing.T) {
	runtime := t.TempDir()
	mine := newClaimDir(t, runtime, hexClaim("abcd"))
	other := newClaimDir(t, runtime, hexClaim("beef")) // another live team, lock held
	otherLock, err := Lock(filepath.Join(other, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer otherLock.Close()
	stale := newClaimDir(t, runtime, hexClaim("feed")) // still inside the sweep grace window

	c := Config{Server: "http://reclaim.invalid", Runtime: runtime}
	before := time.Now()
	reclaimOwnClaim(c, "tok", mine)
	if time.Since(before) > 10*time.Second {
		t.Fatalf("the exit reclaim must not wait for the grace period")
	}
	if _, err := os.Stat(filepath.Join(runtime, mine)); !os.IsNotExist(err) {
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
	c := Config{Server: "http://reclaim.invalid", Runtime: runtime}
	reclaimOwnClaim(c, "tok", claim)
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
	reclaimOwnClaim(c, "tok", claim)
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
	c := Config{Server: "http://reclaim.invalid", Runtime: runtime}
	reclaimOwnClaim(c, "tok", claim)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unarchived pending events must keep the claim: %v", err)
	}
}

const (
	envExitRuntime = "CV_TEST_EXIT_RUNTIME"
	envExitClaim   = "CV_TEST_EXIT_CLAIM"
)

// TestChildNormalExitReclaimsOwnClaim: through the real team-child entry
// point — Child, the executable's own `team` mode, run in a separate
// process exactly as start does — a run that finishes normally removes its
// own claim directory right away, without the sweep's grace wait, and a
// concurrently live claim's workspace is untouched.
func TestChildNormalExitReclaimsOwnClaim(t *testing.T) {
	if runtime := os.Getenv(envExitRuntime); runtime != "" {
		childNormalExitBody(t, runtime)
		return
	}
	runtime := t.TempDir()
	claim := hexClaim("cafe")
	// A concurrently live claim must survive the child's exit reclaim.
	witness := newClaimDir(t, runtime, hexClaim("d00d"))
	witnessLock, err := Lock(filepath.Join(witness, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer witnessLock.Close()
	c := Config{Server: "http://unused", Runtime: runtime}
	j := p.Job{Claim: claim, Project: p.Project{Name: "exit-child", Path: t.TempDir()}, Issue: p.Issue{ID: "1"}}
	slot, err := lockTask(teamPath(c, j))
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChildNormalExitReclaimsOwnClaim$", "-test.v")
	cmd.Env = append(os.Environ(), envExitRuntime+"="+runtime, envExitClaim+"="+claim)
	cmd.ExtraFiles = []*os.File{slot}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(input).Encode(j); err != nil {
		t.Error(err)
	}
	input.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child failed: %v\n%s", err, &out)
	}
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		t.Fatalf("the child's own claim must be reclaimed right after its normal exit, stat err: %v", err)
	}
	if _, err := os.Stat(witness); err != nil {
		t.Fatalf("a concurrent live claim must survive the child's exit reclaim: %v", err)
	}
}

// childNormalExitBody runs inside the child process: a real Child call
// over fd 3 and stdin, with the run finishing normally. The claim
// directory must be gone by the time Child returns.
func childNormalExitBody(t *testing.T, runtime string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	claim := os.Getenv(envExitClaim)
	c := Config{Server: srv.URL, Runtime: runtime, Capacity: 1,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ran := false
	err := Child(ctx, c, "secret", os.Stdin, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		ran = true
		if _, err := os.Stat(filepath.Join(runtime, claim)); err != nil {
			fmt.Fprintf(os.Stderr, "workspace must exist while the team runs: %v\n", err)
			os.Exit(1)
		}
		return p.Result{Status: "no_changes"}, nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "child run failed: %v\n", err)
		os.Exit(1)
	}
	if !ran {
		fmt.Fprintln(os.Stderr, "the run never executed")
		os.Exit(1)
	}
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "claim not reclaimed after normal exit: %v\n", err)
		os.Exit(1)
	}
}

// TestOnceNormalExitReclaimsOwnClaim: the one-shot runner entry point —
// Serve with once — claims, runs normally, and reclaims its own claim
// before returning; nothing waits for the sweep grace.
func TestOnceNormalExitReclaimsOwnClaim(t *testing.T) {
	runtime := t.TempDir()
	claim := hexClaim("7777")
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
		return p.Result{Status: "no_changes"}, nil
	})
	if err != nil {
		t.Fatalf("the once run must finish cleanly: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		t.Fatalf("the once run's claim must be reclaimed on normal exit without the grace wait, stat err: %v", err)
	}
}
