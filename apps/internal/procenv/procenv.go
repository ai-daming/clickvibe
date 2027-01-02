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
// semantics that cannot take tools away from current callers while still
// rejecting injection:
//
//   - ControlledPath keeps only absolute host PATH entries — relative,
//     empty, and current-directory entries are dropped, because they let a
//     repository script shadow system tools — plus the configured absolute
//     managed tool directories, which are prepended so they win.
//   - Configured absolute CLI executables stay usable: ExecutableLookup
//     honors an absolute name directly (adding the platform executable
//     suffix for an extension-less Windows path, like exec.LookPath does)
//     and a bare name is searched in the controlled PATH only, never the
//     working directory.
//   - BaseEnv builds an explicit allowlisted base environment from the
//     host: only names on the BaseEntry list are inherited, never by
//     prefix. Nothing that redefines a home, temporary or cache directory,
//     a toolchain's configuration, a program to run, or a credential enters
//     through it. Callers append the task-specific entries they prepared
//     (managed HOME/TMPDIR, managed or explicitly authorized caches, CLI
//     state, model credentials, Git overrides) after the base environment,
//     in one composed slice.
//
// This is not kernel-level read isolation and does not install tools; the
// per-platform sandbox boundaries (macOS Seatbelt, Linux mounts, Windows
// MXC) continue to enforce what the process can actually see (design §5,
// Issue #1015).
package procenv

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// normalizedKey upper-cases a variable name and trims surrounding space so
// Windows-style mixed case (Path, Temp, NodeOptions) and accidental
// spellings such as " my key " follow the same rule everywhere.
func normalizedKey(key string) string {
	return strings.ToUpper(strings.TrimSpace(key))
}

// localeEnv is the closed list of locale, time-zone and terminal variables
// a managed process inherits from the host. They choose message language
// and output encoding; none of them names a program, a file or a credential.
var localeEnv = map[string]bool{
	"LANG":              true,
	"LANGUAGE":          true,
	"LC_ALL":            true,
	"LC_CTYPE":          true,
	"LC_MESSAGES":       true,
	"LC_NUMERIC":        true,
	"LC_TIME":           true,
	"LC_COLLATE":        true,
	"LC_MONETARY":       true,
	"LC_PAPER":          true,
	"LC_NAME":           true,
	"LC_ADDRESS":        true,
	"LC_TELEPHONE":      true,
	"LC_MEASUREMENT":    true,
	"LC_IDENTIFICATION": true,
	"TZ":                true,
	"TERM":              true,
}

// certEnv names the files or directories that add trusted CA certificates
// for TLS clients (OpenSSL, curl, Python, Node). A host-installed corporate
// CA is configured here; these are not credentials and name no program.
var certEnv = map[string]bool{
	"SSL_CERT_FILE":       true,
	"SSL_CERT_DIR":        true,
	"CURL_CA_BUNDLE":      true,
	"REQUESTS_CA_BUNDLE":  true,
	"NODE_EXTRA_CA_CERTS": true,
}

// proxyEnv names the proxy variables inherited by url-aware tools. Their
// values are URLs; BaseEnv strips userinfo (user:password@host) before the
// entry enters the managed environment and drops the entry when nothing
// usable remains, so a host proxy credential never reaches a managed
// process. The upper-case spellings are separate names because CGI-hosted
// tools treat them differently from the lower-case ones.
var proxyEnv = map[string]bool{
	"HTTP_PROXY":  true,
	"HTTPS_PROXY": true,
	"ALL_PROXY":   true,
	"FTP_PROXY":   true,
	"NO_PROXY":    true,
}

