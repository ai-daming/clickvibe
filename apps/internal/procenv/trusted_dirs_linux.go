//go:build linux

package procenv

// Linux broad-boundary rules for the trusted tool directories (Issue
// #1220). They reuse the mount layer's existing boundary primitives —
// linuxSystemRuntime's closed system runtime set, the home directory and
// its ancestors, and the shared broadHomeSubdirs list linuxRejectBroad
// refuses — so the trusted-directory validation and the sandbox mounts
// refuse exactly the same trees. Dedicated versioned installs, packages and
// release trees nested below the mixed prefixes stay allowed, exactly as in
// the mount layer.

import "path/filepath"

// toolDirsRefuseBroad returns the redacted cause refusing p as a trusted
// tool directory, or "" when p is acceptable.
func toolDirsRefuseBroad(p string) string {
	for _, root := range []string{"/etc", "/dev", "/proc", "/sys", "/run"} {
		if linuxPathContains(root, p) {
			return "covers a broad host directory"
		}
	}
	// /usr/local is outside the distribution runtime and a host-installed
	// mixed tree (linuxRefuseToolRoot); the prefix itself is never a
	// trusted tool directory, while dedicated trees nested below it stay
	// allowed.
	switch p {
	case "/usr", "/usr/local", "/home", "/opt", "/var", "/tmp", "/mnt", "/srv", "/media":
		return "covers a broad host directory"
	}
	home := linuxHome()
	if home == "" {
		return ""
	}
	if p == home || linuxPathContains(p, home) {
		return "covers the home directory"
	}
	for _, mixed := range broadHomeSubdirs {
		if p == filepath.Join(home, mixed) {
			return "covers a broad mixed home directory"
		}
	}
	return ""
}
