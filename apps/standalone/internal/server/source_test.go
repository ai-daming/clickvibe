package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func commitAll(t *testing.T, pr p.Project) string {
	t.Helper()
	gitTest(t, pr.Path, "add", "-A")
	gitTest(t, pr.Path, "commit", "-m", "test")
	return gitTest(t, pr.Path, "rev-parse", "HEAD")
}

func TestIntakeSourceRejectsUnknownProject(t *testing.T) {
	s, _, _, _ := setup(t, false)
	if _, err := s.IntakeSource(context.Background(), "nope"); err == nil {
		t.Fatal("expected error for unknown project")
	}
}

func TestIntakeSourceRejectsInvalidSHA(t *testing.T) {
	s, f, _, _ := setup(t, false)
	f.base = "not-a-sha"
	if _, err := s.IntakeSource(context.Background(), "demo"); err == nil {
		t.Fatal("expected error for invalid sha")
	}
}

func TestIntakeSourceCanceledContext(t *testing.T) {
	s, _, _, _ := setup(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.IntakeSource(ctx, "demo"); err == nil {
		t.Fatal("expected error on canceled context")
	}
}

func TestIntakeSourceFilesFilter(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "a/b.txt", "hello\nworld\n")
	write(t, pr.Path, "c.txt", "other\n")
	f.base = commitAll(t, pr)

	src, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	all, err := src.Files(context.Background(), "")
	if err != nil || !strings.Contains(all, "a/b.txt") || !strings.Contains(all, "c.txt") {
		t.Fatalf("Files all = %q, %v", all, err)
	}
	sel, _ := src.Files(context.Background(), "b.txt")
	if strings.Contains(sel, "c.txt") || !strings.Contains(sel, "a/b.txt") {
		t.Fatalf("Files filter = %q", sel)
	}
	if got, _ := src.Files(context.Background(), "zzz-nothing"); got != "" {
		t.Fatalf("Files no-match = %q", got)
	}
}

func TestIntakeSourceSearchLiteral(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "a/b.txt", "hello\na.b\naxb\n")
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	out, err := src.Search(context.Background(), "a.b")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !strings.Contains(out, "a/b.txt:2:a.b") || strings.Contains(out, "axb") {
		t.Fatalf("Search literal = %q", out)
	}
	if out, err := src.Search(context.Background(), "hello"); err != nil || !strings.Contains(out, "a/b.txt:1:hello") {
		t.Fatalf("missing hello line: %q", out)
	}
	if got, err := src.Search(context.Background(), "no-such-thing"); err != nil || got != "" {
		t.Fatalf("Search no-match = %q, %v", got, err)
	}
}

func TestIntakeSourceRead(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "a/b.txt", "l1\nl2\nl3\n")
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	if out, _ := src.Read(context.Background(), "a/b.txt", 2); out != "l2\nl3" {
		t.Fatalf("Read start=2 = %q", out)
	}
	if out, _ := src.Read(context.Background(), "a/b.txt", 0); out != "l1\nl2\nl3" {
		t.Fatalf("Read start=0 = %q", out)
	}
	if _, err := src.Read(context.Background(), "a/b.txt", -1); err == nil {
		t.Fatal("expected error for negative start")
	}
	if _, err := src.Read(context.Background(), "../../etc/passwd", 1); err == nil {
		t.Fatal("expected error for escaping path")
	}
	if _, err := src.Read(context.Background(), "missing.txt", 1); err == nil {
		t.Fatal("expected error for path outside snapshot")
	}
}

func TestIntakeSourceRejectsUntrackedSymlinkEscape(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "keep.txt", "keep\n")
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	// untracked file must not appear
	write(t, pr.Path, "untracked.txt", "x\n")
	if out, _ := src.Files(context.Background(), ""); strings.Contains(out, "untracked") {
		t.Fatalf("untracked leaked: %q", out)
	}
	// symlink committed must not be a snapshot file
	if err := os.Symlink(filepath.Join(pr.Path, "keep.txt"), filepath.Join(pr.Path, "link.txt")); err != nil {
		t.Fatal(err)
	}
	f.base = commitAll(t, pr)
	if out, _ := src.Files(context.Background(), ""); strings.Contains(out, "link.txt") {
		t.Fatalf("symlink leaked: %q", out)
	}
	if out, _ := src.Files(context.Background(), "../"); out != "" {
		t.Fatalf("escape filter = %q", out)
	}
}

