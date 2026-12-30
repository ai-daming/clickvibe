package bootstrap

import (
	"context"
	"path/filepath"
	"testing"
)

// The post-ready context derives the service configuration paths from the
// confirmed root, matching the filenames the authorization phase prepares
// and startup.go emits.
func TestPostReadyContextPaths(t *testing.T) {
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true, Intake: true}})
	pctx := NewPostReadyContext(c, []CheckResult{{Component: CompGit, Status: StatusReady}})
	if got, want := pctx.ServerConfigPath(), filepath.Join(c.Root, "server.json"); got != want {
		t.Fatalf("ServerConfigPath = %s, want %s", got, want)
	}
	if got, want := pctx.RunnerConfigPath(), filepath.Join(c.Root, "runner.json"); got != want {
		t.Fatalf("RunnerConfigPath = %s, want %s", got, want)
	}
	if got, want := pctx.IntakeConfigPath(), filepath.Join(c.Root, "intake.json"); got != want {
		t.Fatalf("IntakeConfigPath = %s, want %s", got, want)
	}
	if len(pctx.Results) != 1 || pctx.Results[0].Component != CompGit {
		t.Fatalf("Results = %+v, want the pre-ready results carried through", pctx.Results)
	}
}

// The zero composition carries no entries: a nil entry is never ready, and
// the wiring reports it as StatusNotImplemented (covered in
// postready_flow_test.go). The shipped composition wires both downstream
// entries so the default entry uses them without a runtime switch.
func TestPostReadyZeroEntriesNotReady(t *testing.T) {
	var entries PostReadyEntries
	if entries.ImportEntry != nil || entries.LaunchEntry != nil {
		t.Fatal("zero PostReadyEntries must carry no entries")
	}
	shipped := EntryPostReady()
	if shipped.ImportEntry == nil || shipped.LaunchEntry == nil {
		t.Fatalf("EntryPostReady must ship both entries, got %+v", shipped)
	}
}

// The entries receive the run context and terminal and answer with the
// shared StepResult shape; the wiring (postready_flow.go) owns the sequencing.
func TestPostReadyEntriesReceiveInputs(t *testing.T) {
	var gotCtx *PostReadyContext
	var gotRepo, gotProject string
	importEntry := func(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult {
		gotCtx = pctx
		gotRepo = repository
		return StepResult{Status: StatusReady, Project: "first-repo"}
	}
	launchEntry := func(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult {
		gotProject = project
		if pctx != gotCtx {
			t.Fatal("launch did not receive the same post-ready context")
		}
		return StepResult{Status: StatusReady, ConsoleURL: "http://127.0.0.1:8420"}
	}
	c := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}})
	pctx := NewPostReadyContext(c, nil)
	term := NewTerminal(nil, nil)
	res := importEntry(context.Background(), pctx, term, "/tmp/repo")
	if res.Status != StatusReady || res.Project != "first-repo" || gotRepo != "/tmp/repo" || gotCtx != pctx {
		t.Fatalf("import result = %+v repo=%q", res, gotRepo)
	}
	res = launchEntry(context.Background(), pctx, term, res.Project)
	if res.ConsoleURL == "" || gotProject != "first-repo" {
		t.Fatalf("launch result = %+v project=%q", res, gotProject)
	}
}
