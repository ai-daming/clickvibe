package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSweepAgentTempContinuesAfterDeletionFailure(t *testing.T) {
	state := t.TempDir()
	w := Worktrees{StateDir: state}
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	cutoff := now.Add(-24 * time.Hour)
	repo := filepath.Join(state, "agent-tmp", "retired__repo__name")
	scope := func(name string, stamp time.Time) string {
		t.Helper()
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Join(path, "task"), 0700); err != nil {
			t.Fatal(err)
		}
		ageSweepEntry(t, path, stamp)
		return path
	}
	failed := scope("issue-1", old)
	stale := scope("issue-2", old)
	active := scope("issue-3", old)
	fresh := scope("issue-4", now)
	unknown := scope("issue-5", old)
	invalid := scope("issue-06", old)
	refreshed := scope("issue-8", old)
	outside := t.TempDir()
	link := filepath.Join(repo, "issue-7")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	repoLink := filepath.Join(state, "agent-tmp", "other__repo")
	if err := os.Symlink(outside, repoLink); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	var reports []string
	var checked []string
	w.sweepAgentStorage(t.Context(), cutoff, cutoff,
		func(_ context.Context, repo string, issue int) (bool, error) {
			checked = append(checked, fmt.Sprintf("%s#%d", repo, issue))
			if issue == 5 {
				return false, errors.New("database is busy")
			}
			if issue == 8 {
				ageSweepEntry(t, refreshed, now)
			}
			return issue != 3, nil
		},
		func(err error) { reports = append(reports, err.Error()) },
		func(root *os.Root, name string) error {
			if name == "issue-1" {
				return &os.PathError{Op: "remove", Path: "ignored", Err: errors.New("operation not permitted\npassword=hidden " + strings.Repeat("x", 800))}
			}
			return root.RemoveAll(name)
		})
	wantChecked := []string{"retired/repo__name#1", "retired/repo__name#2", "retired/repo__name#3", "retired/repo__name#5", "retired/repo__name#8"}
	if !reflect.DeepEqual(checked, wantChecked) {
		t.Fatalf("ownership checks %v, want %v", checked, wantChecked)
	}
	if len(reports) != 2 || !strings.Contains(reports[0], "issue-1") ||
		!strings.Contains(reports[0], "operation not permitted") ||
		strings.Contains(reports[0], "hidden") || strings.ContainsAny(reports[0], "\r\n") || len(reports[0]) > 600 ||
		!strings.Contains(reports[1], "issue-5") || !strings.Contains(reports[1], "database is busy") {
		t.Fatalf("maintenance diagnostics: %q", reports)
	}
	for _, path := range []string{failed, active, fresh, unknown, invalid, refreshed, link, repoLink, outside} {
		assertSweepEntry(t, path, true)
	}
	assertSweepEntry(t, stale, false)
	after, err := os.Stat(repo)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("repository lock inode changed: %v", err)
	}
}

func TestSweepGoCacheRecognizesOnlyOldObjects(t *testing.T) {
	state := t.TempDir()
	cache := filepath.Join(state, "cache", "go-build")
	w := Worktrees{StateDir: state}
	now := time.Now()
	old := now.Add(-6 * 24 * time.Hour)
	cutoff := now.Add(-5*24*time.Hour - time.Hour)
	object := func(shard, hex, suffix string) string {
		return filepath.Join(cache, shard, strings.Repeat(hex, 64)+suffix)
	}
	file := func(path string, stamp time.Time, mode os.FileMode) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), mode); err != nil {
			t.Fatal(err)
		}
		ageSweepEntry(t, path, stamp)
		return path
	}
	action := file(object("aa", "a", "-a"), old, 0600)
	data := file(object("aa", "a", "-d"), old, 0600)
	newData := file(object("bb", "b", "-d"), now, 0600)
	wrongShard := file(object("bb", "c", "-d"), old, 0600)
	unknown := file(filepath.Join(cache, "bb", "unrelated-d"), old, 0600)
	trimMarker := file(filepath.Join(cache, "trim.txt"), old, 0600)
	executable := object("cc", "c", "-d")
	file(filepath.Join(executable, "test"), old, 0700)
	ageSweepEntry(t, executable, old)
	unrelatedDir := object("dd", "d", "-d")
	unrelated := file(filepath.Join(unrelatedDir, "unexpected"), old, 0600)
	ageSweepEntry(t, unrelatedDir, old)
	outside := file(filepath.Join(t.TempDir(), "outside"), old, 0600)
	link := filepath.Join(cache, "aa", "aa"+strings.Repeat("b", 62)+"-d")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	outsideShard := t.TempDir()
	shardTarget := file(filepath.Join(outsideShard, strings.Repeat("e", 64)+"-d"), old, 0600)
	if err := os.Symlink(outsideShard, filepath.Join(cache, "ee")); err != nil {
		t.Fatal(err)
	}

	var reports []string
	w.SweepAgentStorage(t.Context(), cutoff, cutoff, nil, func(err error) { reports = append(reports, err.Error()) })
	if len(reports) != 1 || !strings.Contains(reports[0], "reject symlink") || !strings.Contains(reports[0], "ee") {
		t.Fatalf("sweep diagnostics: %q", reports)
	}
	for _, path := range []string{action, data, executable} {
		assertSweepEntry(t, path, false)
	}
	for _, path := range []string{newData, wrongShard, unknown, trimMarker, unrelated, outside, link, shardTarget} {
		assertSweepEntry(t, path, true)
	}
}

func TestSweepGoCacheRechecksUseBeforeRemoving(t *testing.T) {
	w := Worktrees{}
	dir, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const name = "cache-file"
	if err := dir.WriteFile(name, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cutoff := now.Add(-24 * time.Hour)
	path := filepath.Join(dir.Name(), name)
	ageSweepEntry(t, path, cutoff.Add(-time.Hour))
	before, err := dir.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	ageSweepEntry(t, path, now)
	removed, err := w.removeOldCacheFile(dir, name, before, cutoff)
	if err != nil || removed {
		t.Fatalf("cache file used after inspection was eligible for removal: removed=%v err=%v", removed, err)
	}
	assertSweepEntry(t, path, true)
}

func ageSweepEntry(t *testing.T, path string, stamp time.Time) {
	t.Helper()
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
}

func assertSweepEntry(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if (want && err != nil) || (!want && !errors.Is(err, os.ErrNotExist)) {
		t.Fatalf("Lstat %s, want present=%v: %v", path, want, err)
	}
}
