package bootstrap

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func allReadyWithResolved(t *testing.T, root string) []CheckResult {
	t.Helper()
	return []CheckResult{
		{Component: CompPlatform, Status: StatusReady, Detail: HostOSArch()},
		{Component: CompRoot, Status: StatusReady, Detail: root, Resolved: filepath.Join(root, "ignored-root-path")},
		{Component: CompSpace, Status: StatusReady, Detail: "ok"},
		{Component: CompModelCLI, Status: StatusReady, Detail: "cli", Resolved: filepath.Join(root, "tools", "model", "bin")},
		{Component: CompCLIRuntime, Status: StatusReady, Detail: "node", Resolved: filepath.Join(root, "tools", "node", "bin")},
		{Component: CompGit, Status: StatusReady, Detail: "git", Resolved: filepath.Join(root, "tools", "git", "bin")},
		{Component: CompIsolation, Status: StatusReady, Detail: "isolation", Resolved: filepath.Join(root, "tools", "isolation", "bin")},
		{Component: CompHostingTool, Status: StatusReady, Detail: "gh", Resolved: filepath.Join(root, "tools", "gh", "bin")},
	}
}

func TestVerifiedToolDirsOrderedReadyOnlyAndDeduped(t *testing.T) {
	root := t.TempDir()
	results := []CheckResult{
		{Component: CompHostingTool, Status: StatusReady, Resolved: filepath.Join(root, "gh", "bin")},
		{Component: CompGit, Status: StatusReady, Resolved: filepath.Join(root, "git", "bin")},
		{Component: CompModelCLI, Status: StatusReady, Resolved: filepath.Join(root, "model", "bin")},
		{Component: CompCLIRuntime, Status: StatusReady, Resolved: filepath.Join(root, "node", "bin")},
		{Component: CompIsolation, Status: StatusReady, Resolved: filepath.Join(root, "git", "bin")}, // duplicate, deduped
		// These must never contribute a PATH directory:
		{Component: CompPlatform, Status: StatusReady, Resolved: filepath.Join(root, "platform", "bin")},
		{Component: CompRoot, Status: StatusReady, Resolved: filepath.Join(root, "root-bin")},
		{Component: CompSpace, Status: StatusReady, Resolved: filepath.Join(root, "space-bin")},
		// Unverified components contribute nothing:
		{Component: CompModelCLI + "-missing", Status: StatusReady},
	}
	// Replace model-cli with a non-ready result in a second list below.
	got, rejected := VerifiedToolDirs(results)
	if len(rejected) != 0 {
		t.Fatalf("unexpected rejected dirs: %+v", rejected)
	}
	want := []string{
		filepath.Join(root, "model", "bin"),
		filepath.Join(root, "node", "bin"),
		filepath.Join(root, "git", "bin"),
		filepath.Join(root, "gh", "bin"),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("VerifiedToolDirs = %v, want %v (model launcher before its Node runtime)", got, want)
	}

	// A missing, failed, unimplemented or non-absolute Resolved is never used.
	got, _ = VerifiedToolDirs([]CheckResult{
		{Component: CompModelCLI, Status: StatusMissing, Resolved: filepath.Join(root, "missing", "bin")},
		{Component: CompCLIRuntime, Status: StatusReady, Resolved: "relative/node/bin"},
		{Component: CompGit, Status: StatusFailed, Resolved: filepath.Join(root, "failed", "bin")},
		{Component: CompIsolation, Status: StatusNotImplemented, Resolved: filepath.Join(root, "unimpl", "bin")},
		{Component: CompHostingTool, Status: StatusNotApplicable, Resolved: filepath.Join(root, "na", "bin")},
	})
	if len(got) != 0 {
		t.Fatalf("unverified paths leaked into startup PATH: %v", got)
	}
}

func TestStartupPathListSeparatorFollowsTargetShell(t *testing.T) {
	if startupPathListSeparator("windows") != ';' {
		t.Fatalf("windows separator = %q, want ';'", string(startupPathListSeparator("windows")))
	}
	if startupPathListSeparator("linux") != ':' || startupPathListSeparator("darwin") != ':' {
		t.Fatalf("unix separator = %q, want ':'", string(startupPathListSeparator("linux")))
	}
}

