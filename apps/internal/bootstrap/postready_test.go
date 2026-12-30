package bootstrap

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPostReadyUnimplementedNeverReady(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}})
	pctx := NewPostReadyContext(c, nil)
	res := RunPostReady(context.Background(), pctx,
		ImportRequest{Repository: "/tmp/repo", Confirmed: true},
		ImportHooks{}, LaunchHooks{})
	if len(res) != 1 {
		t.Fatalf("got %d results, want only the first import stage", len(res))
	}
	r := res[0]
	if r.Stage != string(ImportInspect) || r.Phase != "import" || r.Status != StatusNotImplemented {
		t.Fatalf("first step = %+v, want import/inspect unimplemented", r)
	}
}

// A launch stage must never run unless the import phase ended ready with a
// usable project; with no registered import hooks there is nothing to launch.
func TestPostReadyLaunchGatedOnImport(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}})
	pctx := NewPostReadyContext(c, nil)
	var launched []string
	res := RunPostReady(context.Background(), pctx, ImportRequest{}, ImportHooks{}, LaunchHooks{
		LaunchLifecycle: func(ctx context.Context, req LaunchRequest) StepResult {
			launched = append(launched, string(req.Stage))
			return StepResult{Status: StatusReady}
		},
	})
	for _, r := range res {
		if r.Phase == "launch" {
			t.Fatalf("launch ran without a usable project: %+v", r)
		}
	}
	if len(launched) != 0 {
		t.Fatalf("launch hooks invoked: %v", launched)
	}
}

func TestPostReadyFullSequence(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}})
	pctx := NewPostReadyContext(c, nil)
	var order []string
	imports := ImportHooks{
		ImportInspect: func(ctx context.Context, req ImportRequest) StepResult {
			order = append(order, "inspect")
			return StepResult{Status: StatusReady, Detail: "no existing instance"}
		},
		ImportPreview: func(ctx context.Context, req ImportRequest) StepResult {
			order = append(order, "preview")
			if req.Repository == "" {
				t.Fatal("preview did not receive the repository")
			}
			return StepResult{Status: StatusReady}
		},
		ImportConfirm: func(ctx context.Context, req ImportRequest) StepResult {
			order = append(order, "confirm")
			return StepResult{Status: StatusReady}
		},
		ImportRegister: func(ctx context.Context, req ImportRequest) StepResult {
			order = append(order, "register")
			return StepResult{Status: StatusReady, Project: "first-repo"}
		},
	}
	launches := LaunchHooks{
		LaunchLifecycle: func(ctx context.Context, req LaunchRequest) StepResult {
			order = append(order, "lifecycle")
			if req.Project != "first-repo" {
				t.Fatalf("lifecycle got project %q", req.Project)
			}
			return StepResult{Status: StatusReady}
		},
		LaunchHandoff: func(ctx context.Context, req LaunchRequest) StepResult {
			order = append(order, "handoff")
			return StepResult{Status: StatusReady, ConsoleURL: "http://127.0.0.1:8420"}
		},
	}
	res := RunPostReady(context.Background(), pctx,
		ImportRequest{Repository: "/tmp/repo", Confirmed: true}, imports, launches)
	want := []string{"inspect", "preview", "confirm", "register", "lifecycle", "handoff"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("stage order = %v, want %v", order, want)
	}
	if len(res) != len(want) {
		t.Fatalf("got %d results, want %d", len(res), len(want))
	}
	last := res[len(res)-1]
	if last.ConsoleURL == "" || last.Phase != "launch" || last.Status != StatusReady {
		t.Fatalf("final step = %+v", last)
	}
}