// systemEnv is the closed list of Windows OS-discovery entries a process
// needs to start programs and find the machine-wide installation: the
// Windows directory, command interpreter, executable suffix list, processor
// description and the machine-wide Program Files/ProgramData roots,
// system drive and system directories. User-profile directories (APPDATA,
// LOCALAPPDATA, USERPROFILE, OneDrive) and the PowerShell module path are
// deliberately absent. On non-Windows hosts these names pass BaseEntry when
// the host sets them; nothing requires them there.
var systemEnv = map[string]bool{
	"SYSTEMROOT":              true,
	"WINDIR":                  true,
	"COMSPEC":                 true,
	"PATHEXT":                 true,
	"OS":                      true,
	"PROCESSOR_ARCHITECTURE":  true,
	"PROCESSOR_IDENTIFIER":    true,
	"NUMBER_OF_PROCESSORS":    true,
	"PROGRAMFILES":            true,
	"PROGRAMFILES(X86)":       true,
	"PROGRAMW6432":            true,
	"COMMONPROGRAMFILES":      true,
	"COMMONPROGRAMFILES(X86)": true,
	"COMMONPROGRAMW6432":      true,
	"PROGRAMDATA":             true,
	"ALLUSERSPROFILE":         true,
	"SYSTEMDRIVE":             true,
	"SYSTEMDIRECTORY":         true,
	"WINDOWSDIRECTORY":        true,
}

// BaseEntry reports whether a host environment variable may enter the
// allowlisted base environment of a managed process. The list is explicit:
// a name that is not on it is not inherited, whatever its value looks
// like. That replaces the earlier "anything that does not look like a
// credential" default, which let arbitrary host configuration and
// credentials under unexpected names through.
//
// The allowlisted families are:
//
//   - locale, time-zone and terminal presentation: LANG, LANGUAGE, LC_*,
//     TZ, TERM;
//   - TLS trust bundles: SSL_CERT_FILE, SSL_CERT_DIR, CURL_CA_BUNDLE,
//     REQUESTS_CA_BUNDLE, NODE_EXTRA_CA_CERTS;
//   - proxy URLs (http_proxy/https_proxy/all_proxy/ftp_proxy/no_proxy, any
//     case), with userinfo removed by BaseEnv;
//   - Windows OS-discovery essentials: SystemRoot, windir, ComSpec,
//     PATHEXT, OS, PROCESSOR_ARCHITECTURE, PROCESSOR_IDENTIFIER,
//     NUMBER_OF_PROCESSORS, the machine-wide Program Files/Common
//     Program Files/ProgramData/All Users roots, SystemDrive and the
//     system directories.
//
// Everything else is left out, including PATH, HOME, TMPDIR/TEMP/TMP,
// XDG_* directories, tool caches and toolchain configuration (GO*, GOCACHE,
// GOMODCACHE, GOPATH, GOFLAGS, GIT_* including GIT_CONFIG_NOSYSTEM and
// GIT_TERMINAL_PROMPT, NPM_*, CARGO_*, MAVEN_*, GRADLE_*, PIP_*, YARN_*,
// PNPM_*), user-profile directories (APPDATA, LOCALAPPDATA, USERPROFILE),
// CLI state and provider prefixes (PI_*, CODEX_*, CLAUDE_*, OPENAI_*,
// ANTHROPIC_*, AWS_*), credentials, and every shell or config injection
// variable. Callers prepare and append what their task needs.
func BaseEntry(key string) bool {
	k := normalizedKey(key)
	if k == "" || strings.ContainsAny(k, "=\x00") {
		return false
	}
	return localeEnv[k] || certEnv[k] || proxyEnv[k] || systemEnv[k]
}

// RewrittenEntry reports whether a base-environment name BaseEnv rewrites
// or may drop when it composes the managed environment: proxy entries lose
// their userinfo, collapse to a canonical spelling across cases and are
// dropped when nothing usable remains. A caller that reads such a name from
// its own process environment therefore does not see the value a managed
// child actually receives and must not report one; every other
// BaseEntry-allowed family passes through verbatim.
func RewrittenEntry(key string) bool {
	return proxyEnv[normalizedKey(key)]
}

