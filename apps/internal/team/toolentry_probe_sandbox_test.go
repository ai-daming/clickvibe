//go:build darwin || linux

package team

// The sandboxed candidate verification fixtures (#1198): a host candidate
// that works under a plain host exec but cannot run under the real
// platform boundary must be refused with its recorded phase and cause, and
// the next candidate must decide. These fixtures drive the boundary through
// the same fsbox tool stand-in seam the rest of the suite uses, so they run
// on hosts that refuse the nested sandbox.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// refusingSandboxStandin installs an isolation-tool stand-in that refuses
// exactly the launches whose inner program path contains marker, and
// transparently execs everything else.
func refusingSandboxStandin(t *testing.T, marker string) {
	t.Helper()
	standin := filepath.Join(t.TempDir(), "refusing-sandbox-standin")
	script := `#!/bin/sh
while [ "$1" != "--" ]; do shift || exit 2; done
shift
case "$1" in
  *` + marker + `*) echo "sandbox refused the marked program" >&2; exit 1 ;;
  *) exec "$@" ;;
esac
`
	if err := os.WriteFile(standin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := fsboxToolPath
	fsboxToolPath = standin
	t.Cleanup(func() { fsboxToolPath = old })
}

func writeRealScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func pathAddition(additions []string) string {
	for _, a := range additions {
		if strings.HasPrefix(a, "PATH=") {
			return a
		}
	}
	return ""
}

func TestSandboxProbeFallsBackToNextConfiguredCandidate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "unusable-dir")
	// A distinguished empty ambient PATH: a PATH hit can never supply the
	// tool here, so the assertion proves the configured directory did.
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	unusable := filepath.Join(base, "unusable-dir")
	good := filepath.Join(base, "good-dir")
	goodNode := filepath.Join(good, "node")
	writeRealScript(t, filepath.Join(unusable, "node"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; fi\n")
	writeRealScript(t, goodNode, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; else exit 0; fi\n")

	// The first configured candidate reports a compatible version under the
	// plain host probe but is refused by the real sandbox launch; the second
	// real candidate is usable and wins.
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{unusable, good})
	launch, additions, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	defer closeFn()
	if err != nil {
		t.Fatalf("the usable configured candidate must win after the sandboxed refusal: %v", err)
	}
	if launch[0] != goodNode {
		t.Fatalf("launch entry = %q, want the second configured candidate %q", launch[0], goodNode)
	}
	// Child processes also look up the selected Node on PATH.
	if pathAdd := pathAddition(additions); !strings.HasPrefix(pathAdd, "PATH="+good+string(os.PathListSeparator)) {
		t.Fatalf("pinned launch must pass the selected Node directory on PATH, got %q", pathAdd)
	}
}

func TestSandboxProbeRefusalOfEveryCandidateNamesPhaseAndCause(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "unusable")
	t.Setenv("PATH", emptyHostPath(t))

	base := t.TempDir()
	unusable := filepath.Join(base, "unusable-dir")
	writeRealScript(t, filepath.Join(unusable, "node"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; fi\n")
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{unusable})
	_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "--version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	defer closeFn()
	if err == nil {
		t.Fatal("a candidate the real sandbox refuses must not be accepted")
	}
	for _, want := range []string{"no managed tool cache", "sandbox launch", "sandbox refused the marked program"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal must record the %q phase/cause, got: %v", want, err)
		}
	}
}

func TestHostJDKSandboxedProbeSelectsAndRecordsCauses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	refusingSandboxStandin(t, "unusable")
	t.Setenv("PATH", emptyHostPath(t))

	base := canonicalFixtureDir(t)
	unusable := filepath.Join(base, "unusable-jdk")
	good := filepath.Join(base, "good-jdk")
	javaOut := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'openjdk version \"21.0.5\"' >&2; fi\n"
	javacOut := "#!/bin/sh\nif [ \"$1\" = -version ]; then echo 'javac 21.0.5'; fi\n"
	writeRealScript(t, filepath.Join(unusable, "java"), javaOut)
	writeRealScript(t, filepath.Join(unusable, "javac"), javacOut)
	writeRealScript(t, filepath.Join(good, "java"), javaOut)
	writeRealScript(t, filepath.Join(good, "javac"), javacOut)
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{unusable, good})
	launch, additions, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	defer closeFn()
	if err != nil {
		t.Fatalf("the usable JDK candidate must win after the sandboxed refusal: %v", err)
	}
	if want, err := filepath.EvalSymlinks(filepath.Join(good, "java")); err != nil || launch[0] != want {
		t.Fatalf("launch entry = %q, want %q: %v", launch[0], want, err)
	}
	javaHome := ""
	for _, a := range additions {
		if strings.HasPrefix(a, "JAVA_HOME=") {
			javaHome = strings.TrimPrefix(a, "JAVA_HOME=")
		}
	}
	if realHome, err := filepath.EvalSymlinks(good); err != nil || javaHome != realHome {
		t.Fatalf("JAVA_HOME = %q, want the real home %q (err %v)", javaHome, realHome, err)
	}
}

// TestHostJDKJavacMustMatchJavaAndRequest drives the dual-probe rule on the
// direct-probe seam (a non-boundary fixture): javac of the same JDK home
// must exist, report the same version as java and satisfy the request.
func TestHostJDKJavacMustMatchJavaAndRequest(t *testing.T) {
	useDirectHostProbe(t)
	base := t.TempDir()
	bin := filepath.Join(base, "jdk", "bin")
	writeRealScript(t, filepath.Join(bin, "java"), "#!/bin/sh\necho 'openjdk version \"21.0.5\"' >&2\n")
	// javac of the same distribution reports a different version: the
	// mismatch must refuse the candidate with its phase and cause.
	writeRealScript(t, filepath.Join(bin, "javac"), "#!/bin/sh\necho 'javac 17.0.9'\n")
	t.Setenv("PATH", bin)
	req := &toolRequirement{tool: toolenv.JDK, entry: "javac", request: "21"}
	_, err := resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err == nil {
		t.Fatal("a javac version mismatching its own java must not satisfy the JDK selection")
	}
	if !containsAll(err.Error(), "does not match java 21.0.5", "21") {
		t.Fatalf("refusal must name the javac/java mismatch, got: %v", err)
	}
}
