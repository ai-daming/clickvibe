package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func jsonDecode(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

// TestNeedsInputResultReleasesSlot: a job that ends on a hard stop returns
// a needs_input result (the Server's human-decision hold) and Execute
// exits cleanly — the claim directory's spool lock is released, so the
// runner's capacity slot is free for the next job immediately.
func TestNeedsInputResultReleasesSlot(t *testing.T) {
	var result p.Result
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/result" {
			if err := jsonDecode(r, &result); err != nil {
				t.Error(err)
			}
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	runtime := t.TempDir()
	c := Config{Server: srv.URL, Runtime: runtime}
	j := p.Job{Claim: "halted", Project: p.Project{Name: "project", Path: t.TempDir()}, Issue: p.Issue{ID: "test"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Execute(ctx, c, "tok", j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		return p.Result{Status: "needs_input", Summary: "halt summary"}, nil
	})
	if err != nil {
		t.Fatalf("a needs_input result must finish the claim cleanly: %v", err)
	}
	if result.Status != "needs_input" || result.Summary != "halt summary" {
		t.Fatalf("the structured stop summary must reach the server: %+v", result)
	}
	lock, err := Lock(filepath.Join(runtime, "halted", "spool.lock"))
	if err != nil {
		t.Fatalf("the slot must be released right after the run: %v", err)
	}
	lock.Close()
	if _, err := os.Stat(filepath.Join(runtime, "halted")); err != nil {
		t.Fatalf("the claim dir stays until the sweep ages it out: %v", err)
	}
	// The spool lock alone cannot prove the runner's capacity slot is free:
	// measure the release the way the runner itself does — the .team owner
	// lock accounting — and prove the next job of the same issue can be
	// claimed and executed right away.
	n, err := activeCount(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the .team slot must be released after a needs_input run, activeCount=%d", n)
	}
	next, err := Lock(teamPath(c, j))
	if err != nil {
		t.Fatalf("the next claim of the same issue must be lockable: %v", err)
	}
	next.Close()
	j2 := j
	j2.Claim = "second"
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := Execute(ctx2, c, "tok", j2, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		return p.Result{Status: "no_changes"}, nil
	}); err != nil {
		t.Fatalf("the next job must proceed after the released slot: %v", err)
	}
}

// TestServeClaimsNextJobAfterTeamExit: through the Serve loop itself — the
// path that owns the capacity accounting — a team that exits frees its .team
// slot and the loop goes on to claim and execute the next queued job. The
// runs execute for real: the first job holds its .team lock while it runs
// (the slot is taken), ends as a needs_input stop, and only then does the
// accounting return to zero and the second job get its turn.
func TestServeClaimsNextJobAfterTeamExit(t *testing.T) {
	// The test owns the real Serve loop and the .team slot lifecycle, not
	// the host's user systemd: on Linux the real enterTeamScope would call
	// busctl and move this very test process into a transient scope (up to
	// 5s per Serve), so isolate it behind the platform seam — the real
	// implementation keeps its own coverage in team_resources_linux_test.go.
	scopeCalls := 0
	prevScope := enterTeamScopeFn
	enterTeamScopeFn = func(_ Config, _ context.Context) error {
		scopeCalls++
		return nil
	}
	t.Cleanup(func() { enterTeamScopeFn = prevScope })

	runtime := t.TempDir()
	cfg := Config{Runtime: runtime, Capacity: 1, PollSeconds: 1,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
	j1 := p.Job{Claim: "first", Project: p.Project{Name: "p", Path: t.TempDir()}, Issue: p.Issue{ID: "one"}}
	j2 := p.Job{Claim: "second", Project: p.Project{Name: "p", Path: t.TempDir()}, Issue: p.Issue{ID: "two"}}
	var mu sync.Mutex
	var served []string
	var runErrs []string
	claimN := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/exec/claim" {
			w.Write([]byte("{}"))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch n := claimN.Add(1); n {
		case 1:
			served = append(served, j1.Claim)
			_ = json.NewEncoder(w).Encode(j1)
		case 2:
			served = append(served, j2.Claim)
			_ = json.NewEncoder(w).Encode(j2)
		default:
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	cfg.Server = srv.URL
	// run records what the run observed and returns the stop the first job
	// ends with; while it runs, its .team slot is genuinely held.
	checkSlot := func(j p.Job) {
		n, err := activeCount(runtime)
		if err != nil {
			runErrs = append(runErrs, fmt.Sprintf("activeCount: %v", err))
		} else if n != 1 {
			runErrs = append(runErrs, fmt.Sprintf("%s: the .team slot must be held while the team runs, activeCount=%d", j.Claim, n))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := Serve(ctx, cfg, "key", "", true, func(_ context.Context, j p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		mu.Lock()
		checkSlot(j)
		mu.Unlock()
		return p.Result{Status: "needs_input", Summary: "halt: waiting for a human decision"}, nil
	}); err != nil {
		t.Fatalf("the first job must run through Serve and stop cleanly: %v", err)
	}
	n, err := activeCount(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the .team slot must be released after the needs_input stop, activeCount=%d", n)
	}
	if err := Serve(ctx, cfg, "key", "", true, func(_ context.Context, j p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		mu.Lock()
		checkSlot(j)
		mu.Unlock()
		return p.Result{Status: "no_changes", Summary: "done"}, nil
	}); err != nil {
		t.Fatalf("the second job must be claimed and executed after the slot freed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(served) != 2 || served[0] != "first" || served[1] != "second" {
		t.Fatalf("both queued jobs must be claimed in order, got %v", served)
	}
	if len(runErrs) != 0 {
		t.Fatalf("slot accounting broken while teams ran: %v", runErrs)
	}
	if scopeCalls != 2 {
		t.Fatalf("each claimed job must pass through the team scope step, got %d calls", scopeCalls)
	}
}
