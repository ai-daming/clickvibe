package server

// Issue #847: the read-only delivery-rule preview must reproduce exactly the
// delivery gate's judgment for a verifiable candidate — manual, protected
// target branch, protected-path hit or miss, and automatic — and degrade to
// unknown with a bounded cause whenever the candidate cannot be verified.
// The preview never writes anything; the endpoint is GET-only.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// previewRepo builds a small local repository whose target branch carries
// AGENTS.md, so candidates can touch protected or ordinary paths.
func previewRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitTest(t, dir, "init", "--template=", "-b", "main")
	writeWorkFile(t, dir, "AGENTS.md", "policy\n")
	gitTest(t, dir, "add", "AGENTS.md")
	gitTest(t, dir, "commit", "-m", "base")
	return dir
}

// previewCommit records a one-file change on a detached chain and returns
// the new tip; the target branch refs/heads/main stays untouched.
func previewCommit(t *testing.T, dir, parent, file, content string) string {
	t.Helper()
	if i := strings.LastIndex(file, "/"); i > 0 {
		if err := os.MkdirAll(filepath.Join(dir, file[:i]), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeWorkFile(t, dir, file, content)
	gitTest(t, dir, "add", file)
	tree := gitTest(t, dir, "write-tree")
	tip := gitTest(t, dir, "commit-tree", tree, "-p", parent, "-m", "change "+file)
	// Each chain builds its own tree; the shared worktree index is reset so
	// the next chain never inherits the previous files.
	gitTest(t, dir, "reset", "-q")
	return tip
}

func previewGet(t *testing.T, h http.Handler, query string) (*httptest.ResponseRecorder, approvalPreviewView) {
	t.Helper()
	r := httptest.NewRequest("GET", "/api/approval/preview"+query, nil)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var v approvalPreviewView
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("preview JSON: %v — %s", err, w.Body.String())
		}
	}
	return w, v
}