// CredentialEntry reports whether an environment variable name carries a
// credential or authentication entry point a managed process must not
// inherit. It covers the Runner's own credentials, the Feishu/GitHub/SSH
// prefixes, the Git authentication entry points and arbitrary git config,
// CLI state directories, and provider API keys, tokens, secrets, passwords
// and credentials. Ordinary build, proxy and locale variables are not
// credentials.
//
// BaseEnv no longer consults this predicate: it keeps only what BaseEntry
// allows. CredentialEntry stays exported for the callers that already use
// it (scrubbing, redaction allowlists) and keeps the answers it gave before
// Wave 2.
func CredentialEntry(key string) bool {
	key = normalizedKey(key)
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

// Prepare creates the explicit managed home and temporary directories and
// returns the environment entries that point every home- and temporary-
// oriented variable at them: HOME and USERPROFILE, TMPDIR and the Windows
// TEMP/TMP, and the XDG state/config/cache/data directories inside the
// managed home. HOME itself stays the managed home, so a process that
// ignores XDG still writes under it instead of the personal home. The JVM
// system properties are pinned through one JAVA_TOOL_OPTIONS entry
// (jvmEnv): user.home is pinned to the managed home on every platform —
// the JVM derives it from the account database, never from HOME — and on
// darwin java.io.tmpdir is pinned to the managed tmp, because the macOS
// JVM takes its runtime temp directory from
// confstr(_CS_DARWIN_USER_TEMP_DIR) (/var/folders/.../T), never from
// TMPDIR, and the sandbox denies that host temp root (#1217). Linux keeps
// the JVM's native /tmp default: the Linux sandbox provides the
// task-private /tmp itself. Every managed process that may run a JVM
// child — member model invocation, handoff relaunch, project check, queue
// re-verification, platform verification, Intake — carries the same rules.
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
		jvmEnv(home, tmp),
	}, nil
}

// ControlledPath builds the controlled PATH from managed tool directories
// (prepended, so they win) plus the authorized absolute directories of the
// host PATH. Host entries that are empty, relative, or resolve to the
// working directory are rejected: a repository checkout must not be able
// to shadow system tools by planting a same-named executable. Entries are
// deduplicated (case-insensitively on Windows) and the host order is
// otherwise preserved. Entries that contain the PATH list separator are
// rejected: on Unix such an entry is a whole PATH string rather than one
// directory, and treating it as a directory would silently search a
// nonsensical path.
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
		key := d
		if runtime.GOOS == "windows" {
			key = strings.ToLower(d)
		}
		if seen[key] || (cwd != "" && sameDir(d, cwd)) {
			return
		}
		seen[key] = true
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
// tool directories — with the controlled PATH appended. Proxy entries lose
// their userinfo; an entry with nothing left after stripping is dropped. A
// name that appears twice in host keeps its first value, so a later
// duplicate spelling cannot replace an allowed entry.
//
// Callers append their task-specific entries (managed HOME/TMPDIR, managed
// or explicitly authorized caches, CLI state, model credentials, Git
// overrides) after it and hand the composed environment to the process in
// one piece, so no unfiltered ambient value can re-enter through a wrapper
// that rebuilds the environment (#906 E).
func BaseEnv(host []string, path []string) []string {
	out := make([]string, 0, len(host)+1)
	seen := map[string]bool{}
	for _, kv := range host {
		rv := strings.IndexByte(kv, '=')
		if rv <= 0 {
			continue
		}
		key := kv[:rv]
		if !BaseEntry(key) {
			continue
		}
		key = strings.TrimSpace(key)
		nk := normalizedKey(key)
		if seen[nk] {
			continue
		}
		value := kv[rv+1:]
		if proxyEnv[nk] {
			v, ok := stripProxyUserinfo(nk, value)
			if !ok {
				continue
			}
			value = v
			// Proxy names collapse across spellings: whichever of
			// https_proxy / HTTPS_PROXY comes first fills the slot, and a
			// credential-only or duplicate spelling never replaces it.
			seen[nk] = true
			key = proxyCanonicalName(nk)
		}
		seen[nk] = true
		out = append(out, key+"="+value)
	}
	return append(out, "PATH="+strings.Join(path, string(os.PathListSeparator)))
}

// FilterAllowed keeps only the entries of an explicit environment slice
// that BaseEntry allows, applying the same proxy userinfo stripping as
// BaseEnv. It is for callers that already hold a host-derived slice (for
// example one built for a helper process) and want the allowlist applied to
// it before passing it on; the first occurrence of a name wins, as in
// BaseEnv. PATH is never kept: the caller composes its controlled PATH.
func FilterAllowed(env []string) []string {
	out := make([]string, 0, len(env))
	seen := map[string]bool{}
	for _, kv := range env {
		rv := strings.IndexByte(kv, '=')
		if rv <= 0 {
			continue
		}
		key := strings.TrimSpace(kv[:rv])
		if !BaseEntry(key) {
			continue
		}
		nk := normalizedKey(key)
		if seen[nk] {
			continue
		}
		value := kv[rv+1:]
		if proxyEnv[nk] {
			v, ok := stripProxyUserinfo(nk, value)
			if !ok {
				continue
			}
			value = v
		}
		seen[nk] = true
		out = append(out, key+"="+value)
	}
	return out
}

