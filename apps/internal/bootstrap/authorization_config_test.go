// Failure-path and idempotence tests for the configuration preparation step
// (authorization_config.go, Issue #1026). Every existing-configuration case
// asserts that the file on disk is byte-identical after the step, so a
// silent replacement or partial rewrite cannot hide behind a needs-action
// result.
package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/node"
)

func authConfigReq(t *testing.T, root string, choices Choices) (AuthRequest, context.CancelFunc) {
	t.Helper()
	return AuthRequest{Context: NewContext(root, choices)}, func() {}
}

func newModeChoices(server, runner, intake bool) Choices {
	c := Choices{
		Mode:     ModeNew,
		Services: ServiceSet{Server: server, Runner: runner, Intake: intake},
		Hosting:  HostingLocal,
	}
	if c.NeedsModelCLI() {
		c.ModelCLI = "codex"
	}
	return c
}

func joinChoices() Choices {
	return Choices{Mode: ModeJoin, Services: JoinServices, ModelCLI: "codex"}
}

func fullInputs() InitConfigInputs {
	return InitConfigInputs{
		JoinServerURL: "http://127.0.0.1:8787",
		RoleCommands: map[string][]string{
			"lead":     {"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"},
			"worker":   {"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"},
			"reviewer": {"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"},
		},
		IntakeModel: []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"},
		CommitName:  "ClickVibe Init",
		CommitEmail: "init@example.invalid",
	}
}

func mustReady(t *testing.T, res AuthResult) {
	t.Helper()
	if res.Status != AuthReady {
		t.Fatalf("status = %s, want ready (detail: %s; hint: %s)", res.Status, res.Detail, res.RecoveryHint)
	}
	if strings.Contains(res.Detail, "example.invalid") {
		t.Fatalf("result detail leaks identity material: %s", res.Detail)
	}
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func mustNeedsAction(t *testing.T, res AuthResult) AuthResult {
	t.Helper()
	if res.Status != AuthNeedsAction {
		t.Fatalf("status = %s, want needs-action (detail: %s)", res.Status, res.Detail)
	}
	return res
}

func TestPrepareConfigNewInstallsPreparesAllSelectedServices(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, true))
	res := prepareInitServiceConfigInputs(context.Background(), req, fullInputs())
	mustReady(t, res)

	scfg, err := os.ReadFile(filepath.Join(root, "server.json"))
	if err != nil || !bytes.Contains(scfg, []byte(`"projects": []`)) {
		t.Fatalf("server.json missing or projects not empty: %v", err)
	}
	rcfg, err := node.LoadConfig(filepath.Join(root, "runner.json"))
	if err != nil {
		t.Fatalf("written runner.json does not load: %v", err)
	}
	if rcfg.Server != "http://127.0.0.1:8787" || !filepath.IsAbs(rcfg.Runtime) {
		t.Fatalf("runner.json server/runtime wrong: %+v", rcfg)
	}
	if len(rcfg.Models.Command("lead")) == 0 || len(rcfg.Models.Command("worker")) == 0 || len(rcfg.Models.Command("reviewer")) == 0 {
		t.Fatalf("role commands missing: %+v", rcfg.Models)
	}
	icfg, err := intake.LoadConfig(filepath.Join(root, "intake.json"))
	if err != nil {
		t.Fatalf("written intake.json does not load: %v", err)
	}
	if icfg.Server != "http://127.0.0.1:8787" || icfg.Listen != defaultIntakeListen {
		t.Fatalf("intake.json server/listen wrong: %+v", icfg)
	}

	// Idempotence: a re-run recognizes everything and rewrites nothing.
	snapshots := map[string][]byte{}
	for _, name := range []string{"server.json", "runner.json", "intake.json"} {
		snapshots[name] = readFileBytes(t, filepath.Join(root, name))
	}
	res = prepareInitServiceConfigInputs(context.Background(), req, fullInputs())
	mustReady(t, res)
	for _, name := range []string{"server.json", "runner.json", "intake.json"} {
		if got := readFileBytes(t, filepath.Join(root, name)); !bytes.Equal(got, snapshots[name]) {
			t.Fatalf("%s was rewritten on recognition", name)
		}
	}
}

