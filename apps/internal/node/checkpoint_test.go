package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestExecuteCheckpoint(t *testing.T) {
	const token = "fixture-runner-token"
	claim := strings.Repeat("ab", 24)
	repo := initGitRepo(t, t.TempDir())
	claimed := headSHAOf(t, repo)
	gitRun(t, repo, "commit", "--allow-empty", "-qm", "new target")
	base := headSHAOf(t, repo)
	gitPath := strings.TrimSpace(gitRun(t, repo, "--exec-path"))
	gitHTTP := &cgi.Handler{
		Path: filepath.Join(gitPath, "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(repo), "GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=uploadpack.allowAnySHA1InWant", "GIT_CONFIG_VALUE_0=true"},
	}
	original := errors.New("session-audit timed out")
	for _, tc := range []struct {
		name, status, failure string
		runErr                error
		bundle, plain         bool
	}{
		{name: "run error", status: "failed", runErr: original, bundle: true},
		{name: "model wait", status: "wait", bundle: true},
		{name: "timeout needs input", status: "needs_input", bundle: true},
		{name: "archive failure", status: "failed", failure: "archive", runErr: original, bundle: true},
		{name: "no integration", status: "failed", failure: "empty", runErr: original, plain: true},
		{name: "pack failure", status: "failed", failure: "pack", runErr: original, plain: true},
		{name: "rejected transfer", status: "wait", failure: "reject", bundle: true, plain: true},
		{name: "unknown transfer", status: "failed", failure: "unknown", runErr: original, bundle: true},
		{name: "ambiguous server failure", status: "failed", failure: "server", runErr: original, bundle: true},
		{name: "revoked transfer", status: "wait", failure: "revoked", bundle: true},
		{name: "expired before transfer", status: "wait", failure: "expired", bundle: true},
		{name: "canceled run", status: "failed", failure: "canceled", runErr: original},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := t.TempDir()
			var bundled, plain []p.Result
			var bundleData []byte
			var tickCount int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/exec/git/info/refs", "/api/v1/exec/git/git-upload-pack":
					r.URL.Path = "/" + filepath.Base(repo) + strings.TrimPrefix(r.URL.Path, "/api/v1/exec/git")
					gitHTTP.ServeHTTP(w, r)
				case "/api/v1/exec/base":
					_ = json.NewEncoder(w).Encode(base)
				case "/api/v1/exec/tick":
					tickCount++
				case "/api/v1/exec/event":
					var event p.Event
					if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
						t.Error(err)
					}
					if tc.failure == "archive" && event.ID == "node.finish" {
						http.Error(w, "archive unavailable", http.StatusUnprocessableEntity)
					}
				case "/api/v1/exec/git/bundle":
					result, data, err := readCheckpointBundle(r)
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					bundled = append(bundled, result)
					bundleData = data
					switch tc.failure {
					case "reject":
						http.Error(w, token+"\n"+claim+"\n"+runtime+"\n"+strings.Repeat("supplemental detail ", 28)+"incompatible bundle", http.StatusUnprocessableEntity)
					case "unknown":
						panic(http.ErrAbortHandler)
					case "server":
						w.WriteHeader(http.StatusInternalServerError)
					case "revoked":
						w.WriteHeader(http.StatusConflict)
					case "expired":
						if len(bundled) == 1 {
							w.Header().Set("X-ClickVibe-Lease-Expired", "1")
							w.WriteHeader(http.StatusConflict)
						}
					}
				case "/api/v1/exec/result":
					var result p.Result
					if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
						t.Error(err)
					}
					plain = append(plain, result)
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cfg := Config{Server: srv.URL, Runtime: runtime}
			job := p.Job{Claim: claim, Project: p.Project{Name: "demo", Base: "main"},
				Issue: p.Issue{ID: "689"}, Branch: "clickvibe/test", Base: claimed, Head: claimed}
			var head string
			err := Execute(ctx, cfg, token, job, func(ctx context.Context, job p.Job, _ p.Models, _ string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
				result := p.Result{Status: tc.status, Summary: "model wait reason"}
				switch tc.failure {
				case "canceled":
					head = claimed
					cancel()
				case "empty":
					return p.Result{}, tc.runErr
				case "pack":
					head = strings.Repeat("0a", 20)
				default:
					// The current target advances between claim and integration.
					if _, err := sink.Base(ctx); err != nil {
						t.Fatal(err)
					}
					tree := strings.TrimSpace(gitRun(t, job.LocalRepo, "rev-parse", base+"^{tree}"))
					head = strings.TrimSpace(gitRun(t, job.LocalRepo, "commit-tree", tree, "-p", base, "-m", "integrated"))
				}
				result.Head, result.CheckpointBase = head, base
				return result, tc.runErr
			})
			srv.Close() // Join handlers before reading their captured results.
			if tc.runErr != nil && tc.failure != "canceled" && !errors.Is(err, tc.runErr) {
				t.Errorf("Execute error = %v, want original %v", err, tc.runErr)
			}
			if tc.failure == "canceled" && !errors.Is(err, context.Canceled) {
				t.Errorf("Execute error = %v, want cancellation", err)
			}
			if tc.failure == "revoked" && !errors.Is(err, ErrRevoked) {
				t.Errorf("Execute error = %v, want revocation", err)
			}
			if tc.runErr == nil && tc.failure != "revoked" && err != nil {
				t.Errorf("Execute error = %v", err)
			}
			wantBundles := 0
			if tc.bundle {
				wantBundles = 1
			}
			if tc.failure == "expired" {
				wantBundles = 2
				if tickCount != 2 {
					t.Errorf("one lease renewal before the refused transfer: ticks=%d", tickCount)
				}
			}
			if len(bundled) != wantBundles || (len(plain) == 1) != tc.plain || len(plain) > 1 {
				t.Fatalf("bundle submissions = %d, plain submissions = %d", len(bundled), len(plain))
			}
			reason := "model wait reason"
			if tc.runErr != nil {
				reason = tc.runErr.Error()
			}
			for _, result := range append(bundled, plain...) {
				if result.Status != tc.status || !strings.Contains(result.Summary, reason) {
					t.Errorf("result status or reason lost: %+v", result)
				}
			}
			if tc.bundle {
				result := bundled[0]
				if result.Head != head || result.CheckpointBase != base || !result.HasCheckpoint() {
					t.Errorf("checkpoint fields lost: %+v", result)
				}
				header, _, _ := strings.Cut(string(bundleData), "\n\n")
				if !strings.Contains(header, "-"+base+" ") || !strings.Contains(header, head+" refs/clickvibe/bundle") {
					t.Errorf("bundle does not describe checkpoint %s relative to %s: %q", head, base, header)
				}
			}
			if tc.plain {
				result := plain[0]
				if result.Head != "" || result.CheckpointBase != "" {
					t.Errorf("fallback claimed a checkpoint: %+v", result)
				}
				if tc.failure != "empty" && !strings.Contains(result.Summary, "checkpoint synchronization failed") {
					t.Errorf("missing diagnostic: %q", result.Summary)
				}
				if tc.failure == "reject" && !strings.Contains(result.Summary, "incompatible bundle") {
					t.Errorf("diagnostic lost trailing cause: %q", result.Summary)
				}
				if len([]rune(result.Summary)) > 400 {
					t.Errorf("unbounded summary: %q", result.Summary)
				}
				for _, unsafe := range []string{token, claim, runtime, "\n"} {
					if strings.Contains(result.Summary, unsafe) {
						t.Errorf("unsafe summary: %q", result.Summary)
					}
				}
			}
		})
	}
}

func readCheckpointBundle(r *http.Request) (p.Result, []byte, error) {
	var result p.Result
	reader, err := r.MultipartReader()
	if err != nil {
		return result, nil, err
	}
	meta, err := reader.NextPart()
	if err != nil {
		return result, nil, err
	}
	if err := json.NewDecoder(meta).Decode(&result); err != nil {
		return result, nil, err
	}
	part, err := reader.NextPart()
	if err != nil {
		return result, nil, err
	}
	data, err := io.ReadAll(part)
	return result, data, err
}
