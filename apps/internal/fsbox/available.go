//go:build linux

package fsbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// checkTool verifies the isolation executable exists and is runnable. The
// full usability probe (user namespaces, mount permissions) is Available.
func checkTool() error {
	fi, err := os.Stat(toolPath)
	if err != nil {
		return fmt.Errorf("fsbox unavailable: %w; install bubblewrap (the bwrap binary, e.g. /usr/bin/bwrap) and re-run the launch", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("fsbox unavailable: %s is not executable; check its permissions and re-run the launch", toolPath)
	}
	return nil
}

// ErrNotEnforced marks the case where bubblewrap launches the payload but
// the kernel mount flags are ignored: the sandbox argv succeeds while the
// read-only boundary silently does not exist. Callers must treat it as a
// hard failure (no unprotected launch, no skip), not as an absent
// component, because the isolation facility is present but ineffective.
var ErrNotEnforced = errors.New("read-only mount enforcement")

// Available probes that the isolation primitive actually works on this host
// with the current user: it runs the equivalent of a minimal Spec (system
// runtime only, one writable probe directory) under the real bubblewrap.
// User-namespace restrictions (sysctl limits, AppArmor profiles on newer
// Ubuntu releases) fail here, not at first real use. The returned error is
// actionable: it names the component and the settings to check and says the
// command must not launch unprotected.
func Available() error {
	if err := checkTool(); err != nil {
		return err
	}
	probe, err := os.MkdirTemp("", "fsbox-probe-")
	if err != nil {
		return fmt.Errorf("fsbox unavailable: probe directory: %w", err)
	}
	defer os.RemoveAll(probe)
	work := filepath.Join(probe, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return fmt.Errorf("fsbox unavailable: probe directory: %w", err)
	}

	// The launch and enforcement checks share one probe launch: the probe
	// payload itself proves the sandbox launches (a failed launch is a probe
	// failure, never a silent pass) and that every read-only location refuses
	// writes and the synthetic root really is read-only. One bubblewrap run
	// under one 10s bound keeps the probe bounded and cheap.
	return enforcementProbe(probe, work)
}

// enforcementProbe runs one sandboxed shell that (1) announces begin and end
// markers, (2) attempts a write into each read-only location the probe spec
// grants — the ro-bound canary file, the internal /usr/local mask and the
// synthetic read-only /tmp, all existing inside the sandbox — (3) verifies
// the exact read-only mount status of the synthetic root (the --remount-ro
// / finalization: /proc/mounts is the namespace's own mount table, and a
// missing or unreadable entry is reported, never read as protection), and
// (4) exits 0. Every successful write or unverifiable check prints a
// violation marker; denied writes stay silent, and the end marker proves
// the payload ran to completion, so a marker-free output is a positive
// proof of enforcement, not a failed or truncated command. The canary path
// travels as positional argv data (referenced as "$1"), never interpolated
// into the shell source, and the write probes use shell builtins (redirects,
// read) so an unavailable test command can only fail loudly, never masquerade
// as an effective protection.
func enforcementProbe(probe, work string) error {
	canary := filepath.Join(probe, "ro", "canary")
	if err := os.MkdirAll(filepath.Dir(canary), 0o700); err != nil {
		return fmt.Errorf("fsbox unavailable: probe canary: %w", err)
	}
	if err := os.WriteFile(canary, []byte("clean"), 0o600); err != nil {
		return fmt.Errorf("fsbox unavailable: probe canary: %w", err)
	}
	script := "" +
		"echo fsbox-probe-begin; " +
		"if echo x >> \"$1\" 2>/dev/null; then echo fsbox-probe: ro-bind write permitted; fi; " +
		"if ! IFS= read -r cvline < \"$1\" 2>/dev/null && [ -z \"$cvline\" ]; then echo fsbox-probe: ro-bind canary unreadable; fi; " +
		"if echo x > /usr/local/fsbox-probe 2>/dev/null; then echo fsbox-probe: mask write permitted; fi; " +
		"if echo x > /tmp/fsbox-probe 2>/dev/null; then echo fsbox-probe: tmp write permitted; fi; " +
		// Mountpoint-ancestor write inside the internal /tmp tmpfs: the
		// canary lives under the probe temp dir, so its parent directory is
		// an ancestor bubblewrap created inside the synthetic /tmp for the
		// ro-bind destination — exactly the surface that stayed writable
		// when only the root and the masks were remounted (Issue #1017).
		"d=$(dirname \"$1\"); if echo x > \"$d/fsbox-probe\" 2>/dev/null; then echo fsbox-probe: mountpoint-ancestor write permitted; fi; " +
		// Exact read-only status of the synthetic root: the fourth field of
		// the namespace's own / line must start with ro. An absent or
		// unreadable mount table is a violation marker, never a pass. Run
		// last: it consumes the positional parameters.
		"set -- $(grep '^[^ ]* / ' /proc/mounts 2>/dev/null | head -n 1); " +
		"if [ $# -lt 4 ]; then echo fsbox-probe: root mount status unverifiable; " +
		"elif [ \"$4\" = \"${4#ro}\" ]; then echo fsbox-probe: root mount not read-only; fi; " +
		"echo fsbox-probe-end"
	argv, err := Argv([]string{"/bin/sh", "-c", script, "fsbox-probe", canary}, Spec{
		Dir:           work,
		ReadOnly:      []string{canary},
		SystemRuntime: true,
	})
	if err != nil {
		return fmt.Errorf("fsbox unavailable: %v; the launch must not proceed unprotected", err)
	}
	var out, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	// The 10s bound must reach every descendant of the probe: a killed
	// payload can leave a grandchild holding the stdout/stderr pipes, and
	// Wait would block on the pipe drain forever. WaitDelay closes the
	// pipes shortly after the process itself is killed, so the bound is
	// real (found live with a hanging probe payload, Issue #1017).
	cmd.WaitDelay = time.Second
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("fsbox unavailable: bubblewrap enforcement probe did not finish within 10s; check for hung namespace setup (user namespace or mount hooks), then re-run the launch. Do not start the command without isolation.")
	}
	if runErr != nil {
		// A failed launch or payload must fail the probe: it is never evidence
		// that writes were denied (the silent-success contract forbids reading
		// an absent marker from a command that never completed).
		return probeFailure(runErr, stderr.String())
	}
	// Markers travel on stdout only, so bwrap diagnostics on stderr can never
	// masquerade as probe records.
	outStr := out.String()
	detail := boundedDetail(outStr)
	if strings.Contains(outStr, "fsbox-probe:") {
		return fmt.Errorf("fsbox unavailable: %w is inert on this runtime: %s; the isolation boundary would be silently absent. Check the bubblewrap setuid state, AppArmor restrictions on unprivileged user namespaces and mounts (sysctl kernel.apparmor_restrict_unprivileged_userns), and the runner/kernel mount support, then re-run the launch. Do not start the command without isolation.", ErrNotEnforced, detail)
	}
	if !strings.Contains(outStr, "fsbox-probe-begin") || !strings.Contains(outStr, "fsbox-probe-end") {
		return fmt.Errorf("fsbox unavailable: enforcement probe payload did not reach completion (missing begin/end marker): %s; the isolation state is unverified and the launch must not proceed. Check the runner/kernel mount support, then re-run the launch. Do not start the command without isolation.", detail)
	}
	return nil
}

// boundedDetail flattens and bounds one diagnostic line.
func boundedDetail(s string) string {
	detail := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if len(detail) > 400 {
		detail = detail[:400]
	}
	return detail
}

// probeFailure turns a failed probe into an actionable, bounded, single-line
// diagnostic matching the production host's failure wording, consumable by
// every caller's log pipeline.
func probeFailure(err error, stderr string) error {
	detail := boundedDetail(stderr)
	var exitErr *exec.ExitError
	hints := "check /proc/sys/user/max_user_namespaces and kernel.unprivileged_userns_clone, any AppArmor restriction on unprivileged user namespaces, and that /usr/bin/bwrap is the setuid-less bubblewrap binary; then re-run the launch. Do not start the command without isolation."
	if errors.As(err, &exitErr) {
		return fmt.Errorf("fsbox unavailable: bubblewrap exited with %v: %s; %s", exitErr, detail, hints)
	}
	return fmt.Errorf("fsbox unavailable: %v: %s; %s", err, detail, hints)
}
