package maintenance_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/maintenance"
)

func TestList(t *testing.T) {
	want := []string{"prune-code", "bugs-to-proptests", "invariants-audit", "rules-audit"}
	list := maintenance.List()
	var ids []string
	for _, entry := range list {
		ids = append(ids, entry.ID)
		public := jsonObject(t, entry)
		for _, key := range []string{"id", "title", "description"} {
			if value, ok := public[key].(string); !ok || value == "" {
				t.Errorf("playbook %q has missing or empty %s", entry.ID, key)
			}
		}
		if len(public) != 3 {
			t.Errorf("unexpected catalog JSON fields: %v", public)
		}
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("catalog IDs = %v, want %v", ids, want)
	}
	list[0] = maintenance.Playbook{}
	if again := maintenance.List(); again[0].ID != want[0] {
		t.Fatalf("changing List result modified catalog: %v", again)
	}
}

func TestRenderPlaybooks(t *testing.T) {
	headings := []string{
		"## Problem & Evidence", "## Goal", "## Non-goals", "## Architecture & Technical Constraints",
		"## Acceptance Criteria", "## Verification", "## Dependencies",
	}
	for _, tc := range []struct {
		id   string
		want []string
	}{
		{"prune-code", []string{"30%–50%", "before/after LOC", "same scope and counting method", "exact LOC command", "passing behavior tests", "avoid padding"}},
		{"bugs-to-proptests", []string{
			"## Goal\n- Turn recent in-scope bug fixes into property or fuzz tests",
			"- [ ] Add property or fuzz tests for the selected fixes", "map each selected fix",
			"failing on the pre-fix revision", "equivalent failing case", "reproducible input or seed",
		}},
		{"invariants-audit", []string{"assumptions", "proof tied to the implementation", "reproducible counterexample", "expected and observed behavior"}},
		{"rules-audit", []string{
			"AGENTS.md, rules, and documentation", "document path and section", "existing or added check",
			"add executable tests, lints, or code checks for uncovered rules",
			"For each uncovered rule, add an executable test, lint, or code check",
			"Document a gap only when automation is impractical within that scope, and cite evidence for why",
			"compliant case passing", "representative violation failing",
		}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			req := maintenance.Request{Repo: "ai-daming/clickvibe", PlaybookID: tc.id, TargetScope: "apps/daemon/internal/api"}
			draft := render(t, req)
			if again := render(t, req); again != draft {
				t.Fatalf("second Render did not return an identical draft")
			}
			if !strings.HasSuffix(draft.Title, ": "+req.TargetScope) {
				t.Errorf("title missing scope: %q", draft.Title)
			}
			var gotHeadings []string
			for _, line := range strings.Split(draft.Body, "\n") {
				if strings.HasPrefix(line, "## ") {
					gotHeadings = append(gotHeadings, line)
				}
			}
			if !slices.Equal(gotHeadings, headings) {
				t.Errorf("headings = %q, want %q", gotHeadings, headings)
			}
			for _, want := range tc.want {
				if !strings.Contains(draft.Body, want) {
					t.Errorf("draft missing playbook-specific evidence requirement %q", want)
				}
			}
			for _, want := range []string{
				"Requested scope: ` " + req.TargetScope + " `",
				"unknown", "Changes outside the requested scope", "Preserve documented public behavior",
				"- [ ] **Failure Path (if applicable)**", "user-visible diagnostic names the phase", "redacted cause",
				"only valid recovery actions",
			} {
				if !strings.Contains(draft.Body, want) {
					t.Errorf("draft missing %q", want)
				}
			}
			if !strings.HasSuffix(draft.Body, "## Dependencies\n- None\n") || len(discovery.ParseDependencies(req.Repo, draft.Body, nil)) != 0 {
				t.Errorf("unexpected dependency declaration: %s", draft.Body)
			}
			if got := strings.Count(draft.Body, "\n- [ ] "); got != 4 {
				t.Errorf("got %d acceptance criteria, want 4", got)
			}
		})
	}
}

