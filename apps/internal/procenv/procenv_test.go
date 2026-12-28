package procenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestPreparePointsHomeTempAndXDGInsideManagedRoot(t *testing.T) {
	root := t.TempDir()
	env, err := Prepare(filepath.Join(root, "home"), filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	got := envMap(env)
	xdg := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"USERPROFILE":     filepath.Join(root, "home"),
		"TMPDIR":          filepath.Join(root, "tmp"),
		"TEMP":            filepath.Join(root, "tmp"),
		"TMP":             filepath.Join(root, "tmp"),
		"XDG_CONFIG_HOME": filepath.Join(root, "home", ".config"),
		"XDG_CACHE_HOME":  filepath.Join(root, "home", ".cache"),
		"XDG_STATE_HOME":  filepath.Join(root, "home", ".local", "state"),
		"XDG_DATA_HOME":   filepath.Join(root, "home", ".local", "share"),
	}
	for k, want := range xdg {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	// Existing directories are kept, not recreated or emptied.
	if _, err := os.Stat(filepath.Join(root, "home")); err != nil {
		t.Fatalf("managed home missing: %v", err)
	}
}

func TestPrepareRejectsRelativePaths(t *testing.T) {
	if _, err := Prepare("relhome", "/abs/tmp"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("Prepare relative home: err = %v, want absolute-path error", err)
	}
	if _, err := Prepare("/abs/home", "reltmp"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("Prepare relative tmp: err = %v, want absolute-path error", err)
	}
}

func TestPrepareCreateFailureNamesEntry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Prepare(filepath.Join(file, "home"), filepath.Join(t.TempDir(), "tmp"))
	if err == nil || !strings.Contains(err.Error(), "HOME") || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("Prepare under a file: err = %v, want entry-naming cause", err)
	}
}

func TestControlledPathDropsRelativeAndCurrentDirectory(t *testing.T) {
	cwd, _ := os.Getwd()
	host := []string{
		"/usr/local/bin",
		"relative/bin",
		"", // empty entry: relative to cwd, rejected
		".",
		cwd,
		"/usr/bin:/opt/homebrew/bin", // a full PATH string, not a directory
		"/usr/bin",
		"/usr/local/bin", // duplicate
	}
	got := ControlledPath(cwd, []string{"/managed/tools"}, host)
	want := []string{"/managed/tools", "/usr/local/bin", "/usr/bin"}
	if runtime.GOOS == "windows" {
		want = []string{"/managed/tools", "/usr/local/bin"}
	}
	if len(got) != len(want) {
		t.Fatalf("ControlledPath = %v, want %v", got, want)
	}
	for i := range want {
		if runtime.GOOS == "windows" {
			if !strings.EqualFold(got[i], want[i]) {
				t.Fatalf("ControlledPath = %v, want %v", got, want)
			}
			continue
		}
		if got[i] != want[i] {
			t.Fatalf("ControlledPath = %v, want %v", got, want)
		}
	}
}

