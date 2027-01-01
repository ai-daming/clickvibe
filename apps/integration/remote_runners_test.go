package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

const execAPI = "/api/v1/exec/"

type remoteFixture struct {
	t       *testing.T
	ctx     context.Context
	project p.Project
	archive string
	desk    *server.Server
	host    p.Host
	url     string
	mu      sync.RWMutex
	handler http.Handler
}

func newRemoteFixture(t *testing.T, project p.Project, intercept func(http.Handler) http.Handler) *remoteFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	f := &remoteFixture{t: t, ctx: ctx, project: project, archive: t.TempDir()}
	f.reopen()
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.RLock()
		defer f.mu.RUnlock()
		f.handler.ServeHTTP(w, r)
	})
	if intercept != nil {
		handler = intercept(handler)
	}
	httpd := httptest.NewServer(handler)
	f.url = httpd.URL
	t.Cleanup(httpd.Close)
	t.Cleanup(cancel)
	return f
}

func (f *remoteFixture) reopen() {
	f.t.Helper()
	f.desk, f.host = open(f.t, f.project, f.archive)
	console, err := connector.New(f.desk, connector.Config{DataDir: f.archive})
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = f.desk.Handler("secret", "admin", "test", console)
}

func (f *remoteFixture) expire(j p.Job) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	expireLeaseFile(f.t, f.archive, j.Claim)
	f.reopen()
}

func (f *remoteFixture) issue(title, body string) p.Issue {
	f.t.Helper()
	i, err := f.desk.Create(f.ctx, f.project.Name, title, body, title)
	if err != nil {
		f.t.Fatal(err)
	}
	return i
}

func (f *remoteFixture) request(method, path, claim string, out any) (int, http.Header) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.ctx, method, f.url+path, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	if strings.HasPrefix(path, execAPI) {
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-ClickVibe-Claim", claim)
	} else {
		req.SetBasicAuth("admin", "test")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		if res.StatusCode != http.StatusOK {
			f.t.Fatalf("%s %s returned HTTP %d", method, path, res.StatusCode)
		}
		if dst, ok := out.(*string); ok {
			b, err := io.ReadAll(res.Body)
			if err != nil {
				f.t.Fatal(err)
			}
			*dst = string(b)
		} else if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			f.t.Fatal(err)
		}
	}
	return res.StatusCode, res.Header
}

func (f *remoteFixture) runner(name string) node.Config {
	f.t.Helper()
	return node.Config{Server: f.url, Name: name, Runtime: f.t.TempDir(), Capacity: 1, PollSeconds: 1,
		GoBuildCache: filepath.Join(f.t.TempDir(), "go-cache"),
		Models:       p.Models{Lead: []string{"/nonexistent/lead"}, Worker: []string{"/nonexistent/worker"}, Reviewer: []string{"/nonexistent/reviewer"}}}
}

type remoteTeamView struct {
	Issue, Project string
	RunnerID       string `json:"runner_id"`
	RunnerName     string `json:"runner_name"`
}

type remoteStatus struct {
	Runners []struct {
		p.RunnerSnapshot
		Online bool
	}
	Teams []remoteTeamView
}

func (f *remoteFixture) status() (v remoteStatus) {
	f.request(http.MethodGet, "/api/status", "", &v)
	return v
}

func TestRemoteRunnersJoinSharedPool(t *testing.T) {
	f := newRemoteFixture(t, repo(t), nil)
	want := map[string]string{}
	for _, name := range []string{"mac", "ubuntu", "third"} {
		issue := f.issue("work for "+name, "shared project work")
		cfg := f.runner(name)
		config := filepath.Join(cfg.Runtime, "runner.json")
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config, data, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(f.ctx)
		done := make(chan error, 1)
		go func() { done <- node.Serve(ctx, cfg, "secret", config, false, nil) }()
		t.Cleanup(func() {
			stop()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
			// The Team is independent of its parent and must be released.
			if err := os.WriteFile(filepath.Join(cfg.Runtime, "continue"), nil, 0600); err != nil {
				t.Error(err)
			}
			drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := waitFile(drain, cfg.Runtime, "done"); err != nil {
				t.Error(err)
			}
		})
		if err := waitFile(f.ctx, cfg.Runtime, "ready"); err != nil {
			t.Fatal(err)
		}
		want[node.RunnerID(cfg.Runtime)] = issue.ID
		v := f.status()
		for attempts := 0; len(v.Runners) < len(want) && attempts < 20; attempts++ {
			// Heartbeat and Team startup are independent.
			time.Sleep(50 * time.Millisecond)
			v = f.status()
		}
		if len(v.Runners) != len(want) || len(v.Teams) != len(want) {
			t.Fatalf("after %s joined: %d Runners, %d Teams, want %d of each", name, len(v.Runners), len(v.Teams), len(want))
		}
		names := map[string]string{}
		for _, r := range v.Runners {
			if !r.Online || r.Capacity != 1 || r.Name == "" {
				t.Fatalf("invalid Runner status: %+v", r)
			}
			names[r.ID] = r.Name
		}
		if names[node.RunnerID(cfg.Runtime)] != name {
			t.Fatalf("Runner name mismatch: %v", names)
		}
		seen := map[string]bool{}
		for _, tm := range v.Teams {
			if seen[tm.RunnerID] || want[tm.RunnerID] != tm.Issue || names[tm.RunnerID] != tm.RunnerName || tm.Project != f.project.Name {
				t.Fatalf("wrong Team ownership: %+v", tm)
			}
			seen[tm.RunnerID] = true
		}
	}
}

