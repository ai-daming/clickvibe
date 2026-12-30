package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
)

func runAuthIn(t *testing.T, dir, input string, hooks bootstrap.Hooks, auth bootstrap.Authorization, postReady bootstrap.PostReadyEntries) (int, string, string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()
	var out, errOut strings.Builder
	code := runWithAuth(context.Background(), nil, strings.NewReader(input), &out, &errOut, hooks, auth, postReady)
	return code, out.String(), errOut.String()
}

func TestAuthorizationOutcomeMapsToExitCodes(t *testing.T) {
	root := t.TempDir()
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{
		Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal,
	}); err != nil {
		t.Fatal(err)
	}
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		comp := comp
		hooks[comp] = bootstrap.Hook{Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(comp)}
		}}
	}
	ready := func(context.Context, bootstrap.AuthRequest) bootstrap.AuthResult {
		return bootstrap.AuthResult{Status: bootstrap.AuthReady, Detail: "verified"}
	}

	cases := []struct {
		name string
		auth bootstrap.Authorization
		want int
	}{
		{
			name: "ready",
			auth: bootstrap.Authorization{PrepareConfig: ready, VerifyAccess: ready},
			want: ExitReady,
		},
		{
			name: "needs action",
			auth: bootstrap.Authorization{
				PrepareConfig: ready,
				VerifyAccess: func(context.Context, bootstrap.AuthRequest) bootstrap.AuthResult {
					return bootstrap.AuthResult{Status: bootstrap.AuthNeedsAction, Detail: "connection refused", RecoveryHint: "restart Server"}
				},
			},
			want: ExitNeedsAction,
		},
		{
			name: "unimplemented wrong hook set",
			auth: bootstrap.Authorization{PrepareConfig: ready},
			want: ExitUnknown,
		},
		{
			name: "cancelled",
			auth: bootstrap.Authorization{
				PrepareConfig: func(context.Context, bootstrap.AuthRequest) bootstrap.AuthResult {
					return bootstrap.AuthResult{Status: bootstrap.AuthCancelled, Detail: "login interrupted"}
				},
				VerifyAccess: ready,
			},
			want: ExitInterrupted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runAuthIn(t, root, "\n\n\n", hooks, tc.auth, bootstrap.PostReadyEntries{})
			if code != tc.want {
				t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, tc.want, out, errOut)
			}
			if strings.Contains(out, "Start the selected services") != (tc.want == ExitReady) {
				t.Fatalf("startup command presence mismatch (code=%d):\n%s", code, out)
			}
		})
	}
}

// The default composition (EntryAuthorization) runs all three steps through
// the no-argument entry on the initial-ready path: it prepares the new
// zero-project server.json, verifies the first repository with the real Git,
// reports write permission as unknown, and withholds the unusable Server
// start command while keeping the first-import prerequisite visible.
func TestDefaultEntryAuthorizationInitialReadyPath(t *testing.T) {
	root := t.TempDir()
	repo, gitDir := localGitRepo(t)
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{
		Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal,
	}); err != nil {
		t.Fatal(err)
	}
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		comp := comp
		hooks[comp] = bootstrap.Hook{Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			r := bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(comp)}
			if comp == bootstrap.CompGit {
				r.Resolved = gitDir
			}
			return r
		}}
	}
	code, out, errOut := runAuthIn(t, root, "\n\n"+repo+"\n\n", hooks, bootstrap.EntryAuthorization(), bootstrap.PostReadyEntries{})
	if code != ExitReady {
		t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, ExitReady, out, errOut)
	}
	for _, want := range []string{
		"Authorization:", "server.json scaffold prepared",
		"import the first repository before the Server can start",
		"read and pull verified", "write permission is intentionally not probed and stays unknown",
		"Service authorization is ready.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("default ready output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Start the selected services") || strings.Contains(out, "exec ./bin/clickvibe-server") {
		t.Fatalf("zero-project Server start command advertised:\n%s", out)
	}
	if !strings.Contains(out, "Server startup command is withheld") {
		t.Fatalf("withheld Server command note missing:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "server.json")); err != nil {
		t.Fatalf("server.json was not prepared: %v", err)
	}
	for _, name := range []string{"runner.json", "intake.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("unselected %s was written", name)
		}
	}
}