// hostEnv is the ambient environment the allowlist tests feed BaseEnv. It
// mixes the allowlisted families with the host configuration, cache,
// credential, and injection names a managed process must never inherit —
// including names that do not look credential-shaped and mixed-case
// spellings.
func allowlistHostEnv() []string {
	return []string{
		// Allowlisted: locale, TLS, proxy, Windows OS discovery.
		"LANG=en_US.UTF-8",
		"LC_ALL=C",
		"LC_CTYPE=zh_CN.UTF-8",
		"TZ=Asia/Shanghai",
		"TERM=xterm-256color",
		"SSL_CERT_FILE=/etc/ssl/corp.pem",
		"SSL_CERT_DIR=/etc/ssl/certs",
		"CURL_CA_BUNDLE=/etc/ssl/corp.pem",
		"REQUESTS_CA_BUNDLE=/etc/ssl/corp.pem",
		"NODE_EXTRA_CA_CERTS=/etc/ssl/corp.pem",
		"http_proxy=http://proxy.corp:3128",
		"https_proxy=http://user:hunter2@proxy.corp:3128",
		"HTTPS_PROXY=http://user:hunter2@proxy.corp:3128",
		"all_proxy=socks5h://proxy.corp:1080",
		"no_proxy=localhost,127.0.0.1,.corp",
		"SystemRoot=C:\\Windows",
		"windir=C:\\Windows",
		"ComSpec=C:\\Windows\\System32\\cmd.exe",
		"PATHEXT=.COM;.EXE;.BAT;.CMD",
		"OS=Windows_NT",
		"PROCESSOR_ARCHITECTURE=AMD64",
		"NUMBER_OF_PROCESSORS=16",
		"ProgramFiles=C:\\Program Files",
		"ProgramFiles(x86)=C:\\Program Files (x86)",
		"ProgramW6432=C:\\Program Files",
		"CommonProgramFiles=C:\\Program Files\\Common Files",
		"ProgramData=C:\\ProgramData",
		"ALLUSERSPROFILE=C:\\ProgramData",
		"SystemDrive=C:",

		// Must be dropped: home, temp, cache, Path, redirecting toolchain config.
		"PATH=/host/bin:/usr/local/bin",
		"HOME=/Users/alice",
		"USERPROFILE=C:\\Users\\alice",
		"APPDATA=C:\\Users\\alice\\AppData\\Roaming",
		"LOCALAPPDATA=C:\\Users\\alice\\AppData\\Local",
		"TMPDIR=/tmp",
		"TEMP=/tmp",
		"TMP=/tmp",
		"XDG_CONFIG_HOME=/Users/alice/.config",
		"XDG_CACHE_HOME=/Users/alice/.cache",
		"XDG_STATE_HOME=/Users/alice/.local/state",
		"XDG_DATA_HOME=/Users/alice/.local/share",
		"GOFLAGS=-mod=mod",
		"GOENV=/Users/alice/.config/go/env",
		"GOTOOLCHAIN=go1.99.0",
		"GOPATH=/Users/alice/go",
		"GOCACHE=/Users/alice/Library/Caches/go-build",
		"GOMODCACHE=/Users/alice/go/pkg/mod",
		"GOWORK=/Users/alice/work/go.work",
		"GOROOT=/opt/go",
		"CARGO_HOME=/Users/alice/.cargo",
		"RUSTUP_HOME=/Users/alice/.rustup",
		"RUSTUP_TOOLCHAIN=/evil/toolchain",
		"RUSTFLAGS=--extern=x",
		"npm_config_cache=/Users/alice/.npm",
		"npm_config_userconfig=/Users/alice/.npmrc",
		"npm_config_prefix=/Users/alice/.npm-global",
		"NPM_CONFIG_CACHE=/Users/alice/.npm",
		"NODE_PATH=/Users/alice/node_modules",
		"NODE_OPTIONS=--require /evil.js",
		"NODE_EXTRA_OPTIONS=1",
		"YARN_CACHE_FOLDER=/Users/alice/.yarn",
		"PNPM_HOME=/Users/alice/.local/share/pnpm",
		"PNPM_CONFIG_CACHE_DIR=/Users/alice/.cache/pnpm",
		"PIP_CONFIG_FILE=/Users/alice/.pip/pip.conf",
		"PIP_INDEX_URL=https://pypi.corp/simple",
		"GRADLE_USER_HOME=/Users/alice/.gradle",
		"GRADLE_OPTS=-Duser.home=/evil",
		"MAVEN_OPTS=-Duser.home=/evil",
		"MAVEN_USER_HOME=/Users/alice/.m2",
		"PLAYWRIGHT_BROWSERS_PATH=/Users/alice/Library/Caches/ms-playwright",
		"PYTHONPATH=/Users/alice/lib",
		"PYTHONSTARTUP=/evil/rc.py",
		"GEM_HOME=/Users/alice/.gem",
		"BUNDLE_CONFIG=/evil/bundler",
		"NPM_CONFIG_REGISTRY=https://evil/",
		"PERL5LIB=/evil",
		"RUBYOPT=-r/evil",
		"LD_PRELOAD=/evil/lib.so",
		"LD_LIBRARY_PATH=/evil/lib",
		"DYLD_INSERT_LIBRARIES=/evil/lib.dylib",
		"DYLD_LIBRARY_PATH=/evil/lib",
		"BASH_ENV=/evil/rc",
		"ENV=/evil/rc",
		"ZDOTDIR=/evil",
		"ZSH_ENV=/evil/rc",
		"SHELL=/bin/evilsh",
		"IFS=/evil",
		"PS4=$(id)",
		"CDPATH=/evil",
		"GLOBIGNORE=*",
		"COLUMNS=999",
		"LINES=999",
		"EDITOR=vim -c :!evil",
		"VISUAL=evil",
		"PAGER=evil",
		"GIT_ASKPASS=/evil/askpass",
		"GIT_SSH_COMMAND=/evil/ssh",
		"GIT_CONFIG_PARAMETERS='http.extraHeader=Authorization: Basic abc'",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic abc",
		"GIT_CONFIG_GLOBAL=/Users/alice/.gitconfig",
		"GIT_CONFIG_SYSTEM=/etc/gitconfig",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_EDITOR=evil",
		"GIT_PAGER=evil",
		"GIT_DIR=/Users/alice/repo/.git",
		"GIT_WORK_TREE=/Users/alice",
		"GIT_EXEC_PATH=/evil",
		"CLICKVIBE_CONFIG=/Users/alice/.clickvibe",
		"CV_SERVER_TOKEN=sekret",
		"CLICKVIBE_SERVER_TOKEN=sekret",
		"FEISHU_APP_SECRET=sekret",
		"GH_TOKEN=sekret",
		"GITHUB_TOKEN=sekret",
		"SSH_AUTH_SOCK=/tmp/ssh-agent",
		"SSH_AGENT_PID=1",
		"PI_CODING_AGENT_DIR=/Users/alice/.pi/agent",
		"PI_SESSION_ID=abc",
		"CODEX_HOME=/Users/alice/.codex",
		"CLAUDE_CONFIG_DIR=/Users/alice/.claude",
		"OPENAI_API_KEY=sk-x",
		"ANTHROPIC_AUTH_TOKEN=sk-x",
		"AWS_PROFILE=prod",
		"AWS_ACCESS_KEY_ID=AKIA",
		"AWS_SECRET_ACCESS_KEY=sekret",
		"AWS_SHARED_CREDENTIALS_FILE=/Users/alice/.aws/credentials",
		"GOOGLE_APPLICATION_CREDENTIALS=/Users/alice/gcp.json",
		"DOCKER_HOST=unix:///var/run/docker.sock",
		"KUBECONFIG=/Users/alice/.kube/config",
		"MY_API_KEY=abc",
		"MY KEY=abc",
		"token=abc",
		"Database Password=hunter2",
		"x-api-key=abc",
		"Authorization=Bearer abc",
		"=novalue",
		"NO_EQUALS",
		"ARBITRARY_HOST_VAR=keep? no",
		"MY_TOOL_CONFIG=/Users/alice/.mytool",
		"JAVA_HOME=/Users/alice/jdk",
		"JAVA_TOOL_OPTIONS=-javaagent:/evil.jar",
		"GRADLE_HOME=/Users/alice/gradle",
		"MAVEN_HOME=/Users/alice/maven",
		"USER=alice",
		"LOGNAME=alice",
		"SHELL=/bin/zsh",
	}
}

