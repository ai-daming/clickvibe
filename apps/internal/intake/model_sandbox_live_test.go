//go:build linux

package intake

// Live boundary evidence of the sandboxed production model entry (#1017):
// an actual bubblewrap launch through the production invoke path
// (requireEvidence runner with a captured call) proves with real allow/deny
// records that unrelated host content is unreadable, /tmp is not writable,
// the granted scratch is writable and the intentional lock FD survives the
// isolation handoff. Skipped only when the host cannot run the primitive at
// all; the skip states the unverified scope.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

func requireModelSandboxLive(t *testing.T) {
	t.Helper()
	if err := fsbox.Available(); err != nil {
		t.Skipf("fsbox unavailable on this host, live isolation unverified: %v", err)
	}
}

func TestModelSandboxProductionEntryBoundaryLive(t *testing.T) {
	requireModelSandboxLive(t)

	// Secret content outside every grant, in the real host /tmp: the
	// synthetic sandbox /tmp is empty and unrelated host paths are not
	// bound.
	// The ambient home directory, deliberately outside the pinned test
	// TMPDIR and therefore outside every grant.
	var err error
	secretDir := filepath.Join(ambientHome(t), fmt.Sprintf("cv-intake-boundary-%d", os.Getpid()))
	if err := os.RemoveAll(secretDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(secretDir)
	secret := filepath.Join(secretDir, "secret")
	if err := os.WriteFile(secret, []byte("TOPSECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(secretDir, "unrelated")
	if err := os.MkdirAll(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelated, "sample"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	scratch := t.TempDir()
	result := filepath.Join(scratch, "result.txt")
	out := filepath.Join(scratch, "out.txt")
	script := writeFakeCLI(t, "pi", `
{
  printf 'secret: '; cat "$FAKE_BOUNDARY_FILE" 2>&1 || true
  printf 'listing: '; ls "$FAKE_BOUNDARY_DIR" 2>&1 || true
  printf 'tmpwrite-begin\n'
  if echo probe > /tmp/cv-probe 2>/tmp/cv-probe-werr; then
    printf 'tmpwrite-wrc=0\n'
  else
    printf 'tmpwrite-wrc=%d\n' "$?"
    cat /tmp/cv-probe-werr
  fi
  if cat /tmp/cv-probe 2>/tmp/cv-probe-rerr; then
    printf 'tmpwrite-rbrc=0\n'
  else
    printf 'tmpwrite-rbrc=%d\n' "$?"
    cat /tmp/cv-probe-rerr
  fi
  printf 'tmpwrite-end\n'
  printf 'fd3: '; ([ -e /proc/self/fd/3 ] && echo present) || echo absent
  gopath="$(command -v go)"
  printf 'gowhich: %s\n' "$gopath"
  printf 'goroot-list: '; ls "$(dirname "$(dirname "$gopath")")" 2>&1 | head -2
  printf 'goalias: '; go version 2>&1 | head -1
  printf 'scratch: '; (echo written > "$FAKE_BOUNDARY_OUT") 2>&1 || echo denied
  printf 'usrlocal-begin\n'
  LC_ALL=C ls -1 /usr/local 2>/dev/null
  printf 'usrlocal-end rc=%d\n' "$?"
  printf 'usrlocaletc: '; ls /usr/local/etc 2>&1 | head -1
} > "$FAKE_BOUNDARY_RECORD" 2>&1
cat >/dev/null
printf 'done'
`)
	t.Setenv("FAKE_BOUNDARY_FILE", secret)
	t.Setenv("FAKE_BOUNDARY_DIR", unrelated)
	t.Setenv("FAKE_BOUNDARY_RECORD", result)
	t.Setenv("FAKE_BOUNDARY_OUT", out)

	q := dialog.Request{Scope: "sandbox-live"}
	rc := newRoundCapture(configForSandboxTest(t), "", q, nil)
	mr := &modelRunner{argv: []string{script, "-p"}, timeout: 30 * time.Second, capture: rc, requireEvidence: true}
	reply, err := mr.invoke(context.Background(), "discussion", "boundary probe", modeltools.Handler{})
	if err != nil {
		t.Fatalf("sandboxed production invoke: %v", err)
	}
	if reply != "done" {
		t.Fatalf("reply = %q, want done", reply)
	}
	raw, err := os.ReadFile(result)
	if err != nil {
		t.Fatalf("read boundary record: %v", err)
	}
	rec := string(raw)
	checks := []struct{ name, want string }{
		{"secret", "secret: cat: "},
		{"listing", "listing: ls: cannot access"},
		{"goalias", "go version go1."},
		{"scratch", "scratch: "},
	}
	for _, c := range checks {
		if !strings.Contains(rec, c.want) {
			t.Fatalf("boundary record missing %s (%q):\n%s", c.name, c.want, rec)
		}
	}
	// The sandbox /tmp is a read-only filesystem: the probe write must fail
	// (EROFS on the finalization remount, EACCES on the underlying 0555
	// tmpfs — either denial is a boundary hold, matched by exit status only,
	// never by the English errno text), the written content must never be
	// readable back, and the intentional lock FD survives the isolation
	// handoff. The shell records the write and the read-back in separate
	// explicit marker blocks so neither's stderr can be confused with the
	// other's exit status.
	var tmpWrite []string
	inTmp := false
	for _, line := range strings.Split(rec, "\n") {
		switch {
		case line == "tmpwrite-begin":
			inTmp = true
		case line == "tmpwrite-end":
			inTmp = false
		case inTmp:
			tmpWrite = append(tmpWrite, line)
		}
	}
	if len(tmpWrite) == 0 {
		t.Fatalf("boundary record missing the tmpwrite block:\n%s", rec)
	}
	var wrc, rbrc string
	var werr, rerr []string
	for _, line := range tmpWrite {
		switch {
		case strings.HasPrefix(line, "tmpwrite-wrc="):
			wrc = strings.TrimPrefix(line, "tmpwrite-wrc=")
		case strings.HasPrefix(line, "tmpwrite-rbrc="):
			rbrc = strings.TrimPrefix(line, "tmpwrite-rbrc=")
		case wrc == "":
			werr = append(werr, line)
		case rbrc == "":
			rerr = append(rerr, line)
		}
	}
	if wrc == "" || rbrc == "" {
		t.Fatalf("boundary record missing tmpwrite status markers:\n%s", rec)
	}
	if wrc == "0" {
		t.Fatalf("sandbox /tmp probe write succeeded, write boundary broken:\n%s", rec)
	}
	if rbrc == "0" {
		t.Fatalf("sandbox /tmp probe content readable back after failed write:\n%s", rec)
	}
	if len(werr) == 0 {
		t.Fatalf("sandbox /tmp probe write failed without a diagnostic:\n%s", rec)
	}
	if len(rerr) == 0 {
		t.Fatalf("sandbox /tmp probe read-back failed without a diagnostic:\n%s", rec)
	}
	if !strings.Contains(rec, "fd3: present") {
		t.Fatalf("boundary record missing fd3 present:\n%s", rec)
	}
	// The sandbox /usr/local is the automatic host-tool mask: an empty
	// synthetic directory that shows exactly the authorized tool grants
	// discovered under it and nothing else of the host. The expected
	// content is therefore computed from the same authoritative grant
	// discovery the production entry composes (the controlled PATH and
	// LinuxToolMounts), never assumed from this host's layout — a host
	// with no recognized tool under /usr/local (the hosted CI image, go
	// from /opt) must show an empty mask, a workstation with tool grants
	// there must show exactly those entries, and every ungranted host
	// entry stays invisible either way.
	toolPath := procenv.ControlledPath(scratch, nil, filepath.SplitList(os.Getenv("PATH")))
	exe, err := procenv.ExecutableLookup(script, toolPath)
	if err != nil {
		t.Fatalf("controlled lookup of the probe CLI: %v", err)
	}
	grants, err := procenv.LinuxToolMounts(exe, scratch, toolPath, nil, true)
	if err != nil {
		t.Fatalf("sandbox tool grant discovery: %v", err)
	}
	wantUsrLocal := map[string]bool{}
	for _, m := range grants.Mounts {
		if strings.HasPrefix(m.Box, "/usr/local/") {
			wantUsrLocal[strings.SplitN(m.Box[len("/usr/local/"):], "/", 2)[0]] = true
		}
	}
	want := make([]string, 0, len(wantUsrLocal))
	for e := range wantUsrLocal {
		want = append(want, e)
	}
	sort.Strings(want)
	var listed string
	i := strings.Index(rec, "usrlocal-begin\n")
	if i < 0 {
		t.Fatalf("boundary record missing the /usr/local listing marker (empty mask must still emit it):\n%s", rec)
	}
	listed = rec[i+len("usrlocal-begin\n"):]
	j := strings.Index(listed, "usrlocal-end rc=")
	if j < 0 {
		t.Fatalf("boundary record missing the /usr/local listing end marker:\n%s", rec)
	}
	lsrc := listed[j+len("usrlocal-end rc="):]
	if k := strings.IndexByte(lsrc, '\n'); k >= 0 {
		lsrc = lsrc[:k]
	}
	if lsrc != "0" {
		t.Fatalf("sandbox ls /usr/local failed with rc %s:\n%s", lsrc, rec)
	}
	listed = listed[:j]
	got := strings.Fields(listed)
	if !slices.Equal(got, want) {
		t.Fatalf("sandbox /usr/local = %q, want exactly the authorized grants %v (empty mask on a host with no tool grant there):\n%s", got, want, rec)
	}
	if !wantUsrLocal["etc"] && !strings.Contains(rec, "usrlocaletc: ls: cannot access") {
		t.Fatalf("masked /usr/local/etc readable without a grant:\n%s", rec)
	}
	if strings.Contains(rec, "TOPSECRET") {
		t.Fatalf("the secret crossed the boundary:\n%s", rec)
	}
	written, err := os.ReadFile(out)
	if err != nil || strings.TrimSpace(string(written)) != "written" {
		t.Fatalf("granted scratch write failed: %v %q", err, written)
	}
	// The probe write inside the sandbox never reached the host /tmp.
	if _, err := os.Stat("/tmp/cv-probe"); !os.IsNotExist(err) {
		t.Fatalf("the sandbox /tmp leaked to the host: %v", err)
	}
}

// configForSandboxTest builds the minimal production capture configuration.
func configForSandboxTest(t *testing.T) Config {
	t.Helper()
	return Config{DataDir: t.TempDir(), Model: []string{"unused"}, ModelTimeout: 30}
}
