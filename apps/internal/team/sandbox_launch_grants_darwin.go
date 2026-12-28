//go:build darwin

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Explicit read grants for isolated launches (#1016). The macOS boundary
// denies every read by default, so each launch passes in the exact real
// files it legitimately needs: the selected program's actual executable
// file — resolved by the shared team.SandboxExecutable contract, the same
// resolution the kernel performs at exec — and, for native model CLI
// launches only, the exact real configuration files of the host identity
// source the private CLI state was provisioned from. The managed CLI state
// is writable to the model, so the grants are derived only from the
// selected host source and the shared manifest — never from the state
// directory's own contents; the state's actual links may only narrow that
// authorization (an entry absent from the state), and a state link that
// resolves to anything other than its expected host entry refuses the
// launch. Config entries are granted as exact real files only: a manifest
// entry that resolves to a directory is refused, because directory grants
// come solely from the independently authorized resource directories and
// caches (#1015) that already travel in the writable set. Nothing else is
// granted: no tool installation directory or prefix, no ambient PATH
// directory, no shebang-interpreter or runtime-library grant (each of
// those stays an open gap recorded for #1016 acceptance), no host-home,
// root or sibling-directory grant, and no scan of personal folders.

// sandboxLaunchReadGrants returns the read grants one isolated launch
// legitimately needs. An error means the selected program could not be
// resolved to an exact executable file — the launch must not start
// unprotected, and nothing has started when it is returned.
func sandboxLaunchReadGrants(argv []string, dir string, env []string) ([]string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, nil
	}
	exe, err := launchGrantExecutable(argv[0], dir, env)
	if err != nil {
		return nil, err
	}
	grants := []string{exe}
	if name := nativeCLIFor(argv); name != "" {
		identity, err := cliIdentityReadGrants(name, envEntryValue(env, keyForCLI(name)))
		if err != nil {
			return nil, err
		}
		grants = append(grants, identity...)
	}
	return dedupeReadGrants(grants), nil
}

// launchGrantExecutable resolves the exact executable file the launch will
// run, with the same semantics the entry's exec performs: an absolute
// program as configured, a bare name against the run's own PATH (never the
// working directory), and an explicitly checkout-relative program (the
// ./gradlew-style argv some entries accept) against the entry's working
// directory. SandboxExecutable then turns the selected program into the
// real regular executable file to grant.
func launchGrantExecutable(program, dir string, env []string) (string, error) {
	name := strings.TrimSpace(program)
	if filepath.IsAbs(name) {
		return SandboxExecutable(name, env)
	}
	if strings.ContainsAny(name, "/") {
		return SandboxExecutable(filepath.Join(dir, name), nil)
	}
	return SandboxExecutable(name, env)
}

// cliIdentityReadGrants returns the exact real configuration files of the
// host identity source selected for one CLI (#1015, #1016). The source is
// the authoritative one cliStateSource resolves for the same manifest key —
// the Runner process's own environment and home, never the launch
// environment a project script could influence — so ordinary tasks cannot
// enable model configuration reads through an environment value. Only
// manifest entries that exist there as regular files are granted, each as
// its exact real file — never the source directory, the state directory or
// the home; a directory-type entry is refused.
//
// state is the launch's private CLI state directory. It is model-writable,
// so it never authorizes anything: a missing state entry only narrows the
// grant, but a state link that resolves to anything other than its
// expected host entry means the identity boundary cannot be verified and
// refuses the launch.
func cliIdentityReadGrants(name, state string) ([]string, error) {
	key, defaultDir, files := cliStateManifest(name)
	if key == "" {
		return nil, nil
	}
	src, err := cliStateSource(key, defaultDir)
	if err != nil {
		return nil, fmt.Errorf("CLI state: %w", err)
	}
	var grants []string
	for _, file := range files {
		real, err := filepath.EvalSymlinks(filepath.Join(src, file))
		if err != nil {
			continue
		}
		if fi, err := os.Stat(real); err != nil || !fi.Mode().IsRegular() {
			// Directory-type manifest entries are refused: directory
			// grants come only from the independently authorized
			// resource directories and caches (#1015).
			continue
		}
		if state != "" {
			if fi, err := os.Lstat(filepath.Join(state, file)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				linked, err := filepath.EvalSymlinks(filepath.Join(state, file))
				if err != nil || linked != real {
					return nil, fmt.Errorf("CLI state: %s entry %s does not match the expected host entry %s", state, file, real)
				}
			}
		}
		grants = append(grants, filepath.Clean(real))
	}
	return grants, nil
}

// keyForCLI returns the identity environment key of one supported CLI.
func keyForCLI(name string) string {
	key, _, _ := cliStateManifest(name)
	return key
}

// envEntryValue returns the value of one environment variable in the run's
// final environment.
func envEntryValue(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

// dedupeReadGrants drops duplicates while keeping the order.
func dedupeReadGrants(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// sandboxArgvReadGrants applies the platform boundary with the launch's
// explicit read grants.
func sandboxArgvReadGrants(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, readable, readOnlyDir)
}
