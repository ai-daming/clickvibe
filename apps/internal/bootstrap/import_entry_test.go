// Tests for the first-repository import phase (Issue #1028): preview and
// explicit confirmation before persistence, atomic idempotent registration,
// recognition of already configured projects without a second confirmation
// or a reset adoption boundary, and the failure paths for unusable
// repositories and colliding project names.
package bootstrap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// importFixture prepares one install root with a start-pending server.json
// scaffold (no projects) and the verified-Git results, exactly as the
// pre-ready and configuration steps leave them.
type importFixture struct {
	root       string
	repo       string
	pctx       *PostReadyContext
	serverPath string
}

func newImportFixture(t *testing.T) *importFixture {
	t.Helper()
	results := gitResults(t)
	root := t.TempDir()
	serverPath := filepath.Join(root, "server.json")
	doc := `{"listen": "127.0.0.1:8787", "data_dir": "` + filepath.Join(root, "data") + `", "projects": []}`
	if err := os.WriteFile(serverPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	return &importFixture{
		root:       root,
		repo:       localRepo(t),
		pctx:       NewPostReadyContext(NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}}), results),
		serverPath: serverPath,
	}
}

// runImport runs importEntry with the given scripted answers and returns
// the result plus everything the entry printed.
func runImport(t *testing.T, f *importFixture, repo, answers string) (StepResult, string) {
	t.Helper()
	var out bytes.Buffer
	term := NewTerminal(strings.NewReader(answers), &out)
	res := importEntry(context.Background(), f.pctx, term, repo)
	return res, out.String()
}

