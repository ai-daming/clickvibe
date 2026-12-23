package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestRunnerGitCacheRebuildsAfterDeletion(t *testing.T) {
	pr := repo(t)
	d, _ := open(t, pr, t.TempDir())
	httpd := httptest.NewServer(d.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()
	runtime := t.TempDir()
	cfg := node.Config{Runtime: runtime, Server: httpd.URL, Models: p.Models{
		Lead: []string{"true"}, Worker: []string{"true"}, Reviewer: []string{"true"},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	for _, issue := range []string{"first", "second"} {
		if _, err := d.Create(ctx, pr.Name, issue, "cache fixture", issue); err != nil {
			t.Fatal(err)
		}
		run := func(_ context.Context, j p.Job, _ p.Models, dir string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
			if j.Project.Path != "" || filepath.Dir(j.LocalRepo) != dir {
				t.Fatalf("Runner did not bind a local repository: project path %q, checkout %q", j.Project.Path, j.LocalRepo)
			}
			root := filepath.Join(runtime, "repos")
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			var caches []string
			for _, e := range entries {
				if e.IsDir() && strings.HasSuffix(e.Name(), ".git") {
					caches = append(caches, filepath.Join(root, e.Name()))
				}
			}
			if len(caches) != 1 {
				t.Fatalf("expected one bare cache, found %v", caches)
			}
			if got := git(t, caches[0], "rev-parse", "--is-bare-repository"); got != "true" {
				t.Fatalf("expected a bare cache, got %s", got)
			}
			git(t, caches[0], "cat-file", "-e", j.Base+"^{commit}")
			storage := node.CollectStorageSnapshot(cfg, time.Now(), 0, "")
			var measured bool
			for _, entry := range storage.Entries {
				if entry.Kind == p.StorageGitCache {
					measured = entry.CountedInAdmin && entry.Bytes > 0 && entry.Bytes <= storage.AdminBytes
				}
			}
			if !measured {
				t.Fatalf("Git cache missing from runtime storage: %+v", storage)
			}
			if issue == "first" {
				if err := os.RemoveAll(caches[0]); err != nil {
					t.Fatal(err)
				}
				git(t, j.LocalRepo, "cat-file", "-e", j.Base+"^{commit}")
			}
			return p.Result{Status: "no_changes", Summary: "cache verified"}, nil
		}
		if err := node.Serve(ctx, cfg, "secret", "", true, run); err != nil {
			t.Fatal(err)
		}
	}
}
