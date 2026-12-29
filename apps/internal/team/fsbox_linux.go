//go:build linux

package team

import "path/filepath"

var fsboxToolPath = "/usr/bin/bwrap"

// sandboxArgv wraps argv in a bubblewrap sandbox with a read-only root, its
// own PID/proc/dev namespaces and a writable /dev/shm, while keeping network
// access. Only the working directory and extra writable directories are
// writable; /tmp is left as part of the read-only root and TMPDIR is not set.
func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
}

// SandboxArgvRead is the Linux read-grant form of SandboxArgv: readable adds
// directories the command may read but not write. The bubblewrap root is
// already a read-only bind of the whole host tree, so the grants are validated
// for the shared contract but need no extra bind of their own. An error means
// the boundary could not be established and the command must not run.
func SandboxArgvRead(argv []string, dir string, writable, readable []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, readable, false)
}

func sandboxArgvReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, nil, readOnlyDir)
}

// sandboxArgvRead is the single Linux boundary builder: every entry point
// (SandboxArgv, SandboxArgvRead, SandboxArgvReadOnly, the read-grant form)
// validates the same layout through sandboxPathsReadGrant and renders the
// same bubblewrap argv, so the read-grant form can never drift from the
// boundary the rest of the Runner uses.
func sandboxArgvRead(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	paths, err := sandboxPathsReadGrant(argv, dir, writable, readable, readOnlyDir)
	if err != nil {
		return nil, err
	}
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		return nil, err
	}
	out := []string{
		fsboxToolPath,
		"--die-with-parent",
		"--unshare-pid",
		"--ro-bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/dev/shm",
		"--chdir", paths.dir,
	}
	for _, d := range paths.writable {
		out = append(out, "--bind", d, d)
	}
	out = append(out, "--")
	return append(out, argv...), nil
}

// validateSandboxWriteRoots: bubblewrap re-binds each writable path over the
// read-only root, and the platform contract keeps ancestor grants allowed,
// so no extra layout constraint applies beyond the shared validation.
func validateSandboxWriteRoots(sandboxLayout) error { return nil }

func expectedSandboxPath(clean string) (string, error) {
	return filepath.Clean(clean), nil
}