func readServerJSON(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A confirmed local import registers the project exactly once, with the
// derived target branch, and reports ready with its project name.
func TestImportEntryRegistersConfirmedLocalProject(t *testing.T) {
	f := newImportFixture(t)
	res, out := runImport(t, f, f.repo, "\ny\n")
	if res.Status != StatusReady || res.Project != "repo" {
		t.Fatalf("want ready with project repo, got %+v\n%s", res, out)
	}
	if !strings.Contains(out, "First repository import preview") || !strings.Contains(out, "history scope") {
		t.Fatalf("the preview with target branch, label and history scope must be shown:\n%s", out)
	}
	cfg := mustLoadConfig(t, f.serverPath)
	if len(cfg.Projects) != 1 {
		t.Fatalf("want exactly one registered project, got %d", len(cfg.Projects))
	}
	pr := cfg.Projects[0]
	if pr.Kind != "local" || pr.Path != f.repo || pr.Base == "" || pr.Manual {
		t.Fatalf("unexpected registered project: %+v", pr)
	}
}

// The confirmed trial records the exact trial issue in the published
// project entry: no branch-wide manual approval is registered, the entry
// names the trial, and the history boundary lands in the data directory
// before the configuration changes. No separate trial record exists.
func TestImportEntryTrialRecordsExactIssue(t *testing.T) {
	f := newImportFixture(t)
	if _, e := accessCommand(context.Background(), f.pctx.Results[0].Resolved, "git",
		"-C", f.repo, "remote", "add", "origin", "https://github.com/acme/demo.git"); e != nil {
		t.Skip("git unusable in this environment")
	}
	// A real clone carries refs/remotes/origin/HEAD pointing at the remote
	// default branch (#1165); the fixture mimics that instead of relying on
	// the checked-out local branch.
	if br, e := accessCommand(context.Background(), f.pctx.Results[0].Resolved, "git",
		"-C", f.repo, "symbolic-ref", "--short", "HEAD"); e != nil {
		t.Skip("git unusable in this environment")
	} else if _, e := accessCommand(context.Background(), f.pctx.Results[0].Resolved, "git",
		"-C", f.repo, "symbolic-ref", "refs/remotes/origin/HEAD",
		"refs/remotes/origin/"+strings.TrimSpace(br)); e != nil {
		t.Skip("git unusable in this environment")
	}
	f.pctx.Results = append(f.pctx.Results, fakeGHResult(t))
	res, out := runImport(t, f, f.repo, "y\n7\ny\n")
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v\n%s", res, out)
	}
	pr := mustLoadConfig(t, f.serverPath).Projects[0]
	if pr.Manual {
		t.Fatalf("the trial must never register branch-wide manual approval: %+v", pr)
	}
	if pr.TrialIssueID != "7" {
		t.Fatalf("the confirmed trial must record the exact issue in the published entry: %+v", pr)
	}
	if _, err := os.Stat(filepath.Join(f.root, "data", "trial-"+enrollmentHash(pr.Name, pr.Path, pr.Repo))); !os.IsNotExist(err) {
		t.Fatalf("no separate trial record may exist; the entry carries the trial (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "data", "enrolled-"+enrollmentHash(pr.Name, pr.Path, pr.Repo))); err != nil {
		t.Fatalf("the confirmed import must record the history boundary: %v", err)
	}
}

// fakeGHResult installs a fake gh executable that answers one issue and
// reports it as this run's verified hosting tool.
func fakeGHResult(t *testing.T) CheckResult {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho '{\"number\": 7, \"state\": \"open\", \"title\": \"Trial\", \"labels\": [{\"name\": \"clickvibe\"}]}'\n"
	if err := os.WriteFile(filepath.Join(dir, toolExeName("gh", hostGOOS)), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return CheckResult{Component: CompHostingTool, Status: StatusReady, Resolved: dir}
}

// A #1020 check suggestion is adopted only on its own confirmation.
func TestImportEntryCheckSuggestionAdoptedOnlyOnConfirmation(t *testing.T) {
	f := newImportFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, "package.json"),
		[]byte(`{"name":"demo","scripts":{"test":"node test.js"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Decline the suggestion, confirm the adoption: no check is registered.
	res, out := runImport(t, f, f.repo, "\nn\ny\n")
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v\n%s", res, out)
	}
	if !strings.Contains(out, "npm test") || !strings.Contains(out, "package.json scripts.test") {
		t.Fatalf("the suggestion must be shown with its file provenance:\n%s", out)
	}
	if checks := mustLoadConfig(t, f.serverPath).Projects[0].Checks; len(checks) != 0 {
		t.Fatalf("a declined suggestion must not be registered: %v", checks)
	}

	// Accept the suggestion: it becomes a configured check.
	f2 := newImportFixture(t)
	if err := os.WriteFile(filepath.Join(f2.repo, "package.json"),
		[]byte(`{"name":"demo","scripts":{"test":"node test.js"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, _ := runImport(t, f2, f2.repo, "\ny\ny\n")
	if res2.Status != StatusReady {
		t.Fatalf("want ready, got %+v", res2)
	}
	checks := mustLoadConfig(t, f2.serverPath).Projects[0].Checks
	if len(checks) != 1 || strings.Join(checks[0], " ") != "npm test" {
		t.Fatalf("the confirmed suggestion must be registered as a check: %v", checks)
	}
}

// An unconfirmed preview registers nothing.
func TestImportEntryWithoutConfirmationChangesNothing(t *testing.T) {
	f := newImportFixture(t)
	before := readServerJSON(t, f.serverPath)
	res, _ := runImport(t, f, f.repo, "\n\n")
	if res.Status != StatusMissing {
		t.Fatalf("want missing without confirmation, got %+v", res)
	}
	if after := readServerJSON(t, f.serverPath); !bytes.Equal(before, after) {
		t.Fatalf("an unconfirmed import must not touch server.json")
	}
}

// Re-entering after a completed import recognizes the persisted project
// without asking anything again and leaves the file byte-identical.
func TestImportEntryReentryRecognizesPersistedProject(t *testing.T) {
	f := newImportFixture(t)
	if res, _ := runImport(t, f, f.repo, "\ny\n"); res.Status != StatusReady {
		t.Fatalf("initial import failed: %+v", res)
	}
	before := readServerJSON(t, f.serverPath)
	res, out := runImport(t, f, f.repo, "")
	if res.Status != StatusReady || res.Project != "repo" {
		t.Fatalf("re-entry must recognize the project, got %+v\n%s", res, out)
	}
	if strings.Contains(out, "Adopt") {
		t.Fatalf("re-entry must not ask for a second confirmation:\n%s", out)
	}
	if after := readServerJSON(t, f.serverPath); !bytes.Equal(before, after) {
		t.Fatalf("re-entry must not rewrite server.json")
	}
}

// An existing adoption boundary is kept unchanged and reported, never reset.
func TestImportEntryKeepsExistingEnrollmentBoundary(t *testing.T) {
	f := newImportFixture(t)
	if res, _ := runImport(t, f, f.repo, "\ny\n"); res.Status != StatusReady {
		t.Fatalf("initial import failed: %+v", res)
	}
	pr := mustLoadConfig(t, f.serverPath).Projects[0]
	if err := os.MkdirAll(filepath.Join(f.root, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Join(f.root, "data"), "enrolled-"+enrollmentHash(pr.Name, pr.Path, pr.Repo))
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second).Format(time.RFC3339)
	body := `{"enrolled_at": "` + at + `"}`
	if err := os.WriteFile(marker, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	res, out := runImport(t, f, f.repo, "")
	if res.Status != StatusReady || !strings.Contains(out, at) {
		t.Fatalf("re-entry must show the existing boundary %s, got %+v\n%s", at, res, out)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != body {
		t.Fatalf("the enrollment marker must be kept unchanged (err=%v, body=%q)", err, data)
	}
}

// A GitHub checkout derives kind, owner/name and the default adoption label.
func TestImportEntryGitHubCheckoutDerivesRepoAndLabel(t *testing.T) {
	f := newImportFixture(t)
	if _, e := accessCommand(context.Background(), f.pctx.Results[0].Resolved, "git",
		"-C", f.repo, "remote", "add", "origin", "https://github.com/acme/demo.git"); e != nil {
		t.Skip("git unusable in this environment")
	}
	// A real clone carries refs/remotes/origin/HEAD pointing at the remote
	// default branch (#1165); the fixture mimics that instead of relying on
	// the checked-out local branch.
	if br, e := accessCommand(context.Background(), f.pctx.Results[0].Resolved, "git",
		"-C", f.repo, "symbolic-ref", "--short", "HEAD"); e != nil {
		t.Skip("git unusable in this environment")
	} else if _, e := accessCommand(context.Background(), f.pctx.Results[0].Resolved, "git",
		"-C", f.repo, "symbolic-ref", "refs/remotes/origin/HEAD",
		"refs/remotes/origin/"+strings.TrimSpace(br)); e != nil {
		t.Skip("git unusable in this environment")
	}
	res, out := runImport(t, f, f.repo, "\ny\n")
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v\n%s", res, out)
	}
	pr := mustLoadConfig(t, f.serverPath).Projects[0]
	if pr.Kind != "github" || pr.Repo != "acme/demo" || pr.RequiredLabel != defaultAdoptionLabel {
		t.Fatalf("unexpected github project: %+v", pr)
	}
	if pr.AllNewIssues {
		t.Fatalf("the import must never enable all_new_issues: %+v", pr)
	}
}

// Failure paths: unusable repository, colliding name, missing repository.
func TestImportEntryFailurePaths(t *testing.T) {
	f := newImportFixture(t)
	plain := filepath.Join(f.root, "plain")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	if res, _ := runImport(t, f, plain, "y"); res.Status != StatusFailed ||
		!strings.Contains(res.Detail, "could not be used") {
		t.Fatalf("want failed for a non-repository path, got %+v", res)
	}
	if res, _ := runImport(t, f, "", ""); res.Status != StatusMissing {
		t.Fatalf("want missing for an empty repository, got %+v", res)
	}
	if res, _ := runImport(t, f, "acme/demo", ""); res.Status != StatusMissing {
		t.Fatalf("want missing for a bare owner/name without a checkout, got %+v", res)
	}

	// A configured project holding the derived name for a different
	// repository is a collision, never a silent replace.
	f2 := newImportFixture(t)
	other := filepath.Join(t.TempDir(), "repo")
	doc := `{"listen": "127.0.0.1:8787", "data_dir": "` + filepath.Join(f2.root, "data") +
		`", "projects": [{"name": "repo", "kind": "local", "path": "` + other + `", "base": "main"}]}`
	if err := os.WriteFile(f2.serverPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _ := runImport(t, f2, f2.repo, "y"); res.Status != StatusFailed ||
		!strings.Contains(res.Detail, "already uses the name") {
		t.Fatalf("want failed for a name collision, got %+v", res)
	}
}

// A missing or unusable server.json is refused, never recreated.
func TestImportEntryRefusesUnusableServerConfig(t *testing.T) {
	f := newImportFixture(t)
	if err := os.WriteFile(f.serverPath, []byte(`{"projects": [], "unknown_field": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, _ := runImport(t, f, f.repo, "y")
	if res.Status != StatusFailed || !strings.Contains(res.Detail, "server.json") {
		t.Fatalf("want failed for an unusable server.json, got %+v", res)
	}
	if err := os.Remove(f.serverPath); err != nil {
		t.Fatal(err)
	}
	res, _ = runImport(t, f, f.repo, "y")
	if res.Status != StatusFailed {
		t.Fatalf("want failed without server.json, got %+v", res)
	}
}

func mustLoadConfig(t *testing.T, path string) servercfg.Config {
	t.Helper()
	cfg, err := servercfg.Load(path)
	if err != nil {
		t.Fatalf("server.json must re-validate after import: %v", err)
	}
	return cfg
}
