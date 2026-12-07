package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

const discoveryImport = "github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"

var executionPackages = [...]string{"runner", "review", "merge"}

func TestExecutionReadPaths(t *testing.T) {
	for _, violation := range executionReadViolations(os.DirFS("..")) {
		t.Error(violation)
	}
}

func executionReadViolations(source fs.FS) []string {
	var violations []string
	for _, pkg := range executionPackages {
		entries, err := fs.ReadDir(source, pkg)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: enumerate production Go files: %v", pkg, err))
			continue
		}
		files := 0
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			files++
			filename := path.Join(pkg, name)
			data, err := fs.ReadFile(source, filename)
			if err != nil {
				violations = append(violations, fmt.Sprintf("%s: read source: %v", filename, err))
				continue
			}
			violations = append(violations, checkExecutionReads(filename, data)...)
		}
		if files == 0 {
			violations = append(violations, fmt.Sprintf("%s: no production Go files found", pkg))
		}
	}
	return violations
}

// Routes can be literal paths, API URLs, or suffixes appended to an issue
// endpoint. Requiring the complete string to look like a path excludes prose.
var dependencyRoute = regexp.MustCompile(`^(?:(?:[A-Za-z0-9_./:%{}+@~-]*/)?dependencies/blocked_by|/blocked_by)(?:/[A-Za-z0-9_./:%{}+@~-]*)?(?:[?#][^\s]*)?$`)

func checkExecutionReads(filename string, data []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, data, parser.SkipObjectResolution)
	if err != nil {
		return []string{fmt.Sprintf("parse production Go source: %v", err)}
	}
	var violations []string
	report := func(pos token.Pos, message string) {
		violations = append(violations, fmt.Sprintf("%s: %s", fset.PositionFor(pos, false), message))
	}
	checkLookup := func(id *ast.Ident) {
		if id == nil {
			return
		}
		switch id.Name {
		case "GetIssueWithDependencies", "ListIssues":
			report(id.Pos(), "dependency-enriched lookup "+id.Name+" is reserved for discovery")
		}
	}
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			report(imp.Pos(), "cannot decode import path: "+err.Error())
			continue
		}
		if importPath == discoveryImport {
			report(imp.Pos(), "execution packages must not import internal/discovery")
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			checkLookup(node.Sel)
		case *ast.CallExpr:
			checkLookup(bareCallName(node.Fun))
		case *ast.BasicLit:
			if dependencyRoute.MatchString(routeText(node)) {
				report(node.Pos(), "direct blocked_by endpoint reference is reserved for discovery")
			}
		case *ast.BinaryExpr:
			if node.Op == token.ADD && dependencyRoute.MatchString(routeText(node)) &&
				!dependencyRoute.MatchString(routeText(node.X)) && !dependencyRoute.MatchString(routeText(node.Y)) {
				report(node.Pos(), "direct blocked_by endpoint reference is reserved for discovery")
			}
		}
		return true
	})
	return violations
}

// bareCallName finds an unqualified callee through parentheses and index
// wrappers. The AST walk checks selected callees at their selectors.
func bareCallName(fun ast.Expr) *ast.Ident {
	switch fun := ast.Unparen(fun).(type) {
	case *ast.Ident:
		return fun
	case *ast.IndexExpr:
		return bareCallName(fun.X)
	case *ast.IndexListExpr:
		return bareCallName(fun.X)
	default:
		return nil
	}
}

// Treat dynamic path components like format placeholders. The route's
// identifying segments still have to be present in the string literals.
func routeText(expr ast.Expr) string {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		if expr.Kind == token.STRING {
			value, _ := strconv.Unquote(expr.Value)
			return value
		}
	case *ast.BinaryExpr:
		if expr.Op == token.ADD {
			return routeText(expr.X) + routeText(expr.Y)
		}
	}
	return "{}"
}