// proxyCanonicalName spells a proxy variable as url-aware tools prefer:
// lower case for http_proxy/https_proxy/all_proxy/ftp_proxy (go, curl) and
// NO_PROXY for the bypass list (a lower-case no_proxy is also honoured by
// go, but the upper-case form is the one every tool reads).
func proxyCanonicalName(upper string) string {
	if upper == "NO_PROXY" {
		return "NO_PROXY"
	}
	return strings.ToLower(upper)
}

// stripProxyUserinfo removes any user:password@ from a proxy URL value
// (scheme://user:pass@host:port becomes scheme://host:port). It reports
// false when nothing usable remains — an empty value, or a URL that is
// only credentials — so a credential-only proxy entry is dropped instead
// of inherited. A NO_PROXY list names hosts rather than URL authorities and
// is returned unchanged (after rejecting an empty value). A value that is
// not a parseable URL or host[:port] is dropped rather than passed through
// with a possible embedded credential.
func stripProxyUserinfo(key, value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if key == "NO_PROXY" {
		return value, true
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" || !strings.HasPrefix(value, u.Scheme+"://") || strings.HasPrefix(value, u.Scheme+":////") {
		// Host[:port][@credentials] shorthand: word it as an absolute http
		// proxy URL, keeping any userinfo so the removal below strips it.
		rest := value
		authority := rest
		if i := strings.IndexAny(authority, "/?#"); i >= 0 {
			authority = authority[:i]
		}
		if i := strings.IndexByte(authority, '@'); i >= 0 {
			rest = rest[i+1:]
		} else {
			rest = value
		}
		u2, err2 := url.Parse("http://" + rest)
		if err2 != nil || u2.Host == "" {
			return "", false
		}
		u = u2
	}
	if u.User != nil {
		u.User = nil
	}
	if u.Host == "" {
		return "", false
	}
	// A proxy whose path, query or fragment carried credentials loses them
	// too: only scheme, host and port are kept.
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = ""
	u.RawPath = ""
	return u.String(), true
}

// ExecutableLookup resolves an executable against a given path list the way
// the controlled PATH means it to be resolved: an absolute name is accepted
// as-is (a configured absolute CLI executable stays usable without being
// re-homed), a bare name is searched in the given path in order — and only
// there, never the working directory — and a relative name is rejected.
//
// Only a regular file that can actually be executed is accepted: on Unix
// the executable bits must be set; on Windows the file must match a PATHEXT
// suffix. A directory or a non-executable file of the same name is skipped,
// and the lookup never falls back to the current directory.
//
// Windows lookup follows the exec.LookPath rules the callers already rely
// on: a bare name without a PATHEXT suffix resolves to name.exe, name.cmd
// and so on, the suffix comparison is case-insensitive, and an
// extension-less absolute path gains its suffix from PATHEXT. PATHEXT is
// read from the process environment; when it is unset or empty the Windows
// default .COM;.EXE;.BAT;.CMD applies. On non-Windows systems no suffix is
// ever appended and names match exactly.
func ExecutableLookup(name string, path []string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("executable lookup: empty name")
	}
	if strings.ContainsAny(name, "/\\") {
		if !filepath.IsAbs(name) {
			return "", fmt.Errorf("executable lookup: refusing relative executable %q", name)
		}
		if runtime.GOOS == "windows" {
			return resolveWindowsAbsolute(name)
		}
		if err := checkExecutable(name); err != nil {
			return "", fmt.Errorf("executable lookup: %s: %v", name, err)
		}
		return name, nil
	}
	if runtime.GOOS != "windows" && strings.ContainsRune(name, ':') {
		return "", fmt.Errorf("executable lookup: refusing relative executable %q", name)
	}
	dirs := make([]string, 0, len(path))
	for _, d := range path {
		if d != "" && filepath.IsAbs(d) {
			dirs = append(dirs, d)
		}
	}
	if runtime.GOOS == "windows" {
		return searchWindowsPath(name, dirs)
	}
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if err := checkExecutable(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable lookup: %q not found in controlled PATH (%d directories)", name, len(dirs))
}

