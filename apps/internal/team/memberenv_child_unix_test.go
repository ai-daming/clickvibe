//go:build unix

package team

// Real-child verification for the #1015 cache boundary: two members run as
// actual concurrent child processes on the composed managed environment
// (procBaseEnv + memberEnv), each writing only its own identity directories,
// never seeing the sibling's ambient values, and never touching the host
// home — even when the host sets cache variables and MAVEN_OPTS that the
// managed composition must not forward or reintroduce.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMemberEnvRealChildConcurrentIdentityIsolation(t *testing.T) {
	t.Setenv("GOCACHE", "")
	// Ambient host values that must never reach or steer the children.
	hostHome := t.TempDir()
	t.Setenv("HOME", hostHome)
	t.Setenv("MAVEN_OPTS", "-Duser.home=/host/maven-user -Dmaven.repo.local=/host/m2-repo")
	t.Setenv("GOMODCACHE", filepath.Join(hostHome, "go", "pkg", "mod"))

	cfgCache := filepath.Join(t.TempDir(), "go-build")
	tt := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer tt.releaseCacheLease()

	script := `set -eu
other_tmp="$1"; other_id="$2"
printf '%s' "$TPID" > "$TMPDIR/identity"
deadline=$(( $(date +%s) + 30 ))
while [ ! -f "$other_tmp/identity" ]; do
    [ "$(date +%s)" -lt "$deadline" ] || exit 7
    sleep 0.05
done
got=$(cat "$other_tmp/identity")
[ "$got" = "$other_id" ] || { echo "sibling identity $got, want $other_id"; exit 3; }
[ -z "${MAVEN_OPTS:-}${GOMODCACHE:-}" ] || exit 4
mkdir -p "$XDG_CACHE_HOME"
printf '%s' "$TPID" > "$XDG_CACHE_HOME/identity"
# The managed HOME is task-specific, not the host home.
[ "$HOME" != "$HOSTHOME" ] || exit 5
# The JVM options are purely managed: they target the managed HOME and, on
# macOS, the member's own tmp, and no ambient JVM option string reaches the
# child.
[ "$JAVA_TOOL_OPTIONS" = "$EXPECTED_JTO" ] || { echo "JAVA_TOOL_OPTIONS=$JAVA_TOOL_OPTIONS"; exit 6; }
[ -z "${_JAVA_OPTIONS:-}" ] || exit 8
printf 'OK\n'
`

	ids := []string{"member-a", "member-b"}
	type child struct {
		id, tmp string
		cmd     *exec.Cmd
		out     strings.Builder
	}
	envs, tmps := map[string][]string{}, map[string]string{}
	for _, id := range ids {
		env, err := tt.memberEnv(&member{id: id})
		if err != nil {
			t.Fatalf("memberEnv(%s): %v", id, err)
		}
		envs[id] = env
		tmps[id] = envValue(env, "TMPDIR")

	}
	children := make([]*child, 0, len(ids))
	for _, id := range ids {
		env := envs[id]
		// The expected managed JVM options: the user.home pin, plus on macOS
		// the managed runtime temp pin (#1217) pointed at this member's own
		// tmp — both inside the single JAVA_TOOL_OPTIONS entry.
		wantJVM := `-Duser.home="` + filepath.Join(tt.dir, "home", id) + `"`
		if runtime.GOOS == "darwin" {
			wantJVM += ` -Djava.io.tmpdir="` + tmps[id] + `"`
		}
		// The composed child environment starts from the allowlisted base,
		// so ambient host cache variables and MAVEN_OPTS never reach it.
		childEnv := append(append([]string{}, procBaseEnv()...), env...)
		childEnv = append(childEnv,
			"TPID="+id, "HOSTHOME="+hostHome, "EXPECTED_JTO="+wantJVM)
		m := &child{id: id, tmp: tmps[id]}
		other := "member-b"
		if id == "member-b" {
			other = "member-a"
		}
		m.cmd = exec.Command("/bin/sh", "-c", script, "sh", tmps[other], other)
		m.cmd.Env = childEnv
		m.cmd.Stdout = &m.out
		m.cmd.Stderr = &m.out
		if err := m.cmd.Start(); err != nil {
			t.Fatalf("start child %s: %v", id, err)
		}
		children = append(children, m)
	}
	for _, m := range children {
		done := make(chan error, 1)
		go func() { done <- m.cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("child %s failed: %v\noutput: %s", m.id, err, m.out.String())
			}
		case <-time.After(60 * time.Second):
			_ = m.cmd.Process.Kill()
			t.Fatalf("child %s timed out\noutput: %s", m.id, m.out.String())
		}
		if got := strings.TrimSpace(m.out.String()); got != "OK" {
			t.Fatalf("child %s reported %q, want OK", m.id, got)
		}
	}
	// Each identity wrote its own directory, and the paths are disjoint.
	seen := map[string]string{}
	for _, m := range children {
		data, err := os.ReadFile(filepath.Join(m.tmp, "identity"))
		if err != nil {
			t.Fatalf("%s: identity marker: %v", m.id, err)
		}
		if string(data) != m.id {
			t.Fatalf("%s: marker holds %q", m.id, data)
		}
		if prev, ok := seen[m.tmp]; ok {
			t.Fatalf("TMPDIR %s shared by %s and %s", m.tmp, prev, m.id)
		}
		seen[m.tmp] = m.id
	}
	for _, id := range ids {
		home := filepath.Join(tt.dir, "home", id)
		got, err := os.ReadFile(filepath.Join(home, ".cache", "identity"))
		if err != nil || string(got) != id {
			t.Fatalf("%s: private HOME cache marker = %q, %v", id, got, err)
		}
	}
	// A real JVM child, when a JDK is present on the host, proves the pin is
	// actually consumed: without it the JVM derives user.home from the
	// account database, never from HOME. Unavailable JDKs skip the probe;
	// the composition itself is asserted by the shell children above.
	java, jerr := exec.LookPath("java")
	if jerr != nil {
		t.Logf("no host JDK on PATH; JVM consumption not verified in this run")
	} else {
		home := filepath.Join(tt.dir, "home", ids[0])
		cmd := exec.Command(java, "-XshowSettings:properties", "-version")
		cmd.Env = append(append([]string{}, procBaseEnv()...), envs[ids[0]]...)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("probe java: %v\noutput: %s", err, out.String())
		}
		if want := " user.home = " + home + "\n"; !strings.Contains(out.String(), want) {
			t.Fatalf("JVM user.home not pinned to %s\noutput: %s", home, out.String())
		}
	}
	// The host home stayed untouched: the children never wrote into it.
	entries, err := os.ReadDir(hostHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("host home was written: %d entries", len(entries))
	}
}
