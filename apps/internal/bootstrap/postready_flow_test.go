package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newPostReadyFlow builds a Flow wired for post-ready wiring tests: the
// given compositions, a terminal over input, and a server-only new
// installation at a temporary root.
func newPostReadyFlow(t *testing.T, input string, entries PostReadyEntries, choices Choices) (*Flow, *bytes.Buffer, *Context) {
	t.Helper()
	root := t.TempDir()
	var out bytes.Buffer
	f := &Flow{
		Term:      NewTerminal(strings.NewReader(input), &out),
		Hooks:     Hooks{},
		PostReady: entries,
		CWD:       root,
	}
	return f, &out, NewContext(root, choices)
}

func serverOnlyChoices() Choices {
	return Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
}

// The verified repository of the authorization phase (#1026) is used
// directly as the import input: no second selection prompt is asked, and
// the import entry receives exactly that repository.
func TestPostReadyUsesVerifiedRepositoryWithoutReprompt(t *testing.T) {
	var gotRepo string
	entries := PostReadyEntries{
		ImportEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult {
			gotRepo = repository
			return StepResult{Status: StatusReady, Project: "first"}
		},
		LaunchEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult {
			return StepResult{Status: StatusReady, ConsoleURL: "http://127.0.0.1:8420"}
		},
	}
	f, out, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	if err := f.runPostReady(context.Background(), fctx, nil, "/repos/verified"); err != nil {
		t.Fatalf("runPostReady: %v\n%s", err, out.String())
	}
	if gotRepo != "/repos/verified" {
		t.Fatalf("import repository = %q, want the verified path without a prompt", gotRepo)
	}
	if len(f.PostReadyResults) != 2 || f.PostReadyResults[0].Phase != "import" || f.PostReadyResults[1].Phase != "launch" {
		t.Fatalf("PostReadyResults = %+v", f.PostReadyResults)
	}
	if f.PostReadyResults[1].ConsoleURL != "http://127.0.0.1:8420" {
		t.Fatalf("console URL not surfaced: %+v", f.PostReadyResults[1])
	}
	if text := out.String(); !strings.Contains(text, "console: http://127.0.0.1:8420") ||
		!strings.Contains(text, "import") || !strings.Contains(text, "launch") {
		t.Fatalf("report missing facts:\n%s", text)
	}
}

// With no verified repository the phase skips without asking a second
// selection question: an unverified repository is never previewed or
// registered, and the choices/configuration already on disk stay resumable.
func TestPostReadyNoVerifiedRepositorySkipsWithoutPrompt(t *testing.T) {
	calls := 0
	entries := PostReadyEntries{
		ImportEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult {
			calls++
			return StepResult{Status: StatusReady, Project: "p"}
		},
	}
	f, out, fctx := newPostReadyFlow(t, "should-not-be-read\n", entries, serverOnlyChoices())
	if err := f.runPostReady(context.Background(), fctx, nil, ""); err != nil {
		t.Fatalf("runPostReady: %v\n%s", err, out.String())
	}
	if calls != 0 || len(f.PostReadyResults) != 0 {
		t.Fatalf("phase ran without a verified repository: calls=%d results=%+v", calls, f.PostReadyResults)
	}
	text := out.String()
	if strings.Contains(text, "Repository to import") || strings.Contains(text, "should-not-be-read") {
		t.Fatalf("wiring asked for a second repository selection:\n%s", text)
	}
	if !strings.Contains(text, "Name and verify the first repository") {
		t.Fatalf("missing resume note:\n%s", text)
	}
}

// A failed import result maps to needs-action and never launches.
func TestPostReadyFailedImportNeedsAction(t *testing.T) {
	var gotRepo string
	launched := false
	entries := PostReadyEntries{
		ImportEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult {
			gotRepo = repository
			return StepResult{Status: StatusFailed, Detail: "not a git checkout", RecoveryHint: "give a checkout path"}
		},
		LaunchEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
			launched = true
			return StepResult{Status: StatusReady}
		},
	}
	f, out, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	if err := f.runPostReady(context.Background(), fctx, nil, "/repos/verified"); err != nil {
		t.Fatalf("runPostReady: %v\n%s", err, out.String())
	}
	if gotRepo != "/repos/verified" {
		t.Fatalf("import repository = %q", gotRepo)
	}
	if launched {
		t.Fatal("launch ran after a failed import")
	}
	if SummarizePostReady(f.PostReadyResults) != RecoveryNeedsAction {
		t.Fatalf("summary = %s, want needs-action", SummarizePostReady(f.PostReadyResults))
	}
}

