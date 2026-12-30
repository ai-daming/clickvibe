package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

func slotClient(t *testing.T, handle http.HandlerFunc) (*Client, Config) {
	t.Helper()
	cfg := beatConfig(1, 1)
	cfg.Runtime = t.TempDir()
	c := NewClient("http://test.invalid", "key", "", cfg.Runtime)
	c.http.Transport = restartTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer key" {
			t.Fatal("missing claim authentication")
		}
		w := httptest.NewRecorder()
		handle(w, r)
		return w.Result(), nil
	})
	return c, cfg
}

func TestQueueSlotIndependent(t *testing.T) {
	var paths []string
	c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		j := p.Job{Claim: "claim", Project: p.Project{Name: "p"}, Issue: p.Issue{ID: "work"}}
		if r.URL.Path != "/api/v1/exec/claim/work" {
			j.Queue = &p.QueueVerify{}
			j.Issue.ID = "queue"
		}
		_ = json.NewEncoder(w).Encode(j)
	})
	ctx := t.Context()
	for _, full := range []bool{true, false} {
		var team *os.File
		if full {
			var err error
			team, err = lockTask(teamPath(cfg, p.Job{}))
			if err != nil {
				t.Fatal(err)
			}
		}
		paths = nil
		n, err := activeCount(cfg.Runtime)
		if err != nil {
			t.Fatal(err)
		}
		q, lock, err := c.claimSlot(ctx, cfg, n)
		if err != nil || q.Queue == nil || lock == nil {
			t.Fatalf("queue claim: %v", err)
		}
		want := "/api/v1/exec/claim"
		if full {
			want += "/queue"
		}
		if len(paths) != 1 || paths[0] != want {
			t.Fatalf("paths %v want %s", paths, want)
		}
		if full {
			team.Close()
		}
		if n, err := activeCount(cfg.Runtime); err != nil || n != 0 {
			t.Fatal("queue counted as team", n, err)
		}
		ageDir(t, lock.Name(), idleAge)
		sweepRuntime(cfg, time.Now(), func(string) {})
		held, err := lockHeld(lock.Name())
		if err != nil || !held {
			t.Fatal("sweep detached live queue lock", err)
		}
		work, wl, err := c.claimSlot(ctx, cfg, 0)
		if err != nil || work.Queue != nil || wl == nil || len(paths) != 2 || paths[1] != "/api/v1/exec/claim/work" {
			t.Fatalf("expected work only: %v %v", paths, err)
		}
		if n, err := activeCount(cfg.Runtime); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if job, l, err := c.claimSlot(ctx, cfg, 1); err != nil || job.Claim != "" || l != nil || len(paths) != 2 {
			t.Fatal("polled with both slots occupied", paths, err)
		}
		wl.Close()
		lock.Close()
		if held, err := lockHeld(lock.Name()); err != nil || held {
			t.Fatal("queue slot not released", err)
		}
	}
}

func TestQueueSlotFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"empty", 204, false}, {"old-server", 404, false}, {"transient", 503, true}, {"unauthenticated", 401, true}, {"wrong-job", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/api/v1/exec/claim/queue" {
					t.Fatalf("unsafe fallback: %s", r.URL)
				}
				if calls == 1 {
					w.WriteHeader(tc.status)
					if tc.status == 200 {
						io.WriteString(w, `{"claim":"unexpected"}`)
					}
					return
				}
				_ = json.NewEncoder(w).Encode(p.Job{Claim: "q", Queue: &p.QueueVerify{}})
			})
			if j, l, err := c.claimSlot(t.Context(), cfg, 1); (err != nil) != tc.wantErr || l != nil || j.Claim != "" || calls != 1 {
				t.Fatal("first poll", calls, err)
			}
			j, l, err := c.claimSlot(t.Context(), cfg, 1)
			if err != nil || l == nil || j.Queue == nil || calls != 2 {
				t.Fatal("reservation leaked", err, calls)
			}
			l.Close()
		})
	}
}

