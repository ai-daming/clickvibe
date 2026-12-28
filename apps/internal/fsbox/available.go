//go:build linux

package fsbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

	argv, err := Argv([]string{"/bin/true"}, Spec{
		Dir:           probe,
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
