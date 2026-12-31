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
	wantRole := []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}
	want := map[string][]string{
		"lead":     wantRole,
		"worker":   wantRole,
		"reviewer": wantRole,
	}
	if !reflect.DeepEqual(got.RoleCommands, want) {
		t.Fatalf("RoleCommands = %v, want explicit codex argv %v for every role", got.RoleCommands, wantRole)
	}
	if !strings.Contains(out.String(), "not a usable Server address") {
		t.Fatalf("invalid address was not re-asked with guidance:\n%s", out.String())
	}
}

func TestCollectInputsJoinRejectsCredentialCarryingAddressWithoutEcho(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	got, out, err := collect(t, root, choices,
		"http://user:secret@127.0.0.1:8787\nhttp://127.0.0.1:8787?x=1\nhttp://127.0.0.1:8787#frag\nhttp://127.0.0.1:8787\n\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.JoinServerURL != "http://127.0.0.1:8787" {
		t.Fatalf("JoinServerURL = %q", got.JoinServerURL)
	}
	text := out.String()
	if strings.Contains(text, "secret") || strings.Contains(text, "user@") || strings.Contains(text, "?x=1") || strings.Contains(text, "#frag") {
		t.Fatalf("refused URL input was echoed back:\n%s", text)
	}
	if !strings.Contains(text, "no credentials, query or fragment") {
		t.Fatalf("missing fixed guidance:\n%s", text)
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

func TestCollectInputsJoinFreshNeverNamesRepoEvenWithStaleServerJSON(t *testing.T) {
	root := t.TempDir()
	// A stale server.json with a sentinel repository must not leak into join
	// mode: join ends after the Runner connection and role values.
	serverDoc := `{"listen":"127.0.0.1:8787","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","projects":[{"name":"sentinel","path":"/sentinel/repo","kind":"local"}]}`
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(serverDoc), 0o644); err != nil {
		t.Fatal(err)
	}
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	got, out, err := collect(t, root, choices, "http://127.0.0.1:8787\n\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.JoinServerURL != "http://127.0.0.1:8787" {
		t.Fatalf("JoinServerURL = %q", got.JoinServerURL)
	}
	if got.FirstRepoPath != "" || got.CommitName != "" || got.CommitEmail != "" {
		t.Fatalf("join collected repo/identity: %+v", got)
	}
	text := out.String()
	if strings.Contains(text, "First repository") || strings.Contains(text, "user.name") {
		t.Fatalf("join asked the repository or identity question:\n%s", text)
	}
	if strings.Contains(text, "/sentinel/repo") {
		t.Fatalf("the stale server.json repository was printed:\n%s", text)
	}
}

func TestCollectInputsJoinUnreadableRunnerGoesToConfigRecovery(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "runner.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	// No terminal input at all: nothing is asked when the existing file
	// cannot be read; the configuration step reports it.
	got, out, err := collect(t, root, choices, "")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.JoinServerURL != "" || len(got.RoleCommands) != 0 || got.FirstRepoPath != "" {
		t.Fatalf("a replacement was collected for an unreadable file: %+v", got)
	}
	if !strings.Contains(out.String(), "could not be read") {
		t.Fatalf("fixed recognition text missing:\n%s", out.String())
	}
}

func TestCollectInputsJoinExistingRunnerWithBadServerURLNotShown(t *testing.T) {
	root := t.TempDir()
	choices := Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
	doc := `{"name":"r","server":"http://bob:secret@127.0.0.1:9999","runtime":"` + filepath.Join(root, "runtime") + `","capacity":1,"poll_seconds":5,"models":{"lead":["l"],"worker":["w"],"reviewer":["r"],"max_workers":2,"timeout_seconds":1800}}`
	if err := os.WriteFile(filepath.Join(root, "runner.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	got, out, err := collect(t, root, choices, "")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.JoinServerURL != "" || len(got.RoleCommands) != 0 {
		t.Fatalf("a replacement was collected although the existing connection is unusable: %+v", got)
	}
	text := out.String()
	if strings.Contains(text, "secret") || strings.Contains(text, "bob") || strings.Contains(text, "9999") {
		t.Fatalf("raw existing URL was printed:\n%s", text)
	}
	if !strings.Contains(text, "not a usable credential-free http(s) endpoint") {
		t.Fatalf("fixed recognition text for the malformed connection missing:\n%s", text)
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

func TestCollectInputsFirstRepoPromptBlankNoneAndOwnerName(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Blank means none: no path is assumed from the working directory, even
	// when it is a checkout.
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	got, out, err := collect(t, root, choices, "\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.FirstRepoPath != "" || got.CommitName != "" {
		t.Fatalf("blank answer collected %q/%q, want no path and no identity", got.FirstRepoPath, got.CommitName)
	}
	if strings.Contains(out.String(), "press Enter") {
		t.Fatalf("a convenience default was offered unrequested:\n%s", out.String())
	}
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.FirstRepoPath != "" || got.CommitName != "" {
		t.Fatalf("blank answer collected %q/%q, want no path and no identity", got.FirstRepoPath, got.CommitName)
	}

	// GitHub hosting: one prompt accepts owner/name for the hosted API-only
	// proof; no repo-local identity is offered without a checkout path.
	choices.Hosting = HostingGitHub
	got, out, err = collect(t, root, choices, "acme/widgets\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out.String())
	}
	if got.FirstRepoPath != "acme/widgets" {
		t.Fatalf("FirstRepoPath = %q, want the answered owner/name", got.FirstRepoPath)
	}
	if got.CommitName != "" || got.CommitEmail != "" || strings.Contains(out.String(), "user.name") {
		t.Fatalf("commit identity was offered for an owner/name answer:\n%s", out.String())
	}
	// An explicit local checkout still offers the identity question.
	got2, out2, err := collect(t, root, choices, root+"\nn\n")
	if err != nil {
		t.Fatalf("collectInitInputs: %v\n%s", err, out2.String())
	}
	if got2.FirstRepoPath != root || got2.CommitName != "" {
		t.Fatalf("explicit checkout path = %q, identity = %q/%q", got2.FirstRepoPath, got2.CommitName, got2.CommitEmail)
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
	if !strings.Contains(text, "service identity") || !strings.Contains(text, "starts no service") {
		t.Fatalf("service identity prerequisite not stated clearly:\n%s", text)
	}
	if !strings.Contains(text, "authorization step later runs and confirms") {
		t.Fatalf("later confirmation of the authorized role commands not stated:\n%s", text)
	}
}

func TestServerURLProblemSharedRule(t *testing.T) {
	good := []string{"http://127.0.0.1:8787", "https://server.example.invalid"}
	bad := []string{"127.0.0.1:8787", "ftp://x", "http://user:pw@h:1", "http://h:1/?a=1", "http://h:1/#f", "", "not-a-url"}
	for _, s := range good {
		if node.ServerURLProblem(s) != "" {
			t.Fatalf("ServerURLProblem(%q) = %q, want usable", s, node.ServerURLProblem(s))
		}
	}
	for _, s := range bad {
		if node.ServerURLProblem(s) == "" {
			t.Fatalf("ServerURLProblem(%q) = \"\", want refused", s)
		}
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