func TestPrepareConfigServerOnlyWritesServerJSONOnly(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{})
	mustReady(t, res)
	if _, err := os.Stat(filepath.Join(root, "server.json")); err != nil {
		t.Fatalf("server.json not written: %v", err)
	}
	for _, name := range []string{"runner.json", "intake.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should not exist for a server-only installation", name)
		}
	}
}

func TestPrepareConfigJoinWithoutServerAddressNeedsAction(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, joinChoices())
	res := prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{})
	res = mustNeedsAction(t, res)
	if !strings.Contains(res.Detail, "Server address") {
		t.Fatalf("detail does not name the missing Server address: %s", res.Detail)
	}
	if _, err := os.Stat(filepath.Join(root, "runner.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runner.json must not be written without the join address")
	}
}

func TestPrepareConfigJoinPreparesRunnerFromConfirmedAddress(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, joinChoices())
	res := prepareInitServiceConfigInputs(context.Background(), req, fullInputs())
	mustReady(t, res)
	rcfg, err := node.LoadConfig(filepath.Join(root, "runner.json"))
	if err != nil || rcfg.Server != "http://127.0.0.1:8787" {
		t.Fatalf("join runner.json wrong: %+v err=%v", rcfg, err)
	}
}

func TestPrepareConfigJoinKeepsExistingRunnerConnection(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, joinChoices())
	if res := prepareInitServiceConfigInputs(context.Background(), req, fullInputs()); res.Status != AuthReady {
		t.Fatalf("setup run: %s %s", res.Status, res.Detail)
	}
	path := filepath.Join(root, "runner.json")
	before := readFileBytes(t, path)

	// A different confirmed Server address must not silently replace the
	// existing connection.
	other := fullInputs()
	other.JoinServerURL = "http://127.0.0.1:9999"
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, other))
	if !strings.Contains(res.Detail, "http://127.0.0.1:9999") {
		t.Fatalf("mismatch detail does not name the confirmed address: %s", res.Detail)
	}
	if strings.Contains(res.Detail, "127.0.0.1:8787") {
		t.Fatalf("mismatch detail echoes the existing file's raw address: %s", res.Detail)
	}
	if after := readFileBytes(t, path); !bytes.Equal(before, after) {
		t.Fatalf("runner.json was rewritten despite the needs-action result")
	}

	// The matching address is recognized as the same instance.
	res = prepareInitServiceConfigInputs(context.Background(), req, fullInputs())
	mustReady(t, res)
	if after := readFileBytes(t, path); !bytes.Equal(before, after) {
		t.Fatalf("runner.json was rewritten on recognition")
	}
}

func TestPrepareConfigExistingInvalidServerJSONKeptUntouched(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "server.json")
	broken := []byte(`{"listen":"127.0.0.1:8787","unknown_field":true}`)
	if err := os.WriteFile(path, broken, 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{}))
	if !strings.Contains(res.Detail, "server.json") {
		t.Fatalf("detail does not name server.json: %s", res.Detail)
	}
	if after := readFileBytes(t, path); !bytes.Equal(broken, after) {
		t.Fatalf("broken server.json was rewritten")
	}
}

func TestPrepareConfigExistingInvalidRunnerJSONKeptUntouched(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "runner.json")
	broken := []byte(`{"server":"http://127.0.0.1:8787","bogus":1}`)
	if err := os.WriteFile(path, broken, 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := authConfigReq(t, root, newModeChoices(true, true, false))
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, fullInputs()))
	if !strings.Contains(res.Detail, "runner.json") {
		t.Fatalf("detail does not name runner.json: %s", res.Detail)
	}
	if after := readFileBytes(t, path); !bytes.Equal(broken, after) {
		t.Fatalf("broken runner.json was rewritten")
	}
}

func TestPrepareConfigMissingRoleCommandWritesNothing(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, false))
	in := fullInputs()
	delete(in.RoleCommands, "reviewer")
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, in))
	if !strings.Contains(res.Detail, "reviewer") {
		t.Fatalf("detail does not name the missing role: %s", res.Detail)
	}
	if _, err := os.Stat(filepath.Join(root, "runner.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runner.json must not be written when a role command is missing")
	}
}

func TestPrepareConfigMissingIntakeModelWritesNothing(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, true))
	in := fullInputs()
	in.IntakeModel = nil
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, in))
	if !strings.Contains(res.Detail, "Intake model command") {
		t.Fatalf("detail does not name the missing intake model: %s", res.Detail)
	}
	if _, err := os.Stat(filepath.Join(root, "intake.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("intake.json must not be written without a confirmed model command")
	}
}

