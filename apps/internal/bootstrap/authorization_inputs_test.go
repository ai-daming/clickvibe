// Focused tests for the terminal collection of InitConfigInputs
// (authorization_inputs.go). Each test drives the real Terminal through
// strings.Reader input and asserts exactly the collected run-scoped inputs
// and the prompts shown; nothing here persists anything. The full-flow seam
// (collection results reaching the authorization steps) is covered by the
// updated flow tests in authorization_test.go.
package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newCollectFlow builds a Flow and context wired for collection testing: a
// terminal fed with input and the given confirmed choices. The tests call
// collectInitInputs directly.
func newCollectFlow(t *testing.T, root string, choices Choices, input string) (*Flow, *Context, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	f := &Flow{
		Term: NewTerminal(strings.NewReader(input), &out),
		Auth: Authorization{PrepareConfig: func(context.Context, AuthRequest) AuthResult {
			return AuthResult{Status: AuthReady}
		}},
		CWD: root,
	}
	return f, NewContext(root, choices), &out
}

func collect(t *testing.T, root string, choices Choices, input string) (InitConfigInputs, *bytes.Buffer, error) {
	t.Helper()
	f, fctx, out := newCollectFlow(t, root, choices, input)
	in, err := f.collectInitInputs(context.Background(), fctx)
	return in, out, err
}

func TestCollectInputsJoinExistingRunnerKeepsConnection(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	cfg := node.Config{
		Server: "http://127.0.0.1:9999", Runtime: filepath.Join(root, "runtime"),
		Capacity: 1, PollSeconds: 5,
		Models: nodeModels("existing-lead", "existing-worker", "existing-reviewer"),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(root, "runner.json"), cfg); err != nil {
		t.Fatal(err)
	}
	got, out, err := collect(t, root, choices, "0\n\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.JoinServerURL != "" {
		t.Fatalf("JoinServerURL = %q, want empty when the existing runner.json is kept", got.JoinServerURL)
	}
	want := map[string][]string{"lead": {"existing-lead"}, "worker": {"existing-worker"}, "reviewer": {"existing-reviewer"}}
	if !reflect.DeepEqual(got.RoleCommands, want) {
		t.Fatalf("RoleCommands = %v, want the existing file's commands reused", got.RoleCommands)
	}
	if !strings.Contains(out.String(), "http://127.0.0.1:9999") {
		t.Fatalf("existing connection was not shown:\n%s", out.String())
	}
	if data, err := os.ReadFile(filepath.Join(root, "runner.json")); err != nil || !strings.Contains(string(data), "9999") {
		t.Fatalf("existing runner.json was rewritten: data=%q err=%v", data, err)
	}
}

func TestCollectInputsJoinCancelledOnDifferentInstallRootChoice(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	cfg := node.Config{
		Server: "http://127.0.0.1:9999", Runtime: filepath.Join(root, "runtime"),
		Capacity: 1, PollSeconds: 5,
		Models: nodeModels("l", "w", "r"),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(root, "runner.json"), cfg); err != nil {
		t.Fatal(err)
	}
	_, out, err := collect(t, root, choices, "2\n")
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled when the customer declines to keep the existing connection\n%s", err, out.String())
	}
	if data, _ := os.ReadFile(filepath.Join(root, "runner.json")); !strings.Contains(string(data), "9999") {
		t.Fatal("existing runner.json was changed on cancel")
	}
}

func TestCollectInputsJoinFreshAsksAddressOnce(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	got, out, err := collect(t, root, choices, "not-a-url\nhttp://127.0.0.1:8787\n\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.JoinServerURL != "http://127.0.0.1:8787" {
		t.Fatalf("JoinServerURL = %q", got.JoinServerURL)
	}
	want := map[string][]string{
		"lead":     documentedCodexLead,
		"worker":   documentedCodexWorker,
		"reviewer": documentedCodexReviewer,
	}
	if !reflect.DeepEqual(got.RoleCommands, want) {
		t.Fatalf("RoleCommands = %v, want the documented codex defaults", got.RoleCommands)
	}
	if !strings.Contains(out.String(), "not a usable http(s) address") {
		t.Fatalf("invalid address was not re-asked with guidance:\n%s", out.String())
	}
}

func TestCollectInputsNewRunnerDefaultsAndJSONArgv(t *testing.T) {
	root := t.TempDir()
	// codex: documented defaults offered; declined, so three JSON argv answers.
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}, Hosting: HostingLocal, ModelCLI: "codex"}
	got, out, err := collect(t, root, choices, "n\n[\"claude\",\"-p\",\"--model\",\"claude-sonnet\"]\n[\"claude\",\"-p\"]\n[\"claude\",\"-p\",\"--review\"]\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	want := map[string][]string{
		"lead":     {"claude", "-p", "--model", "claude-sonnet"},
		"worker":   {"claude", "-p"},
		"reviewer": {"claude", "-p", "--review"},
	}
	if !reflect.DeepEqual(got.RoleCommands, want) {
		t.Fatalf("RoleCommands = %v, want the asked JSON argv", got.RoleCommands)
	}

	// claude: no documented default exists, so argv is asked per role.
	choices.ModelCLI = "claude"
	got2, out2, err := collect(t, root, choices, "[\"claude\",\"-p\"]\n[\"claude\",\"-p\"]\n[\"claude\",\"-p\"]\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out2.String())
	}
	if len(got2.RoleCommands) != 3 {
		t.Fatalf("RoleCommands = %v, want asked argv for every role", got2.RoleCommands)
	}
	if !strings.Contains(out2.String(), "No documented example command exists") {
		t.Fatalf("missing-cli guidance not shown:\n%s", out2.String())
	}
}

