//go:build !darwin

package team

// Read-grant plumbing for platforms whose boundary does not need explicit
// read grants (#1016). Linux bubblewrap read-only-binds the host root and
// Windows has its own sandbox file, so both keep their existing behavior:
// no readable list is derived, and the exported read-grant forms accept and
// ignore one. No Linux or Windows behavior changes here.

// SandboxArgvRead is the cross-platform read-grant form of SandboxArgv. On
// macOS readable adds directories the command may read but not write; on
// other platforms the boundary already grants the needed reads and the
// readable list is ignored. An error means the boundary could not be
// established and the command must not run.
func SandboxArgvRead(argv []string, dir string, writable, readable []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
}

// sandboxArgvRead accepts a readable grant list like the macOS contract;
// off macOS the boundary already grants the needed reads and the list is
// ignored.
func sandboxArgvRead(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, readOnlyDir)
}

// ToolHomeReadGrants and HomeReadGrants exist so cross-platform callers can
// compose read grants unconditionally; off macOS no personal-home read deny
// exists, so no grant is ever derived.
func ToolHomeReadGrants(string) []string { return nil }
func HomeReadGrants([]string) []string   { return nil }

// sandboxReadGrants derives no read grants off macOS.
func sandboxReadGrants(argv, env []string) []string { return nil }
