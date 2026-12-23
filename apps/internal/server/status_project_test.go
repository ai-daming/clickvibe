package server

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestStatusProjectApprovalRules834 pins the status project approval
// projection to the actual delivery rules across manual, protected target
// branch, protected paths, no rule/hit, malformed rule and precedence cases.
func TestStatusProjectApprovalRules834(t *testing.T) {
	t.Parallel()
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	var paths []string
	mk := func(name string, mutate func(*p.Project)) p.Project {
		dir := testRepo(t)
		paths = append(paths, dir)
		pr := p.Project{Name: name, Kind: "local", Path: dir, Base: "main"}
		if mutate != nil {
			mutate(&pr)
		}
		return pr
	}
	projects := []p.Project{
		mk("manual", func(pr *p.Project) {
			pr.Manual = true
			pr.RequireSpec = true
			pr.Repo = "acme/manual"
			pr.ProtectedBranches = []string{"main"}
			pr.ProtectedPaths = []string{"AGENTS.md"}
		}),
		mk("branch", func(pr *p.Project) {
			pr.Base = "release/1.0"
			pr.Repo = "acme/branch"
			pr.ProtectedBranches = []string{"release/*"}
			pr.ProtectedPaths = []string{"docs/**"}
		}),
		mk("paths", func(pr *p.Project) {
			pr.ProtectedBranches = []string{"release/*"}
			pr.ProtectedPaths = []string{"AGENTS.md", "docs/**"}
		}),
		mk("auto", nil),
		mk("nomatch", func(pr *p.Project) {
			pr.ProtectedBranches = []string{"release/*"}
		}),
		mk("badbranch", func(pr *p.Project) {
			pr.Repo = "acme/bad"
			pr.ProtectedBranches = []string{"[bad"}
			pr.ProtectedPaths = []string{"AGENTS.md"}
		}),
		mk("badpath", func(pr *p.Project) {
			pr.ProtectedBranches = []string{"release/*"}
			pr.ProtectedPaths = []string{"AGENTS.md", "[bad"}
		}),
		// The actual delivery gate resolves the global manual rule before
		// checking branch/path patterns, so a manual project stays manual
		// even when another list is malformed.
		mk("manualbad", func(pr *p.Project) {
			pr.Manual = true
			pr.ProtectedBranches = []string{"[bad"}
			pr.ProtectedPaths = []string{"[bad"}
		}),
		// A matched protected target branch gates the whole change before
		// protected-path validation, matching approvalRequirement.
		mk("branchbadpath", func(pr *p.Project) {
			pr.Base = "release/1.0"
			pr.ProtectedBranches = []string{"release/*"}
			pr.ProtectedPaths = []string{"[bad"}
		}),
	}
	hosts := map[string]p.Host{}
	for _, pr := range projects {
		hosts[pr.Name] = f
	}
	s, err := New(t.TempDir(), projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	v, body := getStatus(t, h)
	if len(v.Projects) != len(projects) {
		t.Fatalf("expected all projects in status: %+v", v.Projects)
	}
	byName := map[string]projectView{}
	for _, pv := range v.Projects {
		byName[pv.Name] = pv
	}
	type want struct {
		mode      string
		repo      string
		branches  []string
		paths     []string
		errSubstr string
	}
	wants := map[string]want{
		"manual":        {mode: "manual", repo: "acme/manual", branches: []string{"main"}, paths: []string{"AGENTS.md"}},
		"branch":        {mode: "branch", repo: "acme/branch", branches: []string{"release/*"}, paths: []string{"docs/**"}},
		"paths":         {mode: "paths", branches: []string{"release/*"}, paths: []string{"AGENTS.md", "docs/**"}},
		"auto":          {mode: "auto", branches: []string{}, paths: []string{}},
		"nomatch":       {mode: "auto", branches: []string{"release/*"}, paths: []string{}},
		"badbranch":     {mode: "unknown", repo: "acme/bad", branches: []string{"[bad"}, paths: []string{"AGENTS.md"}, errSubstr: "保护分支"},
		"badpath":       {mode: "unknown", branches: []string{"release/*"}, paths: []string{"AGENTS.md", "[bad"}, errSubstr: "保护路径"},
		"manualbad":     {mode: "manual", branches: []string{"[bad"}, paths: []string{"[bad"}},
		"branchbadpath": {mode: "branch", branches: []string{"release/*"}, paths: []string{"[bad"}},
	}
	for _, pr := range projects {
		w := wants[pr.Name]
		pv := byName[pr.Name]
		if pv.Name != pr.Name || pv.Kind != pr.Kind || pv.Base != pr.Base || pv.Manual != pr.Manual || pv.RequireSpec != pr.RequireSpec || pv.Queue == nil {
			t.Fatalf("%s legacy project fields changed: %+v", pr.Name, pv)
		}
		if pv.Repo == nil {
			if w.repo != "" {
				t.Fatalf("%s missing repo %q", pr.Name, w.repo)
			}
		} else if *pv.Repo != w.repo {
			t.Fatalf("%s repo = %q, want %q", pr.Name, *pv.Repo, w.repo)
		}
		if pv.Approval == nil {
			t.Fatalf("%s must carry approval projection", pr.Name)
		}
		a := pv.Approval
		if a.Mode != w.mode {
			t.Fatalf("%s approval mode = %q, want %q", pr.Name, a.Mode, w.mode)
		}
		if a.ProtectedBranches == nil || a.ProtectedPaths == nil {
			t.Fatalf("%s protected lists must be non-null arrays: %+v", pr.Name, a)
		}
		if !reflect.DeepEqual(a.ProtectedBranches, w.branches) || !reflect.DeepEqual(a.ProtectedPaths, w.paths) {
			t.Fatalf("%s protected lists = %v / %v, want %v / %v", pr.Name, a.ProtectedBranches, a.ProtectedPaths, w.branches, w.paths)
		}
		if w.errSubstr == "" {
			if a.Error != nil {
				t.Fatalf("%s unexpected approval error: %q", pr.Name, *a.Error)
			}
		} else {
			if a.Error == nil || !strings.Contains(*a.Error, w.errSubstr) {
				t.Fatalf("%s approval error = %v, want substring %q", pr.Name, a.Error, w.errSubstr)
			}
			if strings.ContainsAny(*a.Error, "\r\n") || len([]rune(*a.Error)) > 401 {
				t.Fatalf("%s approval error must be single-line and bounded: %q", pr.Name, *a.Error)
			}
		}
	}
	for _, dir := range paths {
		if strings.Contains(body, dir) {
			t.Fatalf("status leaked local project path %q: %s", dir, body)
		}
	}
	if strings.Contains(body, `"mode":"auto","protected_branches":[],"protected_paths":[]`) == false {
		t.Fatalf("auto approval must serialize empty arrays, not null: %s", body)
	}
}

// TestStatusProjectRepoSafety834 covers safe verifiable repo identifiers,
// remote fallback and omission without leaking local paths or credentials.
func TestStatusProjectRepoSafety834(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		repo       string
		remote     string
		want       string
		forbidBody []string
	}{
		{name: "configured wins", repo: "acme/demo", remote: "https://github.com/remote/other.git", want: "acme/demo", forbidBody: []string{"remote/other", "https://github.com/remote/other.git"}},
		{name: "configured unsafe path omitted", repo: "/home/alice/private/repo", want: "", forbidBody: []string{"/home/alice/private/repo"}},
		{name: "no remote omitted", want: "", forbidBody: []string{`"repo":`}},
		{name: "https remote", remote: "https://github.com/acme/demo.git", want: "acme/demo"},
		{name: "scp remote", remote: "git@github.com:acme/demo.git", want: "acme/demo"},
		{name: "ssh remote with credential", remote: "ssh://git@github.com/acme/demo.git", want: "acme/demo", forbidBody: []string{"ssh://", "git@github.com"}},
		{name: "credential URL stripped", remote: "https://user:ghp_secret123@github.com/acme/demo.git", want: "acme/demo", forbidBody: []string{"ghp_secret123", "user:", "https://"}},
		{name: "local path remote omitted", remote: "/tmp/origin-acme-demo.git", want: "", forbidBody: []string{"/tmp/origin-acme-demo.git"}},
		{name: "file URL remote omitted", remote: "file:///tmp/origin-acme-demo.git", want: "", forbidBody: []string{"file://", "/tmp/origin-acme-demo.git"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := testRepo(t)
			if tc.remote != "" {
				gitTest(t, dir, "remote", "add", "origin", tc.remote)
			}
			pr := p.Project{Name: "demo", Kind: "local", Path: dir, Base: "main", Repo: tc.repo}
			f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
			s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"demo": f}, true)
			if err != nil {
				t.Fatal(err)
			}
			h := s.Handler("private", "admin", "pass", &deskProbe{})
			v, body := getStatus(t, h)
			if len(v.Projects) != 1 {
				t.Fatalf("one project expected: %+v", v.Projects)
			}
			pv := v.Projects[0]
			if tc.want == "" {
				if pv.Repo != nil {
					t.Fatalf("repo must be omitted, got %q", *pv.Repo)
				}
			} else if pv.Repo == nil || *pv.Repo != tc.want {
				t.Fatalf("repo = %v, want %q", pv.Repo, tc.want)
			}
			if pv.Name != "demo" || pv.Base != "main" || pv.Approval == nil || pv.Approval.Mode != "auto" {
				t.Fatalf("known project and approval info must survive repo absence: %+v", pv)
			}
			for _, secret := range append([]string{dir, filepath.Dir(dir)}, tc.forbidBody...) {
				if secret != "" && strings.Contains(body, secret) {
					t.Fatalf("status leaked %q: %s", secret, body)
				}
			}
		})
	}
}

