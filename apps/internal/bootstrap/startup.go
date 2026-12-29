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

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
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

// RejectedToolDir is one verified directory that cannot be placed on the
// startup PATH: it carries the target shell's path-list separator, so
// joining it would silently split one verified path into two entries,
// neither of which is the directory that was actually verified.
type RejectedToolDir struct {
	Component Component
	Dir       string
	Reason    string
}

// absForGOOS reports whether p is absolute for the target platform. The
// check follows the target shell, not the host: a drive-letter path is
// absolute for windows even when the check runs on a Unix build host.
func absForGOOS(goos, p string) bool {
	if goos == "windows" {
		if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
			return true
		}
		return strings.HasPrefix(p, `\\`)
	}
	return filepath.IsAbs(p)
}

// startupPathListSeparator is the separator the startup renderer for goos
// joins PATH directories with. The check uses the same separator the
// emitted command will use, never both: a Windows drive colon is a normal
// part of an absolute directory and must not reject it.
func startupPathListSeparator(goos string) byte {
	if goos == "windows" {
		return ';'
	}
	return ':'
}

// VerifiedToolDirs returns the absolute bin directories published by the
// ready tool-bearing components of one run, in startup PATH order, with
// duplicates removed, plus every verified directory that was rejected. A
// component that is missing, failed, unimplemented or not applicable
// contributes nothing; a directory containing the target shell's path-list
// separator is rejected explicitly instead of being joined, because even a
// quoted separator splits the PATH value into entries that were never
// verified.
func VerifiedToolDirs(results []CheckResult) ([]string, []RejectedToolDir) {
	return VerifiedToolDirsFor(results, runtime.GOOS)
}

