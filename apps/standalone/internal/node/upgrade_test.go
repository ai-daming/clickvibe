package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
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
		err := Child(ctx, cfg, "secret", os.Stdin, func(ctx context.Context, j p.Job, _ p.Models, dir string, sink p.Sink) (p.Result, error) {
			if e := sink.Log(ctx, p.Event{ID: "working", Agent: "worker", Role: "worker", Kind: "running"}); e != nil {
				return p.Result{}, e
			}
			for ctx.Err() == nil {
				if _, e := os.Stat(filepath.Join(cfg.Runtime, "continue")); e == nil {
					_, e = sink.Board(ctx, p.BoardRequest{ID: "1", Agent: "reviewer", Role: "reviewer", Op: "post", Text: "alive"})
					return p.Result{Status: "ready", Summary: "finished"}, e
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
	os.Exit(m.Run())
}

func TestRunnerReplacementKeepsTeam(t *testing.T) {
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
			_ = json.NewEncoder(w).Encode(p.Job{Claim: "alive", Issue: p.Issue{ID: "1"}, Project: p.Project{Name: "demo", Path: proj}})
			return
		case "/api/v1/exec/event":
			var event p.Event
			_ = json.NewDecoder(r.Body).Decode(&event)
			if event.ID == "working" {
				ready <- struct{}{}
			}
			if event.ID == "node.start" && event.Role == "runner" && event.Agent == "runner" && event.Kind == "start" {
				nodeStarts.Add(1)
			}
			if event.ID == "node.finish" && event.Role == "runner" && event.Agent == "runner" && event.Kind == "decision" {
				nodeFinishes.Add(1)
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
	cfg := Config{Server: srv.URL, Runtime: runtime, Capacity: 1, PollSeconds: 1, Models: p.Models{Lead: []string{"lead"}, Reviewer: []string{"review"}, Worker: []string{"worker"}}}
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
		b, _ := os.ReadFile(filepath.Join(runtime, "teams.log"))
		t.Fatal(string(b), ctx.Err())
	}
	cancel()
	if e := <-serve; e != nil && !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if e := Serve(t.Context(), cfg, "secret", path, true, nil); e == nil || e.Error() != "no free team slot" {
		t.Fatalf("new runner lost active count: %v", e)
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
}
