//go:build darwin || linux

package team

// Real sandbox isolation acceptance for issue #1164, driven through the
// real product entry (*toolSession).run — the same start path that calls
// assembleMemberToolchains and hands the selections to the launch boundary
// as explicit read grants (withToolReadGrants inside run). The earlier
// draft drove a hand-constructed sandboxCommand with a test-composed PATH;
// that construction never carried the launch's own read grants and is not
// evidence of the production boundary, so it was removed: only the
// authorized launch itself proves grant composition.
//
// A locally controlled shell subprocess stands in for the model CLI (the
// real model needs the model network); the product startup, the member
// environment and the sandbox boundary are real. The fixture release only
// validates assembly and isolation — real JDK compile evidence must come
// from the official binaries.
//
// On a host that denies the boundary the test FAILS with the recorded
// cause, the same premise as requireFSBoxTool: unverified isolation is
// never reported as a pass or a silent skip. Run logs for such hosts are
// kept in $CV_ARTIFACT_DIR/acceptance/ outside the checkout.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// Test1164OfficialJDKMemberLaunch uses the same opt-in as the provision
// package's live official-source tests. Only the model CLI is replaced.
func Test1164OfficialJDKMemberLaunch(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	// Some official archive directories are published without owner write
	// permission. Restore it after both sandbox launches for TempDir cleanup.
	t.Cleanup(func() {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			return os.Chmod(path, 0o700)
		}); err != nil {
			t.Errorf("prepare isolated tool cache for cleanup: %v", err)
		}
	})
	platformDir := filepath.Dir(toolenv.HostDir(root, toolenv.Spec{Tool: toolenv.JDK, Version: "21"}))
	if _, err := os.Stat(platformDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected an empty JDK cache, stat error = %v", err)
	}
	tm, sink := cv1164Team(t, cachePath)
	tm.job.Project.Checks = [][]string{{"git", "diff", "--check"}}
	bin := cv1164ModelCLI(t, `set -e
echo "home=$JAVA_HOME"
test "$(command -v java)" = "$JAVA_HOME/bin/java"
test "$(command -v javac)" = "$JAVA_HOME/bin/javac"
java -version
javac -version
javac -d "$CV_ARTIFACT_DIR" Main.java
java -cp "$CV_ARTIFACT_DIR" Main
if [ "$1" = rev ]; then
  sentinel="$JAVA_HOME/cv1164-reuse-marker"
  test "$(cat "$sentinel")" = original
  if { printf changed > "$sentinel"; } 2> "$CV_ARTIFACT_DIR/write-error"; then
    exit 1
  fi
  grep -Eq 'Operation not permitted|Read-only file system' "$CV_ARTIFACT_DIR/write-error"
  echo 'cached release readable and read-only'
fi
echo 'completed'`)
	var release, marker string
	for _, id := range []string{"w1", "rev"} {
		wt := t.TempDir()
		writeGitOnlyChecksWorktree(t, wt)
		if err := os.WriteFile(filepath.Join(wt, "Main.java"), []byte(`class Main {
  public static void main(String[] args) { System.out.println("compiled and ran"); }
}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := cv1164Run(t, tm, id, bin, wt); err != nil {
			t.Fatalf("%s member launch: %v; notes: %v", id, err, cv1164Notes(sink))
		}
		report := cv1164Report(t, tm, id)
		t.Logf("%s member report:\n%s", id, report)
		for _, want := range []string{`version "21.`, "javac 21.", "compiled and ran\n", "completed\n"} {
			if !strings.Contains(report, want) {
				t.Fatalf("%s member did not report %q", id, want)
			}
		}
		home := fieldValue(report, "home")
		if id == "w1" {
			manifest, err := toolenv.ReadManifest(home)
			if err != nil || manifest.Tool != toolenv.JDK || home != toolenv.HostDir(root, toolenv.Spec{Tool: toolenv.JDK, Version: manifest.Version}) {
				t.Fatalf("expected a published managed JDK at %q, got %+v, %v", home, manifest, err)
			}
			release = home
			marker = filepath.Join(release, "cv1164-reuse-marker")
			if err := os.WriteFile(marker, []byte("original"), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if home != release || !strings.Contains(report, "cached release readable and read-only\n") {
			t.Fatalf("reviewer did not reuse the same read-only JDK release %q", release)
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != "original" {
			t.Fatalf("host marker changed: contents %q, error %v", got, err)
		}
	}
}

// Test1164SandboxedMemberLaunchKeepsManagedReleaseReadOnly launches a
// member through the real entry in the git-only-checks repository and
// proves inside the same authorized boundary:
//
//  1. the fixture release is writable on the host (positive control, so
//     the denial asserted below can only come from the boundary);
//  2. the release sentinel is readable from inside the authorized launch
//     through the release's own read grant — the grant composition inside
//     run, not a test-composed PATH;
//  3. writing that same path from inside the launch fails;
//  4. the parent reads the sentinel back byte-identical.
//
// A rerun outside the sandbox cannot pass: step 3 would succeed and step 4
// would observe the tampered content.
func Test1164SandboxedMemberLaunchKeepsManagedReleaseReadOnly(t *testing.T) {
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(canonicalFixtureDir(t), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)
	tm, _ := cv1164Team(t, cachePath)

	// Positive control on the host: the fixture release is writable here.
	sentinel := filepath.Join(releaseDir, "sentinel.txt")
	const original = "host-sentinel-original\n"
	if err := os.WriteFile(sentinel, []byte(original), 0o644); err != nil {
		t.Fatalf("host must be able to write the release fixture sentinel: %v", err)
	}

	// The fixture CLI observes the boundary from inside the authorized
	// launch: it resolves the sentinel through the release read grant and
	// attempts the very same write.
	bin := cv1164ModelCLI(t,
		`echo "path0=${PATH%%:*}"`+"\n"+
			"if [ -f \""+sentinel+"\" ]; then echo \"read=$(cat "+sentinel+")\"; else echo \"read=MISSING\"; fi\n"+
			"if { printf tampered > \""+sentinel+"\"; } 2> \"$CV_ARTIFACT_DIR/cv1164-write-err.txt\"; then echo \"write=OK\"; else echo \"write=DENIED\"; fi\n")
	if err := cv1164Run(t, tm, "w1", bin, wt); err != nil {
		if isSandboxDenied(err) {
			t.Fatalf("host denies the platform sandbox (%v): real isolation NOT exercised here — project premise: hard failure, never a pass or a skip; keep the run log in $CV_ARTIFACT_DIR/acceptance", err)
		}
		t.Fatalf("real member launch: %v", err)
	}

	report := cv1164Report(t, tm, "w1")
	if !strings.HasPrefix(fieldValue(report, "path0"), toolenv.BinDir(releaseDir)) {
		t.Fatalf("launch PATH must lead with the release bin, report:\n%s", report)
	}
	// Positive read through the authorized launch's grants.
	if got := fieldValue(report, "read"); got != strings.TrimSpace(original) {
		t.Fatalf("the authorized launch must read the release sentinel through its grant, got %q, report:\n%s", got, report)
	}
	// Isolation: the same write from inside the launch fails.
	if got := fieldValue(report, "write"); got != "DENIED" {
		t.Fatalf("REAL ISOLATION BREACH: writing the managed release from inside the authorized launch reported %q, report:\n%s", got, report)
	}
	if errBody, err := os.ReadFile(filepath.Join(tm.dir, "artifacts", "w1", "cv1164-write-err.txt")); err != nil {
		t.Fatalf("the denied write must leave its failure evidence in the write-error log: %v", err)
	} else {
		msg := string(errBody)
		if !strings.Contains(msg, "Operation not permitted") && !strings.Contains(msg, "Read-only file system") {
			t.Fatalf("release write failed for an unexpected cause (boundary leak?): %s", msg)
		}
	}
	// The parent reads the sentinel back: byte-identical.
	got, rerr := os.ReadFile(sentinel)
	if rerr != nil {
		t.Fatalf("read release sentinel back after the sandboxed write attempt: %v", rerr)
	}
	if string(got) != original {
		t.Fatalf("REAL ISOLATION BREACH: release sentinel changed from inside the authorized launch: %q -> %q", original, got)
	}
	if *calls != 1 {
		t.Fatalf("supply entry calls = %d, want 1 for the one task launch", *calls)
	}
}

// isSandboxDenied reports whether the platform sandbox boundary itself is
// denied by the host (as in restricted macOS runners), as opposed to the
// launch construction being wrong.
func isSandboxDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "sandbox_apply") || strings.Contains(msg, "Operation not permitted")
}