func TestPrepareConfigInvalidIntakeModelRejectedBeforeWrite(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, true))
	in := fullInputs()
	in.IntakeModel = []string{"not-a-supported-cli", "-"}
	mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, in))
	if _, err := os.Stat(filepath.Join(root, "intake.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("intake.json must not be written when the model command fails admission")
	}
}

func TestPrepareConfigCredentialConflictReportedWithoutValues(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CV_SERVER_TOKEN", "same-secret")
	t.Setenv("CV_ADMIN_PASSWORD", "same-secret")
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{}))
	if !strings.Contains(res.Detail, "CV_SERVER_TOKEN") || !strings.Contains(res.Detail, "CV_ADMIN_PASSWORD") {
		t.Fatalf("conflict detail does not name both credentials: %s", res.Detail)
	}
	if strings.Contains(res.Detail, "same-secret") {
		t.Fatalf("conflict detail leaks the credential value: %s", res.Detail)
	}
}

func TestPrepareConfigDistinctCredentialsPass(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CV_SERVER_TOKEN", "token-a")
	t.Setenv("CV_ADMIN_PASSWORD", "password-b")
	t.Setenv("CV_INTAKE_TOKEN", "intake-c")
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	mustReady(t, prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{}))
}

func TestPrepareConfigCancelledContextReportsCancelled(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, true))
	res := prepareInitServiceConfigInputs(ctx, req, fullInputs())
	if res.Status != AuthCancelled {
		t.Fatalf("status = %s, want cancelled", res.Status)
	}
}

func commitIdentityRequest(t *testing.T, root string, withGit bool) AuthRequest {
	t.Helper()
	req := AuthRequest{Context: NewContext(root, newModeChoices(true, false, false))}
	if withGit {
		gitPath, err := exec.LookPath("git")
		if err != nil {
			t.Skip("no ambient git to anchor the verified-component fixture")
		}
		req.Results = []CheckResult{{Component: CompGit, Status: StatusReady, Resolved: filepath.Dir(gitPath)}}
	}
	return req
}

func initIdentityRepo(t *testing.T, root string) string {
	t.Helper()
	repo := filepath.Join(root, "demo")
	if out, err := exec.Command("git", "init", "-b", "main", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	return repo
}

func identityInputs(repo string) InitConfigInputs {
	in := fullInputs()
	in.FirstRepoPath = repo
	return in
}

func TestPrepareConfigCommitIdentityRepoLocalOnly(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	res := prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), identityInputs(repo))
	mustReady(t, res)

	name, err := exec.Command("git", "-C", repo, "config", "--local", "user.name").Output()
	if err != nil || strings.TrimSpace(string(name)) != "ClickVibe Init" {
		t.Fatalf("repo-local user.name = %q err=%v", string(name), err)
	}
	email, err := exec.Command("git", "-C", repo, "config", "--local", "user.email").Output()
	if err != nil || strings.TrimSpace(string(email)) != "init@example.invalid" {
		t.Fatalf("repo-local user.email = %q err=%v", string(email), err)
	}
}

func TestPrepareConfigCommitIdentityGlobalConfigUntouched(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	globalCfg := filepath.Join(root, "home", "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	res := prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), identityInputs(repo))
	mustReady(t, res)
	if _, err := os.Stat(globalCfg); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("global git config was written: %v", err)
	}
}

func TestPrepareConfigCommitIdentityWithoutGitNeedsAction(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, false), identityInputs(repo)))
	if !strings.Contains(res.Detail, "Git") {
		t.Fatalf("detail does not name the missing verified Git: %s", res.Detail)
	}
}

func TestPrepareConfigEmptyIdentityKeepsExisting(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	in := identityInputs(repo)
	in.CommitName, in.CommitEmail = "", ""
	if res := prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), in); res.Status != AuthReady {
		t.Fatalf("status = %s detail=%s", res.Status, res.Detail)
	}
	if out, err := exec.Command("git", "-C", repo, "config", "--local", "user.name").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Fatalf("identity written despite empty inputs: %s", out)
	}
}

