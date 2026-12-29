package main

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
)

func runAuthIn(t *testing.T, dir, input string, hooks bootstrap.Hooks, auth bootstrap.Authorization) (int, string, string) {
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
	code := runWithAuth(context.Background(), nil, strings.NewReader(input), &out, &errOut, hooks, auth)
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
			code, out, errOut := runAuthIn(t, root, "\n\n\n", hooks, tc.auth)
			if code != tc.want {
				t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, tc.want, out, errOut)
			}
			if strings.Contains(out, "Start the selected services") != (tc.want == ExitReady) {
				t.Fatalf("startup command presence mismatch (code=%d):\n%s", code, out)
			}
		})
	}
}

func TestDefaultEntryAuthorizationPreservesExistingReadyBehavior(t *testing.T) {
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
	code, out, errOut := runAuthIn(t, root, "\n\n\n", hooks, bootstrap.EntryAuthorization())
	if code != ExitReady {
		t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, ExitReady, out, errOut)
	}
	if strings.Contains(out, "Authorization:") {
		t.Fatalf("zero-value authorization produced new output:\n%s", out)
	}
	if !strings.Contains(out, "Start the selected services") {
		t.Fatalf("existing startup output missing:\n%s", out)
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
	code, out, errOut := runAuthIn(t, root, "\n\nn\n", hooks, auth)
	if code != ExitNeedsAction {
		t.Fatalf("code = %d, want %d\nout:\n%s\nerr:\n%s", code, ExitNeedsAction, out, errOut)
	}
	if strings.Contains(out, "Authorization:") || strings.Contains(out, "main-auth-secret-sentinel") ||
		strings.Contains(errOut, "main-auth-secret-sentinel") {
		t.Fatalf("incomplete run leaked authorization output or secret:\nout:\n%s\nerr:\n%s", out, errOut)
	}
}
