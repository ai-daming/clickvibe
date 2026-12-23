//go:build darwin

package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAcceptanceRunnerLanguages(t *testing.T) {
	switch mode := os.Getenv("ACCEPT_RUNNER_LANGUAGES"); mode {
	case "":
		t.Skip("see docs/acceptance/runner-languages.md")
	case "native":
		t.Log("using the original macOS sandbox-exec")
	case "substitute":
		withoutNamespaceSandbox(t)
		t.Log("using a pass-through test launcher; filesystem sandbox enforcement is unverified")
	default:
		t.Fatalf("unknown ACCEPT_RUNNER_LANGUAGES mode %q", mode)
	}

	tm, sink, journal, repo := checkEvidenceFixture(t)
	tm.base = headSHA(t, repo)
	tm.launch = journal
	tm.models.TimeoutSeconds = 240
	tm.models.ShellFallback = []string{"/bin/sh"}
	tm.job.Project.Checks = [][]string{{"/bin/sh", "./runner-languages.sh"}}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv("MAVEN_OPTS", "-Duser.home="+home)

	script, err := os.ReadFile("testdata/runner-languages.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "runner-languages.sh"), script, 0o600); err != nil {
		t.Fatal(err)
	}

	runMember := func(ctx context.Context, id string) *toolSession {
		m := &member{id: id, role: "worker", wt: repo, argv: []string{"/bin/sh", "./runner-languages.sh"}}
		tm.members[id] = m
		return newSession(ctx, tm, m, false)
	}
	for _, entry := range []struct {
		name, member, evidenceKind string
		run                        func(context.Context) (string, error)
	}{
		{"model", "model", "", func(ctx context.Context) (string, error) {
			_, out, err := runMember(ctx, "model").run(nil, repo, "", launchSwitch{})
			return out, err
		}},
		{"cv_exec", "exec", EvidenceTool, func(ctx context.Context) (string, error) {
			result := runMember(ctx, "exec").call("languages", "cv_exec", json.RawMessage(`{"command":"/bin/sh ./runner-languages.sh"}`))
			if result.IsError {
				return "", fmt.Errorf("cv_exec: %s", result.Content[0]["text"])
			}
			return "", nil
		}},
		{"project-check", "@checks", EvidenceCheck, func(ctx context.Context) (string, error) {
			return "", tm.checks(ctx, repo, "review")
		}},
	} {
		t.Run(entry.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()

			out, err := entry.run(ctx)
			if err != nil {
				t.Error(err)
			}
			if entry.evidenceKind != "" {
				records := evidenceSummaries(t, sink, entry.evidenceKind)
				if len(records) != 1 || records[0].Member != entry.member {
					t.Fatalf("expected one %s evidence record for %s, got %+v", entry.evidenceKind, entry.member, records)
				}
				for _, file := range records[0].Files {
					if file.Rel == "bodies/stdout.raw" {
						out = summaryBody(t, tm, records[0], file.Rel)
						break
					}
				}
			}
			if err != nil && out == "" {
				return // The launcher failed before the program produced any output.
			}
			t.Logf("output:\n%s", out)
			tmp := filepath.Join(tm.dir, "tmp", entry.member)
			for _, line := range []string{"TMPDIR=" + tmp, os.Getenv("GOCACHE")} {
				if entry.evidenceKind != "" {
					line = string(checkRedactedBytes(tm, []byte(line)))
				}
				if !strings.Contains(out, line+"\n") {
					t.Errorf("entry did not report cache environment line %q", line)
				}
			}
			for _, language := range []struct {
				marker string
				cache  []string
			}{
				{"go-ok ", []string{"go-mod/cache/download/github.com/google/uuid/@v/v1.6.0.zip"}},
				{"typescript-ok", []string{"npm/_cacache/content-v2/sha512/*/*/*"}},
				{`"java-ok"`, []string{
					"maven/wrapper/dists/apache-maven-3.9.11-bin/*/apache-maven-3.9.11-bin.zip",
					"maven/wrapper/dists/apache-maven-3.9.11-bin/*/apache-maven-3.9.11/lib/maven-core-3.9.11.jar",
					"maven-repo/com/google/code/gson/gson/2.13.2/gson-2.13.2.jar",
				}},
			} {
				if !strings.Contains(out, language.marker) {
					t.Errorf("missing actual run output %q", language.marker)
					continue
				}
				for _, pattern := range language.cache {
					assertLanguageCacheFile(t, tmp, pattern)
				}
			}
			if strings.Contains(out, "go-ok ") {
				assertLanguageCacheFile(t, os.Getenv("GOCACHE"), "*/*-d")
			}
		})
	}

	for _, path := range []string{".m2/wrapper", ".m2/repository", ".npm", "go/pkg/mod", "Library/Caches/go-build"} {
		if _, err := os.Lstat(filepath.Join(home, path)); !os.IsNotExist(err) {
			t.Errorf("unexpected fallback cache %s: %v", path, err)
		}
	}
}

func assertLanguageCacheFile(t *testing.T, root, pattern string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, pattern))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range matches {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			t.Logf("cache file %s (%d bytes)", path, info.Size())
			return
		}
	}
	t.Errorf("no nonempty cache file matching %q under %s", pattern, root)
}