func TestApprovalPreview847(t *testing.T) {
	t.Parallel()
	dir := previewRepo(t)
	base := gitTest(t, dir, "rev-parse", "refs/heads/main")
	// One independent chain per scenario, all off the same baseline, so a
	// candidate's diff contains exactly its own file change.
	ordinary := previewCommit(t, dir, base, "docs/note.md", "note\n")
	unrelated := previewCommit(t, dir, base, "notes/x.md", "x\n")
	hit := previewCommit(t, dir, base, "AGENTS.md", "changed policy\n")

	mk := func(name string, mutate func(*p.Project)) p.Project {
		pr := p.Project{Name: name, Kind: "local", Path: dir, Base: "main"}
		if mutate != nil {
			mutate(&pr)
		}
		return pr
	}
	branchBase := gitTest(t, dir, "rev-parse", "refs/heads/main")
	projects := []p.Project{
		mk("manual", func(pr *p.Project) { pr.Manual = true }),
		mk("protected-branch", func(pr *p.Project) {
			pr.Base = "release/1.0"
			pr.ProtectedBranches = []string{"release/*"}
			pr.ProtectedPaths = []string{"AGENTS.md"}
		}),
		mk("paths-hit", func(pr *p.Project) { pr.ProtectedPaths = []string{"AGENTS.md"} }),
		mk("paths-miss", func(pr *p.Project) { pr.ProtectedPaths = []string{"docs/**"} }),
		mk("auto", nil),
		mk("badpath", func(pr *p.Project) { pr.ProtectedPaths = []string{"AGENTS.md", "[bad"} }),
	}
	hosts := map[string]p.Host{}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: branchBase}
	for _, pr := range projects {
		hosts[pr.Name] = f
	}
	s, err := New(t.TempDir(), projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})

	type want struct {
		code      int
		mode      string
		wide      bool
		reasonSub string
		hits      []string
		errSub    string
	}
	cases := []struct {
		project string
		query   string
		want    want
	}{
		{"manual", "?project=manual&head=" + ordinary + "&base=" + base,
			want{200, "manual", true, "全局人工审批", nil, ""}},
		{"protected-branch", "?project=protected-branch&head=" + ordinary + "&base=" + base,
			want{200, "branch", true, "保护分支", nil, ""}},
		{"paths-hit", "?project=paths-hit&head=" + hit + "&base=" + base,
			want{200, "paths", false, "受保护路径", []string{"AGENTS.md"}, ""}},
		{"paths-miss", "?project=paths-miss&head=" + unrelated + "&base=" + base,
			want{200, "auto", false, "无需人工审批", nil, ""}},
		{"auto", "?project=auto&head=" + hit + "&base=" + base,
			want{200, "auto", false, "未设置", nil, ""}},
		{"badpath", "?project=badpath&head=" + ordinary + "&base=" + base,
			want{200, "unknown", false, "", nil, "保护路径规则无效"}},
	}
	for _, c := range cases {
		w, v := previewGet(t, h, c.query)
		if w.Code != c.want.code {
			t.Fatalf("%s: code = %d, want %d — %s", c.project, w.Code, c.want.code, w.Body.String())
		}
		if v.Mode != c.want.mode {
			t.Fatalf("%s: mode = %q, want %q (%s)", c.project, v.Mode, c.want.mode, w.Body.String())
		}
		if v.BranchWide != c.want.wide {
			t.Fatalf("%s: branch_wide = %v, want %v", c.project, v.BranchWide, c.want.wide)
		}
		if !strings.Contains(v.Reason, c.want.reasonSub) {
			t.Fatalf("%s: reason = %q, want substring %q", c.project, v.Reason, c.want.reasonSub)
		}
		if v.TargetBranch != "main" && v.TargetBranch != "release/1.0" {
			t.Fatalf("%s: target branch %q leaks configuration", c.project, v.TargetBranch)
		}
		if len(v.ProtectedPathsHit) != len(c.want.hits) {
			t.Fatalf("%s: hits = %v, want %v", c.project, v.ProtectedPathsHit, c.want.hits)
		}
		for i, hitPath := range c.want.hits {
			if v.ProtectedPathsHit[i] != hitPath {
				t.Fatalf("%s: hits = %v, want %v", c.project, v.ProtectedPathsHit, c.want.hits)
			}
		}
		if c.want.errSub == "" {
			if v.Error != nil {
				t.Fatalf("%s: unexpected error %q", c.project, *v.Error)
			}
		} else if v.Error == nil || !strings.Contains(*v.Error, c.want.errSub) {
			t.Fatalf("%s: error = %v, want substring %q", c.project, v.Error, c.want.errSub)
		}
	}

	// A candidate the gate cannot verify (head equals the baseline, an
	// unrelated history, or a broken revision) never reads as automatic.
	wz, _ := previewGet(t, h, "?project=paths-miss&head=zzzz&base="+base)
	if wz.Code != http.StatusUnprocessableEntity {
		t.Fatalf("broken revision: code = %d, want 422", wz.Code)
	}
	for _, q := range []string{
		"?project=paths-miss&head=" + base + "&base=" + base,
		"?project=paths-miss&head=" + ordinary + "&base=" + hit,
	} {
		w, v := previewGet(t, h, q)
		if w.Code != 200 {
			t.Fatalf("%s: code = %d, want 200 — %s", q, w.Code, w.Body.String())
		}
		if v.Mode != "unknown" || v.Error == nil {
			t.Fatalf("%s: unverifiable candidate must be unknown with cause: %+v", q, v)
		}
	}

	// Bad requests fail loudly instead of guessing.
	if w, _ := previewGet(t, h, "?project=missing&head="+ordinary+"&base="+base); w.Code != http.StatusNotFound {
		t.Fatalf("unknown project: code = %d, want 404", w.Code)
	}
	if w, _ := previewGet(t, h, "?project=auto&head=nothex&base="+base); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid revision: code = %d, want 422", w.Code)
	}
	// The preview must not move the target branch or write any ref.
	if got := gitTest(t, dir, "rev-parse", "refs/heads/main"); got != base {
		t.Fatalf("preview moved the target branch: %s, want %s", got, base)
	}
}

