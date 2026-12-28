// Package procenv is the shared foundation that prepares the environment of
// a managed ClickVibe process (member model invocation, project check,
// queue re-verification, platform verification, optional Intake) so it sees
// an explicit managed HOME and TMPDIR, XDG directories inside that home, and
// a controlled PATH instead of the ambient shell environment.
//
// # PATH semantics and the current authorization mechanisms
//
// Today the Runner inherits the host PATH wholesale: scrubEnv and
// checkBaseEnv keep every host entry, and the only existing restriction is
// in the Windows sandbox, which accepts absolute PATH directories as
// read-only volume roots (mxcReadonlyRoots). There is no existing
// allowlist of authorized tool directories. This package therefore adopts a
// conservative semantics that cannot take tools away from current callers
// while still rejecting injection:
//
//   - ControlledPath keeps only absolute host PATH entries — relative,
//     empty, and current-directory entries are dropped, because they let a
//     repository script shadow system tools.
//   - Configured managed tool directories (managed installs, authorized
//     absolute CLI executables' directories) are prepended, so they win.
//   - Configured absolute CLI executables stay usable: ExecutableLookup
//     honors an absolute name directly and Look searches the controlled
//     PATH only, never the working directory.
//   - BaseEnv builds an allowlisted base environment from the host: it
//     drops Runner credentials (CV_*/CLICKVIBE_*, Feishu/GitHub/SSH), the
//     Git authentication entry points, provider credentials, and the
//     generic shell/config injection variables (BASH_ENV, ENV, ZDOTDIR,
//     IFS, PS4, CDPATH, GLOBIGNORE, PYTHONSTARTUP, PERL5OPT, RUBYOPT,
//     NODE_OPTIONS, LD_PRELOAD, DYLD_INSERT_LIBRARIES, LD_LIBRARY_PATH).
//     Ordinary build, proxy and locale variables stay.
//
// This is not kernel-level read isolation and does not install tools; the
// per-platform sandbox boundaries (macOS Seatbelt, Linux mounts, Windows
// MXC) continue to enforce what the process can actually see (design §5,
// Issue #1015).
package procenv

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// shellInjectionEnv reports whether an environment variable lets an
// inherited shell or runtime auto-execute configuration chosen by the
// caller's environment. A managed process must not inherit these: a
// repository script could otherwise be re-executed with attacker-chosen
// configuration that the allowlisted base environment never saw.
var shellInjectionEnv = map[string]bool{
	"BASH_ENV":              true, // bash non-interactive startup file
	"ENV":                   true, // POSIX sh startup file
	"ZDOTDIR":               true, // zsh relocation of all dotfiles
	"ZSH_ENV":               true, // zsh -z/-Z startup file
	"IFS":                   true, // word-splitting control
	"PS4":                   true, // xtrace prompt, classic execution vector
	"CDPATH":                true, // cd redirection
	"GLOBIGNORE":            true, // glob redirection
	"PYTHONSTARTUP":         true, // Python interactive startup script
	"PERL5OPT":              true, // Perl command-line flags
	"PERL5LIB":              true, // Perl library injection
	"RUBYOPT":               true, // Ruby command-line flags
	"NODE_OPTIONS":          true, // Node.js runtime flags (--require)
	"LD_PRELOAD":            true, // preload library injection
	"DYLD_INSERT_LIBRARIES": true, // macOS preload library injection
	"LD_LIBRARY_PATH":       true, // shared library redirection
	"DYLD_LIBRARY_PATH":     true, // macOS shared library redirection
}

// CredentialEntry reports whether an environment variable name carries a
// credential or authentication entry point a managed process must not
// inherit. It covers the Runner's own credentials, the Feishu/GitHub/SSH
// prefixes, the Git authentication entry points and arbitrary git config,
// and provider API keys, tokens, secrets, passwords and credentials.
// Ordinary build, proxy and locale variables are not credentials.
//
// GIT_ variables are not filtered wholesale: ordinary build configuration
// such as GIT_CONFIG_NOSYSTEM and GIT_TERMINAL_PROMPT stays, and
// GIT_EDITOR and GIT_PAGER name a program git may legitimately need. Only
// the variables that hand git an authentication entry point or
// credential-bearing config are removed.
func CredentialEntry(key string) bool {
	key = normalizeKey(key)
	switch key {
	case "PI_CODING_AGENT_DIR", "CODEX_HOME", "CLAUDE_CONFIG_DIR":
		return true
	}
	for _, prefix := range []string{"CV_", "CLICKVIBE_", "FEISHU_", "GH_", "GITHUB_", "SSH_"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	if strings.HasPrefix(key, "GIT_") {
		switch key {
		case "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT", "GIT_EDITOR", "GIT_PAGER":
			return false
		case "GIT_ASKPASS", "GIT_SSH", "GIT_SSH_COMMAND",
			"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT":
			return true
		}
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			return true
		}
		// Any other GIT_ variable (GIT_TRACE_*, GIT_SSL_*, GIT_HTTP_*...)
		// is not a documented build input; keep it out.
		return true
	}
	for _, part := range strings.Split(strings.ToUpper(key), "_") {
		switch part {
		case "TOKEN", "SECRET", "SECRETS", "PASSWORD", "PASSWD",
			"CREDENTIAL", "CREDENTIALS", "AUTH", "OAUTH", "KEY":
			return true
		}
		for _, suffix := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "APIKEY"} {
			if len(part) > len(suffix) && strings.HasSuffix(part, suffix) {
				return true
			}
		}
	}
	return false
}