func TestQueueSlotBusyAndInvalid(t *testing.T) {
	calls := 0
	c, cfg := slotClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/v1/exec/claim/work" {
			t.Fatalf("unsafe fallback: %s", r.URL)
		}
		if calls == 1 {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(p.Job{Claim: "second", Queue: &p.QueueVerify{}})
	})
	path := filepath.Join(cfg.Runtime, "queue.lock")
	held, err := lockTask(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, l, err := c.claimSlot(t.Context(), cfg, 0); err != nil || l != nil || calls != 1 {
		t.Fatal("legacy work-only poll", err, calls)
	}
	if _, l, err := c.claimSlot(t.Context(), cfg, 0); err == nil || l != nil || calls != 2 {
		t.Fatal("accepted second queue job", err, calls)
	}
	held.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := storageTestLink(t, "foreign", path); err != nil {
		t.Fatal(err)
	}
	if _, l, err := c.claimSlot(t.Context(), cfg, 1); !isQueueLinkRejection(err) || l != nil || calls != 2 {
		t.Fatal("bad queue lock must fail before polling", err, calls)
	}
}

// Run Child in a separate process, just as start does. Only that process
// installs the in-memory HTTP transport. The parent closes its copy of the
// flock before the child checks what a replacement Runner can claim.
func TestQueueSlotReplacement(t *testing.T) {
	const env = "CV_TEST_QUEUE_RUNTIME"
	runtime := os.Getenv(env)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if runtime == "" {
		runtime = t.TempDir()
		cfg := Config{Runtime: runtime}
		lock, err := lockTask(queuePath(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQueueSlotReplacement$")
		cmd.Env = append(os.Environ(), env+"="+runtime)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := startTeamProcess(cmd, lock); err != nil {
			t.Fatal(err)
		}
		lock.Close()
		proj := t.TempDir()
		if err := os.Mkdir(filepath.Join(proj, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
		j := p.Job{Claim: "queue", Project: p.Project{Name: "demo", Path: proj}, Issue: p.Issue{ID: "1"}, Queue: &p.QueueVerify{}}
		if err := json.NewEncoder(input).Encode(j); err != nil {
			t.Error(err)
		}
		input.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child failed: %v\n%s", err, &out)
		}
		if held, err := lockHeld(queuePath(cfg)); err != nil || held {
			t.Fatal("child left queue slot busy", err)
		}
		return
	}
	cfg := beatConfig(1, 3600)
	cfg.Runtime = runtime
	snapshots := make(chan p.RunnerSnapshot, 1)
	polled := make(chan string, 1)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/tick":
			if r.Header.Get("X-ClickVibe-Claim") == "team" {
				w.WriteHeader(http.StatusConflict)
				return
			}
		case "/api/v1/exec/heartbeat", "/api/v1/exec/heartbeat-paths", "/api/v1/exec/heartbeat-capabilities":
			var snap p.RunnerSnapshot
			if err := json.NewDecoder(r.Body).Decode(&snap); err != nil {
				t.Error(err)
			}
			snapshots <- snap
		case "/api/v1/exec/claim", "/api/v1/exec/claim/work", "/api/v1/exec/claim/queue":
			polled <- r.URL.Path
			w.WriteHeader(204)
			return
		}
		io.WriteString(w, "{}")
	}))
	http.DefaultTransport = srv.Client().Transport
	cfg.Server = srv.URL
	err := Child(ctx, cfg, "key", os.Stdin, func(ctx context.Context, j p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		// A different runtime gets its ownership verdict from the Server.
		other := cfg
		other.Runtime = t.TempDir()
		j.Claim, j.Queue = "team", nil
		if err := Execute(ctx, other, "key", j, func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
			t.Error("revoked Team reached execution")
			return p.Result{}, nil
		}); !errors.Is(err, ErrRevoked) {
			t.Fatalf("Server did not exclude competing Team: %v", err)
		}
		stop, done := serveNode(t, cfg)
		defer stopServe(t, stop, done)
		select {
		case snap := <-snapshots:
			if snap.Active != 0 || snap.Capacity != 1 {
				t.Fatalf("wrong occupancy: %+v", snap)
			}
		case <-ctx.Done():
			t.Fatal("missing heartbeat")
		}
		select {
		case path := <-polled:
			if path != "/api/v1/exec/claim/work" {
				t.Fatalf("replacement polled %s", path)
			}
		case <-ctx.Done():
			t.Fatal("replacement failed to poll")
		}
		return p.Result{Status: "no_changes"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
