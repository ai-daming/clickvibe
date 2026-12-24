package team

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// sandboxLayout is the validated, canonical set of writable directories for a
// sandboxed invocation. writable always contains dir first.
type sandboxLayout struct {
	dir      string
	writable []string
}

// sandboxPaths validates argv and normalizes the writable directories. It is
// shared by the platform wrappers so both fail closed on the same bad inputs.
func sandboxPaths(argv []string, dir string, writable []string) (sandboxLayout, error) {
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
	dirs := []string{work}
	seen := map[string]bool{work: true}
	for _, w := range writable {
		p, err := normalizeSandboxDir(w)
		if err != nil {
			return sandboxLayout{}, fmt.Errorf("sandbox writable: %w", err)
		}
		if !seen[p] {
			seen[p] = true
			dirs = append(dirs, p)
		}
	}
	return sandboxLayout{dir: work, writable: dirs}, nil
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