func TestPrepareConfigCommitIdentityNotARepoNeedsAction(t *testing.T) {
	root := t.TempDir()
	notARepo := filepath.Join(root, "plain")
	if err := os.MkdirAll(notARepo, 0o755); err != nil {
		t.Fatal(err)
	}
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), identityInputs(notARepo)))
	if !strings.Contains(res.Detail, "plain") {
		t.Fatalf("detail does not name the failing project: %s", res.Detail)
	}
}

func TestPrepareConfigJoinIgnoresStaleServerJSON(t *testing.T) {
	root := t.TempDir()
	stale := []byte(`{"listen":"127.0.0.1:8787","unknown":true}`)
	if err := os.WriteFile(filepath.Join(root, "server.json"), stale, 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := authConfigReq(t, root, joinChoices())
	mustReady(t, prepareInitServiceConfigInputs(context.Background(), req, fullInputs()))
	if after := readFileBytes(t, filepath.Join(root, "server.json")); !bytes.Equal(stale, after) {
		t.Fatalf("join mode rewrote server.json")
	}
}

func TestPrepareConfigWrittenRunnerValidatesAgainstNodeRules(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, false))
	mustReady(t, prepareInitServiceConfigInputs(context.Background(), req, fullInputs()))
	cfg, err := node.LoadConfig(filepath.Join(root, "runner.json"))
	if err != nil {
		t.Fatalf("written runner.json is not strict-decodable: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("written runner.json fails node.Config.Validate: %v", err)
	}
}

func TestPrepareConfigFreshServerJSONDetailNamesPendingScaffold(t *testing.T) {
	root := t.TempDir()
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{})
	mustReady(t, res)
	if !strings.Contains(res.Detail, "scaffold") || !strings.Contains(res.Detail, "import the first repository") {
		t.Fatalf("fresh zero-project server.json is not reported as a pending scaffold: %s", res.Detail)
	}
}

func TestPrepareConfigRunnerUsesExistingCustomServerListen(t *testing.T) {
	root := t.TempDir()
	server := `{"listen":"127.0.0.1:9087","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","board":true,"projects":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(server), 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := authConfigReq(t, root, newModeChoices(true, true, true))
	res := prepareInitServiceConfigInputs(context.Background(), req, fullInputs())
	mustReady(t, res)
	rcfg, err := node.LoadConfig(filepath.Join(root, "runner.json"))
	if err != nil || rcfg.Server != "http://127.0.0.1:9087" {
		t.Fatalf("new runner.json must use the existing custom Server listen: %+v err=%v", rcfg, err)
	}
	icfg, err := intake.LoadConfig(filepath.Join(root, "intake.json"))
	if err != nil || icfg.Server != "http://127.0.0.1:9087" {
		t.Fatalf("intake.json must point at the existing custom Server listen: %+v err=%v", icfg, err)
	}
}

func TestPrepareConfigIntakeDefaultURLObesidesCustomListenNeedsAction(t *testing.T) {
	root := t.TempDir()
	server := `{"listen":"127.0.0.1:8787","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","board":true,"projects":[],"intake":{"url":"http://127.0.0.1:8788"}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(server), 0o644); err != nil {
		t.Fatal(err)
	}
	in := fullInputs()
	req, _ := authConfigReq(t, root, newModeChoices(true, true, true))
	if res := prepareInitServiceConfigInputs(context.Background(), req, in); res.Status != AuthReady {
		t.Fatalf("setup run: %s %s", res.Status, res.Detail)
	}
	// Move the actual Intake listen away from the default the Server names:
	// the mismatch must be reported even though one side is the default.
	path := filepath.Join(root, "intake.json")
	before := readFileBytes(t, path)
	icfg, err := intake.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	icfg.Listen = "127.0.0.1:9788"
	b, err := json.Marshal(icfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, in))
	if !strings.Contains(res.Detail, "intake.url") {
		t.Fatalf("detail does not name the intake endpoint mismatch: %s", res.Detail)
	}
	if after := readFileBytes(t, path); !bytes.Equal(before, after) && !bytes.Equal(after, b) {
		t.Fatalf("intake.json was rewritten despite the needs-action result")
	}
}

func TestPrepareConfigUnresolvedJoinAddressNeedsAction(t *testing.T) {
	root := t.TempDir()
	in := fullInputs()
	in.JoinServerURL = "http://no-such-host-name-xyz.invalid:8787"
	req, _ := authConfigReq(t, root, joinChoices())
	_ = mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, in))
	if _, err := os.Stat(filepath.Join(root, "runner.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runner.json must not be written for an unresolvable Server address")
	}
}

