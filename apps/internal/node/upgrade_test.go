package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Use the test executable itself for the hidden team command. File descriptors,
// the lifecycle lock and the HTTP client are all real.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "team" && os.Args[2] == "-config" {
		var cfg Config
		if err := load(os.Args[3], &cfg); err != nil {
			panic(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := Child(ctx, cfg, "secret", os.Stdin, func(ctx context.Context, j p.Job, _ p.Models, dir string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
			if os.Getenv("CV_TEST_TEAM_FAIL") != "" {
				return p.Result{}, errors.New("injected team failure")
			}
			if os.Getenv("CV_TEST_TEAM_QUIET") == "" {
				if e := sink.Log(ctx, p.Event{ID: "working", Agent: "worker", Role: "worker", Kind: "running"}); e != nil {
					return p.Result{}, e
				}
			}
			for ctx.Err() == nil {
				if _, e := os.Stat(filepath.Join(cfg.Runtime, "continue")); e == nil {
					_, e = sink.Board(ctx, p.BoardRequest{ID: "1", Agent: "reviewer", Role: "reviewer", Op: "post", Text: "alive"})
					return p.Result{Status: "no_changes", Summary: "finished"}, e
				}
				time.Sleep(20 * time.Millisecond)
			}
			return p.Result{}, ctx.Err()
		})
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	code := m.Run()
	cleanupSharedGocasesScratch()
	cleanupSharedTeamTestBinary()
	os.Exit(code)
}

// TestRunnerReplacementKeepsTeam runs a real upgrade — the parent runner is
// replaced while the hidden team process keeps running — and pins the sweep
// cooperation on top of the replacement contract: the active team's claim
// directory and team.log survive an aged sweep because its spool lock is
// held, and once the team is dead and its events are archived the sweep
// recycles the directory together with its team.log. The parent never
// touches a shared teams.log anywhere.
func TestRunnerReplacementKeepsTeam(t *testing.T) {
	claim := strings.Repeat("ab", 24) // the Server-minted 48-hex format the sweep accepts
	runtime := t.TempDir()
	proj := t.TempDir()
	if e := os.Mkdir(filepath.Join(proj, ".git"), 0700); e != nil {
		t.Fatal(e)
	}
	ready := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	var claims, posts, nodeStarts, nodeFinishes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/claim":
			if claims.Add(1) != 1 {
				w.WriteHeader(204)
				return
			}
			_ = json.NewEncoder(w).Encode(p.Job{Claim: claim, Issue: p.Issue{ID: "1"}, Project: p.Project{Name: "demo", Path: proj}})
			return
		case "/api/v1/exec/event":
			var event p.Event
			_ = json.NewDecoder(r.Body).Decode(&event)
			if event.ID == "working" {
				ready <- struct{}{}
			}
			if event.ID == "node.start" && event.Role == "runner" && event.Agent == "runner" && event.Kind == "start" {
				nodeStarts.Add(1)
				if event.Session != p.RunSession(claim) {
					t.Errorf("node.start session = %q, want the run's marker %q", event.Session, p.RunSession(claim))
				}
			}
			if event.ID == "node.finish" && event.Role == "runner" && event.Agent == "runner" && event.Kind == "decision" {
				nodeFinishes.Add(1)
				if event.Session != p.RunSession(claim) {
					t.Errorf("node.finish session = %q, want the run's marker %q", event.Session, p.RunSession(claim))
				}
			}
		case "/api/v1/exec/board":
			posts.Add(1)
			w.Write([]byte("[]"))
			return
		case "/api/v1/exec/result":
			done <- struct{}{}
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	cfg := Config{Server: srv.URL, Runtime: runtime, Capacity: 1, PollSeconds: 1, SweepAfterSeconds: 1, Models: p.Models{Lead: []string{"lead"}, Reviewer: []string{"review"}, Worker: []string{"worker"}}}
	path := filepath.Join(runtime, "runner.json")
	if err := store(path, cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serve := make(chan error, 1)
	go func() { serve <- Serve(ctx, cfg, "secret", path, false, nil) }()
	select {
	case <-ready:
	case err := <-serve:
		t.Fatalf("exited before start: %v", err)
	case <-ctx.Done():
		b, _ := os.ReadFile(filepath.Join(runtime, claim, "team.log"))
		t.Fatal(string(b), ctx.Err())
	}
	// The live team keeps its own team.log; the parent holds no handle on it.
	teamLog := filepath.Join(runtime, claim, "team.log")
	before, err := os.ReadFile(teamLog)
	if err != nil {
		t.Fatalf("the active team must keep its own team.log: %v", err)
	}
	cancel()
	if e := <-serve; e != nil && !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if e := Serve(t.Context(), cfg, "secret", path, true, nil); e == nil || e.Error() != "no free team slot" {
		t.Fatalf("new runner lost active count: %v", e)
	}
	// An aged sweep must leave the live team — its spool lock is held —
	// untouched, including its team.log.
	var notes []string
	ageDir(t, filepath.Join(runtime, claim), 2*time.Hour)
	sweepRuntime(cfg, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(teamLog); err != nil {
		t.Fatalf("a live team's team.log must never be swept: %v", err)
	}
	after, err := os.ReadFile(teamLog)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("the sweep must not touch an active team's log:\nbefore: %s\nafter: %s", before, after)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("sweeping around a live team must report no failures: %v", got)
	}
	if e := os.WriteFile(filepath.Join(runtime, "continue"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("team did not report after restart")
	}
	for limit := time.Now().Add(3 * time.Second); ; {
		n, e := activeCount(runtime)
		if e != nil {
			t.Fatal(e)
		}
		if n == 0 {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("team slot was not released")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if claims.Load() != 1 || posts.Load() != 1 {
		t.Fatal(claims.Load(), posts.Load())
	}
	if nodeStarts.Load() != 1 || nodeFinishes.Load() != 1 {
		t.Fatalf("node events over HTTP: start=%d finish=%d", nodeStarts.Load(), nodeFinishes.Load())
	}
	// The team that replaced the parent is a hot upgrade: the exit
	// notification was lost with the old process, so the original
	// recovery applies — the periodic sweep recycles the dead team's
	// claim directory together with its team.log.
	notes = nil
	ageDir(t, filepath.Join(runtime, claim), 2*time.Second)
	sweepRuntime(cfg, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(filepath.Join(runtime, claim)); !os.IsNotExist(err) {
		t.Fatalf("the dead team's directory must be recycled, team.log included: %v", err)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("reclamation must be clean: %v", got)
	}
	if _, err := os.Stat(filepath.Join(runtime, "teams.log")); !os.IsNotExist(err) {
		t.Fatalf("no shared teams.log may exist at any point: %v", err)
	}
}