func TestExecutionReadPathFixtures(t *testing.T) {
	for _, tc := range []struct {
		name, statement, want string
	}{
		{"direct import", `import "` + discoveryImport + `"`, "must not import internal/discovery"},
		{"alias import", `import scan "` + discoveryImport + `"`, "must not import internal/discovery"},
		{"dot import", `import . "` + discoveryImport + `"`, "must not import internal/discovery"},
		{"blank import", `import _ "` + discoveryImport + `"`, "must not import internal/discovery"},
		{"selector lookup", `func f() { gh.GetIssueWithDependencies(ctx, repo, key) }`, "dependency-enriched lookup GetIssueWithDependencies"},
		{"bare lookup", `func f() { (GetIssueWithDependencies)(ctx, repo, key) }`, "dependency-enriched lookup GetIssueWithDependencies"},
		{"discovery list", `func f() { gh.ListIssues(ctx, repo, since) }`, "dependency-enriched lookup ListIssues"},
		{"lookup method value", `var lookup = gh.GetIssueWithDependencies`, "dependency-enriched lookup GetIssueWithDependencies"},
		{"list method value", `var list = gh.ListIssues`, "dependency-enriched lookup ListIssues"},
		{"lookup callback", `func f() { run(gh.GetIssueWithDependencies) }`, "dependency-enriched lookup GetIssueWithDependencies"},
		{"list callback", `func f() { run(gh.ListIssues) }`, "dependency-enriched lookup ListIssues"},
		{"endpoint suffix", `var route = base + "/dependencies/blocked_by"`, "direct blocked_by endpoint reference"},
		{"endpoint URL", `var route = "https://api.github.com/repos/acme/widget/issues/19/dependencies/blocked_by?per_page=100"`, "direct blocked_by endpoint reference"},
		{"format route", `var route = fmt.Sprintf("repos/%s/issues/%d/dependencies/blocked_by", slug, number)`, "direct blocked_by endpoint reference"},
		{"split route", `var route = base + "/dependencies/" + "blocked_" + "by"`, "direct blocked_by endpoint reference"},
		{"ordinary reads", `func f() { gh.GetIssue(ctx, repo, key); gh.api("repos/acme/widget/issues/19") }`, ""},
		{"ordinary method value", `var lookup = gh.GetIssue`, ""},
		{"ordinary callback", `func f() { run(gh.GetIssue) }`, ""},
		{"interface declaration", `type issues interface { GetIssueWithDependencies(ctx, repo, key string) error; ListIssues(ctx, repo, since int) error }`, ""},
		{"lookalike route", `var route = "repos/acme/widget/issues/19/dependencies/blocked_by_status"`, ""},
		{"prose", `var message = "Read /dependencies/blocked_by only when scheduling. The field is called blocked_by."`, ""},
		{"comments", `// gh.GetIssueWithDependencies(ctx, repo, key); "/dependencies/blocked_by"`, ""},
		{"syntax error", `func f( {`, "parse production Go source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := checkExecutionReads("runner/fixture.go", []byte("package runner\n"+tc.statement+"\n"))
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("ordinary execution source flagged: %v", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0], "runner/fixture.go:2:") || !strings.Contains(got[0], tc.want) {
				t.Fatalf("want one diagnostic on fixture line 2 containing %q, got %v", tc.want, got)
			}
		})
	}
}

func TestExecutionReadPathScan(t *testing.T) {
	source := fstest.MapFS{
		"runner/z.go":      {Data: []byte("package runner\nvar path = \"/dependencies/blocked_by\"\n")},
		"runner/a.go":      {Data: []byte("package runner\nfunc f() { gh.ListIssues() }\n")},
		"runner/z_test.go": {Data: []byte("not Go source")},
		"review/a.go":      {Data: []byte("package review\nvar path = \"/dependencies/blocked_by\"\n")},
		"merge/a.go":       {Data: []byte("package merge\nvar path = \"/dependencies/blocked_by\"\n")},
	}
	want := []string{"runner/a.go:2:", "runner/z.go:2:", "review/a.go:2:", "merge/a.go:2:"}
	got := executionReadViolations(source)
	if len(got) != len(want) {
		t.Fatalf("want diagnostics for all production violations, got %v", got)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(got[i], prefix) {
			t.Errorf("diagnostic %d = %q, want prefix %q", i, got[i], prefix)
		}
	}

	delete(source, "merge/a.go")
	delete(source, "review/a.go")
	source["review/a_test.go"] = &fstest.MapFile{}
	source["runner/unreadable.go"] = &fstest.MapFile{Mode: fs.ModeDir}
	got = executionReadViolations(source)
	if joined := strings.Join(got, "\n"); !strings.Contains(joined, "merge: enumerate production Go files") ||
		!strings.Contains(joined, "review: no production Go files found") ||
		!strings.Contains(joined, "runner/unreadable.go: read source") {
		t.Fatalf("expected missing directory, empty package, and unreadable source diagnostics, got %v", got)
	}
}
