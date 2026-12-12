package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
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
	home := t.TempDir()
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
		{name: "worker with personal space", config: SessionConfig{WorkDir: worker.Dir, Env: map[string]string{"CLICKVIBE_WORKER_HOME": home}},
			writable: []string{workerGit, filepath.Join(common, "objects"), home}},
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

func TestCodexSandboxConfig(t *testing.T) {
	ctx := context.Background()
	w := newWorktrees(t, newOriginRepo(t))
	lead := mustPrepare(t, w, 128)

	for _, tc := range []struct {
		name              string
		cfg               SessionConfig
		wantSandbox       string
		wantWritableRoots bool
	}{
		{
			name:              "default workspace-write",
			cfg:               SessionConfig{WorkDir: lead.Dir},
			wantSandbox:       config.SandboxWorkspaceWrite,
			wantWritableRoots: true,
		},
		{
			name:              "danger-full-access skips writable roots",
			cfg:               SessionConfig{WorkDir: lead.Dir, Role: config.Role{Sandbox: config.SandboxDangerFullAccess}},
			wantSandbox:       config.SandboxDangerFullAccess,
			wantWritableRoots: false,
		},
		{
			name:              "read-only request overrides role sandbox",
			cfg:               SessionConfig{WorkDir: lead.Dir, ReadOnly: true, Role: config.Role{Sandbox: config.SandboxDangerFullAccess}},
			wantSandbox:       config.SandboxReadOnly,
			wantWritableRoots: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexSandbox(tc.cfg); got != tc.wantSandbox {
				t.Fatalf("codexSandbox = %q, want %q", got, tc.wantSandbox)
			}
			args, err := (CLI{}).codexArgs(ctx, tc.cfg)
			if err != nil {
				t.Fatalf("codexArgs: %v", err)
			}
			hasRoots := false
			for _, arg := range args {
				if strings.HasPrefix(arg, "sandbox_workspace_write.writable_roots=") {
					hasRoots = true
				}
			}
			if hasRoots != tc.wantWritableRoots {
				t.Fatalf("has writable_roots = %v, want %v (args=%v)", hasRoots, tc.wantWritableRoots, args)
			}
		})
	}
}

func TestCodexManagedWritableRootsMatchChildEnv(t *testing.T) {
	w := newManagedWorktrees(t)
	issue := mustPrepare(t, w, 19)
	review := prepareManagedReview(t, w, issue)
	cli := CLI{StateDir: w.StateDir}
	paths, canonical, err := cli.prepareManagedPaths(t.Context(), review.Dir)
	if err != nil {
		t.Fatal(err)
	}
	base := SessionConfig{
		WorkDir: canonical, managed: paths,
		Env: map[string]string{"GOCACHE": "/override/cache", "TMPDIR": "/override/tmp"},
	}
	for _, tc := range []struct {
		name     string
		mode     string
		readOnly bool
	}{
		{"workspace write", config.SandboxWorkspaceWrite, false},
		{"danger full access", config.SandboxDangerFullAccess, false},
		{"role read only", config.SandboxReadOnly, false},
		{"request read only", config.SandboxWorkspaceWrite, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.Role.Sandbox, cfg.ReadOnly = tc.mode, tc.readOnly
			args, err := cli.codexArgs(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			var roots []string
			for _, arg := range args {
				if raw, ok := strings.CutPrefix(arg, "sandbox_workspace_write.writable_roots="); ok {
					if err := json.Unmarshal([]byte(raw), &roots); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.mode == config.SandboxWorkspaceWrite && !tc.readOnly {
				env, err := cli.childEnv(cfg)
				if err != nil {
					t.Fatal(err)
				}
				var fromEnv []string
				for _, name := range []string{"GOCACHE=", "TMPDIR="} {
					for _, entry := range env {
						if value, ok := strings.CutPrefix(entry, name); ok {
							fromEnv = append(fromEnv, value)
						}
					}
				}
				if !reflect.DeepEqual(roots, []string{paths.goCache, paths.tempDir}) || !reflect.DeepEqual(roots, fromEnv) {
					t.Fatalf("managed writable roots %v, child env paths %v", roots, fromEnv)
				}
			} else if len(roots) != 0 {
				t.Fatalf("unexpected managed writable roots: %v", roots)
			}
		})
	}
}

func TestCodexRequestCannotGrantArbitraryWorkerRoot(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 45)
	cli := CLI{StateDir: w.StateDir}
	unrelated := t.TempDir()
	cfg := SessionConfig{WorkDir: lead.Dir, Env: map[string]string{
		"CLICKVIBE_WORKER_ROOT": unrelated, "CLICKVIBE_WORKER_ENDPOINT": filepath.Join(unrelated, "endpoint"),
	}}
	if _, err := cli.codexArgs(t.Context(), cfg); err == nil {
		t.Fatal("request granted an unrelated writable root")
	}
	workerRoot := lead.WorkerRoot()
	if err := os.MkdirAll(filepath.Dir(workerRoot), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unrelated, workerRoot); err != nil {
		t.Fatal(err)
	}
	cfg.Env["CLICKVIBE_WORKER_ROOT"], cfg.Env["CLICKVIBE_WORKER_ENDPOINT"] = workerRoot, filepath.Join(workerRoot, "endpoint")
	if _, err := cli.codexArgs(t.Context(), cfg); err == nil {
		t.Fatal("request granted a redirected worker root")
	}
}