func TestVerifiedToolDirsRejectsPathListSeparatorsExplicitly(t *testing.T) {
	root := t.TempDir()

	// POSIX: a directory containing ':' must not be joined, because the
	// emitted PATH value would split it into two entries, neither verified.
	posix := []CheckResult{
		{Component: CompModelCLI, Status: StatusReady, Resolved: filepath.Join(root, "cla:ude", "bin")},
		{Component: CompCLIRuntime, Status: StatusReady, Resolved: filepath.Join(root, "node", "bin")},
	}
	got, rejected := VerifiedToolDirsFor(posix, "linux")
	want := []string{filepath.Join(root, "node", "bin")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("VerifiedToolDirsFor = %v, want %v", got, want)
	}
	if len(rejected) != 1 || rejected[0].Component != CompModelCLI || rejected[0].Dir != filepath.Join(root, "cla:ude", "bin") {
		t.Fatalf("rejected = %+v, want the model-cli ':' directory", rejected)
	}
	if !strings.Contains(rejected[0].Reason, "path-list separator") {
		t.Fatalf("rejection reason does not name the separator: %q", rejected[0].Reason)
	}

	// Windows: the drive colon is part of an absolute directory and must be
	// kept; only the ';' join separator rejects.
	win := []CheckResult{
		{Component: CompModelCLI, Status: StatusReady, Resolved: "C:\\claude\\bin"},
		{Component: CompCLIRuntime, Status: StatusReady, Resolved: "D:\\node;evil\\bin"},
	}
	got, rejected = VerifiedToolDirsFor(win, "windows")
	if strings.Join(got, "|") != "C:\\claude\\bin" {
		t.Fatalf("windows dirs = %v, want only the drive-colon dir kept", got)
	}
	if len(rejected) != 1 || rejected[0].Component != CompCLIRuntime {
		t.Fatalf("windows rejected = %+v, want the cli-runtime ';' directory", rejected)
	}
}

func TestStartupCommandsWithholdAllOnRejectedSeparatorDir(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal, ModelCLI: "codex"}
	results := allReadyWithResolved(t, root)
	results[3].Resolved = filepath.Join(root, "model:broken", "bin") // model-cli

	// Every startup command is withheld: launching without the model-cli's
	// verified directory would silently fall back to an unverified ambient
	// binary, which is never a usable command.
	cmds, rejected := startupCommands(root, choices, results)
	if len(cmds) != 0 || len(rejected) != 1 || rejected[0].Component != CompModelCLI {
		t.Fatalf("cmds=%d rejected=%+v, want no commands plus the model-cli rejection", len(cmds), rejected)
	}
	var buf bytes.Buffer
	WriteStartupCommands(&buf, root, choices, results)
	text := buf.String()
	if strings.Contains(text, "Start the selected services") {
		t.Fatalf("commands emitted despite a rejected required directory:\n%s", text)
	}
	if !strings.Contains(text, "Note: model-cli's verified directory") || !strings.Contains(text, "path-list separator") || !strings.Contains(text, "Startup commands are withheld") {
		t.Fatalf("output does not name the rejected directory and the recovery:\n%s", text)
	}
	// No PATH assignment or service command is ever emitted at all.
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "PATH=") || strings.Contains(line, "exec ./bin/clickvibe-server") {
			t.Fatalf("a startup command leaked past the rejection:\n%s", line)
		}
	}
}

func TestStartupCommandsSelectedServicesAndReadinessGate(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true, Intake: true}, Hosting: HostingLocal, ModelCLI: "codex"}
	results := allReadyWithResolved(t, root)
	cmds, rejected := startupCommands(root, choices, results)
	if len(cmds) != 3 || len(rejected) != 0 {
		t.Fatalf("startup commands = %d (rejected %+v), want 3 and none rejected", len(cmds), rejected)
	}
	for i, want := range []string{"server", "runner", "intake"} {
		if cmds[i].Service != want {
			t.Fatalf("cmds[%d] = %s, want %s", i, cmds[i].Service, want)
		}
	}
	// Join mode selects only the Runner, even if the choices carry only Runner.
	join := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	cmds, _ = startupCommands(root, join, results)
	if len(cmds) != 1 || cmds[0].Service != "runner" {
		t.Fatalf("join startup commands = %+v", cmds)
	}
	// A Server-only local install gets only the Server.
	serverOnly := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	cmds, _ = startupCommands(root, serverOnly, results)
	if len(cmds) != 1 || cmds[0].Service != "server" {
		t.Fatalf("server-only startup commands = %+v", cmds)
	}

	// Incomplete or needs-action results never emit commands.
	for _, state := range []Status{StatusMissing, StatusFailed, StatusNotImplemented} {
		bad := append([]CheckResult(nil), results...)
		bad[3].Status = state // model-cli
		if cmds, _ := startupCommands(root, choices, bad); cmds != nil {
			t.Fatalf("state %s still emitted startup commands: %+v", state, cmds)
		}
	}
	var buf bytes.Buffer
	bad := append([]CheckResult(nil), results...)
	bad[4].Status = StatusMissing // cli-runtime
	Written := func() RecoveryState {
		buf.Reset()
		state := WriteReport(&buf, root, bad)
		WriteStartupCommands(&buf, root, choices, bad)
		return state
	}()
	if Written != RecoveryNeedsAction || strings.Contains(buf.String(), "Start the selected services") {
		t.Fatalf("needs-action emitted startup commands (state=%s):\n%s", Written, buf.String())
	}
}

