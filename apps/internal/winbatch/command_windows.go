//go:build windows

// Package winbatch builds exec.Cmd values that run one already-approved
// Windows batch script through the trusted system command interpreter. The
// caller must have resolved and authorized the script path; this package
// only refuses the launch when the interpreter could not pass every
// argument losslessly or when the interpreter itself cannot be located.
package winbatch

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// Lossy reports whether the cmd interpreter would consume part of the
// argument: metacharacters and newlines are refused, while backslashes and
// ordinary text (including a normal .cmd path and non-ASCII arguments) stay
// allowed.
func Lossy(arg string) bool {
	return strings.ContainsAny(arg, "%\"^&|<>\r\n")
}

// Configure rewrites cmd in place so it runs the one confirmed batch script
// abs (an absolute path ending in .cmd or .bat) through the system cmd.exe:
// /d /v:off /s /c followed by one outer quoted string that wraps the fully
// quoted absolute script path and every argument — empty strings included,
// each manually double-quoted, no CRT backslash escaping — exactly as
// cmd.exe itself parses them. The argument list, including argv[0], is
// checked with the same refusal set as before, together with the script
// path itself; the context, working
// directory and every other field of cmd are left untouched, and an
// existing SysProcAttr keeps its other settings.
func Configure(cmd *exec.Cmd, abs string) error {
	if !filepath.IsAbs(abs) {
		return fmt.Errorf("winbatch: script path %q is not absolute", abs)
	}
	switch strings.ToLower(filepath.Ext(abs)) {
	case ".cmd", ".bat":
	default:
		return fmt.Errorf("winbatch: script path %q is not a .cmd or .bat file", abs)
	}
	for _, a := range append([]string{abs}, cmd.Args...) {
		if Lossy(a) {
			return errors.New("the cmd interpreter cannot pass the arguments losslessly")
		}
	}
	root := os.Getenv("SystemRoot")
	if root == "" || !filepath.IsAbs(root) {
		return errors.New("winbatch: SystemRoot must name an absolute Windows directory")
	}
	cmdPath := filepath.Join(root, "System32", "cmd.exe")
	line := windows.ComposeCommandLine([]string{cmdPath}) + ` /d /v:off /s /c ""` +
		strings.Join(append([]string{abs}, cmd.Args[1:]...), `" "`) + `""`
	cmd.Path = cmdPath //nolint:gosec // the trusted system interpreter
	cmd.Args = []string{cmdPath}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = line
	return nil
}
