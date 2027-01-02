package team

// Model-launcher family recognition (issue #1021 wave 3): ordinary trusted
// model CLIs are frequently Node shebang launchers rather than native
// binaries, so a bare-binary-only toolchain entry would leave the launch
// unresolved under an empty or incompatible runtime PATH. The recognition
// here is bounded, static and conservative: the resolved launcher file's
// first line must be a proven env/PATH Node shebang — the interpreter is
// `env` resolved to an absolute path and its final argument is exactly
// `node` — because only that form dispatches node through the launch's own
// PATH, where the managed family can supply it. Anything else is recognized
// as nothing and the launch runs exactly as before: a native binary, a
// shell wrapper, or an absolute/direct interpreter shebang (the kernel
// execs that interpreter itself, so no managed PATH can replace it and no
// family is claimed). The recognized Node family is prepared through the
// shared contract as an extra family with the built-in default release:
// model identity uses the model's own toolchain choice, never the project's
// declared versions, and the original argv stays the launch and report
// argv (a shebang launcher is path-qualified, so nothing is ever pinned).

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// pinNativeLauncher keeps CLI identity dispatch on the Runner's model PATH.
// The configured tool directories remain available to its subprocesses.
func pinNativeLauncher(argv []string, work string, modelPath []string) ([]string, error) {
	if nativeCLIFor(argv) == "" || strings.ContainsAny(argv[0], "/\\:") {
		return argv, nil
	}
	entry, err := procenv.ExecutableLookup(argv[0], procenv.ControlledPath(work, nil, modelPath))
	if err != nil {
		return nil, fmt.Errorf("model launcher: %w", err)
	}
	resolved := append([]string(nil), argv...)
	resolved[0] = entry
	return resolved, nil
}

// modelLauncherFamilies reports the managed families one trusted model CLI
// launch provably needs beyond its own argv: exactly the Node family when
// the resolved launcher file is a proven env/PATH Node shebang launcher.
// env is the launch environment composed so far; its PATH (when the key is
// present, even empty) resolves a bare program name the same way the exec
// will. An explicitly empty PATH never falls back to the ambient one.
func modelLauncherFamilies(argv []string, dir string, env []string) []toolenv.Tool {
	// A shebang is a Unix launch mechanism; Windows model launches keep
	// their existing behavior unchanged.
	if runtime.GOOS == "windows" || len(argv) == 0 {
		return nil
	}
	prog := strings.TrimSpace(argv[0])
	if prog == "" {
		return nil
	}
	path := prog
	if !filepath.IsAbs(prog) {
		if strings.ContainsRune(prog, '/') {
			path = filepath.Join(dir, prog)
		} else {
			// The same trusted executable lookup the sandbox grant flow
			// uses: only the run's own PATH is searched, and an explicitly
			// empty PATH stays empty (no ambient fallback).
			raw, have := envEntry(env, "PATH")
			if !have {
				raw = os.Getenv("PATH")
			}
			found, err := procenv.ExecutableLookup(prog, filepath.SplitList(raw))
			if err != nil {
				return nil
			}
			path = found
		}
	}
	// The same executable rule the exec applies: a regular executable file
	// only. A directory, a special file or an unreadable path is recognized
	// as nothing, and the bounded shebang read never opens anything else.
	if _, err := procenv.ExecutableLookup(path, nil); err != nil {
		return nil
	}
	return shebangNodeFamily(path)
}

// shebangNodeFamily reads only the first line of a proven regular
// executable and reports the Node family exactly when it is a proven
// env/PATH Node shebang: an absolute `env` interpreter whose final argument
// is exactly `node` (an optional `-S` split flag is accepted). A direct
// interpreter shebang (`#!/some/path/node`) runs that interpreter itself,
// so it is never claimed as a managed-family launch.
func shebangNodeFamily(path string) []toolenv.Tool {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	// Bounded static read: the shebang line only, from a regular executable.
	buf := make([]byte, 256)
	n, _ := f.Read(buf)
	line := string(buf[:n])
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	if !strings.HasPrefix(line, "#!") {
		return nil
	}
	fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, "#!")))
	if len(fields) < 2 || !filepath.IsAbs(fields[0]) || filepath.Base(fields[0]) != "env" {
		return nil
	}
	args := fields[1:]
	if len(args) == 2 && (args[0] == "-S" || args[0] == "--split-string") {
		args = args[1:]
	}
	if len(args) != 1 || args[0] != "node" {
		return nil
	}
	return []toolenv.Tool{toolenv.Node}
}

// envEntry returns one environment variable's value and whether its key is
// present at all — an explicitly empty value is present and authoritative.
func envEntry(env []string, key string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// modelToolAdditions keeps only the launch-dispatch additions of a model
// CLI's prepared toolchain: PATH (the selected interpreter and runtime),
// GOTOOLCHAIN and JAVA_HOME. The model's private auth HOME and CLI
// configuration, its own temporary environment and the tool endpoint
// variables belong to the member environment composed for the identity —
// the additive tool environment never replaces them. JAVA_HOME travels so
// a Gradle build or javac run by a member subprocess finds the declared
// JDK the assembly selected (the member env carries no JAVA_HOME of its
// own).
func modelToolAdditions(add []string) []string {
	var out []string
	for _, kv := range add {
		if k, _, ok := strings.Cut(kv, "="); ok && (k == "PATH" || k == "GOTOOLCHAIN" || k == "JAVA_HOME") {
			out = append(out, kv)
		}
	}
	return out
}