// The sequence itself refuses to register without the customer's explicit
// confirmation, even when a register hook is registered and earlier stages
// are ready.
func TestPostReadyRegisterRequiresConfirmation(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}})
	pctx := NewPostReadyContext(c, nil)
	registered := false
	imports := ImportHooks{
		ImportInspect: func(ctx context.Context, req ImportRequest) StepResult { return StepResult{Status: StatusReady} },
		ImportPreview: func(ctx context.Context, req ImportRequest) StepResult { return StepResult{Status: StatusReady} },
		ImportConfirm: func(ctx context.Context, req ImportRequest) StepResult { return StepResult{Status: StatusReady} },
		ImportRegister: func(ctx context.Context, req ImportRequest) StepResult {
			registered = true
			return StepResult{Status: StatusReady, Project: "p"}
		},
	}
	res := RunPostReady(context.Background(), pctx, ImportRequest{Repository: "/tmp/repo"}, imports, LaunchHooks{})
	if registered {
		t.Fatal("register hook ran without customer confirmation")
	}
	last := res[len(res)-1]
	if last.Stage != string(ImportRegister) || last.Status != StatusMissing {
		t.Fatalf("last step = %+v, want unconfirmed register reported missing", last)
	}
}

// A failing stage short-circuits the sequence; later stages of the same phase
// and the whole launch phase are not invoked.
func TestPostReadyFailingStageShortCircuits(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}})
	pctx := NewPostReadyContext(c, nil)
	touched := false
	imports := ImportHooks{
		ImportInspect: func(ctx context.Context, req ImportRequest) StepResult {
			return StepResult{Status: StatusFailed, Detail: "cannot read the repository", RecoveryHint: "check read access"}
		},
		ImportPreview: func(ctx context.Context, req ImportRequest) StepResult {
			touched = true
			return StepResult{Status: StatusReady}
		},
	}
	launches := LaunchHooks{
		LaunchLifecycle: func(ctx context.Context, req LaunchRequest) StepResult {
			touched = true
			return StepResult{Status: StatusReady}
		},
	}
	res := RunPostReady(context.Background(), pctx, ImportRequest{}, imports, launches)
	if touched {
		t.Fatal("stages after a failure were invoked")
	}
	if len(res) != 1 || res[0].Status != StatusFailed || res[0].RecoveryHint == "" {
		t.Fatalf("results = %+v", res)
	}
}

// An interruption before a stage is reported as interrupted, not unimplemented.
func TestPostReadyCancelled(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}})
	pctx := NewPostReadyContext(c, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := RunPostReady(ctx, pctx, ImportRequest{}, ImportHooks{}, LaunchHooks{})
	if len(res) != 1 || res[0].Status != StatusFailed {
		t.Fatalf("results = %+v", res)
	}
}

// The shipped composition registers no hooks yet: a wired run reports every
// stage unimplemented and the entry keeps its pre-skeleton behavior. When a
// downstream implementation is added it must still use only the canonical
// stage identifiers.
func TestEntryPostReadyHooksShape(t *testing.T) {
	imports, launches := EntryPostReadyHooks()
	for stage := range imports {
		if !containsStage(string(stage), importStageNames()) {
			t.Fatalf("shipped import hook uses unknown stage %q", stage)
		}
	}
	for stage := range launches {
		if !containsStage(string(stage), launchStageNames()) {
			t.Fatalf("shipped launch hook uses unknown stage %q", stage)
		}
	}
}

func importStageNames() []string {
	out := make([]string, 0, len(OrderedImportStages))
	for _, s := range OrderedImportStages {
		out = append(out, string(s))
	}
	return out
}

func launchStageNames() []string {
	out := make([]string, 0, len(OrderedLaunchStages))
	for _, s := range OrderedLaunchStages {
		out = append(out, string(s))
	}
	return out
}

func containsStage(s string, list []string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestPostReadyContextPaths(t *testing.T) {
	root := t.TempDir()
	pctx := NewPostReadyContext(NewContext(root, Choices{Mode: ModeNew}), nil)
	if got, want := pctx.ServerConfigPath(), filepath.Join(root, "server.json"); got != want {
		t.Fatalf("server config path = %q, want %q", got, want)
	}
	if got, want := pctx.RunnerConfigPath(), filepath.Join(root, "runner.json"); got != want {
		t.Fatalf("runner config path = %q, want %q", got, want)
	}
	if got, want := pctx.IntakeConfigPath(), filepath.Join(root, "intake.json"); got != want {
		t.Fatalf("intake config path = %q, want %q", got, want)
	}
}