func TestIntakeSourceSnapshotStableAcrossCommits(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "a/b.txt", "old1\nold2\n")
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	write(t, pr.Path, "a/b.txt", "changed\n")
	f.base = commitAll(t, pr)
	if out, _ := src.Read(context.Background(), "a/b.txt", 1); !strings.Contains(out, "old1") || strings.Contains(out, "changed") {
		t.Fatalf("snapshot not stable: %q", out)
	}
	fresh, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("second IntakeSource: %v", err)
	}
	if out, _ := fresh.Read(context.Background(), "a/b.txt", 1); !strings.Contains(out, "changed") {
		t.Fatalf("fresh snapshot stale: %q", out)
	}
}

func TestIntakeSourceTruncation(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	var b strings.Builder
	for i := 0; i < 300; i++ {
		b.WriteString(strings.Repeat("x", 100))
		b.WriteString("\n")
	}
	write(t, pr.Path, "big.txt", b.String())
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), "demo")
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	if out, _ := src.Search(context.Background(), "xxx"); !strings.Contains(out, "truncated") {
		t.Fatalf("Search not truncated")
	}
	if out, _ := src.Read(context.Background(), "big.txt", 1); !strings.Contains(out, "truncated") {
		t.Fatalf("Read not truncated")
	}
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type failingBase struct{ *fixture }

func (f *failingBase) Base(context.Context) (string, error) {
	return f.base, errors.New("fetch failed")
}

func TestIntakeSourcePrefersProjectCommitAndFailsOnFetchError(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	write(t, pr.Path, "file.txt", "old deployed")
	deployed := commitAll(t, pr)
	gitTest(t, pr.Path, "branch", "deployed")
	write(t, pr.Path, "file.txt", "project version")
	write(t, pr.Path, "base-only.txt", "tracked")
	f.base = commitAll(t, pr)
	gitTest(t, pr.Path, "checkout", "deployed")
	write(t, pr.Path, "file.txt", "dirty worktree")
	write(t, pr.Path, "other.txt", "untracked")

	src, err := s.IntakeSource(ctx, pr.Name)
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	if got, err := src.Read(ctx, "file.txt", 0); err != nil || got != "project version" {
		t.Fatalf("Read = %q, %v, want project version", got, err)
	}
	if hits, err := src.Search(ctx, "project version"); err != nil || hits != "file.txt:1:project version" {
		t.Fatalf("Search = %v, %v", hits, err)
	}
	files, err := src.Files(ctx, "")
	if err != nil || files != "base-only.txt\nfile.txt" {
		t.Fatalf("Files = %v, %v", files, err)
	}
	if head := gitTest(t, pr.Path, "rev-parse", "HEAD"); head != deployed {
		t.Fatal("HEAD moved during IntakeSource")
	}
	if dirty, err := os.ReadFile(filepath.Join(pr.Path, "file.txt")); err != nil || string(dirty) != "dirty worktree" {
		t.Fatal("dirty worktree modified")
	}

	s.hosts[pr.Name] = &failingBase{f}
	if stale, err := s.IntakeSource(ctx, pr.Name); stale != nil || err == nil || !strings.Contains(err.Error(), "fetch failed") {
		t.Fatalf("IntakeSource with failing base = %v, want fetch failed error", err)
	}
}

func TestIntakeSourceRejectsNonCommitBase(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "file.txt", "x")
	commitAll(t, pr)
	f.base = gitTest(t, pr.Path, "rev-parse", "HEAD:file.txt")
	if _, err := s.IntakeSource(t.Context(), pr.Name); err == nil {
		t.Fatal("blob SHA accepted as base")
	}
}

func TestIntakeSourceRejectsNonRepo(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	plain := t.TempDir()
	pr.Path = plain
	s.projects[pr.Name] = pr
	if _, err := s.IntakeSource(context.Background(), pr.Name); err == nil {
		t.Fatal("expected error for non-checkout directory")
	}
}

