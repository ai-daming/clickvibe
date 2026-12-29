package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestChoicesValidAndApplicable(t *testing.T) {
	cases := []struct {
		name string
		c    Choices
		ok   bool
		want []Component
	}{
		{
			name: "join fixed runner with model cli",
			c:    Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"},
			ok:   true,
			want: []Component{CompPlatform, CompRoot, CompSpace, CompGit, CompCLIRuntime, CompModelCLI, CompIsolation},
		},
		{
			name: "join rejects extra service",
			c:    Choices{Mode: ModeJoin, Services: ServiceSet{Runner: true, Server: true}, ModelCLI: "codex"},
		},
		{
			name: "join rejects hosting",
			c:    Choices{Mode: ModeJoin, Services: JoinServices, Hosting: HostingGitHub, ModelCLI: "codex"},
		},
		{
			name: "join needs model cli",
			c:    Choices{Mode: ModeJoin, Services: JoinServices},
		},
		{
			name: "new server-only local needs no model cli",
			c:    Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal},
			ok:   true,
			want: []Component{CompPlatform, CompRoot, CompSpace, CompGit},
		},
		{
			name: "new server-only local rejects model cli",
			c:    Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal, ModelCLI: "codex"},
		},
		{
			name: "new server-only github needs hosting tool only",
			c:    Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingGitHub},
			ok:   true,
			want: []Component{CompPlatform, CompRoot, CompSpace, CompGit, CompHostingTool},
		},
		{
			name: "new runner needs model cli and isolation",
			c:    Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}, Hosting: HostingLocal},
		},
		{
			name: "new intake needs model cli but no isolation",
			c:    Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Intake: true}, Hosting: HostingLocal, ModelCLI: "claude"},
			ok:   true,
			want: []Component{CompPlatform, CompRoot, CompSpace, CompGit, CompCLIRuntime, CompModelCLI},
		},
		{
			name: "new requires hosting",
			c:    Choices{Mode: ModeNew, Services: ServiceSet{Server: true}},
		},
		{
			name: "new requires a service",
			c:    Choices{Mode: ModeNew, Hosting: HostingLocal},
		},
		{
			name: "unknown mode",
			c:    Choices{Mode: "other"},
		},
		{
			name: "unsafe model cli",
			c:    Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "../codex"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.Valid()
			if tc.ok && err != nil {
				t.Fatalf("Valid() = %v, want nil", err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatalf("Valid() = nil, want error")
				}
				return
			}
			var got []Component
			for _, comp := range OrderedComponents {
				if Applicable(comp, tc.c) {
					got = append(got, comp)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("applicable = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestChoicesRoundTripAndCorruption(t *testing.T) {
	root := t.TempDir()
	if _, state, err := LoadChoices(root); state != RecordAbsent || err != nil {
		t.Fatalf("absent: state=%s err=%v", state, err)
	}
	want := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true, Intake: true}, Hosting: HostingGitHub, ModelCLI: "pi"}
	if err := SaveChoices(root, want); err != nil {
		t.Fatal(err)
	}
	got, state, err := LoadChoices(root)
	if err != nil || state != RecordPresent || got != want {
		t.Fatalf("round trip: got=%+v state=%s err=%v", got, state, err)
	}
	// The record stores choices only; no step readiness is persisted.
	data, err := os.ReadFile(StatePath(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"ready", "status", "step", "detail", "prepared"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("state record contains %q:\n%s", forbidden, data)
		}
	}

	if err := os.WriteFile(StatePath(root), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, state, err := LoadChoices(root); state != RecordInvalid || err == nil {
		t.Fatalf("corrupt: state=%s err=%v", state, err)
	}
	// An inconsistent record is invalid, never silently accepted.
	if err := os.WriteFile(StatePath(root), []byte(`{"mode":"join"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, state, err := LoadChoices(root); state != RecordInvalid || err == nil {
		t.Fatalf("inconsistent: state=%s err=%v", state, err)
	}
	if err := SaveChoices(root, Choices{Mode: ModeJoin}); err == nil {
		t.Fatalf("SaveChoices accepted invalid join choices")
	}
	// Refusing an invalid save leaves the previous record untouched.
	if data, _ := os.ReadFile(StatePath(root)); string(data) != `{"mode":"join"}` {
		t.Fatalf("invalid save modified the record: %s", data)
	}
}

func TestHookRunOrderAndStageBoundary(t *testing.T) {
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingGitHub, ModelCLI: "codex"}
	ctx := NewContext(t.TempDir(), choices)
	var calls []string
	prepared := map[Component]bool{}
	hook := func(comp Component, check Status) Hook {
		return Hook{
			Check: func(_ context.Context, req Request) CheckResult {
				calls = append(calls, string(comp)+":check")
				if req.Stage != StageCheck {
					t.Errorf("%s check called with stage %s", comp, req.Stage)
				}
				if prepared[comp] {
					return CheckResult{Component: comp, Status: StatusReady, Detail: "prepared"}
				}
				return CheckResult{Component: comp, Status: check, Detail: "live", RecoveryHint: "do the thing"}
			},
			Prepare: func(_ context.Context, req Request) CheckResult {
				calls = append(calls, string(comp)+":prepare")
				if req.Stage != StagePrepare {
					t.Errorf("%s prepare called with stage %s", comp, req.Stage)
				}
				prepared[comp] = true
				return CheckResult{Component: comp, Status: StatusReady, Detail: "prepared", Resolved: filepath.Join(ctx.Root, "tools", "bin")}
			},
		}
	}
	hooks := Hooks{
		CompPlatform:  hook(CompPlatform, StatusReady),
		CompGit:       {Check: hook(CompGit, StatusMissing).Check}, // no Prepare in this build
		CompModelCLI:  hook(CompModelCLI, StatusMissing),
		CompIsolation: hook(CompIsolation, StatusFailed),
	}

	check := hooks.Run(context.Background(), RunRequest{Context: ctx, Stage: StageCheck})
	if len(check) != len(OrderedComponents) {
		t.Fatalf("check results = %d, want %d", len(check), len(OrderedComponents))
	}
	for i, r := range check {
		if r.Component != OrderedComponents[i] {
			t.Fatalf("result %d = %s, want %s", i, r.Component, OrderedComponents[i])
		}
	}
	byComp := func(rs []CheckResult) map[Component]CheckResult {
		m := map[Component]CheckResult{}
		for _, r := range rs {
			m[r.Component] = r
		}
		return m
	}
	m := byComp(check)
	if m[CompCLIRuntime].Status != StatusNotImplemented {
		t.Fatalf("no hook must be unimplemented, got %s", m[CompCLIRuntime].Status)
	}
	if m[CompHostingTool].Status != StatusNotImplemented {
		t.Fatalf("hosting tool (github, no hook registered) must be unimplemented, got %s", m[CompHostingTool].Status)
	}
	if m[CompSpace].Status != StatusNotImplemented {
		t.Fatalf("space without hook must be unimplemented, got %s", m[CompSpace].Status)
	}
	if got := Summarize(check); got != RecoveryIncomplete {
		t.Fatalf("summarize(check) = %s, want incomplete (unimplemented must not fold into ready)", got)
	}
	for _, r := range check {
		if r.Status == StatusNotImplemented && r.RecoveryHint == "" {
			t.Fatalf("unimplemented %s lacks a re-check hint", r.Component)
		}
	}
	// StageCheck must not call Prepare.
	for _, c := range calls {
		if strings.HasSuffix(c, ":prepare") {
			t.Fatalf("check stage called prepare: %v", calls)
		}
	}

	calls = nil
	prepare := hooks.Run(context.Background(), RunRequest{Context: ctx, Stage: StagePrepare})
	wantCalls := []string{
		"platform:check",
		"git:check",
		"model-cli:check", "model-cli:prepare",
		"isolation:check", "isolation:prepare",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("prepare calls = %v, want %v", calls, wantCalls)
	}
	// Hooks invoked only in canonical order.
	order := map[Component]int{}
	for i, c := range OrderedComponents {
		order[c] = i
	}
	prev := -1
	for _, r := range prepare {
		if order[r.Component] < prev {
			t.Fatalf("prepare results out of order at %s", r.Component)
		}
		prev = order[r.Component]
	}
	pm := byComp(prepare)
	if pm[CompModelCLI].Status != StatusReady || pm[CompModelCLI].Resolved == "" {
		t.Fatalf("model cli after prepare = %+v", pm[CompModelCLI])
	}
	if pm[CompGit].Status != StatusMissing || pm[CompGit].RecoveryHint == "" {
		t.Fatalf("git without Prepare must keep its missing status and hint, got %+v", pm[CompGit])
	}
	if pm[CompIsolation].Status != StatusReady {
		t.Fatalf("isolation after prepare = %+v", pm[CompIsolation])
	}
	if got := Summarize(prepare); got != RecoveryIncomplete {
		t.Fatalf("summarize(prepare) = %s, want incomplete (cli-runtime/space still have no probe)", got)
	}

	// Re-running prepare re-checks; already prepared components are not prepared again.
	calls = nil
	again := byComp(hooks.Run(context.Background(), RunRequest{Context: ctx, Stage: StagePrepare}))
	for _, c := range calls {
		if strings.HasSuffix(c, ":prepare") {
			t.Fatalf("already ready component prepared again: %v", calls)
		}
	}
	if again[CompModelCLI].Status != StatusReady || again[CompIsolation].Status != StatusReady {
		t.Fatalf("re-run lost readiness: %+v %+v", again[CompModelCLI], again[CompIsolation])
	}
}

func TestPrepareFailureKeepsHintAndAllReady(t *testing.T) {
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	ctx := NewContext(t.TempDir(), choices)
	hooks := Hooks{
		CompPlatform: {Check: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusReady, Detail: HostOSArch()}
		}},
		CompRoot:  {Check: func(context.Context, Request) CheckResult { return CheckResult{Status: StatusReady, Detail: ctx.Root} }},
		CompSpace: {Check: func(context.Context, Request) CheckResult { return CheckResult{Status: StatusReady, Detail: "ok"} }},
		CompGit:   {Check: func(context.Context, Request) CheckResult { return CheckResult{Status: StatusReady, Detail: "git"} }},
	}
	results := hooks.Run(context.Background(), RunRequest{Context: ctx, Stage: StageCheck})
	if got := Summarize(results); got != RecoveryReady {
		t.Fatalf("summarize = %s, want ready: %+v", got, results)
	}
	// A failing prepare returns the failure with its recovery hint, never ready.
	failing := Hooks{CompPlatform: hooks[CompPlatform], CompRoot: hooks[CompRoot], CompSpace: hooks[CompSpace], CompGit: {
		Check: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusMissing, Detail: "no git", RecoveryHint: "install git"}
		},
		Prepare: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusFailed, Detail: "install was interrupted", RecoveryHint: "re-run this entry to resume"}
		},
	}}
	failed := failing.Run(context.Background(), RunRequest{Context: ctx, Stage: StagePrepare})
	if got := Summarize(failed); got != RecoveryNeedsAction {
		t.Fatalf("summarize = %s, want needs-action", got)
	}
	for _, r := range failed {
		if r.Component == CompGit && (r.Status != StatusFailed || r.RecoveryHint == "") {
			t.Fatalf("failed prepare result = %+v", r)
		}
	}
}

func TestRunStopsOnCancelledContext(t *testing.T) {
	ctx := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal})
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	hooks := Hooks{CompGit: Hook{Check: func(context.Context, Request) CheckResult {
		called = true
		return CheckResult{Status: StatusReady}
	}}}
	results := hooks.Run(cancelledCtx, RunRequest{Context: ctx, Stage: StagePrepare})
	if called {
		t.Fatalf("a hook ran after cancellation")
	}
	for _, r := range results {
		if r.Component == CompGit {
			if r.Status != StatusFailed || r.RecoveryHint == "" {
				t.Fatalf("cancelled git result = %+v", r)
			}
		}
	}
	if got := Summarize(results); got != RecoveryIncomplete {
		t.Fatalf("summarize after cancel = %s, want incomplete", got)
	}
}

func TestProbeCancelledBeforePrepareKeepsCheck(t *testing.T) {
	ctx := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal})
	cancelledCtx, cancel := context.WithCancel(context.Background())
	prepareCalled := false
	hooks := Hooks{
		CompGit: {
			Check: func(context.Context, Request) CheckResult {
				cancel() // customer interrupts while the check is running
				return CheckResult{Status: StatusMissing, Detail: "no git", RecoveryHint: "install git"}
			},
			Prepare: func(context.Context, Request) CheckResult {
				prepareCalled = true
				return CheckResult{Status: StatusReady}
			},
		},
	}
	results := hooks.Run(cancelledCtx, RunRequest{Context: ctx, Stage: StagePrepare})
	if prepareCalled {
		t.Fatalf("Prepare ran after the context was cancelled")
	}
	for _, r := range results {
		if r.Component == CompGit && (r.Status != StatusMissing || r.RecoveryHint == "") {
			t.Fatalf("cancelled check result = %+v", r)
		}
	}
}

func TestSanitizeModelCLI(t *testing.T) {
	for _, ok := range []string{"codex", "claude", "pi"} {
		if got, err := SanitizeModelCLI(" " + ok + " "); err != nil || got != ok {
			t.Fatalf("SanitizeModelCLI(%q) = %q, %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", "a/b", "..", "a\\b", "a b", "a:b", string([]byte{0x01})} {
		if _, err := SanitizeModelCLI(bad); err == nil {
			t.Fatalf("SanitizeModelCLI(%q) accepted", bad)
		}
	}
	for _, name := range ModelCLIs {
		if !SupportedModelCLI(name) {
			t.Fatalf("ModelCLIs entry %q not supported", name)
		}
	}
	if SupportedModelCLI("gemini") {
		t.Fatalf("unsupported model CLI accepted")
	}
}

func TestNoProbesShippedInCore(t *testing.T) {
	// Core ships no environment probe: every applicable component must be
	// reported unimplemented, never ready.
	ctx := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Runner: true}, Hosting: HostingGitHub, ModelCLI: "codex"})
	results := Hooks{}.Run(context.Background(), RunRequest{Context: ctx, Stage: StageCheck})
	for _, r := range results {
		switch r.Status {
		case StatusNotImplemented, StatusNotApplicable:
		default:
			t.Fatalf("component %s reported %s (%q) in core without hooks", r.Component, r.Status, r.Detail)
		}
	}
	if got := Summarize(results); got != RecoveryIncomplete {
		t.Fatalf("summarize = %s, want incomplete", got)
	}
}

func TestNotImplementedDetailNamesStage(t *testing.T) {
	ctx := NewContext(t.TempDir(), Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"})
	results := Hooks{}.Run(context.Background(), RunRequest{Context: ctx, Stage: StagePrepare})
	for _, r := range results {
		if r.Status == StatusNotImplemented && !strings.Contains(r.Detail, "prepare:") {
			t.Fatalf("%s detail does not name the stage: %q", r.Component, r.Detail)
		}
	}
}

func TestSummarizePriority(t *testing.T) {
	if got := Summarize([]CheckResult{{Status: StatusReady}, {Status: StatusNotApplicable}}); got != RecoveryReady {
		t.Fatalf("ready = %s", got)
	}
	if got := Summarize([]CheckResult{{Status: StatusMissing}, {Status: StatusNotImplemented}}); got != RecoveryIncomplete {
		t.Fatalf("missing+unimplemented = %s, want incomplete (unknown is never folded into a settled state)", got)
	}
	if got := Summarize([]CheckResult{{Status: StatusFailed}, {Status: StatusMissing}}); got != RecoveryNeedsAction {
		t.Fatalf("failed = %s", got)
	}
}
