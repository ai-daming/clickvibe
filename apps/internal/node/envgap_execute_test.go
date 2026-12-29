package node

// Entry-point and boundary tests for the Runner's pre-start environment
// gap producer (#1024, Runner revision): the probes go through the real
// Execute entry, the git classification accepts only start failures, and
// the CLI probe runs through the shared typed preparation entry.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// A git that starts but exits nonzero is never a missing-tool fact: only
// a start failure proves the gap.
func TestProbeGitArbitraryExitCodeIsNotAGap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("script-based stub git needs a POSIX shell")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nexit 3\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := probeGit(); err != nil {
		t.Fatalf("a git that starts but exits nonzero must stay on the ordinary path: %v", err)
	}
}

// The role CLI check locates a managed family through the shared typed
// preparation entry: on a host with neither the family binary nor a
// managed cache, the typed CurrentlyMissingTool refusal is the proved
// cli-stage gap naming the single command token — never a bare PATH
// lookup.
func TestPrestartEnvGapCLIProbeTypedEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH-removal semantics differ on this platform")
	}
	bin := t.TempDir()
	// A working stub git keeps the git-stage probe quiet; the family
	// refusal must come from the shared typed CLI entry alone.
	gitStub := "#!/bin/sh\necho git version 2.40.0\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(gitStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	c := gapConfig("go")
	g := prestartEnvGap(context.Background(), t.TempDir(), c, nil)
	if g == nil || g.stage != p.EnvStageCLI {
		t.Fatalf("a host without the family binary and without a managed cache must produce the cli gap, got %+v", g)
	}
	if g.tool != "go" || strings.ContainsAny(g.tool, `/\ `) {
		t.Fatalf("the cli gap must name the single command token: %+v", g)
	}
}

// An unwritable runtime root refuses the claim directory itself, yet the
// tmpdir gap still travels the ordinary authenticated result transport:
// the real Execute entry posts the wait result, and the ordinary
// cancellation path is untouched.
func TestExecuteTmpDirGapStillAuthenticates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-bit refusal not reproducible on this platform")
	}
	var mu sync.Mutex
	var posted p.Result
	postedOK := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/result" {
			var res p.Result
			if err := json.NewDecoder(r.Body).Decode(&res); err == nil {
				mu.Lock()
				posted, postedOK = res, true
				mu.Unlock()
			}
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	root := t.TempDir()
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	cfg := Config{Server: srv.URL, Runtime: root}
	j := p.Job{Claim: strings.Repeat("ab", 24), Base: strings.Repeat("a", 40), Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: "1024"}}
	if err := Execute(context.Background(), cfg, "tok", j, func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
		t.Fatal("a tmpdir gap must stop before the team starts")
		return p.Result{}, nil
	}); err != nil {
		t.Fatalf("the authenticated tmpdir receipt must end the claim normally: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !postedOK || posted.Status != "wait" || posted.EnvMissing == nil {
		t.Fatalf("the tmpdir gap must reach the authenticated result transport: posted=%v ok=%v", posted, postedOK)
	}
	if posted.EnvMissing.Scope != p.EnvScopeTask || posted.EnvMissing.Stage != p.EnvStageTmpDir {
		t.Fatalf("binding mismatch: %+v", posted.EnvMissing)
	}
	if !posted.EnvMissing.Valid() {
		t.Fatalf("the posted report must be valid: %+v", posted.EnvMissing)
	}
}

// An ordinary os.Mkdir failure that is not a tmpdir gap — the claim
// directory already exists — keeps the ordinary error path.
func TestExecuteExistingClaimDirKeepsOrdinaryPath(t *testing.T) {
	runtime_ := t.TempDir()
	dir := filepath.Join(runtime_, strings.Repeat("cd", 24))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Execute(context.Background(), Config{Server: "http://127.0.0.1:1", Runtime: runtime_}, "tok",
		p.Job{Claim: strings.Repeat("cd", 24)}, func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
			t.Fatal("no team may start without a spool lock")
			return p.Result{}, nil
		}); err == nil {
		t.Fatal("an occupied claim directory must keep the ordinary failure path")
	}
}