// Launch never runs without a ready import: not-ready and project-less
// import results both stop the sequence, and cancellation after the import
// is ErrCancelled.
func TestPostReadyLaunchGatedOnReadyProject(t *testing.T) {
	launchCalls := 0
	launch := func(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult {
		launchCalls++
		return StepResult{Status: StatusReady}
	}
	cases := []struct {
		name string
		res  StepResult
	}{
		{"failed import", StepResult{Status: StatusFailed, Detail: "mismatch"}},
		{"ready without project", StepResult{Status: StatusReady}},
	}
	for _, tc := range cases {
		entries := PostReadyEntries{
			ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult { return tc.res },
			LaunchEntry: launch,
		}
		f, _, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
		if err := f.runPostReady(context.Background(), fctx, nil, "/repos/r"); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if launchCalls != 0 {
			t.Fatalf("%s: launch ran without a usable project", tc.name)
		}
	}
	entries := PostReadyEntries{
		ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
			return StepResult{Status: StatusReady, Project: "p"}
		},
		LaunchEntry: launch,
	}
	f, _, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.runPostReady(ctx, fctx, nil, "/repos/r"); !errors.Is(err, ErrCancelled) {
		t.Fatalf("cancellation before the phase = %v, want ErrCancelled", err)
	}
	if launchCalls != 0 {
		t.Fatalf("launch ran on a cancelled context")
	}

	// Cancellation that arrives while the import is running is reported as
	// interrupted even when the entry returns a StepResult failure.
	ctx2, cancel2 := context.WithCancel(context.Background())
	entries.ImportEntry = func(_ context.Context, _ *PostReadyContext, _ *Terminal, _ string) StepResult {
		cancel2()
		return StepResult{Status: StatusFailed, Detail: "import was interrupted"}
	}
	f2, _, fctx2 := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	if err := f2.runPostReady(ctx2, fctx2, nil, "/repos/r"); !errors.Is(err, ErrCancelled) {
		t.Fatalf("cancellation during import = %v, want ErrCancelled", err)
	}
	if launchCalls != 0 {
		t.Fatalf("launch ran after a cancelled import")
	}
}

// A closed console/EOF during an entry prompt is surfaced by the entry as a
// failed StepResult; the wiring maps it to ErrCancelled (exit 3), not a
// needs-action failure.
func TestPostReadyTerminalCancellationMapsToInterrupted(t *testing.T) {
	entries := PostReadyEntries{
		ImportEntry: func(_ context.Context, _ *PostReadyContext, term *Terminal, _ string) StepResult {
			if _, err := term.confirm("Confirm?", false); !errors.Is(err, ErrCancelled) {
				t.Fatalf("confirm err = %v, want ErrCancelled", err)
			}
			return StepResult{Status: StatusFailed, Detail: "the import was cancelled before confirmation; nothing was changed"}
		},
	}
	f, _, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	if err := f.runPostReady(context.Background(), fctx, nil, "/repos/r"); !errors.Is(err, ErrCancelled) {
		t.Fatalf("terminal cancellation = %v, want ErrCancelled", err)
	}
	if len(f.PostReadyResults) != 1 || f.PostReadyResults[0].Phase != "import" {
		t.Fatalf("completed result not recorded: %+v", f.PostReadyResults)
	}
}

// Join mode and zero composition skip the phase entirely: no prompts, no
// results, behavior exactly as before the phase existed.
func TestPostReadySkipsJoinAndZeroComposition(t *testing.T) {
	joinChoices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	entries := PostReadyEntries{
		ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
			t.Fatal("import ran in join mode")
			return StepResult{}
		},
	}
	f, out, fctx := newPostReadyFlow(t, "", entries, joinChoices)
	if err := f.runPostReady(context.Background(), fctx, nil, ""); err != nil {
		t.Fatalf("join: %v", err)
	}
	if len(f.PostReadyResults) != 0 || out.String() != "" {
		t.Fatalf("join mode produced output: %+v %q", f.PostReadyResults, out.String())
	}
	f2, out2, fctx2 := newPostReadyFlow(t, "", PostReadyEntries{}, serverOnlyChoices())
	if err := f2.runPostReady(context.Background(), fctx2, nil, ""); err != nil {
		t.Fatalf("zero composition: %v", err)
	}
	if len(f2.PostReadyResults) != 0 || out2.String() != "" {
		t.Fatalf("zero composition produced output: %+v %q", f2.PostReadyResults, out2.String())
	}
}