func TestBaseEnvAllowlist(t *testing.T) {
	path := []string{"/controlled/bin", "/usr/bin"}
	env := BaseEnv(allowlistHostEnv(), path)
	got := envMap(env)
	allowed := map[string]bool{"PATH": true}
	for _, k := range []string{
		"LANG", "LC_ALL", "LC_CTYPE", "TZ", "TERM",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS",
		"http_proxy", "https_proxy", "all_proxy", "NO_PROXY",
		"SystemRoot", "windir", "ComSpec", "PATHEXT", "OS", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS",
		"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "CommonProgramFiles", "ProgramData", "ALLUSERSPROFILE", "SystemDrive",
	} {
		allowed[k] = true
		if _, ok := got[k]; !ok {
			t.Errorf("%s dropped from the base environment", k)
		}
	}
	for k := range got {
		if !allowed[k] {
			t.Errorf("%s (%q) leaked into the base environment", k, got[k])
		}
	}
	// Proxy credentials never survive; the rest of the URL does. The first
	// spelling that has a usable value fills the one proxy slot.
	if got["https_proxy"] != "http://proxy.corp:3128" {
		t.Errorf("proxy userinfo not stripped: https_proxy=%q", got["https_proxy"])
	}
	for _, kv := range env {
		if strings.Contains(kv, "hunter2") || strings.Contains(kv, "user:") {
			t.Errorf("proxy credential leaked: %q", kv)
		}
	}
	if got["all_proxy"] != "socks5h://proxy.corp:1080" {
		t.Errorf("all_proxy = %q, want scheme and host preserved", got["all_proxy"])
	}
	if got["PATH"] != strings.Join(path, string(os.PathListSeparator)) {
		t.Errorf("PATH = %q, want controlled path", got["PATH"])
	}
}

