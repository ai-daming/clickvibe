package bootstrap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scripted drives Flow with scripted lines. The flow reads one line per ask;
// a script shorter than the flow's questions is an EOF, which is cancellation.
func scripted(lines ...string) (*Flow, *bytes.Buffer) {
	var out bytes.Buffer
	in := strings.Join(lines, "\n") + "\n"
	return &Flow{Term: NewTerminal(strings.NewReader(in), &out), Hooks: Hooks{}}, &out
}

func TestFlowNewInstallChoicesAndReRun(t *testing.T) {
	root := t.TempDir()
	f, out := scripted(
		"",  // accept current directory as the install root
		"",  // mode: new installation
		"y", // include Server
		"y", // include Runner
		"y", // include optional Intake
		"2", // GitHub hosting
		"3", // model CLI: pi
		"",  // prepare? default no (all checks are unimplemented in core)
	)
	f.CWD = root
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	choices, state, lerr := LoadChoices(root)
	if lerr != nil || state != RecordPresent {
		t.Fatalf("record: state=%s err=%v", state, lerr)
	}
	want := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true, Intake: true}, Hosting: HostingGitHub, ModelCLI: "pi"}
	if choices != want {
		t.Fatalf("choices = %+v, want %+v", choices, want)
	}
	if got := Summarize(results); got != RecoveryIncomplete {
		t.Fatalf("core run state = %s, want incomplete", got)
	}
	// The saved file carries only choices.
	data, _ := os.ReadFile(StatePath(root))
	if strings.Contains(string(data), "status") || strings.Contains(string(data), "ready") {
		t.Fatalf("saved record has more than choices: %s", data)
	}
	// host

	// Re-run: recognized, earlier choices shown, accepted, no re-asking.
	f2, out2 := scripted("", "", "")
	f2.CWD = root
	if _, err := f2.Run(context.Background()); err != nil {
		t.Fatalf("re-run: %v\n%s", err, out2.String())
	}
	text := out2.String()
	for _, wantText := range []string{"Recognized here: " + StateFileName, "An earlier run in " + root + " recorded:", "model CLI: pi", "Re-check with these choices? [Y/n]"} {
		if !strings.Contains(text, wantText) {
			t.Fatalf("re-run output missing %q:\n%s", wantText, text)
		}
	}
	if strings.Contains(text, "What is this machine doing?") {
		t.Fatalf("re-run re-asked the choices despite the saved record:\n%s", text)
	}
	if _, _, lerr := LoadChoices(root); lerr != nil {
		t.Fatalf("re-run changed the record: %v", lerr)
	}
}

func TestFlowJoinOnlyRunnerAndModelCLI(t *testing.T) {
	root := t.TempDir()
	f, out := scripted(
		"",
		"2", // join existing Server
		"2", // model CLI: claude
		"",  // no prepare
	)
	f.CWD = root
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	choices, _, lerr := LoadChoices(root)
	if lerr != nil {
		t.Fatalf("record: %v", lerr)
	}
	want := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "claude"}
	if choices != want {
		t.Fatalf("choices = %+v, want %+v", choices, want)
	}
	text := out.String()
	if strings.Contains(text, "Where are the project repositories hosted?") {
		t.Fatalf("join asked hosting:\n%s", text)
	}
	if strings.Contains(text, "Include the Server") {
		t.Fatalf("join asked which services:\n%s", text)
	}
	byComp := map[Component]CheckResult{}
	for _, r := range results {
		byComp[r.Component] = r
	}
	if byComp[CompHostingTool].Status != StatusNotApplicable {
		t.Fatalf("join hosting tool = %+v, want n/a", byComp[CompHostingTool])
	}
	if byComp[CompModelCLI].Status == StatusNotApplicable {
		t.Fatalf("join must require model CLI: %+v", byComp[CompModelCLI])
	}
	if byComp[CompIsolation].Status == StatusNotApplicable {
		t.Fatalf("join runs a local Runner and must require isolation: %+v", byComp[CompIsolation])
	}
	if !strings.Contains(text, "services: runner (joins the existing Server)") {
		t.Fatalf("join services summary missing:\n%s", text)
	}
	if strings.Contains(text, StateFileName) {
		t.Fatalf("join must not create a repository or any file beyond the choice record: %s", text)
	}
}