func TestWriteConfigJSONNeverReplacesExistingTarget(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "server.json")
	first := []byte(`{"listen":"127.0.0.1:8787"}` + "\n")
	if err := os.WriteFile(path, first, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeConfigJSON(context.Background(), path, map[string]string{"listen": "other"}); !errors.Is(err, errConfigAlreadyExists) {
		t.Fatalf("publish over an existing target must fail with errConfigAlreadyExists, got %v", err)
	}
	if after := readFileBytes(t, path); !bytes.Equal(first, after) {
		t.Fatalf("existing target was replaced")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

func TestPrepareConfigKeepsSymlinkedServerConfig(t *testing.T) {
	external := filepath.Join(t.TempDir(), "real-server.json")
	root := t.TempDir()
	doc := `{"listen":"127.0.0.1:8787","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","board":true,"projects":[]}` + "\n"
	if err := os.WriteFile(external, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "server.json")
	if err := os.Symlink(external, link); err != nil {
		t.Skipf("symlinks unavailable on this platform/account: %v", err)
	}
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{})
	mustReady(t, res)
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlinked server.json was replaced by a regular file: %v %v", fi, err)
	}
}

func TestPrepareConfigCommitIdentityRefusesDescendantPath(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), identityInputs(sub)))
	if !strings.Contains(res.Detail, "repository root") {
		t.Fatalf("detail does not name the repository-root rule: %s", res.Detail)
	}
	if out, err := exec.Command("git", "-C", repo, "config", "--local", "user.name").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Fatalf("parent repository configuration was written: %s", out)
	}
}

// A repository root reached through a symlink alias — a final component
// or a symlinked intermediate ancestor with the real repository directory
// behind it — receives the identity: git reports the physical root, and
// the check must compare directories, not path strings (Darwin /var →
// /private/var makes this systematic). Each alias performs a real write
// with its own distinct identity; a symlinked descendant stays refused and
// leaves the already-written identity untouched.
func TestPrepareConfigCommitIdentitySymlinkedRepoPathAccepted(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	// Final component: the alias itself names the repository root.
	final := filepath.Join(root, "alias")
	symlinkFixture(t, repo, final)
	// Intermediate component: an ancestor is the symlink; the repository
	// directory behind it is a real directory.
	via := filepath.Join(root, "link")
	symlinkFixture(t, root, via)
	mid := filepath.Join(via, "demo")
	for _, tc := range []struct {
		label, path string
	}{{"final-component alias", final}, {"intermediate-component alias", mid}} {
		in := identityInputs(tc.path)
		in.CommitName = "Alias " + tc.label
		in.CommitEmail = "alias@example.invalid"
		res := prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), in)
		mustReady(t, res)
		name, err := exec.Command("git", "-C", repo, "config", "--local", "user.name").Output()
		if err != nil || strings.TrimSpace(string(name)) != in.CommitName {
			t.Fatalf("%s: repo-local user.name = %q err=%v", tc.label, string(name), err)
		}
		email, err := exec.Command("git", "-C", repo, "config", "--local", "user.email").Output()
		if err != nil || strings.TrimSpace(string(email)) != in.CommitEmail {
			t.Fatalf("%s: repo-local user.email = %q err=%v", tc.label, string(email), err)
		}
	}
	// The descendant directory must exist before it is linked (Windows
	// cannot create a symlink to a missing target without privilege).
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	subAlias := filepath.Join(root, "subalias")
	symlinkFixture(t, filepath.Join(repo, "sub"), subAlias)
	refused := identityInputs(subAlias)
	refused.CommitName = "Must Not Land"
	refused.CommitEmail = "refused@example.invalid"
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), refused))
	if !strings.Contains(res.Detail, "repository root") {
		t.Fatalf("symlinked descendant must stay refused: %+v", res)
	}
	name, err := exec.Command("git", "-C", repo, "config", "--local", "user.name").Output()
	if err != nil || strings.TrimSpace(string(name)) != "Alias intermediate-component alias" {
		t.Fatalf("the refused descendant must not mutate the written identity: user.name = %q err=%v", string(name), err)
	}
}