// A partially filled composition reports the missing entry StatusNotImplemented
// and never lets launch run on an unknown import.
func TestPostReadyPartialCompositionNotReady(t *testing.T) {
	launchCalls := 0
	entries := PostReadyEntries{
		LaunchEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult {
			launchCalls++
			return StepResult{Status: StatusReady}
		},
	}
	f, out, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	if err := f.runPostReady(context.Background(), fctx, nil, "/repos/r"); err != nil {
		t.Fatalf("runPostReady: %v", err)
	}
	if launchCalls != 0 {
		t.Fatal("launch ran although the import entry is missing")
	}
	if got := SummarizePostReady(f.PostReadyResults); got != RecoveryIncomplete {
		t.Fatalf("summary = %s, want incomplete", got)
	}
	if text := out.String(); !strings.Contains(text, "not implemented") {
		t.Fatalf("report missing unimplemented note:\n%s", text)
	}

	// Import ready, launch entry missing: launch reported unimplemented.
	entries2 := PostReadyEntries{
		ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
			return StepResult{Status: StatusReady, Project: "p"}
		},
	}
	f2, _, fctx2 := newPostReadyFlow(t, "", entries2, serverOnlyChoices())
	if err := f2.runPostReady(context.Background(), fctx2, nil, "/repos/r"); err != nil {
		t.Fatalf("runPostReady: %v", err)
	}
	if len(f2.PostReadyResults) != 2 || f2.PostReadyResults[1].Status != StatusNotImplemented {
		t.Fatalf("results = %+v", f2.PostReadyResults)
	}
}

// An entry that returns no status is normalized to unimplemented, never ready.
func TestPostReadyEmptyStatusNormalized(t *testing.T) {
	entries := PostReadyEntries{
		ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult { return StepResult{} },
	}
	f, _, fctx := newPostReadyFlow(t, "", entries, serverOnlyChoices())
	if err := f.runPostReady(context.Background(), fctx, nil, "/repos/r"); err != nil {
		t.Fatalf("runPostReady: %v", err)
	}
	if f.PostReadyResults[0].Status != StatusNotImplemented {
		t.Fatalf("status = %s, want unimplemented", f.PostReadyResults[0].Status)
	}
}

func TestSummarizePostReady(t *testing.T) {
	if got := SummarizePostReady(nil); got != RecoveryReady {
		t.Fatalf("nil results = %s, want ready", got)
	}
	if got := SummarizePostReady([]PostReadyResult{{Phase: "import", StepResult: StepResult{Status: StatusReady, Project: "p"}}}); got != RecoveryReady {
		t.Fatalf("ready import = %s", got)
	}
	if got := SummarizePostReady([]PostReadyResult{{Phase: "launch", StepResult: StepResult{Status: StatusFailed}}}); got != RecoveryNeedsAction {
		t.Fatalf("failed launch = %s", got)
	}
	if got := SummarizePostReady([]PostReadyResult{{Phase: "import", StepResult: StepResult{Status: StatusNotImplemented}}}); got != RecoveryIncomplete {
		t.Fatalf("unimplemented = %s", got)
	}
}

// The phase runs only after the authorization phase is ready: wired through
// the real componentsReady path of a server-only installation.
func TestPostReadyRunsAfterAuthorizationReady(t *testing.T) {
	root := t.TempDir()
	if err := SaveChoices(root, serverOnlyChoices()); err != nil {
		t.Fatal(err)
	}
	var events []string
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			events = append(events, "config")
			return AuthResult{Status: AuthReady, Detail: "verified config"}
		},
		VerifyAccess: func(context.Context, AuthRequest) AuthResult {
			events = append(events, "access")
			return AuthResult{Status: AuthReady, Detail: "verified access"}
		},
	}
	importRan := false
	entries := PostReadyEntries{
		ImportEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult {
			importRan = true
			for _, r := range pctx.Results {
				if r.Status != StatusReady && r.Status != StatusNotApplicable {
					t.Fatalf("import ran before all components were ready: %+v", r)
				}
			}
			return StepResult{Status: StatusReady, Project: "first"}
		},
		LaunchEntry: func(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult {
			if project != "first" {
				t.Fatalf("launch got project %q", project)
			}
			return StepResult{Status: StatusReady, ConsoleURL: "http://127.0.0.1:8420"}
		},
	}
	var out bytes.Buffer
	f := &Flow{
		Term:      NewTerminal(strings.NewReader("\n\n/repos/verified\n\n"), &out),
		Hooks:     readyComponentHooks(),
		Auth:      auth,
		PostReady: entries,
		CWD:       root,
	}
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if Summarize(results) != RecoveryReady || SummarizeAuth(f.AuthResults) != RecoveryReady {
		t.Fatalf("pre-ready not ready: components=%s auth=%s", Summarize(results), SummarizeAuth(f.AuthResults))
	}
	if !importRan {
		t.Fatalf("post-ready phase did not run\n%s", out.String())
	}
	if len(events) < 2 || events[0] != "config" || events[1] != "access" {
		t.Fatalf("authorization events = %v, want config before access before import", events)
	}
	if len(f.PostReadyResults) != 2 || f.PostReadyResults[0].Phase != "import" || f.PostReadyResults[1].Phase != "launch" ||
		f.PostReadyResults[0].Status != StatusReady || f.PostReadyResults[1].ConsoleURL == "" {
		t.Fatalf("PostReadyResults = %+v", f.PostReadyResults)
	}
	if strings.Contains(out.String(), "Start the selected services") {
		t.Fatalf("manual startup commands printed after launch ran:\n%s", out.String())
	}
}