// checkExecutable reports whether p is a regular file the process can
// execute: on Unix the executable bits must be set; on Windows the file
// must exist as a regular file (the Windows lookup has already matched a
// PATHEXT suffix).
func checkExecutable(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if st.Mode()&0o111 == 0 {
		return fmt.Errorf("not executable")
	}
	return nil
}

// errNotFoundInPath is the shared not-found cause for the Windows lookup.
var errNotFoundInPath = errors.New("not found in controlled PATH")

// readDirNames returns the entry names of an absolute directory, or nil
// when the directory cannot be read. Names are returned as the operating
// system reports them, so matching them case-insensitively reproduces the
// Windows case-insensitive file name lookup even when the lookup runs on a
// case-sensitive file system.
func readDirNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// windowsSuffixes returns the PATHEXT suffix list: from the process
// environment when it is set and non-empty, otherwise the Windows default.
// Each suffix is lower-cased, has one leading dot and appears once, in
// PATHEXT order.
func windowsSuffixes() []string {
	raw := ""
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATHEXT") {
			raw = v
			break
		}
	}
	if raw == "" {
		raw = ".COM;.EXE;.BAT;.CMD"
	}
	var out []string
	seen := map[string]bool{}
	for _, e := range strings.Split(raw, ";") {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if e[0] != '.' {
			e = "." + e
		}
		if seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	return out
}

// findWindowsInDir looks for the bare name in one directory the way
// Windows cmd/exec do: when the name does not already end in a PATHEXT
// suffix, name+suffix is tried for each suffix in PATHEXT order; when it
// does, the name itself is tried first. The entry name is compared
// case-insensitively against the directory listing (with a lower-cased
// exact fallback for case-sensitive file systems on the host) and the file
// is accepted only when it is a regular file. The actual on-disk spelling
// is returned, so the caller gets a path that opens on a case-sensitive
// file system too.
func findWindowsInDir(dir, name string, suffixes []string) (string, bool) {
	entries := readDirNames(dir)
	if entries == nil {
		return "", false
	}
	byLower := make(map[string]string, len(entries))
	for _, e := range entries {
		l := strings.ToLower(e)
		if _, ok := byLower[l]; !ok {
			byLower[l] = e
		}
	}
	try := func(candidate string) (string, bool) {
		actual, ok := byLower[strings.ToLower(candidate)]
		if !ok {
			return "", false
		}
		p := filepath.Join(dir, actual)
		if checkExecutable(p) != nil {
			return "", false
		}
		return p, true
	}
	lowName := strings.ToLower(name)
	if hasSuffixIn(lowName, suffixes) {
		if p, ok := try(name); ok {
			return p, true
		}
	}
	for _, s := range suffixes {
		if p, ok := try(name + s); ok {
			return p, true
		}
	}
	return "", false
}

func hasSuffixIn(lowName string, suffixes []string) bool {
	base := lowName
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	ext := ""
	if j := strings.LastIndexByte(base, '.'); j >= 0 {
		ext = base[j:]
	}
	if ext == "" {
		return false
	}
	for _, s := range suffixes {
		if ext == s {
			return true
		}
	}
	return false
}

// searchWindowsPath searches the given absolute directories in order for a
// bare name. It never consults the working directory.
func searchWindowsPath(name string, dirs []string) (string, error) {
	suffixes := windowsSuffixes()
	for _, dir := range dirs {
		if p, ok := findWindowsInDir(dir, name, suffixes); ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("executable lookup: %q %v (%d directories)", name, errNotFoundInPath, len(dirs))
}

// resolveWindowsAbsolute resolves an absolute Windows executable name: an
// extension-less path gains a PATHEXT suffix when the path as given is not
// itself a regular file, and the name is resolved in the named directory
// only, never through the working directory.
func resolveWindowsAbsolute(name string) (string, error) {
	dir, base := filepath.Split(filepath.Clean(name))
	if base == "" || base == "." || base == ".." {
		return "", fmt.Errorf("executable lookup: %s: not a regular file", name)
	}
	if p, ok := findWindowsInDir(dir, base, windowsSuffixes()); ok {
		return p, nil
	}
	return "", fmt.Errorf("executable lookup: %s: %v", name, errNotFoundInPath)
}