// The default composition also runs once on the after-prepare ready path: a
// missing component is prepared, then configuration and access are verified
// with the real Git and the zero-project Server command stays withheld.
func TestDefaultEntryAuthorizationPreparedPath(t *testing.T) {
	root := t.TempDir()
	repo, gitDir := localGitRepo(t)
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{
		Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal,
	}); err != nil {
		t.Fatal(err)
	}
	ready := func(req bootstrap.Request) bootstrap.CheckResult {
		r := bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(req.Component)}
		if req.Component == bootstrap.CompGit {
			r.Resolved = gitDir
		}
		return r
	}
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		hooks[comp] = bootstrap.Hook{Check: func(_ context.Context, req bootstrap.Request) bootstrap.CheckResult { return ready(req) }}
	}
	prepared := false
	hooks[bootstrap.CompGit] = bootstrap.Hook{
		Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusMissing, Detail: "git absent", RecoveryHint: "prepare git"}
		},
		Prepare: func(_ context.Context, req bootstrap.Request) bootstrap.CheckResult {
			prepared = true
			return ready(req)
		},
	}
	code, out, errOut := runAuthIn(t, root, "\n\ny\n"+repo+"\n\n", hooks, bootstrap.EntryAuthorization(), bootstrap.PostReadyEntries{})
	if code != ExitReady {
		t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, ExitReady, out, errOut)
	}
	if !prepared {
		t.Fatalf("component was never prepared")
	}
	for _, want := range []string{"After prepare:", "Authorization:", "read and pull verified", "Service authorization is ready.", "All required components are ready"} {
		if !strings.Contains(out, want) {
			t.Fatalf("prepared path output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Start the selected services") || strings.Contains(out, "exec ./bin/clickvibe-server") {
		t.Fatalf("zero-project Server start command advertised on prepared path:\n%s", out)
	}
}

func TestIncompleteComponentsDoNotRunAuthorizationOrLeakSecrets(t *testing.T) {
	root := t.TempDir()
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{
		Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal,
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_SERVER_TOKEN", "main-auth-secret-sentinel")
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		comp := comp
		hooks[comp] = bootstrap.Hook{Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			if comp == bootstrap.CompGit {
				return bootstrap.CheckResult{Status: bootstrap.StatusMissing, Detail: "git absent", RecoveryHint: "install git"}
			}
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(comp)}
		}}
	}
	auth := bootstrap.Authorization{
		PrepareConfig: func(context.Context, bootstrap.AuthRequest) bootstrap.AuthResult {
			t.Fatal("authorization ran before components were ready")
			return bootstrap.AuthResult{}
		},
	}
	code, out, errOut := runAuthIn(t, root, "\n\nn\n", hooks, auth, bootstrap.PostReadyEntries{})
	if code != ExitNeedsAction {
		t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, ExitNeedsAction, out, errOut)
	}
	if strings.Contains(out, "Authorization:") || strings.Contains(out, "main-auth-secret-sentinel") ||
		strings.Contains(errOut, "main-auth-secret-sentinel") {
		t.Fatalf("incomplete run leaked authorization output or secret:\nout:\n%s\nerr:\n%s", out, errOut)
	}
}

// The post-ready outcomes map to the documented exit codes at the command
// boundary: ready -> 0, needs action -> 4, interrupted/EOF -> 3,
// unimplemented -> 5, and no manual startup command is printed after an
// entry ran.
func TestPostReadyOutcomeMapsToExitCodes(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{
		Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal,
	}); err != nil {
		t.Fatal(err)
	}
	serverDoc := `{"listen":"127.0.0.1:8787","data_dir":"` + filepath.Join(root, "data") +
		`","projects":[{"name":"repo","kind":"local","path":"` + repo + `","base":"main"}]}`
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(serverDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		comp := comp
		hooks[comp] = bootstrap.Hook{Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(comp)}
		}}
	}
	ready := func(context.Context, bootstrap.AuthRequest) bootstrap.AuthResult {
		return bootstrap.AuthResult{Status: bootstrap.AuthReady, Detail: "verified"}
	}
	auth := bootstrap.Authorization{PrepareConfig: ready, VerifyAccess: ready}
	readyImport := func(context.Context, *bootstrap.PostReadyContext, *bootstrap.Terminal, string) bootstrap.StepResult {
		return bootstrap.StepResult{Status: bootstrap.StatusReady, Project: "repo"}
	}
	readyLaunch := func(context.Context, *bootstrap.PostReadyContext, *bootstrap.Terminal, string) bootstrap.StepResult {
		return bootstrap.StepResult{Status: bootstrap.StatusReady, ConsoleURL: "http://127.0.0.1:8787/?project=repo"}
	}
	cases := []struct {
		name string
		in   string
		post bootstrap.PostReadyEntries
		want int
	}{
		{
			name: "ready",
			in:   "\n\n\n",
			post: bootstrap.PostReadyEntries{ImportEntry: readyImport, LaunchEntry: readyLaunch},
			want: ExitReady,
		},
		{
			name: "needs action",
			in:   "\n\n\n",
			post: bootstrap.PostReadyEntries{ImportEntry: func(context.Context, *bootstrap.PostReadyContext, *bootstrap.Terminal, string) bootstrap.StepResult {
				return bootstrap.StepResult{Status: bootstrap.StatusMissing, Detail: "not confirmed", RecoveryHint: "confirm"}
			}},
			want: ExitNeedsAction,
		},
		{
			name: "unimplemented",
			in:   "\n\n\n",
			post: bootstrap.PostReadyEntries{LaunchEntry: readyLaunch},
			want: ExitUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runAuthIn(t, root, tc.in, hooks, auth, tc.post)
			if code != tc.want {
				t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, tc.want, out, errOut)
			}
			if strings.Contains(out, "Start the selected services") {
				t.Fatalf("manual startup commands printed after post-ready ran:\n%s", out)
			}
		})
	}

	// Cancellation during the post-ready phase maps to the interrupted exit,
	// not a needs-action failure.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()
	ctx, cancel := context.WithCancel(context.Background())
	post := bootstrap.PostReadyEntries{ImportEntry: func(context.Context, *bootstrap.PostReadyContext, *bootstrap.Terminal, string) bootstrap.StepResult {
		cancel()
		return bootstrap.StepResult{Status: bootstrap.StatusFailed, Detail: "interrupted before an answer"}
	}}
	var out, errOut strings.Builder
	code := runWithAuth(ctx, nil, strings.NewReader("\n\n\n"), &out, &errOut, hooks, auth, post)
	if code != ExitInterrupted {
		t.Fatalf("cancelled post-ready code = %d, want %d\nout:\n%s\nerr:\n%s", code, ExitInterrupted, out.String(), errOut.String())
	}
}
