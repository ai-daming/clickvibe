//go:build darwin || linux

package team

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// CV_GRADLE_FIXTURE holds two clean copies of one Gradle project, in cold/
// and warm/. Both calls exercise the actual project check batch.
func TestProjectHomeRealGradleOffline(t *testing.T) {
	fixture := os.Getenv("CV_GRADLE_FIXTURE")
	if fixture == "" {
		t.Skip("provide cold/ and warm/ Gradle checkouts in CV_GRADLE_FIXTURE")
	}
	jdk := discoverFixtureJDK(t)
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)

	cache := filepath.Join(t.TempDir(), "go-build")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	build := func(which string, extra ...string) map[string][]byte {
		t.Helper()
		tk, _, _ := unitToolchainTeamWithDirs(t, cache, []string{filepath.Join(jdk.home, "bin")})
		defer tk.releaseCacheLease()
		tk.sink = &memSink{}
		argv := append([]string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, extra...)
		tk.job.Project = protocol.Project{Name: "gradle-home-cache", Checks: [][]string{argv}}
		wt := filepath.Join(fixture, which)
		start := time.Now()
		if err := tk.checks(ctx, wt, "review"); err != nil {
			t.Fatalf("%s build: %v", which, err)
		}
		t.Logf("%s Gradle build: %s", which, time.Since(start).Round(time.Millisecond))
		classes := map[string][]byte{}
		out := filepath.Join(wt, "build", "classes", "java")
		err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if filepath.Ext(path) != ".class" {
				return nil
			}
			rel, err := filepath.Rel(out, path)
			if err != nil {
				return err
			}
			classes[rel], err = os.ReadFile(path)
			return err
		})
		if err != nil || len(classes) == 0 {
			t.Fatalf("%s build class files: %d, %v", which, len(classes), err)
		}
		return classes
	}

	cold := build("cold")
	warm := build("warm", "--offline")
	if len(cold) != len(warm) {
		t.Fatalf("cold and offline class counts differ: %d vs %d", len(cold), len(warm))
	}
	for name, want := range cold {
		if !bytes.Equal(warm[name], want) {
			t.Errorf("%s differs between cold and offline builds", name)
		}
	}
	t.Logf("%d identical class files", len(cold))
}
