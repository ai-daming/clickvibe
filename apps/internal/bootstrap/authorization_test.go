package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readyComponentHooks() Hooks {
	hooks := Hooks{}
	for _, comp := range OrderedComponents {
		comp := comp
		hooks[comp] = Hook{Check: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusReady, Detail: string(comp)}
		}}
	}
	return hooks
}

func authStepRecorder(t *testing.T, calls *[]AuthStep, after *[]bool, status AuthStatus) Authorization {
	t.Helper()
	record := func(step AuthStep) func(context.Context, AuthRequest) AuthResult {
		return func(_ context.Context, req AuthRequest) AuthResult {
			if req.Context == nil || req.Term == nil {
				t.Errorf("%s hook missing request context or terminal", step)
			}
			*calls = append(*calls, step)
			*after = append(*after, req.AfterPrepare)
			return AuthResult{Status: status, Detail: "verified " + string(step)}
		}
	}
	return Authorization{
		PrepareConfig: record(AuthPrepareConfig),
		VerifyAccess:  record(AuthVerifyAccess),
		VerifyRoles:   record(AuthVerifyRoles),
	}
}

func TestAuthorizationRunsOnceOnExistingReadyPath(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	var calls []AuthStep
	var after []bool
	auth := authStepRecorder(t, &calls, &after, AuthReady)
	rolesCalls := 0
	auth.VerifyRoles = func(context.Context, AuthRequest) AuthResult {
		rolesCalls++
		return AuthResult{Status: AuthReady}
	}

	var out bytes.Buffer
	f := &Flow{
		Term:  NewTerminal(strings.NewReader("\n\n\n"), &out),
		Hooks: readyComponentHooks(),
		Auth:  auth,
		CWD:   root,
	}
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if got := Summarize(results); got != RecoveryReady {
		t.Fatalf("components = %s, want ready", got)
	}
	if rolesCalls != 0 {
		t.Fatalf("roles step ran for a server-only installation")
	}
	if !reflect.DeepEqual(calls, []AuthStep{AuthPrepareConfig, AuthVerifyAccess}) {
		t.Fatalf("auth calls = %v", calls)
	}
	if !reflect.DeepEqual(after, []bool{false, false}) {
		t.Fatalf("AfterPrepare = %v, want false for the existing path", after)
	}
	if len(f.AuthResults) != len(OrderedAuthSteps) {
		t.Fatalf("AuthResults = %+v", f.AuthResults)
	}
	if f.AuthResults[0].Status != AuthReady || f.AuthResults[1].Status != AuthReady || f.AuthResults[2].Status != AuthNotApplicable {
		t.Fatalf("AuthResults = %+v", f.AuthResults)
	}
	if got := SummarizeAuth(f.AuthResults); got != RecoveryReady {
		t.Fatalf("SummarizeAuth = %s, want ready", got)
	}
	text := out.String()
	for _, want := range []string{"Authorization:", "verified config", "verified access", "Service authorization is ready.", "Start the selected services"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}

func TestAuthorizationRunsOnceAfterPreparePath(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	hooks := readyComponentHooks()
	var events []string
	hooks[CompGit] = Hook{
		Check: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusMissing, Detail: "git absent", RecoveryHint: "prepare git"}
		},
		Prepare: func(context.Context, Request) CheckResult {
			events = append(events, "prepare")
			return CheckResult{Status: StatusReady, Detail: "git prepared"}
		},
	}
	var calls []AuthStep
	var after []bool
	auth := authStepRecorder(t, &calls, &after, AuthReady)
	origConfig := auth.PrepareConfig
	auth.PrepareConfig = func(ctx context.Context, req AuthRequest) AuthResult {
		events = append(events, "auth")
		return origConfig(ctx, req)
	}

	var out bytes.Buffer
	f := &Flow{
		// Input: existing flow answers, then the join Server address, the
		// documented codex role defaults confirm, and a blank first-repository
		// answer (none).
		Term:  NewTerminal(strings.NewReader("\n\ny\nhttp://127.0.0.1:8787\n\n\n"), &out),
		Hooks: hooks,
		Auth:  auth,
		CWD:   root,
	}
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if got := Summarize(results); got != RecoveryReady {
		t.Fatalf("components after prepare = %s, want ready", got)
	}
	wantCalls := []AuthStep{AuthPrepareConfig, AuthVerifyAccess, AuthVerifyRoles}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("auth calls = %v, want %v", calls, wantCalls)
	}
	if !reflect.DeepEqual(after, []bool{true, true, true}) {
		t.Fatalf("AfterPrepare = %v, want true for the prepared path", after)
	}
	if !reflect.DeepEqual(events, []string{"prepare", "auth"}) {
		t.Fatalf("events = %v, want prepare before auth", events)
	}
	if !strings.Contains(out.String(), "Start the selected services") {
		t.Fatalf("ready prepared path did not emit startup commands:\n%s", out.String())
	}
}

