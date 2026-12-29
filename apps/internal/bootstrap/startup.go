// Ready-to-copy service startup commands for the selected services. The
// entry never starts a service, writes a launcher or changes the user's
// shell configuration: it prints the documented startup command with the
// verified tool directories scoped to that one service process. Only live
// verified paths from the current run are used; nothing is persisted.
package bootstrap

import (
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
)

// startupToolOrder is the order verified tool directories are placed on the
// service's process-scoped PATH. The chosen model CLI comes before its Node
// runtime so the selected launcher and the runtime that executes an
// env-node shebang resolve first; the remaining tool-bearing components
// follow in the canonical component order. Platform, root and space never
// contribute a PATH directory.
var startupToolOrder = []Component{
	CompModelCLI, CompCLIRuntime, CompGit, CompIsolation, CompHostingTool,
}

// VerifiedToolDirs returns the absolute bin directories published by the
// ready tool-bearing components of one run, in startup PATH order, with
// duplicates removed. A component that is missing, failed, unimplemented or
// not applicable contributes nothing.
func VerifiedToolDirs(results []CheckResult) []string {
	byComp := make(map[Component]CheckResult, len(results))
	for _, r := range results {
		byComp[r.Component] = r
	}
	seen := map[string]bool{}
	var dirs []string
	for _, comp := range startupToolOrder {
		r, ok := byComp[comp]
		if !ok || r.Status != StatusReady {
			continue
		}
		p := strings.TrimSpace(r.Resolved)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		p = filepath.Clean(p)
		if seen[p] {
			continue
		}
		seen[p] = true
		dirs = append(dirs, p)
	}
	return dirs
}

// serviceStartup is one selected service's ready-to-copy startup command in
// the two documented shells. Both forms scope the verified tool PATH to the
// launched service process only and keep the documented relative program and
// config layout under the install root.
type serviceStartup struct {
	Service    string
	Title      string
	Shell      string
	PowerShell string
}

// startupCommands returns one command per selected service when the run is
// verified ready; otherwise it returns nil so unverified paths are never
// presented as usable.
func startupCommands(root string, choices Choices, results []CheckResult) []serviceStartup {
	if Summarize(results) != RecoveryReady {
		return nil
	}
	dirs := VerifiedToolDirs(results)
	root = filepath.Clean(root)
	var out []serviceStartup
	add := func(service, title, program, config string) {
		out = append(out, serviceStartup{
			Service:    service,
			Title:      title,
			Shell:      posixServiceCommand(root, dirs, program, config),
			PowerShell: powerShellServiceCommand(root, dirs, program+".exe", config),
		})
	}
	if choices.Services.Server {
		add("server", "Server", "clickvibe-server", "server.json")
	}
	if choices.Services.Runner {
		add("runner", "Runner", "clickvibe-runner", "runner.json")
	}
	if choices.Services.Intake {
		add("intake", "Intake", "clickvibe-intake", "intake.json")
	}
	return out
}

// posixServiceCommand renders the documented Bash/sh startup command with a
// process-scoped PATH assignment. Every path is single-quoted so spaces,
// quotes, dollar signs, backticks and semicolons stay literal; an empty
// ambient PATH never leaves a trailing empty entry.
func posixServiceCommand(root string, dirs []string, program, config string) string {
	cmd := "cd " + shQuote(root) + " && "
	if len(dirs) > 0 {
		cmd += "PATH=" + shQuote(strings.Join(dirs, ":")) + `"${PATH:+:$PATH}" `
	}
	return cmd + "exec ./bin/" + program + " -config " + config
}

// powerShellServiceCommand renders the documented PowerShell startup command
// with the verified PATH scoped to the launched service process and restored
// afterwards. Single-quoted PowerShell strings keep spaces, quotes, dollar
// signs, backticks, ampersands and semicolons literal.
func powerShellServiceCommand(root string, dirs []string, program, config string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Set-Location -LiteralPath %s\n", psQuote(root))
	if len(dirs) > 0 {
		b.WriteString("$oldPath = $env:Path\n")
		fmt.Fprintf(&b, "$env:Path = %s\n", psQuote(strings.Join(dirs, ";")))
		b.WriteString("if ($oldPath) { $env:Path += [IO.Path]::PathSeparator + $oldPath }\n")
		fmt.Fprintf(&b, "try { & %s -config %s } finally { $env:Path = $oldPath }\n",
			psQuote(`.\bin\`+program), psQuote(`.\`+config))
	} else {
		fmt.Fprintf(&b, "& %s -config %s\n", psQuote(`.\bin\`+program), psQuote(`.\`+config))
	}
	return strings.TrimRight(b.String(), "\n")
}

// shQuote quotes one value as a POSIX shell single-quoted word.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// psQuote quotes one value as a PowerShell single-quoted string.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// WriteStartupCommands prints the ready-to-copy startup commands for the
// selected services when the run is verified ready. It writes nothing for an
// incomplete or needs-action run, and it never starts a service or changes
// the current process environment.
func WriteStartupCommands(w io.Writer, root string, choices Choices, results []CheckResult) {
	cmds := startupCommands(root, choices, results)
	if len(cmds) == 0 {
		return
	}
	fmt.Fprintln(w, "\nStart the selected services in separate terminal windows (the verified tool PATH is scoped to each service process; credentials and account login stay as in the documented startup steps):")
	for _, c := range cmds {
		fmt.Fprintf(w, "\n%s:\n", c.Title)
		if runtime.GOOS == "windows" {
			fmt.Fprintln(w, c.PowerShell)
		} else {
			fmt.Fprintln(w, c.Shell)
		}
	}
}
