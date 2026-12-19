package team

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectChecksStayInTheirCopy(t *testing.T) {
	repo, wt := initRepo(t), t.TempDir()
	tm := &team{repo: repo, dir: t.TempDir(), job: baseJob(repo), base: headSHA(t, repo), sink: &memSink{repo: repo}}
	t.Setenv("PROJECT_FIXTURE", repo)
	t.Setenv("TMPDIR", t.TempDir())
	tm.job.Project.Checks = [][]string{{"sh", "-ec", `
        echo ok > check
        echo ok > "$TMPDIR/tmp"
        if touch "$PROJECT_FIXTURE/from-check" 2>/dev/null; then exit 25; fi
    `}}
	if err := tm.checks(t.Context(), wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt, "check")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "from-check")); !os.IsNotExist(err) {
		t.Fatalf("source touched: %v", err)
	}
}

func TestRefuseSharedCacheOverlappingCheckout(t *testing.T) {
	repo := initRepo(t)
	tm := &team{repo: repo, dir: t.TempDir()}
	for _, path := range []string{repo, filepath.Dir(repo), filepath.Join(repo, "cache"), tm.dir, filepath.Join(tm.dir, "wt")} {
		t.Setenv("GOCACHE", path)
		if _, err := tm.memberEnv(&member{id: "lead"}); err == nil {
			t.Errorf("unsafe writable cache %s", path)
		}
	}
}

func TestCacheValidationDoesNotCreateFilesInSource(t *testing.T) {
	repo := initRepo(t)
	tm := &team{dir: t.TempDir(), repo: repo}
	path := filepath.Join(repo, "cache", "new")
	t.Setenv("GOCACHE", path)
	if _, err := tm.memberEnv(&member{id: "review"}); err == nil {
		t.Fatal("expected refusal")
	}
	if _, err := os.Stat(filepath.Join(repo, "cache")); !os.IsNotExist(err) {
		t.Fatalf("cache created before validation: %v", err)
	}
}