func TestPrepareConfigCommitIdentityIgnoresInjectedGitEnv(t *testing.T) {
	root := t.TempDir()
	repo := initIdentityRepo(t, root)
	other := filepath.Join(root, "elsewhere.gitconfig")
	t.Setenv("GIT_DIR", root)
	t.Setenv("GIT_COMMON_DIR", root)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "injected-override")
	t.Setenv("GIT_CONFIG", other)
	res := prepareInitServiceConfigInputs(context.Background(), commitIdentityRequest(t, root, true), identityInputs(repo))
	mustReady(t, res)
	readEnv := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull}
	read := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Env = readEnv
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	name, err := read("-C", repo, "config", "--local", "user.name")
	if err != nil || name != "ClickVibe Init" {
		t.Fatalf("repo-local user.name = %q err=%v (injected env must not redirect the write)", name, err)
	}
	if _, err := os.Stat(other); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("injected GIT_CONFIG file was used: %v", err)
	}
}

func TestSanitizeGitEnvRemovesContextOverrides(t *testing.T) {
	t.Setenv("GIT_DIR", "somewhere")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.email")
	t.Setenv("GIT_CONFIG_VALUE_0", "injected@example.invalid")
	env := sanitizeGitEnv()
	joined := strings.Join(env, "\n")
	for _, key := range []string{"GIT_DIR=", "GIT_CONFIG_COUNT=", "GIT_CONFIG_KEY_0=", "GIT_CONFIG_VALUE_0="} {
		if strings.Contains(joined, key) {
			t.Fatalf("sanitized env still carries %s", key)
		}
	}
	if !strings.Contains(joined, "GIT_CONFIG_GLOBAL="+os.DevNull) || !strings.Contains(joined, "GIT_CONFIG_SYSTEM="+os.DevNull) {
		t.Fatalf("sanitized env does not pin global/system configuration to the empty device: %s", joined)
	}
}

// Any existing zero-project server.json (not only a fresh scaffold) reports
// the first-import prerequisite while still counting as prepared.
func TestPrepareConfigExistingZeroProjectServerReportsImportPrerequisite(t *testing.T) {
	root := t.TempDir()
	doc := `{"listen":"127.0.0.1:8787","admin":"admin","data_dir":"` + filepath.Join(root, "data") + `","board":true,"projects":[]}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{})
	mustReady(t, res)
	for _, want := range []string{"no projects yet", "import the first repository"} {
		if !strings.Contains(res.Detail, want) {
			t.Fatalf("zero-project server.json detail missing %q: %s", want, res.Detail)
		}
	}
}

// Arbitrary loader errors can quote untrusted config text or token-like
// values; the customer-facing result must reduce them to fixed categories.
func TestPrepareConfigRawLoaderErrorsNeverEchoConfigContent(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "known-env-token-secret")
	root := t.TempDir()
	sentinel := "sup3r-secret-token-value"
	doc := `{"listen":"127.0.0.1:8787","` + sentinel + `":true}`
	if err := os.WriteFile(filepath.Join(root, "server.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	req, _ := authConfigReq(t, root, newModeChoices(true, false, false))
	res := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req, InitConfigInputs{}))
	for _, secret := range []string{sentinel, "known-env-token-secret", "unknown field"} {
		if strings.Contains(res.Detail, secret) || strings.Contains(res.RecoveryHint, secret) {
			t.Fatalf("result leaks raw loader/config content %q: detail=%q hint=%q", secret, res.Detail, res.RecoveryHint)
		}
	}
	if !strings.Contains(res.Detail, "unknown or misspelled field") {
		t.Fatalf("fixed loader category missing: %s", res.Detail)
	}

	root2 := t.TempDir()
	doc2 := `{"listen":` + `"` + sentinel + `"` + `,"unknown":"` + sentinel + `"}`
	if err := os.WriteFile(filepath.Join(root2, "server.json"), []byte(doc2), 0o644); err != nil {
		t.Fatal(err)
	}
	req2, _ := authConfigReq(t, root2, newModeChoices(true, false, false))
	res2 := mustNeedsAction(t, prepareInitServiceConfigInputs(context.Background(), req2, InitConfigInputs{}))
	if strings.Contains(res2.Detail, sentinel) || strings.Contains(res2.RecoveryHint, sentinel) {
		t.Fatalf("second raw loader error leaked content: %+v", res2)
	}
}
