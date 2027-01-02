package procenv

// Dedicated Go distribution root detection shared across platforms: the
// Linux sandbox read-grant resolver (linux_tools.go) and the macOS
// platform-verify boundary both need the same verified layout check, so it
// lives here once instead of behind a build tag. Discovery uses explicit
// layout markers only — bin/go, pkg/tool, src and a VERSION naming a go1.x
// release — never a directory name or a mixed global prefix.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// GoRootForExe returns the verified distribution root of a selected bin/go.
func GoRootForExe(entry string) (string, bool) {
	realExe, err := filepath.EvalSymlinks(entry)
	if err != nil || filepath.Base(realExe) != "go" || filepath.Base(filepath.Dir(realExe)) != "bin" {
		return "", false
	}
	root := filepath.Dir(filepath.Dir(realExe))
	if !isGoRoot(root, realExe) {
		return "", false
	}
	return root, true
}

// TrustedToolRuntimeRoots finds the runtime payload of a Go or JDK bin
// directory explicitly configured by the Runner, and the first JDK home.
// The parent must pass the same trust and writable-overlap checks.
func TrustedToolRuntimeRoots(dirs []string, work string, writable []string) (roots []string, javaHome string) {
	for _, dir := range dirs {
		if filepath.Base(dir) != "bin" {
			continue
		}
		root := filepath.Dir(dir)
		validated, err := TrustedToolDirs([]string{root}, work, writable)
		if err != nil {
			continue
		}
		switch {
		case isJDKRoot(root):
			if javaHome == "" {
				javaHome = validated[0]
			}
		case isGoRoot(root, ""):
		default:
			continue
		}
		roots = append(roots, validated...)
	}
	return roots, javaHome
}

// isJDKRoot verifies the release metadata, runtime modules and launcher
// of a dedicated JDK installation.
func isJDKRoot(dir string) bool {
	if !regularExecutable(filepath.Join(dir, "bin", "java")) ||
		!regularFile(filepath.Join(dir, "lib", "modules")) ||
		!regularFile(filepath.Join(dir, "release")) {
		return false
	}
	raw, err := readSmallFile(filepath.Join(dir, "release"), 4096)
	return err == nil && strings.Contains(string(raw), `JAVA_VERSION="`)
}

// isGoRoot verifies the Go distribution layout: VERSION naming a go1.x
// release, bin/go, pkg/tool and src.
func isGoRoot(dir, realExe string) bool {
	if !regularExecutable(filepath.Join(dir, "bin", "go")) ||
		!directory(filepath.Join(dir, "pkg", "tool")) ||
		!directory(filepath.Join(dir, "src")) ||
		!regularFile(filepath.Join(dir, "VERSION")) {
		return false
	}
	if realExe != "" {
		rel, err := filepath.Rel(dir, realExe)
		if err != nil || !filepath.IsLocal(rel) || !strings.HasPrefix(filepath.ToSlash(rel), "bin/") {
			return false
		}
	}
	raw, err := readSmallFile(filepath.Join(dir, "VERSION"), 64)
	if err != nil {
		return false
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	line = strings.TrimSpace(line)
	return len(line) > 2 && strings.HasPrefix(line, "go") && line[2] >= '0' && line[2] <= '9'
}

func regularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func regularExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

func directory(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func readSmallFile(p string, max int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max+1))
}