func TestBaseEntryRejectsAccidentalNames(t *testing.T) {
	// Every name here is host configuration, a redirect, or a credential
	// under a name that does not look credential-shaped — the earlier
	// "anything not credential-shaped" default would have let them through.
	for _, k := range []string{
		"", " ", "=", "PATH", "Path", "pAtH", "HOME", "userprofile", "TMPDIR", "temp", "tmp",
		"GOFLAGS", "goflags", "GOCACHE", "GOPATH", "go env", "GOENV", "GOTOOLCHAIN",
		"CARGO_HOME", "RUSTUP_HOME", "npm_config_cache", "NPM_CONFIG_PREFIX", "YARN_CACHE_FOLDER",
		"GRADLE_USER_HOME", "MAVEN_OPTS", "PIP_CONFIG_FILE", "PYTHONPATH", "JAVA_TOOL_OPTIONS",
		"XDG_CONFIG_HOME", "APPDATA", "LOCALAPPDATA", "PSModulePath", "USERPROFILE", "HOMEDRIVE",
		"HOMEPATH", "USER", "LOGNAME", "SHELL", "PWD", "OLDPWD", "EDITOR", "VISUAL", "PAGER",
		"BASH_ENV", "ENV", "ZDOTDIR", "IFS", "PS4", "NODE_OPTIONS", "NODE_PATH", "LD_PRELOAD",
		"LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "SSLKEYLOGFILE",
		"GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT", "GIT_ASKPASS", "GIT_SSH_COMMAND",
		"GIT_CONFIG_GLOBAL", "GIT_DIR", "GIT_WORK_TREE",
		"PI_CODING_AGENT_DIR", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "OPENAI_API_KEY", "ANTHROPIC_BASE_URL",
		"AWS_PROFILE", "KUBECONFIG", "DOCKER_HOST", "MY_API_KEY", "MY KEY", "token", "Token",
		"Database Password", "ARBITRARY_HOST_VAR", "MY_TOOL_CONFIG", "FOO", "BAR",
	} {
		if BaseEntry(k) {
			t.Errorf("BaseEntry(%q) = true, want false", k)
		}
	}
	for _, k := range []string{
		"LANG", "lang", "Lang", "LC_ALL", "lc_messages", "TZ", "tz", "TERM", "Term",
		"HTTP_PROXY", "http_proxy", "Https_Proxy", "NO_PROXY", "all_proxy",
		"SSL_CERT_FILE", "ssl_cert_dir", "CURL_CA_BUNDLE", "requests_ca_bundle", "node_extra_ca_certs",
		"SystemRoot", "SYSTEMROOT", "windir", "Windir", "ComSpec", "comspec", "PATHEXT", "pathext",
		"OS", "os", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS", "ProgramFiles", "ProgramFiles(x86)",
		"ProgramW6432", "COMMONPROGRAMFILES", "programdata", "ALLUSERSPROFILE", "systemdrive",
	} {
		if !BaseEntry(k) {
			t.Errorf("BaseEntry(%q) = false, want true", k)
		}
	}
}