func TestRenderCallerFields(t *testing.T) {
	const input = `{
		"repo": "other/repository",
		"playbook_id": "prune-code",
		"target_scope": "  apps/解析/parser_v2/[tokens]* (C++ & Go)  ",
		"non_goals": ["  Move \u0060parser.go\u0060  ", "Rewrite the *public* API"],
		"extra_constraints": ["Keep  A/B's [contract] & <tag>", "Preserve #42 behavior"]
	}`
	var req maintenance.Request
	if err := json.Unmarshal([]byte(input), &req); err != nil {
		t.Fatal(err)
	}
	draft := render(t, req)
	public := jsonObject(t, draft)
	if len(public) != 2 || public["title"] != draft.Title || public["body"] != draft.Body {
		t.Fatalf("unexpected draft JSON: %v", public)
	}
	scope := strings.TrimSpace(req.TargetScope)
	if !strings.HasSuffix(draft.Title, scope) {
		t.Errorf("scope lost in title: %q", draft.Title)
	}
	nonGoals, rest, _ := strings.Cut(draft.Body, "\n## Architecture & Technical Constraints")
	constraints, _, _ := strings.Cut(rest, "\n## Acceptance Criteria")
	for _, want := range []string{
		"- Requested scope: ` " + scope + " `\n",
		"- Requested non-goal: `` Move `parser.go` ``\n",
		"- Requested non-goal: ` Rewrite the *public* API `\n",
	} {
		if !strings.Contains(nonGoals, want) {
			t.Errorf("missing literal user content %q", want)
		}
	}
	for _, want := range []string{
		"- Requested constraint: ` Keep  A/B's [contract] & <tag> `\n",
		"- Requested constraint: ` Preserve #42 behavior `\n",
	} {
		if !strings.Contains(constraints, want) {
			t.Errorf("missing literal constraint %q", want)
		}
	}
}

func TestRenderRejectsInvalidRequests(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*maintenance.Request)
		field string
	}{
		{"missing repo", func(r *maintenance.Request) { r.Repo = "" }, "repo"},
		{"invalid repo", func(r *maintenance.Request) { r.Repo = "https://example.invalid/owner/repo" }, "repo"},
		{"invalid repo owner", func(r *maintenance.Request) { r.Repo = "owner-/repo" }, "repo"},
		{"invalid repo path", func(r *maintenance.Request) { r.Repo = "owner/.." }, "repo"},
		{"oversize repo", func(r *maintenance.Request) { r.Repo = "a/" + strings.Repeat("b", 139) }, "repo"},
		{"unknown playbook", func(r *maintenance.Request) { r.PlaybookID = "Private-value" }, "playbook_id"},
		{"empty scope", func(r *maintenance.Request) { r.TargetScope = " \u3000" }, "target_scope"},
		{"bad UTF-8", func(r *maintenance.Request) { r.TargetScope = "target\xff" }, "target_scope"},
		{"oversize Unicode scope", func(r *maintenance.Request) { r.TargetScope = strings.Repeat("🙂", 51) }, "target_scope"},
		{"oversize Unicode option", func(r *maintenance.Request) { r.NonGoals = []string{strings.Repeat("🙂", 126)} }, "non_goals[0]"},
		{"too many constraints", func(r *maintenance.Request) { r.ExtraConstraints = make([]string, 11) }, "extra_constraints"},
		{"empty option", func(r *maintenance.Request) { r.ExtraConstraints = []string{"ok", ""} }, "extra_constraints[1]"},
		{"heading injection", func(r *maintenance.Request) { r.TargetScope = "path\n## Dependencies" }, "target_scope"},
		{"checkbox injection", func(r *maintenance.Request) { r.NonGoals = []string{"ok\r- [x] Private-value"} }, "non_goals[0]"},
		{"dependency injection", func(r *maintenance.Request) {
			r.ExtraConstraints = []string{"ok\r\n* DePeNdS-oN: Private-value/repo#42"}
		}, "extra_constraints[0]"},
		{"Unicode line separator", func(r *maintenance.Request) { r.NonGoals = []string{"ok\u2028# heading"} }, "non_goals[0]"},
		{"Unicode paragraph separator", func(r *maintenance.Request) { r.NonGoals = []string{"ok\u2029# heading"} }, "non_goals[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := maintenance.Request{Repo: "owner/repo", PlaybookID: "prune-code", TargetScope: "path"}
			tc.edit(&req)
			draft, err := maintenance.Render(req)
			if err == nil || !strings.HasPrefix(err.Error(), tc.field+" ") {
				t.Fatalf("Render error = %v, want actionable %s error", err, tc.field)
			}
			if draft != (maintenance.Draft{}) || strings.Contains(err.Error(), "Private-value") || strings.ContainsAny(err.Error(), "\r\n") {
				t.Errorf("failed draft or diagnostic contains caller data: %#v, %v", draft, err)
			}
		})
	}
}

