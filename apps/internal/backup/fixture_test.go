package backup

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func timeBase(n int) time.Time { return time.Date(2026, 12, 22, 0, n, 0, 0, time.UTC) }

// fixture builds a quiesced fake installation: a data directory with
// leases absent, a Git project with a local decision ref, and a config
// file. It returns the config path and the destination root parent.
type fixture struct {
	t        *testing.T
	root     string
	dataDir  string
	project  string
	config   string
	dest     string
	nowCount int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	git(t) // skip when git is unavailable
	f := &fixture{t: t}
	f.root = t.TempDir()
	f.dataDir = filepath.Join(f.root, "data")
	f.project = filepath.Join(f.root, "repo")
	f.dest = filepath.Join(f.root, "backup-dest")
	for _, d := range []string{
		filepath.Join(f.dataDir, "events"),
		filepath.Join(f.dataDir, "issuearchive", "abc123"),
		filepath.Join(f.dataDir, "leases"),
		filepath.Join(f.dataDir, "index"),
		filepath.Join(f.project),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(f.dataDir, "events", "e1.json"), []byte(`{"id":"e1"}`+"\n"), 0o644)
	write(t, filepath.Join(f.dataDir, "issuearchive", "abc123", "a.gz"), []byte("archive-bytes"), 0o644)
	write(t, filepath.Join(f.dataDir, "index", "logs.sqlite3"), []byte("rebuildable"), 0o644)
	// json.Marshal escapes the Windows backslashes in the paths; hand
	// concatenation would produce invalid JSON there.
	cfg, err := json.Marshal(Config{
		DataDir:  f.dataDir,
		Projects: []ConfigProject{{Name: "demo", Path: f.project}},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.root, "server.json"), cfg, 0o644)
	f.config = filepath.Join(f.root, "server.json")
	initRepo(t, f.project)
	return f
}

func git(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
}

func initRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
			"HOME="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644)
	run("add", ".")
	run("commit", "-qm", "init")
	run("update-ref", "refs/clickvibe/decisions/demo", "HEAD")
}

func write(t *testing.T, path string, b []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, b, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) run() *Manifest {
	f.t.Helper()
	f.nowCount++
	base := timeBase(f.nowCount)
	m, err := Run(f.dest, f.config, RunOptions{Now: func() time.Time { return base }})
	if err != nil {
		f.t.Fatalf("Run: %v", err)
	}
	return m
}

func (f *fixture) restore(ref, target string) *Manifest {
	f.t.Helper()
	m, err := Restore(f.dest, ref, target, RestoreOptions{})
	if err != nil {
		f.t.Fatalf("Restore: %v", err)
	}
	return m
}