func TestCollectInputsNewIntakeModel(t *testing.T) {
	root := t.TempDir()
	intakeDoc := `{"listen":"127.0.0.1:8788","server":"http://127.0.0.1:8787","model":["codex","exec","--sandbox","read-only","-"],"model_timeout":90}`
	if err := os.WriteFile(filepath.Join(root, "intake.json"), []byte(intakeDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true, Intake: true}, Hosting: HostingLocal, ModelCLI: "codex"}
	got, out, err := collect(t, root, choices, "\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if !reflect.DeepEqual(got.IntakeModel, []string{"codex", "exec", "--sandbox", "read-only", "-"}) {
		t.Fatalf("IntakeModel = %v, want the existing file's model reused", got.IntakeModel)
	}
	if strings.Contains(out.String(), "Default intake model") {
		t.Fatalf("intake model was asked although the existing intake.json was recognized:\n%s", out.String())
	}

	// Fresh intake with codex: documented default confirmed with a blank line.
	root2 := t.TempDir()
	got2, out2, err := collect(t, root2, choices, "\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out2.String())
	}
	if !reflect.DeepEqual(got2.IntakeModel, documentedCodexIntake) {
		t.Fatalf("IntakeModel = %v, want the documented codex intake default", got2.IntakeModel)
	}
}

func TestCollectInputsFirstRepoFromServerJSON(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "demo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	serverDoc := `{"listen":"127.0.0.1:8787","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","board":true,"projects":[{"name":"demo","path":"` + repo + `","kind":"local","base":"main"}]}`
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(serverDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	got, out, err := collect(t, root, choices, "\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.FirstRepoPath != repo {
		t.Fatalf("FirstRepoPath = %q, want the first server.json project path %q", got.FirstRepoPath, repo)
	}
	if got.CommitName != "" || got.CommitEmail != "" {
		t.Fatalf("commit identity = %q/%q, want empty when declined", got.CommitName, got.CommitEmail)
	}
	if strings.Contains(out.String(), "user.name to set") {
		t.Fatalf("identity values were asked although the customer declined the identity prompt:\n%s", out.String())
	}
}

func TestCollectInputsCommitIdentityOnlyWhenRepoSelectedAndExplicit(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	got, out, err := collect(t, root, choices, root+"\ny\nDemo User\ndemo@example.invalid\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.FirstRepoPath != root {
		t.Fatalf("FirstRepoPath = %q, want the answered path", got.FirstRepoPath)
	}
	if got.CommitName != "Demo User" || got.CommitEmail != "demo@example.invalid" {
		t.Fatalf("commit identity = %q/%q, want the explicitly given identity", got.CommitName, got.CommitEmail)
	}

	got2, out2, err := collect(t, root, choices, root+"\nn\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out2.String())
	}
	if got2.CommitName != "" || got2.CommitEmail != "" {
		t.Fatalf("commit identity = %q/%q, want empty when the customer answers no", got2.CommitName, got2.CommitEmail)
	}
}

func TestCollectInputsSecretLikeArgvRefusedNotEchoed(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}, Hosting: HostingLocal, ModelCLI: "claude"}
	got, out, err := collect(t, root, choices, "[\"claude\",\"--token=sk-abc123\"]\n[\"claude\",\"-p\"]\n[\"claude\",\"-p\"]\n[\"claude\",\"-p\"]\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "sk-abc123") {
		t.Fatalf("secret-like argv was echoed back:\n%s", out.String())
	}
	for role, argv := range got.RoleCommands {
		for _, a := range argv {
			if strings.Contains(a, "sk-abc123") {
				t.Fatalf("%s accepted a credential-carrying argv: %v", role, argv)
			}
		}
	}
}

func TestCollectInputsIdentityStatedNoStartRequested(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	_, out, err := collect(t, root, choices, "http://127.0.0.1:8787\n\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	text := out.String()
	if !strings.Contains(text, "service identity") || !strings.Contains(text, "never starts a service") {
		t.Fatalf("service identity prerequisite not stated clearly:\n%s", text)
	}
}

func TestCollectInputsEOFCancels(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	_, out, err := collect(t, root, choices, "")
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled on EOF during collection\n%s", err, out.String())
	}
}

// nodeModels builds a p.Models with the given role argv, as real runner
// configuration would carry.
func nodeModels(lead, worker, reviewer string) p.Models {
	return p.Models{
		Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer},
		MaxWorkers: 2, TimeoutSeconds: 1800,
	}
}

// writeTestJSON writes v as a runner.json-compatible JSON document.
func writeTestJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