func TestAuthorizationSkippedInCheckOnly(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			t.Fatal("authorization ran in check-only mode")
			return AuthResult{}
		},
		VerifyAccess: func(context.Context, AuthRequest) AuthResult {
			t.Fatal("authorization ran in check-only mode")
			return AuthResult{}
		},
	}
	var out bytes.Buffer
	f := &Flow{
		Term:      NewTerminal(strings.NewReader("\n\n\n"), &out),
		Hooks:     readyComponentHooks(),
		Auth:      auth,
		CWD:       root,
		CheckOnly: true,
	}
	if _, err := f.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if f.AuthResults != nil {
		t.Fatalf("AuthResults = %+v, want nil in check-only", f.AuthResults)
	}
	text := out.String()
	if strings.Contains(text, "Authorization:") {
		t.Fatalf("check-only printed authorization:\n%s", text)
	}
	if !strings.Contains(text, "Start the selected services") {
		t.Fatalf("check-only ready path lost startup commands:\n%s", text)
	}
}

func TestAuthorizationCancellationStopsBeforeRemainingStepsAndKeepsConfig(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(root, "server.json")
	if err := os.WriteFile(existing, []byte(`{"listen":"127.0.0.1:8787"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var calls []AuthStep
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			calls = append(calls, AuthPrepareConfig)
			cancel()
			return AuthResult{Status: AuthReady, Detail: "saved config kept"}
		},
		VerifyAccess: func(context.Context, AuthRequest) AuthResult {
			t.Fatal("a later authorization step ran after cancellation")
			return AuthResult{}
		},
	}
	var out bytes.Buffer
	f := &Flow{
		Term:  NewTerminal(strings.NewReader("\n\n\n"), &out),
		Hooks: readyComponentHooks(),
		Auth:  auth,
		CWD:   root,
	}
	results, err := f.Run(ctx)
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled\n%s", err, out.String())
	}
	if got := Summarize(results); got != RecoveryReady {
		t.Fatalf("completed component results = %s, want ready", got)
	}
	if !reflect.DeepEqual(calls, []AuthStep{AuthPrepareConfig}) {
		t.Fatalf("auth calls = %v", calls)
	}
	if len(f.AuthResults) != len(OrderedAuthSteps) {
		t.Fatalf("AuthResults = %+v", f.AuthResults)
	}
	if f.AuthResults[0].Status != AuthReady || f.AuthResults[1].Status != AuthCancelled || f.AuthResults[2].Status != AuthNotApplicable {
		t.Fatalf("AuthResults = %+v", f.AuthResults)
	}
	if strings.Contains(out.String(), "Start the selected services") {
		t.Fatalf("startup commands emitted after cancellation:\n%s", out.String())
	}
	if strings.Contains(out.String(), "All required components are ready") || strings.Contains(out.String(), "Service authorization is ready.") {
		t.Fatalf("interrupted authorization advertised readiness:\n%s", out.String())
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != `{"listen":"127.0.0.1:8787"}` {
		t.Fatalf("existing valid config changed on cancel: data=%q err=%v", data, err)
	}
	if _, state, err := LoadChoices(root); err != nil || state != RecordPresent {
		t.Fatalf("choices lost on cancel: state=%s err=%v", state, err)
	}
}

func TestAuthorizationStepReportedCancelledIsReturnedAsCancelled(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			return AuthResult{Status: AuthCancelled, Detail: "login interrupted"}
		},
		VerifyAccess: func(context.Context, AuthRequest) AuthResult {
			t.Fatal("a later step ran after the hook reported cancellation")
			return AuthResult{}
		},
	}
	var out bytes.Buffer
	f := &Flow{Term: NewTerminal(strings.NewReader("\n\n\n"), &out), Hooks: readyComponentHooks(), Auth: auth, CWD: root}
	if _, err := f.Run(context.Background()); !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled\n%s", err, out.String())
	}
	if len(f.AuthResults) != len(OrderedAuthSteps) || f.AuthResults[1].Status != AuthCancelled {
		t.Fatalf("AuthResults = %+v", f.AuthResults)
	}
}

func TestAuthorizationNotRunBeforeComponentsReady(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_SERVER_TOKEN", "init-flow-secret-sentinel")
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			t.Fatal("authorization ran while component checks were incomplete")
			return AuthResult{}
		},
		VerifyAccess: func(context.Context, AuthRequest) AuthResult {
			t.Fatal("authorization ran while component checks were incomplete")
			return AuthResult{}
		},
	}
	hooks := readyComponentHooks()
	hooks[CompGit] = Hook{Check: func(context.Context, Request) CheckResult {
		return CheckResult{Status: StatusMissing, Detail: "git absent", RecoveryHint: "install git"}
	}}
	// Decline prepare: components stay incomplete.
	var out bytes.Buffer
	f := &Flow{Term: NewTerminal(strings.NewReader("\n\nn\n"), &out), Hooks: hooks, Auth: auth, CWD: root}
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if Summarize(results) != RecoveryNeedsAction || f.AuthResults != nil {
		t.Fatalf("state=%s AuthResults=%+v", Summarize(results), f.AuthResults)
	}
	if strings.Contains(out.String(), "Authorization:") || strings.Contains(out.String(), "init-flow-secret-sentinel") {
		t.Fatalf("incomplete run printed authorization or secret:\n%s", out.String())
	}

	// A prepare that does not reach ready also never enters authorization.
	hooks[CompGit] = Hook{
		Check: hooks[CompGit].Check,
		Prepare: func(context.Context, Request) CheckResult {
			return CheckResult{Status: StatusFailed, Detail: "prepare interrupted", RecoveryHint: "re-run"}
		},
	}
	out.Reset()
	f2 := &Flow{Term: NewTerminal(strings.NewReader("\n\ny\n"), &out), Hooks: hooks, Auth: auth, CWD: root}
	results, err = f2.Run(context.Background())
	if err != nil {
		t.Fatalf("Run prepare: %v\n%s", err, out.String())
	}
	if Summarize(results) != RecoveryNeedsAction || f2.AuthResults != nil {
		t.Fatalf("after failed prepare state=%s AuthResults=%+v", Summarize(results), f2.AuthResults)
	}
	if strings.Contains(out.String(), "Authorization:") || strings.Contains(out.String(), "init-flow-secret-sentinel") {
		t.Fatalf("incomplete prepared run printed authorization or secret:\n%s", out.String())
	}
}

func TestAuthorizationRunsLaterStagesAfterEarlierNeedsAction(t *testing.T) {
	ctx := NewContext(t.TempDir(), Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal})
	var calls []AuthStep
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			calls = append(calls, AuthPrepareConfig)
			return AuthResult{Status: AuthNeedsAction, Detail: "config login required", RecoveryHint: "log in and re-run"}
		},
		VerifyAccess: func(context.Context, AuthRequest) AuthResult {
			calls = append(calls, AuthVerifyAccess)
			return AuthResult{Status: AuthReady, Detail: "read/pull verified; write unverified"}
		},
	}
	results := auth.Run(context.Background(), AuthRequest{Context: ctx})
	if !reflect.DeepEqual(calls, []AuthStep{AuthPrepareConfig, AuthVerifyAccess}) {
		t.Fatalf("calls = %v, want both stages", calls)
	}
	if results[0].Status != AuthNeedsAction || results[1].Status != AuthReady || results[2].Status != AuthNotApplicable {
		t.Fatalf("results = %+v", results)
	}
	if got := SummarizeAuth(results); got != RecoveryNeedsAction {
		t.Fatalf("SummarizeAuth = %s, want needs-action", got)
	}
}

func TestAuthorizationMissingStepIsIncompleteAndWithholdsStartup(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(root, choices); err != nil {
		t.Fatal(err)
	}
	auth := Authorization{
		PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			return AuthResult{Status: AuthReady, Detail: "config ready"}
		},
	}
	var out bytes.Buffer
	f := &Flow{Term: NewTerminal(strings.NewReader("\n\n\n"), &out), Hooks: readyComponentHooks(), Auth: auth, CWD: root}
	if _, err := f.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if got := SummarizeAuth(f.AuthResults); got != RecoveryIncomplete {
		t.Fatalf("SummarizeAuth = %s, want incomplete: %+v", got, f.AuthResults)
	}
	if f.AuthResults[1].Status != AuthNotImplemented {
		t.Fatalf("access result = %+v, want unimplemented", f.AuthResults[1])
	}
	text := out.String()
	if !strings.Contains(text, "authorization readiness is unknown") {
		t.Fatalf("missing authorization report wording:\n%s", text)
	}
	if strings.Contains(text, "Start the selected services") {
		t.Fatalf("startup commands emitted before authorization was ready:\n%s", text)
	}
}

// EntryAuthorization is the shipped composition point: all three steps are
// wired so the default no-argument entry never reports a step unimplemented.
func TestEntryAuthorizationWiresAllThreeSteps(t *testing.T) {
	auth := EntryAuthorization()
	if auth.PrepareConfig == nil || auth.VerifyAccess == nil || auth.VerifyRoles == nil {
		t.Fatalf("EntryAuthorization has nil hooks: %+v", auth)
	}
	if !auth.configured() {
		t.Fatal("EntryAuthorization is not configured")
	}
}

// Paid role checks are skipped with a clear result when configuration or
// service identity/access is not verified, while independent earlier results
// stay reported.
func TestAuthorizationSkipsPaidRolesUntilPrerequisitesVerified(t *testing.T) {
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	ready := func(context.Context, AuthRequest) AuthResult {
		return AuthResult{Status: AuthReady, Detail: "verified"}
	}
	cases := []struct {
		name   string
		auth   Authorization
		reason string
	}{
		{
			name: "config not verified",
			auth: Authorization{
				PrepareConfig: func(context.Context, AuthRequest) AuthResult {
					return AuthResult{Status: AuthNeedsAction, Detail: "credential conflict"}
				},
				VerifyAccess: ready,
				VerifyRoles: func(context.Context, AuthRequest) AuthResult {
					t.Fatal("paid role hook ran with unverified configuration")
					return AuthResult{}
				},
			},
			reason: "configuration is not verified",
		},
		{
			name: "identity not verified",
			auth: Authorization{
				PrepareConfig: ready,
				VerifyAccess: func(context.Context, AuthRequest) AuthResult {
					return AuthResult{Status: AuthNeedsAction, Detail: "wrong execution token"}
				},
				VerifyRoles: func(context.Context, AuthRequest) AuthResult {
					t.Fatal("paid role hook ran with unverified identity")
					return AuthResult{}
				},
			},
			reason: "service identity/access is not verified",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := NewContext(t.TempDir(), choices)
			results := tc.auth.Run(context.Background(), AuthRequest{Context: ctx})
			if len(results) != 3 {
				t.Fatalf("results = %+v", results)
			}
			if results[0].Status == AuthReady && results[1].Status == AuthReady {
				t.Fatalf("test setup must leave a prerequisite not ready: %+v", results)
			}
			roles := results[2]
			if roles.Status != AuthNeedsAction {
				t.Fatalf("roles status = %s, want needs-action: %+v", roles.Status, roles)
			}
			for _, want := range []string{"skipped", tc.reason, "no billable model call was started"} {
				if !strings.Contains(roles.Detail, want) {
					t.Fatalf("roles detail missing %q: %q", want, roles.Detail)
				}
			}
			if !strings.Contains(roles.RecoveryHint, "re-run clickvibe-init") {
				t.Fatalf("roles hint missing re-run guidance: %q", roles.RecoveryHint)
			}
			if got := SummarizeAuth(results); got != RecoveryNeedsAction {
				t.Fatalf("SummarizeAuth = %s, want needs-action", got)
			}
		})
	}
}

// Report wording for failure and interruption never advertises readiness.
func TestWriteAuthReportFailureAndInterruptionNeverReady(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []AuthResult
	}{
		{"needs action", []AuthResult{{Step: AuthPrepareConfig, Status: AuthNeedsAction, Detail: "blocked"}}},
		{"interrupted", []AuthResult{{Step: AuthVerifyAccess, Status: AuthCancelled, Detail: "interrupted"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			state := WriteAuthReport(&out, tc.results)
			if state == RecoveryReady {
				t.Fatalf("state = ready for %+v", tc.results)
			}
			if strings.Contains(out.String(), "Service authorization is ready.") || strings.Contains(out.String(), "readiness is ready") {
				t.Fatalf("report advertised readiness:\n%s", out.String())
			}
		})
	}
}
