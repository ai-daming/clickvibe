package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestGitlockCacheLockBusyHoldsUse exercises the production Git cache
// lock path: when another holder keeps the lock, withGitCache must stop
// on the cancelled context without invoking use or creating the cache,
// and without any network access.
func TestGitlockCacheLockBusyHoldsUse(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")

	holder, err := gitlockOpen(cache + ".lock")
	if err != nil {
		t.Fatalf("open holder lock: %v", err)
	}
	defer holder.Close()
	if err := gitlockTry(holder); err != nil {
		t.Fatalf("hold cache lock: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	useCalled := false
	err = (&Client{}).withGitCache(ctx, &claimGit{cache: cache}, "", func() error {
		useCalled = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if useCalled {
		t.Fatal("use must not run while the lock is held elsewhere")
	}
	if _, serr := os.Lstat(cache); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("cache must not be created, got %v", serr)
	}
}

// TestGitlockAcquireAfterRelease confirms the same production helpers
// grant the lock once the previous holder closes its file.
func TestGitlockAcquireAfterRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.lock")
	first, err := gitlockOpen(path)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err := gitlockTry(first); err != nil {
		first.Close()
		t.Fatalf("first try: %v", err)
	}
	first.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		second, err := gitlockOpen(path)
		if err != nil {
			t.Fatalf("second open: %v", err)
		}
		err = gitlockTry(second)
		second.Close()
		if err == nil {
			return
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("second try: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock still busy after release: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestGitCacheConcurrentFetch runs two withGitCache calls concurrently
// against the same cache path, backed by an isolated local dumb-HTTP Git
// server under t.TempDir(). Both fetches must succeed and land their own
// advertised branch ref, leaving a healthy cache repository.
func TestGitCacheConcurrentFetch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, "api", "v1", "exec", p.ExecGitPath)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := gitexec.Command(ctx, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	run(gitDir, "init", "-q", "--bare", "--template=", "--object-format=sha1", ".")

	// Non-empty tree, two distinct commit OIDs, no work tree.
	blobPath := filepath.Join(tmp, "file.txt")
	if err := os.WriteFile(blobPath, []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	blob := strings.TrimSpace(run(gitDir, "hash-object", "-w", blobPath))
	mktreeCmd := gitexec.Command(ctx, "mktree")
	mktreeCmd.Dir = gitDir
	mktreeCmd.Stdin = strings.NewReader("100644 blob " + blob + "\tfile.txt\n")
	treeOut, terr := mktreeCmd.Output()
	if terr != nil {
		t.Fatalf("git mktree: %v\n%s", terr, treeOut)
	}
	tree := strings.TrimSpace(string(treeOut))
	commit := func(msg string) string {
		t.Helper()
		return strings.TrimSpace(run(gitDir,
			"-c", "user.name=test", "-c", "user.email=test@example.invalid",
			"commit-tree", "-m", msg, tree))
	}
	oidA, oidB := commit("a"), commit("b")
	if oidA == oidB {
		t.Fatalf("distinct commits required, both %s", oidA)
	}
	run(gitDir, "update-ref", "refs/heads/a", oidA)
	run(gitDir, "update-ref", "refs/heads/b", oidB)
	run(gitDir, "update-server-info")

	srv := httptest.NewServer(http.FileServer(http.Dir(tmp)))
	defer srv.Close()

	client := NewClient(srv.URL, "test", "test", filepath.Join(tmp, "client"))
	cache := filepath.Join(tmp, "cache")

	start := make(chan struct{})
	errCh := make(chan error, 2)
	oids := []string{oidA, oidB}
	for _, oid := range oids {
		go func(oid string) {
			<-start
			errCh <- client.withGitCache(ctx, &claimGit{cache: cache}, oid, func() error { return nil })
		}(oid)
	}
	close(start)

	var firstErr error
	for range oids {
		if err := <-errCh; err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		t.Errorf("concurrent withGitCache: %v", firstErr)
		t.FailNow()
	}

	for _, oid := range oids {
		out := run(cache, "-C", cache, "rev-parse", "refs/clickvibe/fetched/"+oid)
		if got := strings.TrimSpace(out); got != oid {
			t.Fatalf("fetched ref mismatch: got %s, want %s", got, oid)
		}
	}

	run(cache, "-C", cache, "fsck", "--full", "--strict")
}