// VerifiedToolDirsFor is the target-shell parameterized form of
// VerifiedToolDirs so both renderer branches can be verified from any host.
func VerifiedToolDirsFor(results []CheckResult, goos string) ([]string, []RejectedToolDir) {
	sep := startupPathListSeparator(goos)
	byComp := make(map[Component]CheckResult, len(results))
	for _, r := range results {
		byComp[r.Component] = r
	}
	seen := map[string]bool{}
	var dirs []string
	var rejected []RejectedToolDir
	for _, comp := range startupToolOrder {
		r, ok := byComp[comp]
		if !ok || r.Status != StatusReady {
			continue
		}
		p := strings.TrimSpace(r.Resolved)
		if p == "" || !absForGOOS(goos, p) {
			continue
		}
		p = filepath.Clean(p)
		if strings.ContainsRune(p, rune(sep)) {
			rejected = append(rejected, RejectedToolDir{
				Component: comp,
				Dir:       p,
				Reason:    fmt.Sprintf("contains the path-list separator %q, so it would be split into two PATH entries instead of the one verified directory", string(sep)),
			})
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		dirs = append(dirs, p)
	}
	return dirs, rejected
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
// verified ready, plus the verified directories the startup PATH had to
// reject; otherwise it returns nil so unverified paths are never presented
// as usable. When any verified directory was rejected, every startup
// command is omitted: an emitted command whose PATH misses a required
// tool's verified directory would silently fall back to an ambient binary
// that was never verified, so recovery is reported instead of a usable
// command.
func startupCommands(root string, choices Choices, results []CheckResult) ([]serviceStartup, []RejectedToolDir) {
	if Summarize(results) != RecoveryReady {
		return nil, nil
	}
	dirs, rejected := VerifiedToolDirs(results)
	if len(rejected) > 0 {
		return nil, rejected
	}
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
	if choices.Services.Server && !serverConfigHasNoProjects(root) {
		add("server", "Server", "clickvibe-server", "server.json")
	}
	if choices.Services.Runner {
		add("runner", "Runner", "clickvibe-runner", "runner.json")
	}
	if choices.Services.Intake {
		add("intake", "Intake", "clickvibe-intake", "intake.json")
	}
	return out, rejected
}

// serverConfigHasNoProjects reports whether the new installation's
// server.json is a valid zero-project scaffold. The Server entry rejects
// zero-project documents at startup, so its start command is withheld until
// the first repository import (a later step) adds a project. A missing or
// unreadable file is not this condition: the configuration step reports it
// separately and the check-only path keeps its previous output.
func serverConfigHasNoProjects(root string) bool {
	cfg, err := servercfg.Load(filepath.Join(filepath.Clean(root), "server.json"))
	return err == nil && len(cfg.Projects) == 0
}

// serverStartupWithheld reports whether the selected new Server's startup
// command is deliberately withheld because server.json has no projects yet.
func serverStartupWithheld(root string, choices Choices, results []CheckResult) bool {
	return Summarize(results) == RecoveryReady &&
		choices.Mode == ModeNew && choices.Services.Server &&
		serverConfigHasNoProjects(root)
}

func writeServerWithheldNote(w io.Writer) {
	fmt.Fprintln(w, "\nNote: the Server startup command is withheld because server.json has no projects yet; import the first repository (confirming its branch, checks and settings) before starting the Server.")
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

// powerShellServiceCommand renders the documented PowerShell startup
// command with the verified PATH scoped to the launched service process and
// restored afterwards. Single-quoted PowerShell strings keep spaces, quotes,
// dollar signs, backticks, ampersands and semicolons literal. The whole
// sequence is one try statement: if Set-Location fails (a missing or
// renamed root), -ErrorAction Stop raises a terminating error that skips
// the launch, so the service can never start from the caller's previous
// working directory, and finally restores the process PATH either way.
func powerShellServiceCommand(root string, dirs []string, program, config string) string {
	var b strings.Builder
	b.WriteString("$oldPath = $env:Path\n")
	b.WriteString("try {\n")
	fmt.Fprintf(&b, "    Set-Location -LiteralPath %s -ErrorAction Stop\n", psQuote(root))
	if len(dirs) > 0 {
		fmt.Fprintf(&b, "    $env:Path = %s\n", psQuote(strings.Join(dirs, ";")))
		b.WriteString("    if ($oldPath) { $env:Path += [IO.Path]::PathSeparator + $oldPath }\n")
	}
	fmt.Fprintf(&b, "    & %s -config %s\n", psQuote(`.\bin\`+program), psQuote(`.\`+config))
	b.WriteString("} finally {\n")
	b.WriteString("    $env:Path = $oldPath\n")
	b.WriteString("}")
	return b.String()
}

// shQuote quotes one value as a POSIX shell single-quoted word.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// psQuote quotes one value as a PowerShell single-quoted string.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// StartupPathRejections returns the verified tool directories the startup
// PATH had to reject for one run's results: non-empty only when the run is
// verified ready but a ready component's verified directory carries the
// target shell's path-list separator, so no startup command can be emitted.
// The caller reports the recovery note and treats the outcome as
// needs-action instead of silently presenting a command that would fall
// back to an unverified ambient binary.
func StartupPathRejections(results []CheckResult) []RejectedToolDir {
	if Summarize(results) != RecoveryReady {
		return nil
	}
	_, rejected := VerifiedToolDirs(results)
	return rejected
}

// WriteStartupCommands prints the ready-to-copy startup commands for the
// selected services when the run is verified ready. It writes nothing for an
// incomplete or needs-action run, and it never starts a service or changes
// the current process environment.
func WriteStartupCommands(w io.Writer, root string, choices Choices, results []CheckResult) {
	cmds, rejected := startupCommands(root, choices, results)
	serverWithheld := len(rejected) == 0 && serverStartupWithheld(root, choices, results)
	if len(cmds) == 0 {
		for _, rj := range rejected {
			fmt.Fprintf(w, "\nNote: %s's verified directory %s %s. Startup commands are withheld, because launching a service without that verified directory on its PATH would silently fall back to an unverified ambient binary. Re-prepare %s from a location without a path-list separator in its path, then re-run this entry.", rj.Component, rj.Dir, rj.Reason, rj.Component)
		}
		if serverWithheld {
			writeServerWithheldNote(w)
		}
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
	if serverWithheld {
		writeServerWithheldNote(w)
	}
}
