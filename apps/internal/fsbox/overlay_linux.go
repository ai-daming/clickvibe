//go:build linux

package fsbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Overlay is a writable sandbox directory backed by private upper and work
// directories and a read-only lower. Sources use host paths.
type Overlay struct {
	Lower string
	Upper string
	Work  string
	Box   string
}

func appendOverlay(argv []string, o Overlay) []string {
	return append(argv, "--overlay-src", o.Lower, "--overlay", o.Upper, o.Work, o.Box)
}

func validateOverlay(o Overlay, l layout) error {
	overlaps := func(a, b string) bool { return containsPath(a, b) || containsPath(b, a) }
	sources := []string{o.Lower, o.Upper, o.Work}
	for i, path := range sources {
		real, err := normalizeDir(path)
		if err != nil || real != path || rejectHomeAncestor(homeDir(), path, "fsbox HOME overlay") != nil {
			return errors.New("project HOME overlay layout: invalid source directory")
		}
		for _, other := range sources[:i] {
			if overlaps(path, other) {
				return errors.New("project HOME overlay layout: source directories overlap")
			}
		}
		for _, binds := range [][]bind{l.readOnly, l.writable, l.rebindRO, l.rebindRW} {
			for _, b := range binds {
				if overlaps(path, b.host) {
					return errors.New("project HOME overlay layout: source overlaps a bind grant")
				}
			}
		}
	}
	if clean, err := cleanPathShape(o.Box); err != nil || clean != o.Box || o.Box == "/tmp" {
		return errors.New("project HOME overlay layout: invalid destination")
	}
	for _, paths := range [][]string{{"/proc", "/dev"}, l.hide, l.hideInternal} {
		for _, path := range paths {
			if overlaps(path, o.Box) {
				return errors.New("project HOME overlay layout: destination overlaps a sandbox mount")
			}
		}
	}
	// l.tmpfs leads with the standard task-private /tmp (Issue #1217), which
	// the mount sequence places before every bind and before this overlay:
	// a HOME destination strictly below /tmp layers onto that private mount
	// and shadows no other grant. /tmp itself stays rejected, and every
	// additional caller-granted tmpfs keeps the full overlap check in both
	// directions.
	for _, path := range l.tmpfs {
		if path == "/tmp" && o.Box != path && containsPath(path, o.Box) {
			continue // strictly inside the task-private /tmp mount
		}
		if overlaps(path, o.Box) {
			return errors.New("project HOME overlay layout: destination overlaps a sandbox mount")
		}
	}
	for _, b := range l.readOnly {
		if overlaps(b.box, o.Box) {
			return errors.New("project HOME overlay layout: destination overlaps a read-only grant")
		}
	}
	for _, b := range l.writable {
		if containsPath(o.Box, b.box) {
			return errors.New("project HOME overlay layout: destination shadows a write grant")
		}
		if containsPath(b.box, o.Box) {
			// Platform verification mounts HOME below its writable scratch.
			// Only replace an existing real directory in that bind.
			host := filepath.Join(b.host, strings.TrimPrefix(o.Box, b.box+"/"))
			if real, err := normalizeDir(host); err != nil || real != host {
				return errors.New("project HOME overlay layout: destination inside write grant is unverified")
			}
		}
	}
	for _, s := range l.symlinks {
		if overlaps(s.Link, o.Box) {
			return errors.New("project HOME overlay layout: destination overlaps a sandbox symlink")
		}
	}
	return nil
}

// ProbeOverlay tests the actual layer directories before admitting a user
// command. Its synthetic root has no writable host bind.
func ProbeOverlay(ctx context.Context, bwrap string, o Overlay) error {
	o.Box = "/cv-home-overlay-probe"
	if err := validateOverlay(o, layout{}); err != nil {
		return err
	}
	argv := []string{"--die-with-parent", "--unshare-pid", "--tmpfs", "/"}
	runtime := Spec{SystemRuntime: true}
	for _, path := range runtime.SystemRuntimeDirectories() {
		b, ok, err := systemBind(path)
		if err != nil {
			return errors.New("project HOME overlay probe: system runtime unavailable")
		}
		if ok {
			argv = append(argv, "--ro-bind", b.host, b.box)
		}
	}
	argv = appendOverlay(argv, o)
	argv = append(argv, "--", "/bin/sh", "-ec",
		`test "$(stat -f -c %T -- "$1")" = overlayfs`, "overlay-probe", o.Box)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bwrap, argv...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 250 * time.Millisecond
	var stderr overlayProbeOutput
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return errors.New("project HOME overlay probe: mount probe canceled or timed out")
	}
	detail := strings.ToLower(string(stderr))
	switch {
	case strings.Contains(detail, "unknown option"), strings.Contains(detail, "unrecognized option"):
		return errors.New("project HOME overlay probe: bubblewrap does not support overlay options")
	case strings.Contains(detail, "permission denied"), strings.Contains(detail, "operation not permitted"):
		return errors.New("project HOME overlay probe: namespace or mount permission denied")
	case strings.Contains(detail, "invalid argument"), strings.Contains(detail, "not supported"),
		strings.Contains(detail, "no such device"):
		return errors.New("project HOME overlay probe: kernel or filesystem rejected the mount")
	default:
		return errors.New("project HOME overlay probe: bubblewrap did not establish the mount")
	}
}

type overlayProbeOutput []byte

func (b *overlayProbeOutput) Write(p []byte) (int, error) {
	*b = append(*b, p[:min(len(p), 4096-len(*b))]...)
	return len(p), nil
}