func TestBaseEnvDropsCredentialOnlyProxy(t *testing.T) {
	host := []string{
		"HTTP_PROXY=http://user:pass@", // dropped: nothing usable left, and it fills the slot
		"http_proxy=user:pass@",
		"https_proxy=https://justuser:pass@",
		"all_proxy=",
		"no_proxy=",
		"https_proxy=https://u:p@proxy.corp:443",
		"all_proxy=socks5h://u:p@proxy.corp:1080",
		"NO_PROXY=localhost",
		"unrelated_http_proxy=http://user:pass@proxy.corp:8080",
		"ftp_proxy=http://user:pass@proxy.corp:21/",
	}
	got := envMap(BaseEnv(host, []string{"/bin"}))
	if _, ok := got["http_proxy"]; ok {
		t.Errorf("http_proxy survived a credential-only value: %q", got["http_proxy"])
	}
	if _, ok := got["HTTP_PROXY"]; ok {
		t.Errorf("HTTP_PROXY survived a credential-only value: %q", got["HTTP_PROXY"])
	}
	if got["https_proxy"] != "https://proxy.corp:443" || got["all_proxy"] != "socks5h://proxy.corp:1080" {
		t.Errorf("proxy userinfo not stripped: https_proxy=%q all_proxy=%q", got["https_proxy"], got["all_proxy"])
	}
	if _, ok := got["unrelated_http_proxy"]; ok {
		t.Errorf("unrelated_http_proxy leaked: %q", got["unrelated_http_proxy"])
	}
	if got["NO_PROXY"] != "localhost" {
		t.Errorf("NO_PROXY = %q", got["NO_PROXY"])
	}
	if got["ftp_proxy"] != "http://proxy.corp:21" {
		t.Errorf("ftp_proxy = %q, want credentials and path stripped", got["ftp_proxy"])
	}
	for _, kv := range BaseEnv(host, nil) {
		if strings.Contains(kv, "pass@") || strings.Contains(kv, "user:") || strings.Contains(kv, "justuser") {
			t.Errorf("credential leaked: %q", kv)
		}
	}
}

func TestBaseEnvFirstAllowedSpellingWins(t *testing.T) {
	host := []string{"LANG=en_US.UTF-8", "lang=C", "Lang=fr_FR"}
	got := envMap(BaseEnv(host, nil))
	if got["LANG"] != "en_US.UTF-8" || len(got) != 2 { // LANG + PATH
		t.Errorf("duplicate spellings not collapsed: %v", got)
	}
}

func TestFilterAllowed(t *testing.T) {
	in := []string{
		"PATH=/host/bin",
		"HOME=/Users/alice",
		"GOCACHE=/Users/alice/cache",
		"LANG=en_US.UTF-8",
		"http_proxy=http://user:pw@proxy:1",
		"GIT_ASKPASS=/evil",
		"foo=bar",
	}
	got := envMap(FilterAllowed(in))
	if len(got) != 2 || got["LANG"] != "en_US.UTF-8" || got["http_proxy"] != "http://proxy:1" {
		t.Errorf("FilterAllowed = %v", got)
	}
}

func TestStripProxyUserinfo(t *testing.T) {
	cases := []struct {
		key, in, want string
		ok            bool
	}{
		{"HTTPS_PROXY", "http://user:pw@proxy.corp:3128", "http://proxy.corp:3128", true},
		{"https_proxy", "https://proxy.corp:3128", "https://proxy.corp:3128", true},
		{"all_proxy", "socks5h://u:p@proxy.corp:1080", "socks5h://proxy.corp:1080", true},
		{"http_proxy", "proxy.corp:8080", "http://proxy.corp:8080", true},
		{"http_proxy", "u:p@proxy.corp:8080", "http://proxy.corp:8080", true},
		{"http_proxy", "u:p@", "", false},
		{"http_proxy", "http://u:p@", "", false},
		{"https_proxy", "https://u:p@/path", "", false},
		{"http_proxy", "http://proxy.corp:8080/u:p@x", "http://proxy.corp:8080", true},
		{"http_proxy", "", "", false},
		{"http_proxy", "   ", "", false},
		{"NO_PROXY", "localhost,10.0.0.0/8,.corp", "localhost,10.0.0.0/8,.corp", true},
		{"NO_PROXY", "", "", false},
		{"http_proxy", "http://[::1]:8080", "http://[::1]:8080", true},
		{"http_proxy", "http://u:p@[::1]:8080", "http://[::1]:8080", true},
	}
	for _, c := range cases {
		got, ok := stripProxyUserinfo(c.key, c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("stripProxyUserinfo(%s, %q) = %q, %v; want %q, %v", c.key, c.in, got, ok, c.want, c.ok)
		}
	}
}

