package team

// Model-launcher family recognition (issue #1021 wave 3): ordinary trusted
// model CLIs are frequently Node shebang launchers rather than native
// binaries, so a bare-binary-only toolchain entry would leave the launch
// unresolved under an empty or incompatible runtime PATH. The recognition
// here is bounded, static and conservative: the resolved launcher file's
// first line must be a shebang whose interpreter is node. Anything else —
// a native binary, a shell wrapper, an unreadable file — is recognized as
// nothing and the launch runs exactly as before. The recognized Node
// family is prepared through the shared contract as an extra family with
// the built-in default release: model identity uses the model's own
// toolchain choice, never the project's declared versions, and the
// original argv stays the launch and report argv (a shebang launcher is
// path-qualified, so nothing is ever pinned).

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// modelLauncherFamilies reports the managed families one trusted model CLI
// launch provably needs beyond its own argv: exactly the Node family when
// the resolved launcher file is a Node shebang launcher. env is the launch
// environment composed so far; its PATH (or the host PATH) resolves a bare
// program name the same way the exec will.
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
			raw := ""
			for _, kv := range env {
				if v, ok := strings.CutPrefix(kv, "PATH="); ok {
					raw = v
					break
				}
			}
			if raw == "" {
				raw = os.Getenv("PATH")
			}
			var dirs []string
			if raw != "" {
				dirs = filepath.SplitList(raw)
			}
			found, err := procenv.ExecutableLookup(prog, dirs)
			if err != nil {
				return nil
			}
			path = found
		}
	}
	// Bounded static read: the shebang line only.
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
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
	if len(fields) == 0 || filepath.Base(fields[len(fields)-1]) != "node" {
		return nil
	}
	return []toolenv.Tool{toolenv.Node}
}

// modelToolAdditions keeps only the launch-dispatch additions of a model
// CLI's prepared toolchain: PATH (the selected interpreter and runtime)
// and GOTOOLCHAIN. The model's private auth HOME and CLI configuration,
// its own temporary environment and the tool endpoint variables belong to
// the member environment composed for the identity — the additive tool
// environment never replaces them.
func modelToolAdditions(add []string) []string {
	var out []string
	for _, kv := range add {
		if k, _, ok := strings.Cut(kv, "="); ok && (k == "PATH" || k == "GOTOOLCHAIN") {
			out = append(out, kv)
		}
	}
	return out
}