// BaseEntry reports whether a host environment variable may enter the
// allowlisted base environment of a managed process: not a credential
// entry point and not a shell/config injection vector.
func BaseEntry(key string) bool {
	return !CredentialEntry(normalizeKey(key)) && !shellInjectionEnv[normalizeKey(key)]
}

// normalizeKey upper-cases a variable name so Windows-style mixed case
// (Path, Temp, NodeOptions) follows the same rule everywhere.
func normalizeKey(key string) string {
	return strings.ToUpper(strings.TrimSpace(key))
}

// Prepare creates the explicit managed home and temporary directories and
// returns the environment entries that point every home- and temporary-
// oriented variable at them: HOME and USERPROFILE, TMPDIR and the Windows
// TEMP/TMP, and the XDG state/config/cache/data directories inside the
// managed home. HOME itself stays the managed home, so a process that
// ignores XDG still writes under it instead of the personal home.
//
// Existing directories are kept; neither the managed directories nor any
// explicitly authorized host cache is deleted or taken over (design §5).
// The two directories may be the same root; they are created with 0o700.
// A creation failure names the entry point and the cause and never falls
// back to the personal home.
func Prepare(home, tmp string) ([]string, error) {
	if !filepath.IsAbs(home) || !filepath.IsAbs(tmp) {
		return nil, fmt.Errorf("managed env: HOME %q and TMPDIR %q must be absolute paths", home, tmp)
	}
	for _, d := range []struct{ name, dir string }{{"HOME", home}, {"TMPDIR", tmp}} {
		if err := os.MkdirAll(d.dir, 0o700); err != nil {
			return nil, fmt.Errorf("managed env: create managed %s %s: %v", d.name, d.dir, err)
		}
	}
	xdg := func(sub string) string { return filepath.Join(home, sub) }
	return []string{
		"HOME=" + home,
		"USERPROFILE=" + home,
		"TMPDIR=" + tmp,
		"TEMP=" + tmp,
		"TMP=" + tmp,
		"XDG_CONFIG_HOME=" + xdg(".config"),
		"XDG_CACHE_HOME=" + xdg(".cache"),
		"XDG_STATE_HOME=" + xdg(".local/state"),
		"XDG_DATA_HOME=" + xdg(".local/share"),
	}, nil
}

// ControlledPath builds the controlled PATH from managed tool directories
// (prepended, so they win) plus the authorized absolute directories of the
// host PATH. Host entries that are empty, relative, or resolve to the
// working directory are rejected: a repository checkout must not be able
// to shadow system tools by planting a same-named executable. Entries are
// deduplicated and the host order is otherwise preserved. Entries that
// contain the PATH list separator are rejected: on Unix such an entry is a
// whole PATH string rather than one directory, and treating it as a
// directory would silently search a nonsensical path.
func ControlledPath(cwd string, managedDirs, hostPath []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" || !filepath.IsAbs(d) {
			return
		}
		d = filepath.Clean(d)
		if strings.ContainsRune(d, os.PathListSeparator) {
			return
		}
		if seen[d] || (cwd != "" && sameDir(d, cwd)) {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, d := range managedDirs {
		add(d)
	}
	for _, d := range hostPath {
		add(d)
	}
	return out
}

// sameDir reports whether two paths name the same directory without
// requiring either to exist (no symlink resolution; the sandbox layers
// own symbolic-link handling).
func sameDir(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		a, b = strings.ToLower(a), strings.ToLower(b)
	}
	return a == b
}

// BaseEnv builds the allowlisted base environment a managed process starts
// from: every host entry that BaseEntry allows — the host PATH itself is
// dropped, because the controlled path already carries the authorized host
// tool directories — with the controlled PATH appended. Callers append
// their task-specific entries after it and hand the composed environment
// to the process in one piece, so no unfiltered ambient value can re-enter
// through a wrapper that rebuilds the environment (#906 E).
func BaseEnv(host []string, path []string) []string {
	out := make([]string, 0, len(host)+1)
	for _, kv := range host {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		key := kv[:i]
		if normalizeKey(key) == "PATH" || !BaseEntry(key) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "PATH="+strings.Join(path, string(os.PathListSeparator)))
}

// ExecutableLookup resolves an executable against a given path list the way
// the controlled PATH means it to be resolved: an absolute name is accepted
// as-is (a configured absolute CLI executable stays usable without being
// re-homed), a bare name is searched in the given path in order — and only
// there, never the working directory — and a relative name is rejected.
func ExecutableLookup(name string, path []string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("executable lookup: empty name")
	}
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) || strings.ContainsRune(name, '\\') {
		if !filepath.IsAbs(name) {
			return "", fmt.Errorf("executable lookup: refusing relative executable %q", name)
		}
		if err := checkExecutable(name); err != nil {
			return "", fmt.Errorf("executable lookup: %s: %v", name, err)
		}
		return name, nil
	}
	for _, dir := range path {
		candidate := filepath.Join(dir, name)
		if err := checkExecutable(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable lookup: %q not found in controlled PATH (%d directories)", name, len(path))
}

// checkExecutable reports whether p is a regular file the process can
// execute: on Unix the executable bits must be set; on Windows a
// PATHEXT-style executable suffix is required.
func checkExecutable(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("not a regular file")
	}
	if runtime.GOOS == "windows" {
		if !hasExecutableSuffix(p) {
			return fmt.Errorf("no executable suffix")
		}
		return nil
	}
	if st.Mode()&0o111 == 0 {
		return fmt.Errorf("not executable")
	}
	return nil
}

func hasExecutableSuffix(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".exe", ".bat", ".cmd", ".com":
		return true
	}
	return false
}