// TestStatusProjectPartialKnowledge834 proves a failed Git scan still keeps
// the known project identity, branch, repo and delivery rule, and reports
// only the unreadable queue scope.
func TestStatusProjectPartialKnowledge834(t *testing.T) {
	t.Parallel()
	pr := p.Project{Name: "demo", Kind: "local", Path: t.TempDir(), Base: "main", Manual: true, RequireSpec: true, Repo: "acme/demo", ProtectedBranches: []string{"release/*"}}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("private", "admin", "pass", &deskProbe{})
	v, body := getStatus(t, h)
	if len(v.Projects) != 1 {
		t.Fatalf("one project expected: %+v", v.Projects)
	}
	pv := v.Projects[0]
	if !pv.QueueError || pv.Queue == nil || len(pv.Queue) != 0 {
		t.Fatalf("failed scan must degrade only the queue: %+v", pv)
	}
	if pv.Name != "demo" || pv.Kind != "local" || pv.Base != "main" || !pv.Manual || !pv.RequireSpec || pv.Repo == nil || *pv.Repo != "acme/demo" {
		t.Fatalf("known project fields must survive: %+v", pv)
	}
	if pv.Approval == nil || pv.Approval.Mode != "manual" || !reflect.DeepEqual(pv.Approval.ProtectedBranches, []string{"release/*"}) {
		t.Fatalf("known approval rule must survive: %+v", pv.Approval)
	}
	if strings.Contains(body, pr.Path) {
		t.Fatalf("status must not expose the local project path: %s", body)
	}
	if !strings.Contains(body, `"queue_error":true`) {
		t.Fatalf("unreadable queue scope must be reported: %s", body)
	}
}
