// Config publication tests for the first-import registration (Issue #1028):
// concurrent changes to server.json are serialized and compared against the
// confirmed identity and scope instead of being lost by a reload+rename,
// and a failed history-boundary write keeps the configuration unchanged.
package bootstrap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

func servercfgLoadForTest(path string) (servercfg.Config, error) {
	return servercfg.Load(path)
}

// A concurrent writer holding the publication lock lands its change before
// the import writes: the import serializes on the same lock, so the
// concurrent project survives the registration untouched.
func TestRegisterSerializesWithConcurrentConfigChange(t *testing.T) {
	f := newImportFixture(t)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		unlock, err := acquireFileLock(context.Background(), f.serverPath+".lock", time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		cfg, err := servercfgLoadForTest(f.serverPath)
		if err != nil {
			unlock.Close()
			t.Error(err)
			return
		}
		cfg.Projects = append(cfg.Projects, fakeExtraProject(f.root))
		doc, err := registerDocument(f.serverPath, cfg)
		if err != nil {
			unlock.Close()
			t.Error(err)
			return
		}
		if err := updateConfigJSON(context.Background(), f.serverPath, doc); err != nil {
			unlock.Close()
			t.Error(err)
			return
		}
		time.Sleep(50 * time.Millisecond)
		unlock.Close()
	}()
	res, out := runImport(t, f, f.repo, "\ny\n")
	wg.Wait()
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v\n%s", res, out)
	}
	cfg := mustLoadConfig(t, f.serverPath)
	var names []string
	for _, pr := range cfg.Projects {
		names = append(names, pr.Name)
	}
	if len(cfg.Projects) != 2 || !contains(names, "extra") || !contains(names, "repo") {
		t.Fatalf("the concurrent project must survive the registration: %v", names)
	}
}

// A concurrent registration of the same repository under the same name with
// a different scope is a conflict, never a silent ready. The race reaches
// registerProject directly: importEntry's recognition only matches the
// identical entry, so a scope change between preview and write must be
// refused here.
func TestRegisterRefusesSameNameWithDifferentScope(t *testing.T) {
	f := newImportFixture(t)
	doc := `{"listen": "127.0.0.1:8787", "data_dir": "` + filepath.Join(f.root, "data") +
		`", "projects": [{"name": "repo", "kind": "local", "path": "` + f.repo + `", "base": "other"}]}`
	if err := os.WriteFile(f.serverPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	before := readServerJSON(t, f.serverPath)
	res := registerProject(context.Background(), f.serverPath, gitResults(t)[0].Resolved,
		importPreview{name: "repo", kind: "local", checkout: f.repo, base: "main"}, time.Now().UTC())
	if res.Status != StatusFailed || !strings.Contains(res.Detail, "different scope") {
		t.Fatalf("want failed for a different confirmed scope, got %+v", res)
	}
	if after := readServerJSON(t, f.serverPath); !bytes.Equal(before, after) {
		t.Fatalf("a refused registration must not touch server.json")
	}
}

// The same repository configured under another name is a conflict: one
// repository is never configured twice. The race reaches registerProject
// directly; importEntry's recognition would short-circuit earlier.
func TestRegisterRefusesSameRepositoryUnderAnotherName(t *testing.T) {
	f := newImportFixture(t)
	doc := `{"listen": "127.0.0.1:8787", "data_dir": "` + filepath.Join(f.root, "data") +
		`", "projects": [{"name": "twin", "kind": "local", "path": "` + f.repo + `", "base": "main"}]}`
	if err := os.WriteFile(f.serverPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	res := registerProject(context.Background(), f.serverPath, gitResults(t)[0].Resolved,
		importPreview{name: "repo", kind: "local", checkout: f.repo, base: "main"}, time.Now().UTC())
	if res.Status != StatusFailed || !strings.Contains(res.Detail, "already uses this repository") {
		t.Fatalf("want failed for a duplicate repository, got %+v", res)
	}
}

// A failed history-boundary write keeps the previous configuration intact.
func TestRegisterFailureKeepsConfigUnchanged(t *testing.T) {
	f := newImportFixture(t)
	// The data directory path is occupied by a file, so the boundary record
	// cannot be written.
	if err := os.WriteFile(filepath.Join(f.root, "data"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := readServerJSON(t, f.serverPath)
	res, _ := runImport(t, f, f.repo, "\ny\n")
	if res.Status != StatusFailed || !strings.Contains(res.Detail, "data directory") {
		t.Fatalf("want failed on the boundary write, got %+v", res)
	}
	if after := readServerJSON(t, f.serverPath); !bytes.Equal(before, after) {
		t.Fatalf("a failed boundary write must keep server.json unchanged")
	}
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func fakeExtraProject(root string) (out protocol.Project) {
	return protocol.Project{Name: "extra", Kind: "local", Path: filepath.Join(root, "extra"), Base: "main"}
}

// An enrollment marker a previous interrupted run already wrote stays
// authoritative: the registration keeps its recorded instant, never
// advances the boundary, and publishes the confirmed trial in the project
// entry itself — no separate trial record exists.
func TestRegisterKeepsRecordedBoundaryAndPublishesTrialInEntry(t *testing.T) {
	f := newImportFixture(t)
	dataDir := filepath.Join(f.root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dataDir, "enrolled-"+enrollmentHash("repo", f.repo, ""))
	earlier := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	body := `{"enrolled_at": "` + earlier.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	res := registerProject(context.Background(), f.serverPath, gitResults(t)[0].Resolved,
		importPreview{name: "repo", kind: "local", checkout: f.repo, base: "main", trial: true, trialID: "7"},
		time.Now().UTC())
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v", res)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != body {
		t.Fatalf("the recorded boundary must be kept exactly (err=%v, body=%q)", err, data)
	}
	pr := mustLoadConfig(t, f.serverPath).Projects[0]
	if pr.TrialIssueID != "7" {
		t.Fatalf("the trial must be published in the project entry: %+v", pr)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "trial-"+enrollmentHash(pr.Name, pr.Path, pr.Repo))); !os.IsNotExist(err) {
		t.Fatalf("no separate trial record may exist (err=%v)", err)
	}
}

// A re-registration of the same confirmed identity with a different trial
// is a scope conflict: the one-trial authorization never widens on a
// re-run, it is refused.
func TestRegisterRefusesChangedTrialOnReRun(t *testing.T) {
	f := newImportFixture(t)
	res := registerProject(context.Background(), f.serverPath, gitResults(t)[0].Resolved,
		importPreview{name: "repo", kind: "local", checkout: f.repo, base: "main", trial: true, trialID: "7"},
		time.Now().UTC())
	if res.Status != StatusReady {
		t.Fatalf("want ready, got %+v", res)
	}
	before := readServerJSON(t, f.serverPath)
	res = registerProject(context.Background(), f.serverPath, gitResults(t)[0].Resolved,
		importPreview{name: "repo", kind: "local", checkout: f.repo, base: "main", trial: true, trialID: "8"},
		time.Now().UTC())
	if res.Status != StatusFailed || !strings.Contains(res.Detail, "different scope") {
		t.Fatalf("a changed trial must be refused, got %+v", res)
	}
	if after := readServerJSON(t, f.serverPath); !bytes.Equal(before, after) {
		t.Fatalf("a refused re-run must not touch server.json")
	}
}
