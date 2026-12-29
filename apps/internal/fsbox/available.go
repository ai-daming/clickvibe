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

	argv, err := Argv([]string{"/bin/true"}, Spec{
		Dir:           work,
		SystemRuntime: true,
	})
	if err != nil {
		return fmt.Errorf("fsbox unavailable: %v; the launch must not proceed unprotected", err)
	}
	var stderr bytes.Buffer
	// Time-bound the probe: a host that accepts the launch but hangs in the
	// namespace setup must fail the probe, not block the caller forever.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = &stderr
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("fsbox unavailable: bubblewrap probe did not finish within 10s; check for hung namespace setup (user namespace or mount hooks), then re-run the launch. Do not start the command without isolation.")
		}
		return probeFailure(err, stderr.String())
	}
	return enforcementProbe(probe)
}

// enforcementProbe verifies that the kernel actually enforces the read-only
// boundary the argv builds: a write through a read-only bind, a write into
// the synthetic root (the mountpoint ancestors of every bind destination)
// and a write into the internal /usr/local mask must all be refused.
// A runtime that accepts the sandbox argv but leaves the mount flags inert
// (observed live on a restricted CI runner, Issue #1017) would otherwise
// launch with a silently absent boundary — exactly the silent degradation
// the failure contract forbids. A marker in the probe output is the only
// failure signal: every denied write stays silent and the probe exits 0.
// The canary sits outside the writable work dir so the read-only bind is
// not shadowed by the writable parent bind (bind order is argv order).
func enforcementProbe(probe string) error {
	canary := filepath.Join(probe, "ro", "canary")
	if err := os.MkdirAll(filepath.Dir(canary), 0o700); err != nil {
		return fmt.Errorf("fsbox unavailable: probe canary: %w", err)
	}
	if err := os.WriteFile(canary, []byte("clean"), 0o600); err != nil {
		return fmt.Errorf("fsbox unavailable: probe canary: %w", err)
	}
	script := "" +
		"if echo x >> '" + canary + "' 2>/dev/null; then echo fsbox-probe: ro-bind write permitted; fi; " +
		"if touch /fsbox-probe-root 2>/dev/null; then echo fsbox-probe: synthetic root write permitted; fi; " +
		"if touch /usr/local/fsbox-probe 2>/dev/null; then echo fsbox-probe: mask write permitted; fi\nexit 0"
	argv, err := Argv([]string{"/bin/sh", "-c", script}, Spec{
		Dir:           filepath.Join(probe, "work"),
		ReadOnly:      []string{canary},
		SystemRuntime: true,
	})
	if err != nil {
		return fmt.Errorf("fsbox unavailable: %v; the launch must not proceed unprotected", err)
	}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("fsbox unavailable: bubblewrap enforcement probe did not finish within 10s; check for hung namespace setup (user namespace or mount hooks), then re-run the launch. Do not start the command without isolation.")
		}
		return probeFailure(err, out.String())
	}
	if strings.Contains(out.String(), "fsbox-probe:") {
		detail := strings.Join(strings.Fields(strings.TrimSpace(out.String())), " ")
		if len(detail) > 400 {
			detail = detail[:400]
		}
		return fmt.Errorf("fsbox unavailable: %w is inert on this runtime: %s; the isolation boundary would be silently absent. Check the bubblewrap setuid state, AppArmor restrictions on unprivileged user namespaces and mounts (sysctl kernel.apparmor_restrict_unprivileged_userns), and the runner/kernel mount support, then re-run the launch. Do not start the command without isolation.", ErrNotEnforced, detail)
	}
	return nil
}

// probeFailure turns a failed probe into an actionable, bounded, single-line
// diagnostic matching the production host's failure wording, consumable by
// every caller's log pipeline.
func probeFailure(err error, stderr string) error {
	detail := strings.Join(strings.Fields(strings.TrimSpace(stderr)), " ")
	if len(detail) > 400 {
		detail = detail[:400]
	}
	var exitErr *exec.ExitError
	hints := "check /proc/sys/user/max_user_namespaces and kernel.unprivileged_userns_clone, any AppArmor restriction on unprivileged user namespaces, and that /usr/bin/bwrap is the setuid-less bubblewrap binary; then re-run the launch. Do not start the command without isolation."
	if errors.As(err, &exitErr) {
		return fmt.Errorf("fsbox unavailable: bubblewrap exited with %v: %s; %s", exitErr, detail, hints)
	}
	return fmt.Errorf("fsbox unavailable: %v: %s; %s", err, detail, hints)
}