func TestPOSIXStartupCommandQuotesPathsAndScopesPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell execution test")
	}
	base := t.TempDir()
	root := filepath.Join(base, `cv demo 'quote' $var & ; `+"`echo no`")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "bin", "clickvibe-server")
	body := "#!/bin/sh\nprintf 'PWD:%s\\n' \"$PWD\"\nprintf 'ARG:%s\\n' \"$@\"\nprintf 'PATH:%s\\n' \"$PATH\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	dirs := []string{
		filepath.Join(base, `tool 'one' $node; & bin`),
		filepath.Join(base, "tool two bin"),
	}
	cmdline := posixServiceCommand(root, dirs, "clickvibe-server", "server.json")

	// Execute the exact emitted command in a clean shell with a baseline PATH.
	run := func(ambientPath string, wantPath string) {
		t.Helper()
		env := []string{"PATH=" + ambientPath}
		if ambientPath == "" {
			env = []string{} // truly unset/empty PATH: no trailing empty entry
		}
		c := exec.Command("sh", "-c", cmdline)
		c.Env = env
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("emitted command failed: %v\ncmd: %s\n%s", err, cmdline, out)
		}
		text := string(out)
		for _, want := range []string{
			"PWD:" + root,
			"ARG:-config\nARG:server.json",
			"PATH:" + wantPath,
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("output missing %q:\n%s\ncmd: %s", want, text, cmdline)
			}
		}
	}
	run("/usr/bin:/bin", strings.Join(dirs, ":")+":/usr/bin:/bin")
	run("", strings.Join(dirs, ":"))
	if !strings.Contains(cmdline, `exec ./bin/clickvibe-server -config server.json`) {
		t.Fatalf("command does not keep the documented startup form: %s", cmdline)
	}
	// No verified directories: no PATH assignment at all.
	plain := posixServiceCommand(root, nil, "clickvibe-server", "server.json")
	if strings.Contains(plain, "PATH=") || !strings.Contains(plain, "exec ./bin/clickvibe-server -config server.json") {
		t.Fatalf("no-dirs command = %s", plain)
	}
}

