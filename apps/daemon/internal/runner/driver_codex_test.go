package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexDriverLinkedGitWritableRoots(t *testing.T) {
	ctx := context.Background()
	w := newWorktrees(t, newOriginRepo(t))
	lead := mustPrepare(t, w, 127)
	worker, err := w.CreateSubtask(ctx, lead, "w-fixture")
	if err != nil {
		t.Fatal(err)
	}
	review, err := w.PrepareReview(ctx, lead, gitT(t, lead.Dir, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.CleanupReview(ctx, lead, review); err != nil {
			t.Error(err)
		}
	})
	common := gitT(t, lead.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	leadGit := gitT(t, lead.Dir, "rev-parse", "--absolute-git-dir")
	workerGit := gitT(t, worker.Dir, "rev-parse", "--absolute-git-dir")
	gitT(t, common, "pack-refs", "--all", "--prune")
	logs := filepath.Join(common, "logs", "refs", "heads", "clickvibe")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		config   SessionConfig
		writable []string
	}{
		{
			name: "lead",
			config: SessionConfig{WorkDir: lead.Dir, Env: map[string]string{
				"CLICKVIBE_WORKER_ROOT":     lead.WorkerRoot(),
				"CLICKVIBE_WORKER_ENDPOINT": filepath.Join(lead.WorkerRoot(), "requests"),
			}},
			writable: []string{leadGit, filepath.Join(common, "objects"),
				filepath.Join(common, "refs", "heads", "clickvibe"), logs, lead.WorkerRoot()},
		},
		{name: "worker", config: SessionConfig{WorkDir: worker.Dir},
			writable: []string{workerGit, filepath.Join(common, "objects")}},
		{name: "reviewer", config: SessionConfig{WorkDir: review.Dir}},
	} {
		t.Run(test.name, func(t *testing.T) {
			args, err := (CLI{}).codexArgs(ctx, test.config)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, arg := range args {
				options, ok := strings.CutPrefix(arg, "sandbox_workspace_write.writable_roots=")
				if ok {
					if err := json.Unmarshal([]byte(options), &got); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !reflect.DeepEqual(got, test.writable) {
				t.Fatalf("writable roots %v, want %v", got, test.writable)
			}
		})
	}
}
