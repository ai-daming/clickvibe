package team

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// sandboxLayout is the validated, canonical set of writable directories for a
// sandboxed invocation. writable contains dir first unless readOnlyDir was requested.
// readable lists additional directories the command may read (authorized
// caches, tool roots, identity configuration) that are not writable.
type sandboxLayout struct {
	dir      string
	writable []string
	readable []string
	// readFiles lists exact files granted for reading only. Call sites pass
	// them in the same readable []string; the platform profile grants them as
	// literals instead of recursive subpaths so a standalone config or
	// executable does not open up its containing directory.
	readFiles []string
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
// validates the read-grant entries: each must be an existing absolute path
// resolving each entry to its real file — a directory grants a recursive
// subpath, a regular file an exact literal, and a symbolic link resolves to
// its exact real target (the sandbox matches resolved paths, so the
// containing directory stays closed; selected tools and configs may live in
// symlinked installs, and location such as outside the personal home never
// filters an entry) — and the filesystem root is refused. Read grants are
// deduplicated and never duplicated as writable.
// Platform wrappers may impose extra constraints via validateSandboxWriteRoots.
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
	var reads, readFiles []string
	for _, r := range readable {
		clean, fi, real, err := normalizeSandboxReadPath(r)
		if err != nil {
			return sandboxLayout{}, fmt.Errorf("sandbox readable: %w", err)
		}
		if !fi.IsDir() && !fi.Mode().IsRegular() {
			return sandboxLayout{}, fmt.Errorf("sandbox readable: %q is not a directory or regular file", clean)
		}
		if !seen[real] {
			seen[real] = true
			if fi.IsDir() {
				reads = append(reads, real)
			} else {
				readFiles = append(readFiles, real)
			}
		}
	}
	layout := sandboxLayout{dir: work, writable: dirs, readable: reads, readFiles: readFiles}
	if err := validateSandboxWriteRoots(layout); err != nil {
		return sandboxLayout{}, err
	}
	return layout, nil
}

// validateSandboxWriteRoots lets each platform reject combinations of the
// validated layout that its sandbox would enforce too broadly; each platform
// file provides its own implementation.
func normalizeSandboxPath(p string) (string, os.FileInfo, string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", nil, "", fmt.Errorf("path %q is not absolute", p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", nil, "", fmt.Errorf("path %q contains a control character", p)
		}
	}
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return "", nil, "", errors.New("refusing to grant filesystem root")
	}
	expanded, err := expandSandboxAlias(clean)
	if err != nil {
		return "", nil, "", err
	}
	clean = expanded
	fi, err := os.Stat(clean)
	if err != nil {
		return "", nil, "", err
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", nil, "", err
	}
	real = filepath.Clean(real)
	if real == string(filepath.Separator) {
		return "", nil, "", errors.New("refusing to grant filesystem root")
	}
	expected, err := expectedSandboxPath(clean)
	if err != nil {
		return "", nil, "", err
	}
	if real != expected {
		return "", nil, "", fmt.Errorf("path %q resolves through symlink to %q", clean, real)
	}
	return clean, fi, real, nil
}

// normalizeSandboxReadPath matches normalizeSandboxPath but resolves a
// symbolic link to its exact real target instead of refusing it: the sandbox
// profiles match resolved paths, so granting the real file or directory keeps
// the containing directories closed while allowing selected tools and
// configurations that live in symlinked installs. The filesystem root is
// still refused and the result carries the real path.
func normalizeSandboxReadPath(p string) (string, os.FileInfo, string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", nil, "", fmt.Errorf("path %q is not absolute", p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", nil, "", fmt.Errorf("path %q contains a control character", p)
		}
	}
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return "", nil, "", errors.New("refusing to grant filesystem root")
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", nil, "", err
	}
	real = filepath.Clean(real)
	if real == string(filepath.Separator) {
		return "", nil, "", errors.New("refusing to grant filesystem root")
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", nil, "", err
	}
	return clean, fi, real, nil
}

func normalizeSandboxDir(p string) (string, error) {
	clean, fi, real, err := normalizeSandboxPath(p)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%q is not a directory", clean)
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

// SandboxExecutable is the shared transformation contract for the selected
// tool of a managed launch (#1016 F1): given the program argv the caller
// selected and that run's final environment, it returns the exact regular
// executable file the kernel will execute, resolved to its real absolute
// path, for use as an entry in the same readable []string slice the
// read-grant entry points take. Resolution is the one authoritative rule of
// procenv.ExecutableLookup: an absolute program must be a regular executable
// file (never a directory), a bare name is resolved only against the run's
// own PATH — never the ambient one or the working directory — and a relative
// name is rejected. Nothing else is derived from the result: no parent
// directory, no prefix, no extra grant for shebang interpreters or PATH
// neighbors (each of those needs its own authorization from #1015). The
// result may live anywhere, including under the personal home; it is never
// filtered by location. The entry points normalize the path and grant it as
// an exact literal file, so a symlinked installation resolves to its real
// file and the containing directory stays closed. An error means the launch
// must not start unprotected.
func SandboxExecutable(program string, env []string) (string, error) {
	var path []string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "PATH" {
			path = filepath.SplitList(v)
		}
	}
	selected, err := procenv.ExecutableLookup(program, path)
	if err != nil {
		return "", fmt.Errorf("sandbox executable: %w", err)
	}
	real, err := filepath.EvalSymlinks(selected)
	if err != nil {
		return "", fmt.Errorf("sandbox executable: %w", err)
	}
	return filepath.Clean(real), nil
}

// SandboxArgv wraps argv in the same filesystem write boundary the team's
// project checks and exec sessions use, so other packages (the cross-platform
// verification commands of #828) cannot launch a project command outside it.
// An error means the boundary could not be established and the command must
// not run.
func SandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	if err := sandboxPreflight(); err != nil {
		return nil, err
	}
	return sandboxArgv(argv, dir, writable)
}

// SandboxApplyRefusal reports whether a failed sandboxed launch is the
// macOS sandbox-exec wrapper failing to apply its boundary rather than the
// wrapped command's own failure (#1131): the launch actually went through
// the wrapper and the captured output opens with the wrapper's own
// sandbox_apply diagnostic. A command that ran inside the boundary and
// merely prints "sandbox_apply" anywhere in its output — or any launch on
// a platform without the wrapper — stays the command's own failure. The
// same diagnostic structure is already the intake model-launch contract
// (intake modelstart_sandbox.go); this is the shared check for other
// sandboxed launchers that must tell a wrapper refusal from a command exit.
func SandboxApplyRefusal(wrappedArgv0, output string) bool {
	if filepath.Base(wrappedArgv0) != "sandbox-exec" {
		return false
	}
	return strings.HasPrefix(strings.TrimLeft(output, " \t"), "sandbox-exec: sandbox_apply:")
}

// SandboxToolUsable reports whether the platform's filesystem isolation
// tool itself is present and executable — a proved pre-start isolation
// fact (#1024): the Runner's own preparation probes it before a Team
// starts, and a refusal here means no member session can ever launch
// under the boundary. It is a probe of the platform tool only; every
// per-command boundary construction keeps its own checks.
func SandboxToolUsable() error { return sandboxToolUsable() }

// CredentialEnv reports whether a host environment variable carries a
// credential that an isolated project command must not inherit.
func CredentialEnv(key string) bool { return checkCredentialEnv(key) }
