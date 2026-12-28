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
	"strings"
	"testing"
	"time"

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
  printf 'tmpwrite: '; (echo probe > /tmp/cv-probe) 2>&1; cat /tmp/cv-probe 2>&1 || true
  printf 'fd3: '; ([ -e /proc/self/fd/3 ] && echo present) || echo absent
  gopath="$(command -v go)"
  printf 'gowhich: %s\n' "$gopath"
  printf 'goroot-list: '; ls "$(dirname "$(dirname "$gopath")")" 2>&1 | head -2
  printf 'goalias: '; go version 2>&1 | head -1
  printf 'scratch: '; (echo written > "$FAKE_BOUNDARY_OUT") 2>&1 || echo denied
  printf 'usrlocal: '; ls /usr/local 2>&1 | tr '\n' ' '
  printf '\nusrlocaletc: '; ls /usr/local/etc 2>&1 | head -1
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
		{"tmpwrite", "cannot create /tmp/cv-probe: Permission denied"},
		{"fd3", "fd3: present"},
		{"goalias", "go version go1."},
		{"scratch", "scratch: "},
		{"usrlocal", "usrlocal: bin lib"},
		{"usrlocaletc", "usrlocaletc: ls: cannot access"},
	}
	for _, c := range checks {
		if !strings.Contains(rec, c.want) {
			t.Fatalf("boundary record missing %s (%q):\n%s", c.name, c.want, rec)
		}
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