// TestApprovalPreviewComparison847 covers the scenario-15 control: the
// hypothetical 自动 / 按规则 / 全部人工 trials for one verified candidate,
// computed from in-memory copies only, with no configured patterns stated
// explicitly and unverifiable candidates never reading as automatic.
func TestApprovalPreviewComparison847(t *testing.T) {
	t.Parallel()
	dir := previewRepo(t)
	base := gitTest(t, dir, "rev-parse", "refs/heads/main")
	hit := previewCommit(t, dir, base, "AGENTS.md", "changed policy\n")
	ordinary := previewCommit(t, dir, base, "docs/note.md", "note\n")

	mk := func(name string, mutate func(*p.Project)) p.Project {
		pr := p.Project{Name: name, Kind: "local", Path: dir, Base: "main"}
		if mutate != nil {
			mutate(&pr)
		}
		return pr
	}
	projects := []p.Project{
		mk("paths-hit", func(pr *p.Project) { pr.ProtectedPaths = []string{"AGENTS.md"} }),
		mk("no-rules", nil),
		mk("release-branch", func(pr *p.Project) {
			pr.Base = "release/1.0"
			pr.ProtectedBranches = []string{"release/*"}
			pr.ProtectedPaths = []string{"AGENTS.md"}
		}),
		mk("badpath", func(pr *p.Project) { pr.ProtectedPaths = []string{"AGENTS.md", "[bad"} }),
		mk("manual-project", func(pr *p.Project) { pr.Manual = true }),
	}
	hosts := map[string]p.Host{}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: base}
	for _, pr := range projects {
		hosts[pr.Name] = f
	}
	s, err := New(t.TempDir(), projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})

	expect := func(trial approvalTrialView, mode string, wide bool, reasonSub, errSub string, hits ...string) {
		t.Helper()
		if trial.Mode != mode || trial.BranchWide != wide {
			t.Fatalf("trial mode = %q wide=%v, want %q wide=%v", trial.Mode, trial.BranchWide, mode, wide)
		}
		if reasonSub != "" && !strings.Contains(trial.Reason, reasonSub) {
			t.Fatalf("trial reason = %q, want substring %q", trial.Reason, reasonSub)
		}
		if len(trial.ProtectedPathsHit) != len(hits) {
			t.Fatalf("trial hits = %v, want %v", trial.ProtectedPathsHit, hits)
		}
		for i, want := range hits {
			if trial.ProtectedPathsHit[i] != want {
				t.Fatalf("trial hits = %v, want %v", trial.ProtectedPathsHit, hits)
			}
		}
		if errSub == "" {
			if trial.Error != nil {
				t.Fatalf("unexpected trial error %q", *trial.Error)
			}
		} else if trial.Error == nil || !strings.Contains(*trial.Error, errSub) {
			t.Fatalf("trial error = %v, want substring %q", trial.Error, errSub)
		}
	}
	check := func(query string, auto, rules, manual func(approvalTrialView)) approvalPreviewView {
		t.Helper()
		w, v := previewGet(t, h, query)
		if w.Code != 200 || v.Comparison == nil {
			t.Fatalf("%s: code=%d comparison=%v — %s", query, w.Code, v.Comparison, w.Body.String())
		}
		auto(v.Comparison.Auto)
		rules(v.Comparison.Rules)
		manual(v.Comparison.Manual)
		return v
	}

	// paths-hit project, protected candidate: rules hits, auto clears, manual gates all.
	v := check("?project=paths-hit&head="+hit+"&base="+base,
		func(x approvalTrialView) { expect(x, "auto", false, "假设自动", "") },
		func(x approvalTrialView) { expect(x, "paths", false, "假设按规则", "", "AGENTS.md") },
		func(x approvalTrialView) { expect(x, "manual", true, "假设全部人工", "") },
	)
	// The effective judgment stays separate from the trials.
	if v.Mode != "paths" {
		t.Fatalf("effective mode = %q, want paths", v.Mode)
	}

	// An ordinary candidate under the same rules matches nothing.
	check("?project=paths-hit&head="+ordinary+"&base="+base,
		func(x approvalTrialView) { expect(x, "auto", false, "", "") },
		func(x approvalTrialView) { expect(x, "auto", false, "未命中受保护路径", "") },
		func(x approvalTrialView) { expect(x, "manual", true, "", "") },
	)

	// A project with no configured patterns says so explicitly in the rules trial.
	check("?project=no-rules&head="+hit+"&base="+base,
		func(x approvalTrialView) { expect(x, "auto", false, "", "") },
		func(x approvalTrialView) { expect(x, "auto", false, "未配置保护分支与保护路径规则", "") },
		func(x approvalTrialView) { expect(x, "manual", true, "", "") },
	)

	// The rules trial keeps the project's own protected-branch patterns.
	check("?project=release-branch&head="+ordinary+"&base="+base,
		func(x approvalTrialView) { expect(x, "auto", false, "", "") },
		func(x approvalTrialView) { expect(x, "branch", true, "命中保护分支", "") },
		func(x approvalTrialView) { expect(x, "manual", true, "", "") },
	)

	// A malformed pattern only degrades the trials that need it.
	check("?project=badpath&head="+ordinary+"&base="+base,
		func(x approvalTrialView) { expect(x, "auto", false, "", "") },
		func(x approvalTrialView) { expect(x, "unknown", false, "", "保护路径规则无效") },
		func(x approvalTrialView) { expect(x, "manual", true, "", "") },
	)

	// The effective manual rule stays visible while the auto trial clears it.
	check("?project=manual-project&head="+ordinary+"&base="+base,
		func(x approvalTrialView) { expect(x, "auto", false, "", "") },
		func(x approvalTrialView) { expect(x, "auto", false, "", "") },
		func(x approvalTrialView) { expect(x, "manual", true, "", "") },
	)

	// An unverifiable candidate leaves every trial unknown with the cause.
	w, v := previewGet(t, h, "?project=paths-hit&head="+base+"&base="+base)
	if w.Code != 200 || v.Comparison == nil || v.Mode != "unknown" {
		t.Fatalf("unverified: code=%d mode=%q — %s", w.Code, v.Mode, w.Body.String())
	}
	for key, trial := range map[string]approvalTrialView{
		"auto": v.Comparison.Auto, "rules": v.Comparison.Rules, "manual": v.Comparison.Manual,
	} {
		if trial.Mode != "unknown" || trial.Error == nil || !strings.Contains(*trial.Error, "候选无法核实") {
			t.Fatalf("unverified %s trial = %+v, want unknown with cause", key, trial)
		}
	}

	// The comparison never writes or moves the target branch.
	if got := gitTest(t, dir, "rev-parse", "refs/heads/main"); got != base {
		t.Fatalf("comparison moved the target branch: %s, want %s", got, base)
	}
}
