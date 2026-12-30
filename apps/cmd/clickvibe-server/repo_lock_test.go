package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// initRepo creates a real Git repository for the ownership tests. The
// canonical identity and the lock both depend on Git's actual answers, so
// the tests run the real tool, never a stub.
func initRepo(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", path, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return path
}

func project(name, path string) p.Project {
	return p.Project{Name: name, Kind: "local", Path: path}
}

func TestCanonicalRepoIdentityCollapsesWorktreeAndSymlinkAliases(t *testing.T) {
	repo := initRepo(t)
	id, err := canonicalRepoIdentity(context.Background(), repo)
	if err != nil {
		t.Fatalf("identity: %v", err)
	}

	// A linked worktree of the same repository shares the common dir.
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v: %s", err, out)
	}
	wtID, err := canonicalRepoIdentity(context.Background(), wt)
	if err != nil {
		t.Fatalf("worktree identity: %v", err)
	}
	if wtID != id {
		t.Fatalf("worktree identity %q differs from checkout identity %q", wtID, id)
	}

	// A symlink alias resolves to the same identity.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	aliasID, err := canonicalRepoIdentity(context.Background(), alias)
	if err != nil {
		t.Fatalf("alias identity: %v", err)
	}
	if aliasID != id {
		t.Fatalf("alias identity %q differs from checkout identity %q", aliasID, id)
	}

	// A different repository is a different identity.
	otherID, err := canonicalRepoIdentity(context.Background(), initRepo(t))
	if err != nil {
		t.Fatalf("other identity: %v", err)
	}
	if otherID == id {
		t.Fatalf("two distinct repositories collapsed to one identity %q", id)
	}
}

func TestCanonicalRepoIdentityRefusesNonRepository(t *testing.T) {
	plain := t.TempDir()
	if _, err := canonicalRepoIdentity(context.Background(), plain); err == nil {
		t.Fatal("a plain directory produced a repository identity")
	} else if !strings.Contains(err.Error(), "not a usable Git repository") {
		t.Fatalf("err = %v", err)
	}
}

func TestLockProjectRepositoriesRefusesSecondHolder(t *testing.T) {
	repo := initRepo(t)
	release, err := lockProjectRepositories(context.Background(), []p.Project{project("demo", repo)})
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	// A second Server — here the same call against the same canonical
	// repository — must be refused while the first holds the lock.
	if _, err := lockProjectRepositories(context.Background(), []p.Project{project("other", repo)}); err == nil {
		t.Fatal("a second holder took the repository ownership lock")
	} else if !strings.Contains(err.Error(), "owned by another running clickvibe-server") {
		t.Fatalf("err = %v", err)
	}
	release()
	// The released lock is immediately available again.
	release2, err := lockProjectRepositories(context.Background(), []p.Project{project("demo", repo)})
	if err != nil {
		t.Fatalf("relock after release: %v", err)
	}
	release2()
}

func TestLockProjectRepositoriesRefusesAliasedDuplicatesInOneConfig(t *testing.T) {
	repo := initRepo(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := lockProjectRepositories(context.Background(), []p.Project{project("demo", repo), project("copy", alias)}); err == nil {
		t.Fatal("one configuration locked the same repository twice through an alias")
	} else if !strings.Contains(err.Error(), "already configured as project demo") {
		t.Fatalf("err = %v", err)
	}
}

func TestLockProjectRepositoriesSweepsEarlierLocksOnFailure(t *testing.T) {
	first := initRepo(t)
	plain := t.TempDir()
	release, err := lockProjectRepositories(context.Background(),
		[]p.Project{project("first", first), project("bad", plain)})
	if err == nil {
		release()
		t.Fatal("a configuration with a non-repository project locked anything")
	}
	// The first project's lock was released together with the failure, so
	// the repository is lockable again.
	release2, err := lockProjectRepositories(context.Background(), []p.Project{project("first", first)})
	if err != nil {
		t.Fatalf("first repository stayed locked after the failure: %v", err)
	}
	release2()
}

func TestRepoLockFailureReportsContentionCause(t *testing.T) {
	if msg := repoLockFailure(syscall.EWOULDBLOCK, "/repo"); !strings.Contains(msg, "owned by another running clickvibe-server") {
		t.Fatalf("msg = %q", msg)
	}
	if msg := repoLockFailure(errors.New("disk on fire"), "/repo"); !strings.Contains(msg, "could not be taken") {
		t.Fatalf("msg = %q", msg)
	}
}