// Authorization needs action → the post-ready phase must not run.
func TestPostReadySkippedWhenAuthorizationNeedsAction(t *testing.T) {
	root := t.TempDir()
	if err := SaveChoices(root, serverOnlyChoices()); err != nil {
		t.Fatal(err)
	}
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			return AuthResult{Status: AuthNeedsAction, Detail: "action required", RecoveryHint: "fix it"}
		},
	}
	entries := PostReadyEntries{
		ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
			t.Fatal("import ran although authorization needed action")
			return StepResult{}
		},
	}
	var out bytes.Buffer
	f := &Flow{
		Term:      NewTerminal(strings.NewReader("\n\n/repos/verified\n\n"), &out),
		Hooks:     readyComponentHooks(),
		Auth:      auth,
		PostReady: entries,
		CWD:       root,
	}
	if _, err := f.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if len(f.PostReadyResults) != 0 {
		t.Fatalf("post-ready ran: %+v", f.PostReadyResults)
	}
}

// Recovery of an existing imported setup (reused choice record, matching
// configured project, verified repository access) does not re-run paid role
// probes; a fresh first import keeps full role verification.
func TestPostReadyRecoverySkipsPaidRoleProbeFreshKeepsIt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resumed   bool
		wantCalls int
		wantNote  bool
	}{
		{"recovery", true, 0, true},
		{"fresh", false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingLocal, ModelCLI: "pi"}
			serverDoc := `{"listen":"127.0.0.1:8787","data_dir":"` + filepath.Join(root, "data") +
				`","projects":[{"name":"repo","kind":"local","path":"` + repo + `","base":"main"}]}`
			if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(serverDoc), 0o644); err != nil {
				t.Fatal(err)
			}
			writeRoleRunnerConfig(t, root, []string{"pi"}, []string{"pi"}, []string{"pi"}, nil)
			roleCalls := 0
			auth := Authorization{
				PrepareConfig: func(context.Context, AuthRequest) AuthResult {
					return AuthResult{Status: AuthReady, Detail: "config verified"}
				},
				VerifyAccess: func(context.Context, AuthRequest) AuthResult {
					return AuthResult{Status: AuthReady, Detail: "access verified"}
				},
				VerifyRoles: func(context.Context, AuthRequest) AuthResult {
					roleCalls++
					return AuthResult{Status: AuthReady, Detail: "role tools verified"}
				},
			}
			entries := PostReadyEntries{
				ImportEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
					return StepResult{Status: StatusReady, Project: "repo"}
				},
				LaunchEntry: func(context.Context, *PostReadyContext, *Terminal, string) StepResult {
					return StepResult{Status: StatusReady, ConsoleURL: "http://127.0.0.1:8787/?project=repo"}
				},
			}
			var out bytes.Buffer
			f := &Flow{
				Term:           NewTerminal(strings.NewReader("\n"), &out),
				Hooks:          readyComponentHooks(),
				Auth:           auth,
				PostReady:      entries,
				CWD:            root,
				resumedChoices: tc.resumed,
			}
			fctx := NewContext(root, choices)
			results := f.Hooks.Run(context.Background(), RunRequest{Context: fctx, Stage: StageCheck})
			if err := f.componentsReady(context.Background(), fctx, results, false); err != nil {
				t.Fatalf("componentsReady: %v\n%s", err, out.String())
			}
			if roleCalls != tc.wantCalls {
				t.Fatalf("role hook calls = %d, want %d\n%s", roleCalls, tc.wantCalls, out.String())
			}
			if len(f.AuthResults) != 3 || f.AuthResults[2].Status != AuthReady {
				t.Fatalf("AuthResults = %+v", f.AuthResults)
			}
			hasNote := strings.Contains(f.AuthResults[2].Detail, "not re-probed")
			if hasNote != tc.wantNote {
				t.Fatalf("role detail = %q, want not-re-probed note=%v", f.AuthResults[2].Detail, tc.wantNote)
			}
			if len(f.PostReadyResults) != 2 {
				t.Fatalf("PostReadyResults = %+v\n%s", f.PostReadyResults, out.String())
			}
		})
	}
}