type remoteCandidate struct {
	job    p.Job
	result p.Result
}

// Work is deterministic, but the Runner must fetch the base, own its own
// repository, and transfer the new commit through its normal delivery path.
func makeRemoteCandidate(ctx context.Context, j p.Job, dir, filename, content string) (remoteCandidate, error) {
	if j.Project.Path != "" || j.LocalRepo != filepath.Join(dir, "repo.git") {
		return remoteCandidate{}, errors.New("claim is not using a Runner-local repository")
	}
	if _, err := os.Stat(filepath.Join(j.LocalRepo, "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
		return remoteCandidate{}, fmt.Errorf("claim repository depends on external Git objects: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "repos", fmt.Sprintf("%x.git", sha256.Sum256([]byte(j.Project.Name))))); err != nil {
		return remoteCandidate{}, fmt.Errorf("missing per-Runner bare cache: %w", err)
	}
	wt := filepath.Join(dir, "fixture-work")
	if _, err := remoteGit(ctx, j.LocalRepo, "worktree", "add", "--detach", wt, j.Base); err != nil {
		return remoteCandidate{}, err
	}
	if err := os.WriteFile(filepath.Join(wt, filename), []byte(content), 0600); err != nil {
		return remoteCandidate{}, err
	}
	if _, err := remoteGit(ctx, wt, "add", "--", filename); err != nil {
		return remoteCandidate{}, err
	}
	if _, err := remoteGit(ctx, wt, "-c", "user.name=Runner Fixture", "-c", "user.email=fixture@example.org", "-c", "commit.gpgSign=false", "commit", "-m", content); err != nil {
		return remoteCandidate{}, err
	}
	head, err := remoteGit(ctx, wt, "rev-parse", "HEAD")
	return remoteCandidate{j, p.Result{Status: "ready", Head: head, Summary: content, Evidence: "fixture verified",
		Review: p.Review{Decision: "approve", Message: "verified " + content, Head: head, Base: j.Base, Digest: j.Digest}}}, err
}

func startRemoteCandidate(f *remoteFixture, cfg node.Config, filename, content string, resume func(context.Context, p.Sink) error) (remoteCandidate, <-chan error) {
	f.t.Helper()
	ready := make(chan remoteCandidate, 1)
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(f.ctx)
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			f.t.Error("Runner did not stop after cancellation")
		}
	})
	go func() {
		defer close(done)
		done <- node.Serve(ctx, cfg, "secret", "", true, func(ctx context.Context, j p.Job, _ p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
			candidate, err := makeRemoteCandidate(ctx, j, dir, filename, content)
			if err != nil {
				return p.Result{}, err
			}
			ready <- candidate
			if resume != nil {
				if err := resume(ctx, s); err != nil {
					return p.Result{}, err
				}
			}
			return candidate.result, nil
		})
	}()
	select {
	case candidate := <-ready:
		return candidate, done
	case err := <-done:
		f.t.Fatalf("%s ended before preparing a candidate: %v", cfg.Name, err)
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
	}
	return remoteCandidate{}, nil
}

func (f *remoteFixture) finished(done <-chan error) error {
	f.t.Helper()
	select {
	case err := <-done:
		return err
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
		return nil
	}
}

func (f *remoteFixture) merged(c remoteCandidate, issue p.Issue) {
	f.t.Helper()
	i, err := f.host.Get(f.ctx, issue.ID)
	if err != nil || !i.Closed || c.job.Issue.ID != issue.ID {
		f.t.Fatalf("issue %s was not delivered by its claimant: closed=%v err=%v", issue.ID, i.Closed, err)
	}
	assertBranchRemoved(f.t, f.project.Path, c.job.Branch)
	if got := git(f.t, f.project.Path, "rev-parse", "refs/heads/"+f.project.Base); got != c.result.Head {
		f.t.Fatalf("merged target %s = %s, want delivered head %s", f.project.Base, got, c.result.Head)
	}
}

func waitRemoteResume(ctx context.Context, wake <-chan struct{}) error {
	select {
	case <-wake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// remoteGit runs git in dir and returns its trimmed stdout. Stdout and stderr
// are captured separately so diagnostics that some hosts print on stderr (for
// example macOS xcrun cache warnings from the git shim) never contaminate the
// returned output; stderr is preserved verbatim on failures.
func remoteGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("fixture git %s: %w: stdout %q stderr %q", args[0], err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}