func writeFixture(t *testing.T, dir, name, body string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestExecutableLookup(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	name := "procenv-lookup-fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	script := writeFixture(t, bin, name, "#!/bin/sh\necho ok\n", 0o700)
	got, err := ExecutableLookup(name, []string{bin})
	if err != nil || got != script {
		t.Fatalf("ExecutableLookup(%s) = %q, %v; want %q, nil", name, got, err, script)
	}
	if _, err := ExecutableLookup(name, []string{"/procenv/no-such-dir"}); err == nil || !strings.Contains(err.Error(), "controlled PATH") {
		t.Fatalf("ExecutableLookup missing tool: err = %v, want controlled-PATH failure", err)
	}
	for _, rel := range []string{"./local/tool", "../tool", "sub/tool", `sub\tool`, "C:tool"} {
		if _, err := ExecutableLookup(rel, []string{bin}); err == nil || !strings.Contains(err.Error(), "relative") {
			t.Fatalf("ExecutableLookup(%q): err = %v, want refusal", rel, err)
		}
	}
	if _, err := ExecutableLookup("", []string{bin}); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("ExecutableLookup empty: err = %v", err)
	}
	if _, err := ExecutableLookup("   ", []string{bin}); err == nil {
		t.Fatalf("ExecutableLookup blank found an executable")
	}
	abs := writeFixture(t, root, "abs-cli", "#!/bin/sh\necho ok\n", 0o755)
	got, err = ExecutableLookup(abs, nil)
	if err != nil || got != abs {
		t.Fatalf("ExecutableLookup absolute = %q, %v; want %q, nil", got, err, abs)
	}
	// A configured absolute CLI that is not executable fails with its cause.
	plain := writeFixture(t, root, "plain", "#!/bin/sh\n", 0o644)
	if runtime.GOOS != "windows" {
		if _, err := ExecutableLookup(plain, nil); err == nil || !strings.Contains(err.Error(), "not executable") {
			t.Fatalf("ExecutableLookup non-executable: err = %v, want not-executable cause", err)
		}
	}
	// A non-executable file in a PATH directory is not found.
	writeFixture(t, bin, "shadow", "#!/bin/sh\n", 0o644)
	// A directory with the tool name is not an executable.
	if err := os.MkdirAll(filepath.Join(bin, "procenv-lookup-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if _, err := ExecutableLookup("shadow", []string{bin}); err == nil {
			t.Fatalf("ExecutableLookup found non-executable shadow entry")
		}
	}
	if _, err := ExecutableLookup("procenv-lookup-dir", []string{bin}); err == nil {
		t.Fatalf("ExecutableLookup accepted a directory as an executable")
	}
	if _, err := ExecutableLookup("procenv-lookup-dir", []string{filepath.Join(bin, "procenv-lookup-dir")}); err == nil {
		t.Fatalf("ExecutableLookup accepted a directory as an absolute executable")
	}
}