func TestRenderKeepsInlineSyntaxLiteral(t *testing.T) {
	req := maintenance.Request{
		Repo:             "owner/repo",
		PlaybookID:       "prune-code",
		TargetScope:      "[Draft] ## literal ``` <h1> heading </h1>",
		NonGoals:         []string{"- [ ] checkbox", "Depends-on: #42"},
		ExtraConstraints: []string{"* dEpEnDs-On: other/repo#10", "`![image](https://example.invalid/a)`"},
	}
	draft := render(t, req)
	if deps := discovery.ParseDependencies(req.Repo, draft.Body, nil); len(deps) != 0 {
		t.Errorf("discovery parsed injected dependencies: %v", deps)
	}
	if title := strings.ToLower(draft.Title); strings.HasPrefix(title, "[draft]") || strings.HasPrefix(title, "[wip]") {
		t.Errorf("title starts with an opt-out prefix: %q", draft.Title)
	}
	for _, want := range []string{
		"- Requested scope: ```` [Draft] ## literal ``` <h1> heading </h1> ````\n",
		"- Requested non-goal: ` - [ ] checkbox `\n",
		"- Requested non-goal: ` Depends-on: #42 `\n",
		"- Requested constraint: ` * dEpEnDs-On: other/repo#10 `\n",
		"- Requested constraint: `` `![image](https://example.invalid/a)` ``\n",
	} {
		if !strings.Contains(draft.Body, want) {
			t.Errorf("missing literal form %q", want)
		}
	}
}

func TestRenderWithinGitHubLimits(t *testing.T) {
	for _, entry := range maintenance.List() {
		for _, value := range []string{strings.Repeat("🙂", 125), strings.Repeat("`", 500)} {
			options := slices.Repeat([]string{value}, 10)
			draft := render(t, maintenance.Request{
				Repo: "owner/repo", PlaybookID: entry.ID, TargetScope: strings.Repeat("🙂", 50),
				NonGoals: options, ExtraConstraints: options,
			})
			if !utf8.ValidString(draft.Title) || len(draft.Title) > 256 || !utf8.ValidString(draft.Body) || len(draft.Body) > 65536 {
				t.Errorf("%s produced invalid UTF-8 or exceeded limits: title=%d bytes body=%d bytes", entry.ID, len(draft.Title), len(draft.Body))
			}
		}
	}
}

func render(t *testing.T, req maintenance.Request) maintenance.Draft {
	t.Helper()
	draft, err := maintenance.Render(req)
	if err != nil {
		t.Fatal(err)
	}
	return draft
}

func jsonObject(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestLegacyIgnoreCommentIsLiteral(t *testing.T) {
	for _, marker := range []string{"<!-- clickvibe:ignore -->", "<!-- CLICKVIBE:IGNORE -->"} {
		draft := render(t, maintenance.Request{Repo: "owner/repo", PlaybookID: "prune-code", TargetScope: marker, ExtraConstraints: []string{marker}})
		if !strings.Contains(draft.Body, marker) {
			t.Fatal("literal comment lost")
		}
	}
}