func TestPowerShellStartupCommandQuotesPathsAndScopesPATH(t *testing.T) {
	root := `C:\cv demo 'quote' $var & ; ` + "`echo no`"
	dirs := []string{
		`C:\tool 'one' $node; & bin`,
		`D:\tool two\bin`,
	}
	cmd := powerShellServiceCommand(root, dirs, "clickvibe-runner.exe", "runner.json")
	for _, want := range []string{
		"$oldPath = $env:Path",
		"try {",
		"    Set-Location -LiteralPath 'C:\\cv demo ''quote'' $var & ; `echo no`' -ErrorAction Stop",
		"    $env:Path = 'C:\\tool ''one'' $node; & bin;D:\\tool two\\bin'",
		"    if ($oldPath) { $env:Path += [IO.Path]::PathSeparator + $oldPath }",
		"    & '.\\bin\\clickvibe-runner.exe' -config '.\\runner.json'",
		"} finally {",
		"    $env:Path = $oldPath",
		"}",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("PowerShell command missing %q:\n%s", want, cmd)
		}
	}
	// Set-Location failure can never leave the launch running from the
	// caller's previous working directory: the launch sits inside the same
	// try statement, after the guarded Set-Location, so a terminating error
	// skips the launch entirely.
	setLoc := strings.Index(cmd, "Set-Location")
	launch := strings.Index(cmd, "& '.\\bin\\")
	if setLoc < 0 || launch < 0 || setLoc > launch || !strings.Contains(cmd, "-ErrorAction Stop") {
		t.Fatalf("Set-Location is not guarded before the launch:\n%s", cmd)
	}
	// The emitted single-quoted strings contain no unescaped single quote.
	for _, line := range strings.Split(cmd, "\n") {
		if !strings.Contains(line, "'") {
			continue
		}
		rest := line
		if i := strings.Index(rest, "'"); i >= 0 {
			rest = rest[i:]
			if !strings.HasPrefix(rest, "'") || strings.Count(rest, "'")%2 != 0 {
				t.Fatalf("unbalanced single quotes in line: %s", line)
			}
		}
	}
	if !strings.Contains(cmd, `'.\bin\clickvibe-runner.exe'`) || !strings.Contains(cmd, `'.\runner.json'`) {
		t.Fatalf("PowerShell command lost documented layout:\n%s", cmd)
	}
	plain := powerShellServiceCommand(root, nil, "clickvibe-server.exe", "server.json")
	if strings.Contains(plain, "$env:Path = '") || strings.Contains(plain, "$env:Path +=") || !strings.Contains(plain, "Set-Location -LiteralPath") || !strings.Contains(plain, "-ErrorAction Stop") || !strings.Contains(plain, `& '.\bin\clickvibe-server.exe' -config '.\server.json'`) {
		t.Fatalf("no-dirs PowerShell command = %s", plain)
	}
}

func TestFlowPrintsStartupCommandsOnlyWhenReadyAndWritesNoExtraFiles(t *testing.T) {
	root := t.TempDir()
	hooks := Hooks{}
	results := allReadyWithResolved(t, root)
	for _, r := range results {
		r := r
		hooks[r.Component] = Hook{Check: func(context.Context, Request) CheckResult { return r }}
	}
	if err := SaveChoices(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingLocal, ModelCLI: "codex"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	f := &Flow{Term: NewTerminal(strings.NewReader("\n\n"), &out), Hooks: hooks, CWD: root}
	res, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if Summarize(res) != RecoveryReady {
		t.Fatalf("summarize = %s", Summarize(res))
	}
	text := out.String()
	for _, want := range []string{
		"Start the selected services",
		"Server:",
		"Runner:",
		"exec ./bin/clickvibe-server -config server.json",
		"exec ./bin/clickvibe-runner -config runner.json",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Intake:") {
		t.Fatalf("unselected Intake got a startup command:\n%s", text)
	}
	// Only the choice record exists: no launcher, config or tool record is written.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != StateFileName {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("ready run wrote extra files: %v", names)
	}
}

// A valid zero-project server.json is a prepared scaffold, not a startable
// Server: its start command is withheld with the first-import note while
// other selected services keep their commands.
func TestStartupCommandsWithholdServerForZeroProjectConfig(t *testing.T) {
	root := t.TempDir()
	doc := `{"listen":"127.0.0.1:8787","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","board":true,"projects":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingLocal, ModelCLI: "codex"}
	results := allReadyWithResolved(t, root)
	cmds, rejected := startupCommands(root, choices, results)
	if len(rejected) != 0 || len(cmds) != 1 || cmds[0].Service != "runner" {
		t.Fatalf("zero-project startup commands = %+v, rejected=%+v, want Runner only", cmds, rejected)
	}
	var buf bytes.Buffer
	WriteStartupCommands(&buf, root, choices, results)
	text := buf.String()
	if strings.Contains(text, "exec ./bin/clickvibe-server") || strings.Contains(text, "Server:") {
		t.Fatalf("unusable Server command emitted:\n%s", text)
	}
	if !strings.Contains(text, "Server startup command is withheld") || !strings.Contains(text, "no projects yet") || !strings.Contains(text, "import the first repository") {
		t.Fatalf("withheld Server note missing:\n%s", text)
	}

	// Server-only selection with zero projects emits no startup heading, only
	// the prerequisite note.
	serverOnly := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	buf.Reset()
	WriteStartupCommands(&buf, root, serverOnly, results)
	text = buf.String()
	if strings.Contains(text, "Start the selected services") || strings.Contains(text, "exec ./bin/clickvibe-server") {
		t.Fatalf("server-only zero-project emitted a command:\n%s", text)
	}
	if !strings.Contains(text, "Server startup command is withheld") {
		t.Fatalf("server-only withheld note missing:\n%s", text)
	}
}
