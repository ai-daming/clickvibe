package server

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDependenciesParsing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, body string
		want       []string
	}{
		{"none placeholder", "## Dependencies\nNone", []string{}},
		{"standalone line", "## Dependencies\nDepends-on: #12", []string{"#12"}},
		{"indented line", "  \tdepends-on:  #7", []string{"#7"}},
		{"several refs on one line", "Depends-on: #1, #2 and other/repo#3", []string{"#1", "#2", "other/repo#3"}},
		{"legacy blocked-by is not parsed", "Blocked by #5", []string{}},
		{"inline mention is not parsed", "先看 #5 的结论，再决定是否依赖它", []string{}},
	}
	for _, c := range cases {
		if got := dependencies(p.Issue{Body: c.body}); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	// Structured dependencies are kept and merged with the body.
	i := p.Issue{Dependencies: []string{"#4"}, Body: "Depends-on: #2"}
	if got := dependencies(i); !reflect.DeepEqual(got, []string{"#4", "#2"}) {
		t.Fatalf("structured dependencies must survive: %v", got)
	}
}

// The repo template and contract show the dependency format the server
// actually parses, and their placeholder examples must never block a fresh
// issue that was created straight from the template.
func TestTemplateAndContractDependencyExamples(t *testing.T) {
	t.Parallel()
	templateRaw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "ISSUE_TEMPLATE", "issue.md"))
	if err != nil {
		t.Fatal(err)
	}
	contractRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "issue-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{"GitHub template": string(templateRaw), "issue contract": string(contractRaw)} {
		if got := dependencies(p.Issue{Body: raw}); len(got) != 0 {
			t.Fatalf("%s placeholder dependencies must not self-block: %v", name, got)
		}
	}
	if !strings.Contains(string(templateRaw), "Depends-on: #") {
		t.Fatal("template must show the standalone Depends-on line the server parses")
	}
	if strings.Contains(string(templateRaw), "Blocked by") {
		t.Fatal("template must not advertise the unparsed legacy format")
	}
}

// An issue that only fills in the template's dependency line is blocked while
// the prerequisite stays open and becomes claimable once it closes.
func TestTemplateFilledDependencyGatesClaim(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "ISSUE_TEMPLATE", "issue.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Fill the template's own dependency example from its trailing comment
	// instead of a hardcoded line, so the test breaks when the example drifts.
	_, deps, _ := strings.Cut(string(raw), "## Dependencies")
	_, rest, _ := strings.Cut(deps, "`")
	example, _, ok := strings.Cut(rest, "`")
	if !ok {
		t.Fatal("template dependency comment has no backtick example")
	}
	filled := strings.Replace(string(raw), "## Dependencies\nNone",
		"## Dependencies\n"+strings.Replace(example, "#123", "#2", 1), 1)
	if filled == string(raw) {
		t.Fatal("template dependency placeholder not found")
	}
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	f.issues[0].Body = filled
	// draft keeps the prerequisite itself out of the queue.
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "前置单", Labels: []string{"draft"}})
	if j, e := s.Claim(ctx); j.Claim != "" || e != nil {
		t.Fatal(j, e)
	}
	f.issues[1].Closed = true
	if j, e := s.Claim(ctx); j.Claim == "" || e != nil {
		t.Fatal(j, e)
	}
}

// Platform-native blocking relations keep gating an issue whose body is the
// untouched template; the template must neither bypass nor duplicate them.
func TestTemplateBodyKeepsNativeBlockers(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "ISSUE_TEMPLATE", "issue.md"))
	if err != nil {
		t.Fatal(err)
	}
	s, f, _, _ := setup(t, false)
	g := &blocking{fixture: f, refs: []string{"other/repo#4"}}
	s.hosts["demo"] = g
	f.issues[0].Body = string(raw)
	ctx := t.Context()
	if j, e := s.Claim(ctx); j.Claim != "" || e != nil {
		t.Fatal(j, e)
	}
	g.refs = nil
	if j, e := s.Claim(ctx); j.Claim == "" || e != nil {
		t.Fatal(j, e)
	}
}

func TestItemBlockedByMergesAndNormalizes(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	s.projects["demo"] = p.Project{Name: "demo", Repo: "acme/demo", Base: "main"}
	s.projects["other"] = p.Project{Name: "other", Repo: "acme/other", Base: "main"}
	f.issues[0].ID = "646"
	f.issues[0].OpenBlockers = []string{"acme/demo#628", "acme/other#12", "external/repo#9"}
	f.issues[0].Body = "Depends-on: #628, #642, #646, acme/demo#645"
	items, err := s.Items(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1", len(items))
	}
	want := []string{"demo#628", "other#12", "external/repo#9", "demo#642", "demo#645"}
	if !reflect.DeepEqual(items[0].BlockedBy, want) {
		t.Fatalf("BlockedBy = %v, want %v", items[0].BlockedBy, want)
	}
}
