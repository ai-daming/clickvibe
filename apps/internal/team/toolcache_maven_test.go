package team

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
)

// A repository path without whitespace stays representable under the Maven
// launcher's whitespace tokenization and keeps the managed MAVEN_OPTS
// redirect (always task-private; the shared root is never used for the
// local repository).
func TestMavenRepoEnvCleanPathKeepsRedirect(t *testing.T) {
	repo := filepath.Join("/shared/tools", gocache.MavenRepoSubdir)
	if got, want := mavenRepoEnv(repo), "MAVEN_OPTS=-Dmaven.repo.local="+repo; got != want {
		t.Fatalf("mavenRepoEnv = %q, want %q", got, want)
	}
}

// A whitespace-bearing repository path (a configured runtime or private
// fallback under a space-bearing home) cannot survive the mvn shell
// launcher's unquoted $MAVEN_OPTS expansion: the shell splits on whitespace
// and never re-parses embedded quotes, so the override is omitted and Maven
// uses its default user.home/.m2/repository inside the pinned managed home.
func TestMavenRepoEnvSpaceBearingPathOmitsOverride(t *testing.T) {
	for _, repo := range []string{
		"/home/da ming/.cache/tools/maven-repo",
		"/managed\troot/maven-repo",
		"/managed\nroot/maven-repo",
	} {
		if got := mavenRepoEnv(repo); got != "" {
			t.Fatalf("mavenRepoEnv(%q) = %q, want \"\"", repo, got)
		}
	}
}

// With a space-bearing task root the private composition still covers every
// other managed cache and never emits a broken MAVEN_OPTS; the pinned JVM
// user.home (procenv jvmHomeEnv, part of every managed home preparation)
// keeps Maven's default .m2 inside the managed home.
func TestPrivateToolCacheEnvSpaceBearingRootSkipsMavenOpts(t *testing.T) {
	tmp := "/managed root/task-tmp"
	env := privateToolCacheEnv(tmp)
	count := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "MAVEN_OPTS=") {
			t.Fatalf("space-bearing root must omit MAVEN_OPTS, got %q", kv)
		}
		if strings.HasPrefix(kv, "GRADLE_USER_HOME=") {
			count++
		}
	}
	if count == 0 {
		t.Fatalf("other managed caches missing from %v", env)
	}
}