func TestIntakeSourceRejectsRepoSubdirectory(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "file.txt", "x\n")
	f.base = commitAll(t, pr)
	pr.Path = filepath.Join(pr.Path, "sub")
	s.projects[pr.Name] = pr
	if err := os.MkdirAll(pr.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IntakeSource(context.Background(), pr.Name); err == nil {
		t.Fatal("expected error for subdirectory of repo")
	}
}

func TestIntakeSourceChinesePath(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, filepath.Join(pr.Path, "中文目录"), "文件.txt", "needle\n")
	f.base = commitAll(t, pr)

	src, err := s.IntakeSource(context.Background(), pr.Name)
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	files, err := src.Files(context.Background(), "文件")
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if !strings.Contains(files, "中文目录/文件.txt") {
		t.Fatalf("Files missing chinese path: %q", files)
	}
	hits, err := src.Search(context.Background(), "needle")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !strings.Contains(hits, "中文目录/文件.txt") {
		t.Fatalf("Search missing chinese path: %q", hits)
	}
}

func TestIntakeSourceReadPreservesIndentationAndBlankLines(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "file.txt", "  indented\n\n\ttab\n")
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), pr.Name)
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	got, err := src.Read(context.Background(), "file.txt", 0)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != "  indented\n\n\ttab" {
		t.Fatalf("Read(0) = %q", got)
	}
	got, err = src.Read(context.Background(), "file.txt", 2)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got != "\n\ttab" {
		t.Fatalf("Read(2) = %q", got)
	}
}

func TestIntakeSourceBinaryRejected(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "bin.dat", string([]byte{'a', 0x00, 'b'}))
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), pr.Name)
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	if _, err := src.Read(context.Background(), "bin.dat", 0); err == nil {
		t.Fatal("expected error for binary file")
	}
}

func TestIntakeSourceSymlinkRejected(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "real.txt", "hello\n")
	if err := os.Symlink("real.txt", filepath.Join(pr.Path, "link.txt")); err != nil {
		t.Fatalf("symlink unsupported: %v", err)
	}
	f.base = commitAll(t, pr)
	src, err := s.IntakeSource(context.Background(), pr.Name)
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	files, err := src.Files(context.Background(), "")
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if strings.Contains(files, "link.txt") {
		t.Fatalf("symlink leaked into snapshot: %q", files)
	}
	if _, err := src.Read(context.Background(), "link.txt", 0); err == nil {
		t.Fatal("expected error reading symlink")
	}
}

func TestIntakeSourceFailureCauseAndLiteralFlag(t *testing.T) {
	_, _, err := intakeRun(t.Context(), t.TempDir(), 4096, "grep", "-F", "-e", "hello")
	if err == nil {
		t.Fatal("expected error outside a git repository")
	}
	msg := err.Error()
	if msg == "exit status 1" || strings.HasPrefix(msg, "exit status") {
		t.Fatalf("bare exit status, no cause: %q", msg)
	}
	if lines := strings.Count(msg, "\n"); lines != 0 {
		t.Fatalf("diagnostic must be single line, got %d newlines: %q", lines, msg)
	}
	if len(msg) > 4096 {
		t.Fatalf("diagnostic not bounded: %d chars", len(msg))
	}

	s, f, pr, _ := setup(t, false)
	write(t, pr.Path, "flag.go", "-n\n")
	f.base = commitAll(t, pr)

	src, err := s.IntakeSource(t.Context(), pr.Name)
	if err != nil {
		t.Fatalf("IntakeSource: %v", err)
	}
	hits, err := src.Search(t.Context(), "-n")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, h := range strings.Split(hits, "\n") {
		if h == "flag.go:1:-n" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected flag.go:1:-n in %v", hits)
	}
	if _, err := src.Read(t.Context(), "HEAD:flag.go", 0); err == nil {
		t.Fatal("HEAD:flag.go should be rejected")
	}
	if _, err := src.Read(t.Context(), "--help", 0); err == nil {
		t.Fatal("--help should be rejected")
	}
}