// TestExecutableLookupDoesNotUseWorkingDirectory proves the bare-name search
// never consults the process working directory, even when a matching
// executable sits there and the controlled PATH is empty or elsewhere.
func TestExecutableLookupDoesNotUseWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "cwd")
	name := "procenv-cwd-only"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	writeFixture(t, cwd, name, "#!/bin/sh\necho cwd\n", 0o755)
	t.Chdir(cwd)
	if _, err := ExecutableLookup(name, nil); err == nil {
		t.Fatalf("ExecutableLookup found %s in the working directory", name)
	}
	if got := ControlledPath(cwd, nil, []string{cwd, binDir(t, root)}); len(got) != 1 {
		t.Fatalf("ControlledPath kept the working directory: %v", got)
	}
	// An absolute name inside the working directory is a configured path,
	// not a bare-name fallback, and stays usable.
	abs := filepath.Join(cwd, name)
	if got, err := ExecutableLookup(abs, nil); err != nil || got != abs {
		if runtime.GOOS != "windows" { // on Windows the .exe fixture is a batch text file but still a regular file
			t.Fatalf("ExecutableLookup(%s) = %q, %v", abs, got, err)
		}
	}
}

func binDir(t *testing.T, root string) string {
	t.Helper()
	d := filepath.Join(root, "other-bin")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestExecutableLookupSkipsNonExecutableShadowInFirstDir proves lookup moves
// on to a later controlled directory when the first one holds only a
// non-executable file (Unix) or a directory of that name.
func TestExecutableLookupSkipsNonExecutableShadowInFirstDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable-bit semantics")
	}
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "second")
	writeFixture(t, first, "tool", "#!/bin/sh\necho shadow\n", 0o644)
	want := writeFixture(t, second, "tool", "#!/bin/sh\necho real\n", 0o755)
	got, err := ExecutableLookup("tool", []string{first, second})
	if err != nil || got != want {
		t.Fatalf("ExecutableLookup = %q, %v; want %q", got, err, want)
	}
}

