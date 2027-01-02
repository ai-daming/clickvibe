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

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
)

func TestMemberEnvRealChildConcurrentIdentityIsolation(t *testing.T) {
	t.Setenv("GOCACHE", "")
	for _, spec := range gocache.ToolCacheSpecs {
		t.Setenv(spec.Env, "")
	}
	// Ambient host values that must never reach or steer the children.
	hostHome := t.TempDir()
	t.Setenv("HOME", hostHome)
	t.Setenv("MAVEN_OPTS", "-Duser.home=/host/maven-user -Dmaven.repo.local=/host/m2-repo")
	t.Setenv("GOMODCACHE", filepath.Join(hostHome, "go", "pkg", "mod"))

	cfgCache := filepath.Join(t.TempDir(), "go-build")
	tt := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer tt.releaseCacheLease()
	toolsRoot := gocache.ToolCacheRoot(cfgCache)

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
# The managed Maven repo redirect is explicit; no ambient -Duser.home or
# ambient repo path is reintroduced.
[ "$MAVEN_OPTS" = "-Dmaven.repo.local=$EXPECTED_REPO" ] || { echo "MAVEN_OPTS=$MAVEN_OPTS"; exit 4; }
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
	envs, tmps, repos := map[string][]string{}, map[string]string{}, map[string]string{}
	for _, id := range ids {
		env, err := tt.memberEnv(&member{id: id})
		if err != nil {
			t.Fatalf("memberEnv(%s): %v", id, err)
		}
		envs[id] = env
		tmps[id] = envValue(env, "TMPDIR")
		repo := strings.TrimPrefix(envValue(env, "MAVEN_OPTS"), "-Dmaven.repo.local=")
		if repo == "" {
			t.Fatalf("%s: no managed repo redirect in %q", id, envValue(env, "MAVEN_OPTS"))
		}
		repos[id] = repo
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
			"TPID="+id, "HOSTHOME="+hostHome, "EXPECTED_REPO="+repos[id],
			"EXPECTED_JTO="+wantJVM)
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
	// The shared regenerable caches resolve into the managed tools root for
	// both children; identity-scoped tool homes stay per-member.
	for _, k := range []string{"GOMODCACHE", "npm_config_cache", "PIP_CACHE_DIR"} {
		var first string
		for _, m := range children {
			env, err := tt.memberEnv(&member{id: m.id})
			if err != nil {
				t.Fatal(err)
			}
			v := envValue(env, k)
			if !strings.HasPrefix(v, toolsRoot+string(filepath.Separator)) {
				t.Fatalf("%s for %s = %q, want under %s", k, m.id, v, toolsRoot)
			}
			if first == "" {
				first = v
			} else if v != first {
				t.Fatalf("%s differs between members: %q vs %q", k, first, v)
			}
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