func TestFlowServerOnlyLocalSkipsModelCLIAndHosting(t *testing.T) {
	root := t.TempDir()
	f, out := scripted("", "", "y", "n", "n", "", "")
	f.CWD = root
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	choices, _, lerr := LoadChoices(root)
	if lerr != nil {
		t.Fatalf("record: %v", lerr)
	}
	want := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if choices != want {
		t.Fatalf("choices = %+v, want %+v", choices, want)
	}
	text := out.String()
	if strings.Contains(text, "Which model CLI") {
		t.Fatalf("server-only local asked for a model CLI:\n%s", text)
	}
	for _, r := range results {
		if r.Component == CompModelCLI || r.Component == CompCLIRuntime || r.Component == CompIsolation || r.Component == CompHostingTool {
			if r.Status != StatusNotApplicable {
				t.Fatalf("server-only local %s = %s, want n/a", r.Component, r.Status)
			}
		}
	}
}

func TestFlowIsolatedArtifactDirPromptsAndAcceptsOtherDir(t *testing.T) {
	artifact := t.TempDir()
	install := filepath.Join(t.TempDir(), "cv")
	if err := os.MkdirAll(install, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{EntryName(), "clickvibe-server", "clickvibe-runner"} {
		if err := os.WriteFile(filepath.Join(artifact, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !Recognize(artifact).Isolated() {
		t.Fatalf("artifact dir not recognized as isolated: %+v", Recognize(artifact))
	}
	f, out := scripted(
		install, // use a different install directory
		"2",     // join
		"1",     // codex
		"",      // no prepare
	)
	f.CWD = artifact
	if _, err := f.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	text := out.String()
	if !strings.Contains(text, "downloaded artifact directory itself") {
		t.Fatalf("isolated artifact prompt missing:\n%s", text)
	}
	if _, state, _ := LoadChoices(install); state != RecordPresent {
		t.Fatalf("choices not saved at the confirmed directory (state=%s)\n%s", state, text)
	}
	if _, statErr := os.Stat(StatePath(artifact)); !os.IsNotExist(statErr) {
		t.Fatalf("artifact dir was modified with a state file")
	}
}

func TestFlowCorruptRecordNeedsReplacementConfirmation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(StatePath(root), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No to replacement, then accept the default root and keep going is not
	// possible; the flow re-prompts for a directory until one is usable.
	f, out := scripted("", "n", "")
	f.CWD = root
	_, err := f.Run(context.Background())
	if err != ErrCancelled {
		t.Fatalf("err = %v, want ErrCancelled\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "is not usable") {
		t.Fatalf("corrupt record not named:\n%s", out.String())
	}
	if data, _ := os.ReadFile(StatePath(root)); string(data) != "{broken" {
		t.Fatalf("corrupt record was rewritten without confirmation: %q", data)
	}

	f2, out2 := scripted("", "y", "", "y", "n", "n", "", "")
	f2.CWD = root
	if _, err := f2.Run(context.Background()); err != nil {
		t.Fatalf("replace run: %v\n%s", err, out2.String())
	}
	choices, state, lerr := LoadChoices(root)
	if lerr != nil || state != RecordPresent || choices.Mode != ModeNew {
		t.Fatalf("replaced record: %+v state=%s err=%v", choices, state, lerr)
	}
}

func TestFlowQuitSavesNothingAndExitIsResumable(t *testing.T) {
	root := t.TempDir()
	f, _ := scripted("", "q")
	f.CWD = root
	_, err := f.Run(context.Background())
	if err != ErrCancelled {
		t.Fatalf("err = %v, want ErrCancelled", err)
	}
	if _, statErr := os.Stat(StatePath(root)); !os.IsNotExist(statErr) {
		t.Fatalf("quit wrote a choice record")
	}
	// Quit after the mode but before the model CLI on join also saves nothing.
	f2, _ := scripted("", "2", "q")
	f2.CWD = root
	if _, err := f2.Run(context.Background()); err != ErrCancelled {
		t.Fatalf("err = %v, want ErrCancelled", err)
	}
	if _, statErr := os.Stat(StatePath(root)); !os.IsNotExist(statErr) {
		t.Fatalf("mid-flow quit wrote a choice record")
	}
	// Closed console (EOF) is cancellation, not a crash.
	f3, out3 := scripted("")
	f3.CWD = root
	if _, err := f3.Run(context.Background()); err != ErrCancelled {
		t.Fatalf("EOF err = %v, want ErrCancelled\n%s", err, out3.String())
	}
}

func TestFlowCancelledContextStopsBeforeQuestions(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f, out := scripted("", "", "y", "n", "n", "q")
	f.CWD = root
	_, err := f.Run(ctx)
	if err != ErrCancelled {
		t.Fatalf("err = %v, want ErrCancelled\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "What is this machine doing?") {
		t.Fatalf("cancelled context still asked choices:\n%s", out.String())
	}
}

func TestFlowPrepareGateOnMissing(t *testing.T) {
	root := t.TempDir()
	if err := SaveChoices(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}); err != nil {
		t.Fatal(err)
	}
	prepared := 0
	hooks := Hooks{
		CompPlatform: Hook{Check: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusReady, Detail: HostOSArch()}
		}},
		CompRoot: Hook{
			Check: func(context.Context, Request) CheckResult {
				return CheckResult{Status: StatusMissing, Detail: "root not written", RecoveryHint: "check permissions"}
			},
			Prepare: func(context.Context, Request) CheckResult {
				prepared++
				return CheckResult{Status: StatusReady, Detail: "prepared", Resolved: filepath.Join(root, "bin")}
			},
		},
		CompSpace: Hook{Check: func(context.Context, Request) CheckResult { return CheckResult{Status: StatusReady, Detail: "ok"} }},
		CompGit:   Hook{Check: func(context.Context, Request) CheckResult { return CheckResult{Status: StatusReady, Detail: "git"} }},
	}
	// Decline prepare: missing status and hint stay visible, choices remain.
	// A blank answer must decline too: installing on an explicit yes only.
	var out bytes.Buffer
	f := &Flow{Term: NewTerminal(strings.NewReader("\n\n\n"), &out), Hooks: hooks, CWD: root}
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if prepared != 0 {
		t.Fatalf("prepare ran although the customer answered blank (decline)")
	}
	if strings.Contains(out.String(), "After prepare:") {
		t.Fatalf("prepare report shown although declined:\n%s", out.String())
	}
	if Summarize(results) != RecoveryNeedsAction {
		t.Fatalf("state = %s, want needs-action", Summarize(results))
	}

	// Accept prepare on the next run: Prepare runs once and the result turns ready.
	out.Reset()
	f2 := &Flow{Term: NewTerminal(strings.NewReader("\n\ny\n"), &out), Hooks: hooks, CWD: root}
	results, err = f2.Run(context.Background())
	if err != nil {
		t.Fatalf("Run 2: %v\n%s", err, out.String())
	}
	if prepared != 1 {
		t.Fatalf("prepare count = %d, want 1", prepared)
	}
	if Summarize(results) != RecoveryReady {
		t.Fatalf("state after prepare = %s, want ready\n%s", Summarize(results), out.String())
	}
	if !strings.Contains(out.String(), "After prepare:") {
		t.Fatalf("prepared report missing:\n%s", out.String())
	}
}

func TestFlowCheckOnlyDoesNotSave(t *testing.T) {
	root := t.TempDir()
	f, out := scripted("", "2", "1")
	f.CWD = root
	f.CheckOnly = true
	if _, err := f.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if _, statErr := os.Stat(StatePath(root)); !os.IsNotExist(statErr) {
		t.Fatalf("check-only saved choices")
	}
}

func TestRecognizeAndParseInstallDir(t *testing.T) {
	root := t.TempDir()
	if got := Recognize(root); got.Isolated() || got.Known() {
		t.Fatalf("empty dir recognized: %+v", got)
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, EntryName()), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Recognize(root); got.Isolated() || len(got.Programs) != 0 {
		t.Fatalf("bin-only layout must not be an isolated artifact dir: %+v", got)
	}
	// Programs in <root>/bin are the manual install layout: known, but
	// never mistaken for a just-extracted download directory.
	for _, name := range []string{"clickvibe-server", "clickvibe-runner", "clickvibe-intake"} {
		if err := os.WriteFile(filepath.Join(bin, exeName(name)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := Recognize(root); !got.Known() || got.Isolated() || len(got.Programs) != 3 {
		t.Fatalf("manual bin layout misclassified: %+v", got)
	}
	// A flat download directory with the programs beside the entry is an
	// isolated artifact set until the customer confirms an install root.
	artifact := t.TempDir()
	if err := os.WriteFile(filepath.Join(artifact, EntryName()), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clickvibe-server", "clickvibe-runner", "clickvibe-intake"} {
		if err := os.WriteFile(filepath.Join(artifact, exeName(name)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := Recognize(artifact); !got.Known() || !got.Isolated() || len(got.Programs) != 3 {
		t.Fatalf("artifact dir not recognized: %+v", got)
	}
	// Once a choice record exists it is an install root, not an isolated dir.
	if err := SaveChoices(root, Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}); err != nil {
		t.Fatal(err)
	}
	if got := Recognize(root); !got.Known() || got.Isolated() {
		t.Fatalf("recorded root misclassified: %+v", got)
	}

	cwd := t.TempDir()
	if got, err := ParseInstallDir("", cwd); err != nil || got != filepath.Clean(cwd) {
		t.Fatalf("blank = %q, %v", got, err)
	}
	if got, err := ParseInstallDir("sub", cwd); err != nil || got != filepath.Join(filepath.Clean(cwd), "sub") {
		t.Fatalf("relative = %q, %v", got, err)
	}
	if _, err := ParseInstallDir("no/such/parent/x", cwd); err == nil {
		t.Fatalf("missing parent accepted")
	}
	file := filepath.Join(cwd, "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseInstallDir(file, cwd); err == nil {
		t.Fatalf("file path accepted as install dir")
	}
	// Control characters (e.g. a pasted newline) are refused.
	if _, err := ParseInstallDir("a\x00b", cwd); err == nil {
		t.Fatalf("control character accepted")
	}
}

func TestWriteReportNamesActionsAndStates(t *testing.T) {
	var buf bytes.Buffer
	state := WriteReport(&buf, "/tmp/x", []CheckResult{
		{Component: CompPlatform, Status: StatusReady, Detail: "darwin/arm64"},
		{Component: CompIsolation, Status: StatusFailed, Detail: "sandbox-exec failed", RecoveryHint: "check sandbox-exec permissions"},
		{Component: CompGit, Status: StatusNotImplemented, Detail: "no probe"},
	})
	if state != RecoveryIncomplete {
		t.Fatalf("state = %s", state)
	}
	text := buf.String()
	for _, want := range []string{"platform", "darwin/arm64", "check sandbox-exec permissions", "readiness is unknown", "/tmp/x"} {
		if !strings.Contains(text, want) {
			t.Fatalf("report missing %q:\n%s", want, text)
		}
	}
}