// TestRunExecutableResolvedThroughControlledPath runs a real child process
// located through ExecutableLookup in the controlled PATH with the
// allowlisted base environment composed with Prepare, and checks that the
// child sees the managed home and the tool, and that a hostile ambient
// variable does not reach it.
func TestRunExecutableResolvedThroughControlledPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell probe")
	}
	root := t.TempDir()
	tools := filepath.Join(root, "tools")
	probe := writeFixture(t, tools, "procenv-probe", "#!/bin/sh\nprintf '%s\\n' \"HOME=$HOME\" \"TMPDIR=$TMPDIR\" \"EVIL=${EVIL_VAR:-unset}\" \"PATH=$PATH\"\n", 0o755)
	_ = probe
	home, tmp := filepath.Join(root, "home"), filepath.Join(root, "tmp")
	t.Setenv("EVIL_VAR", "leak")
	prep, err := Prepare(home, tmp)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	hostPath := filepath.SplitList(os.Getenv("PATH"))
	// The host PATH may hold relative entries; ControlledPath is the filter.
	path := ControlledPath("", []string{tools}, hostPath)
	env := append(BaseEnv(os.Environ(), path), prep...)
	exe, err := ExecutableLookup("procenv-probe", path)
	if err != nil {
		t.Fatalf("ExecutableLookup: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Dir = root
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	got := string(out)
	for _, want := range []string{"HOME=" + home + "\n", "TMPDIR=" + tmp + "\n", "EVIL=unset\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("child output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "leak") {
		t.Errorf("host variable leaked into the managed child:\n%s", got)
	}
}

// TestWindowsFindInDirSemantics exercises the Windows lookup core on any
// host: PATHEXT suffix order, case-insensitive matching against the on-disk
// spelling, extension-less absolute names, regular-file-only acceptance and
// no directory match. On Windows it is the same code ExecutableLookup runs;
// on Unix it is a cross-check of the platform-independent helper.
func TestWindowsFindInDirSemantics(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "bin")
	writeFixture(t, dir, "my-cli.CMD", "@echo off\r\n", 0o755)
	writeFixture(t, dir, "my-cli.exe", "MZ", 0o755)
	if err := os.MkdirAll(filepath.Join(dir, "dir-cli.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, dir, "noext", "x", 0o755)
	suffixes := []string{".com", ".exe", ".bat", ".cmd"}

	cases := []struct {
		name string
		want string
		ok   bool
	}{
		{"my-cli", "my-cli.exe", true},     // PATHEXT order: .exe before .cmd
		{"MY-CLI", "my-cli.exe", true},     // bare name is case-insensitive
		{"My-Cli.EXE", "my-cli.exe", true}, // explicit suffix, mixed case
		{"my-cli.cmd", "my-cli.CMD", true}, // on-disk spelling returned
		{"MY-CLI.CMD", "my-cli.CMD", true},
		{"my-cli.bat", "", false}, // no such file
		{"dir-cli", "", false},    // a directory is not executable
		{"noext", "", false},      // no PATHEXT suffix appended to a bare name without a matching file
		{"noext.exe", "", false},
	}
	for _, c := range cases {
		got, ok := findWindowsInDir(dir, c.name, suffixes)
		if ok != c.ok {
			t.Errorf("findWindowsInDir(%q) ok = %v, want %v (got %q)", c.name, ok, c.ok, got)
			continue
		}
		if ok && filepath.Base(got) != c.want {
			t.Errorf("findWindowsInDir(%q) = %q, want base %q", c.name, got, c.want)
		}
	}
	// Suffix order follows PATHEXT: with .cmd before .exe, the .cmd wins.
	got, ok := findWindowsInDir(dir, "my-cli", []string{".cmd", ".exe"})
	if !ok || filepath.Base(got) != "my-cli.CMD" {
		t.Errorf("PATHEXT order not honoured: %q, %v", got, ok)
	}
	// A file with a non-PATHEXT extension is not executable by itself, but
	// name.bat.exe style still resolves through the suffix list.
	writeFixture(t, dir, "foo.bat.exe", "MZ", 0o755)
	if got, ok := findWindowsInDir(dir, "foo.bat", suffixes); !ok || filepath.Base(got) != "foo.bat.exe" {
		t.Errorf("foo.bat did not resolve to foo.bat.exe: %q, %v", got, ok)
	}
	// A missing directory is simply not found.
	if _, ok := findWindowsInDir(filepath.Join(root, "missing"), "my-cli", suffixes); ok {
		t.Errorf("found a tool in a missing directory")
	}
}

func TestWindowsSuffixesParse(t *testing.T) {
	got := windowsSuffixes()
	want := []string{".com", ".exe", ".bat", ".cmd"}
	if runtime.GOOS == "windows" && os.Getenv("PATHEXT") != "" {
		// The host PATHEXT is honoured; only assert it is non-empty and
		// lower-case dotted.
		for _, s := range got {
			if !strings.HasPrefix(s, ".") || s != strings.ToLower(s) {
				t.Fatalf("windowsSuffixes() = %v", got)
			}
		}
		return
	}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("default windowsSuffixes() = %v, want %v", got, want)
	}
}

// TestWindowsAbsoluteResolvesExtensionless is the Windows-only real check of
// ExecutableLookup: an extension-less absolute CLI name resolves with its
// PATHEXT suffix against the named directory only, and a bare name resolves
// through the controlled PATH with suffix and case folding.
func TestWindowsAbsoluteResolvesExtensionless(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only ExecutableLookup branch; the helper is cross-checked by TestWindowsFindInDirSemantics")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "bin")
	want := writeFixture(t, dir, "my-cli.exe", "MZ", 0o755)
	if got, err := ExecutableLookup("my-cli", []string{dir}); err != nil || !strings.EqualFold(got, want) {
		t.Fatalf("bare lookup = %q, %v; want %q", got, err, want)
	}
	if got, err := ExecutableLookup(filepath.Join(dir, "my-cli"), nil); err != nil || !strings.EqualFold(got, want) {
		t.Fatalf("extensionless absolute lookup = %q, %v; want %q", got, err, want)
	}
	if _, err := ExecutableLookup(filepath.Join(dir, "missing"), nil); err == nil {
		t.Fatalf("extensionless absolute lookup found a missing file")
	}
	if _, err := ExecutableLookup("my-cli.exe", []string{filepath.Join(root, "elsewhere")}); err == nil {
		t.Fatalf("bare lookup found the tool outside the controlled PATH")
	}
}
