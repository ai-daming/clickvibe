package team

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// sandboxLayout is the validated, canonical set of writable directories for a
// sandboxed invocation. writable contains dir first unless readOnlyDir was requested.
// readable lists additional directories the command may read (authorized
// caches, tool roots, identity configuration) that are not writable.
type sandboxLayout struct {
	dir      string
	writable []string
	readable []string
}

// sandboxPaths validates argv and normalizes the writable directories. It is
// shared by the platform wrappers so both fail closed on the same bad inputs.
func sandboxPaths(argv []string, dir string, writable []string) (sandboxLayout, error) {
	return sandboxPathsReadOnly(argv, dir, writable, false)
}

// sandboxPathsReadOnly matches sandboxPaths, and when readOnlyDir is true
// validates dir without granting write access to it or any writable path
// contained within it.
func sandboxPathsReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) (sandboxLayout, error) {
	return sandboxPathsReadGrant(argv, dir, writable, nil, readOnlyDir)
}

// sandboxPathsReadGrant matches sandboxPathsReadOnly and additionally
// validates the read-grant directories: each must be an existing absolute
// directory resolving without an unexpected symlink, and the filesystem root
// is refused. Read grants are deduplicated and never duplicated as writable.
func sandboxPathsReadGrant(argv []string, dir string, writable, readable []string, readOnlyDir bool) (sandboxLayout, error) {
	if len(argv) == 0 || argv[0] == "" {
		return sandboxLayout{}, errors.New("sandbox: empty argv")
	}
	for i, a := range argv {
		if strings.IndexByte(a, 0) >= 0 {
			return sandboxLayout{}, fmt.Errorf("sandbox: argv[%d] contains NUL", i)
		}
	}
	work, err := normalizeSandboxDir(dir)
	if err != nil {
		return sandboxLayout{}, fmt.Errorf("sandbox dir: %w", err)
	}
	var dirs []string
	seen := map[string]bool{}
	if !readOnlyDir {
		dirs = append(dirs, work)
		seen[work] = true
	}
	for _, w := range writable {
		p, err := normalizeSandboxDir(w)
		if err != nil {
			return sandboxLayout{}, fmt.Errorf("sandbox writable: %w", err)
		}
		if readOnlyDir && containsPath(work, p) {
			return sandboxLayout{}, fmt.Errorf("sandbox writable: %q lies inside read-only dir %q", p, work)
		}
		if !seen[p] {
			seen[p] = true
			dirs = append(dirs, p)
		}
	}
	var reads []string
	for _, r := range readable {
		p, err := normalizeSandboxDir(r)
		if err != nil {
			return sandboxLayout{}, fmt.Errorf("sandbox readable: %w", err)
		}
		if !seen[p] {
			seen[p] = true
			reads = append(reads, p)
		}
	}
	return sandboxLayout{dir: work, writable: dirs, readable: reads}, nil
}

func normalizeSandboxDir(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", fmt.Errorf("path %q contains a control character", p)
		}
	}
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return "", errors.New("refusing to grant filesystem root")
	}
	fi, err := os.Stat(clean)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%q is not a directory", clean)
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	real = filepath.Clean(real)
	if real == string(filepath.Separator) {
		return "", errors.New("refusing to grant filesystem root")
	}
	expected, err := expectedSandboxPath(clean)
	if err != nil {
		return "", err
	}
	if real != expected {
		return "", fmt.Errorf("path %q resolves through symlink to %q", clean, real)
	}
	return real, nil
}

func checkSandboxExecutable(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("sandbox unavailable: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("sandbox unavailable: %s is not executable", path)
	}
	return nil
}

// SandboxArgv wraps argv in the same filesystem write boundary the team's
// project checks and exec sessions use, so other packages (the cross-platform
// verification commands of #828) cannot launch a project command outside it.
// An error means the boundary could not be established and the command must
// not run.
func SandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgv(argv, dir, writable)
}

// CredentialEnv reports whether a host environment variable carries a
// credential that an isolated project command must not inherit.
func CredentialEnv(key string) bool { return checkCredentialEnv(key) }
