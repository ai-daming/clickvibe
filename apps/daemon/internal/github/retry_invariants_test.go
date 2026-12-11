package github

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestGitHubMutationsDoNotRetry(t *testing.T) {
	repo := config.Repo{Repo: "testorg/project", BaseBranch: "main"}
	ctx := t.Context()
	for _, tc := range []struct {
		name, command, phase string
		call                 func(*Client) error
	}{
		{"merge PR", "api --hostname github.com repos/testorg/project/pulls/17/merge --method PUT", "", func(c *Client) error {
			return c.MergePR(ctx, repo, 17, "reviewed-head")
		}},
		{"create PR", "api --hostname github.com repos/testorg/project/pulls --method POST", "create PR", func(c *Client) error {
			_, err := c.CreatePR(ctx, repo, "candidate", "Title", "Body")
			return err
		}},
		{"update PR body", "pr edit 17 --repo testorg/project --body=Body", "update PR #17 body", func(c *Client) error {
			return c.UpdatePRBody(ctx, repo, 17, "Body")
		}},
		{"update issue body", "api --hostname github.com repos/testorg/project/issues/17 --method PATCH -f body=Body", "update issue testorg/project#17 body", func(c *Client) error {
			return c.UpdateIssueBody(ctx, repo, 17, "Body")
		}},
		{"update PR title", "pr edit 17 --repo testorg/project --title=Title", "update PR #17 title", func(c *Client) error {
			return c.UpdatePRTitle(ctx, repo, 17, "Title")
		}},
		{"close issue", "api --hostname github.com repos/testorg/project/issues/17 --method PATCH", "close issue testorg/project#17", func(c *Client) error {
			return c.CloseIssue(ctx, repo, 17)
		}},
		{"create issue", "api --hostname github.com repos/testorg/project/issues --method POST", "create issue", func(c *Client) error {
			_, err := c.CreateIssue(ctx, repo, "Title", "Body")
			return err
		}},
		{"delete branch", "api --hostname github.com repos/testorg/project/git/refs/heads/candidate --method DELETE", "delete remote branch", func(c *Client) error {
			return c.DeleteBranch(ctx, repo, "candidate")
		}},
		{"post comment", "api --hostname github.com repos/testorg/project/issues/17/comments -X POST", "github: post comment on testorg/project#17", func(c *Client) error {
			_, err := c.PostComment(ctx, repo, 17, "Comment")
			return err
		}},
		{"ensure label", "api --hostname github.com repos/testorg/project/labels --method POST", "ensure label", func(c *Client) error {
			return c.EnsureLabel(ctx, repo, "candidate", "abc123", "Description")
		}},
		{"add label", "api --hostname github.com repos/testorg/project/issues/17/labels --method POST", "add label", func(c *Client) error {
			return c.AddIssueLabel(ctx, repo, 17, "candidate")
		}},
		{"remove label", "api --hostname github.com repos/testorg/project/issues/17/labels/candidate --method DELETE", "remove label", func(c *Client) error {
			return c.RemoveIssueLabel(ctx, repo, 17, "candidate")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("EXPECTED_MUTATION", tc.command)
			countingGH(t, counter, `case "$*" in
  "$EXPECTED_MUTATION"|"$EXPECTED_MUTATION "*) ;;
  *) printf 'fake gh: unexpected mutation arguments\n' >&2; exit 31 ;;
esac
printf 'gh: server unavailable (HTTP 503)\r\nAuthorization: Bearer fixtureBearerValue\naccess_token=fixtureAccessValue\nghp_FIXTURE_TOKEN_VALUE\n%0400d\n' 0 >&2
exit 1
`)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			err := tc.call(c)
			if calls := callCount(t, counter); calls != 1 {
				t.Errorf("%s ran gh %d times after transient failure, want 1", tc.name, calls)
			}
			var cli *commandError
			if !errors.As(err, &cli) || !cli.retryable() {
				t.Fatalf("want a transient GitHub CLI failure for %s, got %v", tc.command, err)
			}
			const summaryPrefix = "gh: server unavailable (HTTP 503) Authorization: Bearer [REDACTED] access_token=[REDACTED] [REDACTED] "
			msg := err.Error()
			if strings.ContainsAny(msg, "\r\n\t") || strings.Contains(msg, "fixtureBearerValue") ||
				strings.Contains(msg, "fixtureAccessValue") || strings.Contains(msg, "FIXTURE_TOKEN_VALUE") {
				t.Fatal("mutation error retained raw whitespace or exposed a synthetic credential")
			}
			if cli.Mode() != ModeSingle || cli.Attempt() != 1 {
				t.Errorf("mutation diagnostic has mode %q, attempt %d, want %q, attempt 1", cli.Mode(), cli.Attempt(), ModeSingle)
			}
			if !strings.HasPrefix(cli.detail, summaryPrefix) || !strings.HasSuffix(cli.detail, "...") ||
				len([]rune(cli.detail)) != stderrSummaryLimit+len("...") {
				t.Errorf("mutation diagnostic lost the bounded, redacted cause: %q", cli.detail)
			}
			if !strings.Contains(msg, cli.detail) || (tc.phase != "" && !strings.HasPrefix(msg, tc.phase)) {
				t.Errorf("mutation error lost operation context or the CLI cause: %q", msg)
			}
		})
	}
}

// retryAPIMethod is the pure decision core of the write-path retry gate: a
// nonempty explicit method other than GET is rejected, and an absent method
// is rejected when -f/-F style fields imply POST. Only an explicit or implied
// GET may ever enter a retry path.
func retryAPIMethod(explicit string, hasFields bool) error {
	if explicit != "" && explicit != "GET" {
		return errors.New("retry gate: explicit method is not GET")
	}
	if explicit == "" && hasFields {
		return errors.New("retry gate: absent method with fields implies POST")
	}
	return nil
}

func TestReadRetryIngress(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("enumerate GitHub production files: %v", err)
	}
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		data, err := os.ReadFile(name)
		if err != nil {
			t.Errorf("read %s: %v", name, err)
			continue
		}
		for _, violation := range retryIngressViolations(name, data) {
			t.Error(violation)
		}
	}
	if checked == 0 {
		t.Fatal("no GitHub production files found")
	}
}

func retryIngressViolations(filename string, data []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, data, parser.SkipObjectResolution)
	if err != nil {
		return []string{fmt.Sprintf("parse retry ingress: %v", err)}
	}
	var violations []string
	report := func(pos token.Pos, err error) {
		violations = append(violations, fmt.Sprintf("%s: %v", fset.PositionFor(pos, false), err))
	}
	for _, decl := range file.Decls {
		fn, _ := decl.(*ast.FuncDecl)
		directCalls := make(map[*ast.SelectorExpr]bool)
		ast.Inspect(decl, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.CallExpr:
				var name string
				switch fun := ast.Unparen(node.Fun).(type) {
				case *ast.SelectorExpr:
					name = fun.Sel.Name
					directCalls[fun] = true
				case *ast.Ident:
					name = fun.Name
				}
				if isRetryIngress(name) {
					if err := checkRetryCall(name, fn, node); err != nil {
						report(node.Pos(), fmt.Errorf("%s: %w", name, err))
					}
				}
			case *ast.SelectorExpr:
				if isRetryIngress(node.Sel.Name) && !directCalls[node] {
					report(node.Pos(), fmt.Errorf("%s must be called directly so retry arguments can be checked", node.Sel.Name))
				}
			}
			return true
		})
	}
	return violations
}

func isRetryIngress(name string) bool {
	return name == "runReadOnly" || name == "apiGET" || name == "readCIEvidenceRetried"
}

func checkRetryCall(name string, fn *ast.FuncDecl, call *ast.CallExpr) error {
	if name == "readCIEvidenceRetried" {
		// The CI evidence retry has its own fixed-argument contract:
		// (ctx, env, limit, gh command...); env, limit and spread arguments
		// must never carry caller- or user-controlled retry invocations.
		if call.Ellipsis.IsValid() {
			return errors.New("unverified variadic CI read arguments")
		}
		return checkCIRetryArgs(call.Args)
	}
	if call.Ellipsis.IsValid() {
		if knownRetryForwarding(name, fn, call) {
			return nil
		}
		return errors.New("unverified variadic retry arguments")
	}
	if len(call.Args) < 3 {
		return errors.New("missing retry command or endpoint")
	}
	args := call.Args[2:]
	if name == "apiGET" {
		// apiGET inserts this single endpoint argument before its fixed GET
		// option. Only known flags may follow it, and none may set the method.
		if endpoint, literal := retryLiteral(args[0]); literal && !retryEndpoint(endpoint) {
			return fmt.Errorf("invalid API endpoint %q", endpoint)
		}
		return checkRetryAPIArgs(args[1:], true)
	}

	command, _ := retryLiteral(args[0])
	switch command {
	case "api":
		return checkRetryAPIArgs(args[1:], false)
	case "pr":
		return checkRetryPRArgs(args[1:])
	default:
		return fmt.Errorf("unverified retry command %s", retrySyntax(args[0]))
	}
}

// These are the two places that pass a slice to retry ingress. Check how the
// slice is built so a dynamic endpoint or field value is never treated as a
// free-form option in the analysis.
func knownRetryForwarding(name string, fn *ast.FuncDecl, call *ast.CallExpr) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	stmts := fn.Body.List
	switch name {
	case "runReadOnly":
		return fn.Name.Name == "apiGET" && len(stmts) == 1 &&
			retrySyntax(stmts[0]) == `return c.runReadOnly(ctx, repo, append([]string{"api", "--hostname", "github.com", path, "--method", "GET"}, args...)...)`
	case "apiGET":
		return fn.Name.Name == "fetchPages" && len(stmts) >= 3 &&
			retrySyntax(stmts[0]) == `args := []string{"--paginate", "--slurp", "-f", "per_page=100"}` &&
			retrySyntax(stmts[1]) == "for _, field := range fields {\n\targs = append(args, \"-f\", field)\n}" &&
			retrySyntax(stmts[2]) == `out, err := c.apiGET(ctx, repo, path, args...)` &&
			retrySyntax(call) == `c.apiGET(ctx, repo, path, args...)` &&
			stmts[2].Pos() <= call.Pos() && call.End() <= stmts[2].End()
	default:
		return false
	}
}

func retrySyntax(node ast.Node) string {
	var out strings.Builder
	// The empty file set keeps source layout out of the comparison.
	if err := printer.Fprint(&out, token.NewFileSet(), node); err != nil {
		panic(err)
	}
	return out.String()
}

func retryLiteral(expr ast.Expr) (string, bool) {
	switch expr := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		if expr.Kind == token.STRING {
			s, err := strconv.Unquote(expr.Value)
			return s, err == nil
		}
	case *ast.BinaryExpr:
		if expr.Op == token.ADD {
			left, leftOK := retryLiteral(expr.X)
			right, rightOK := retryLiteral(expr.Y)
			return left + right, leftOK && rightOK
		}
	}
	return "", false
}

func retryEndpoint(endpoint string) bool {
	return endpoint != "" && !strings.HasPrefix(endpoint, "-")
}

func checkRetryAPIArgs(args []ast.Expr, wrappedGET bool) error {
	var method string
	endpointSeen, hasFields := wrappedGET, false
	for len(args) > 0 {
		arg, literal := retryLiteral(args[0])
		if !literal {
			return fmt.Errorf("unverified API option or endpoint %s", retrySyntax(args[0]))
		}
		args = args[1:]
		if retryEndpoint(arg) {
			if endpointSeen {
				return fmt.Errorf("unexpected API positional argument %q", arg)
			}
			endpointSeen = true
			continue
		}

		flag, value, attached := strings.Cut(arg, "=")
		if len(arg) > 2 && (strings.HasPrefix(arg, "-X") || strings.HasPrefix(arg, "-f") || strings.HasPrefix(arg, "-F")) {
			flag, value, attached = arg[:2], strings.TrimPrefix(arg[2:], "="), true
		}
		switch flag {
		case "--paginate", "--slurp", "--include":
			if attached {
				return fmt.Errorf("unverified API option form %q", arg)
			}
			continue
		case "-X", "--method":
			if wrappedGET {
				return fmt.Errorf("apiGET arguments cannot override the HTTP method with %q", flag)
			}
			if !attached {
				if len(args) == 0 {
					return fmt.Errorf("missing HTTP method after %q", flag)
				}
				value, _ = retryLiteral(args[0])
				args = args[1:]
			}
			if value == "" {
				return fmt.Errorf("unverified HTTP method after %q", flag)
			}
			if err := retryAPIMethod(value, false); err != nil {
				return fmt.Errorf("HTTP method %q: %w", value, err)
			}
			method = value
			continue
		case "-f", "-F", "--field", "--raw-field":
			hasFields = true
		case "--hostname":
			if wrappedGET {
				return errors.New("apiGET arguments cannot override the hostname")
			}
		case "--jq":
			// This option consumes one value and does not select the method.
		default:
			return fmt.Errorf("unverified API option %q", flag)
		}
		if !attached {
			if len(args) == 0 {
				return fmt.Errorf("missing value for API option %q", flag)
			}
			args = args[1:]
		}
	}
	if !endpointSeen {
		return errors.New("missing API endpoint")
	}
	if wrappedGET {
		method = "GET"
	}
	return retryAPIMethod(method, hasFields)
}

func checkRetryPRArgs(args []ast.Expr) error {
	if len(args) == 0 {
		return errors.New("missing pr subcommand")
	}
	subcommand, _ := retryLiteral(args[0])
	if subcommand != "view" && subcommand != "checks" {
		return fmt.Errorf("unverified or mutating pr subcommand %s", retrySyntax(args[0]))
	}
	positionalSeen := false
	for i := 1; i < len(args); i++ {
		arg, literal := retryLiteral(args[i])
		switch arg {
		case "--required":
			continue
		case "--repo", "--json":
			i++
			if i == len(args) {
				return fmt.Errorf("missing value for pr option %q", arg)
			}
			continue
		}
		if !positionalSeen && ((literal && retryEndpoint(arg)) || retryPRNumber(args[i])) {
			positionalSeen = true
			continue
		}
		return fmt.Errorf("unverified pr argument %s", retrySyntax(args[i]))
	}
	return nil
}

func retryPRNumber(expr ast.Expr) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	return ok && len(call.Args) == 1 && !call.Ellipsis.IsValid() && retrySyntax(call.Fun) == "strconv.Itoa"
}

// checkCIRetryArgs validates the fixed CI evidence reads: args are
// (ctx, env, limit, gh command...). Only the read-only `pr view` (via the
// existing pr argument helper) and `run list` / `run view --log-failed`
// subcommands may enter the CI read retry; the general flag grammar and
// numeric argument recognition stay with the production call sites and the
// real CI behavior tests.
func checkCIRetryArgs(args []ast.Expr) error {
	if len(args) < 5 {
		return errors.New("missing CI read command")
	}
	command, ok := retryLiteral(args[3])
	if !ok {
		return fmt.Errorf("unverified CI read command %s", retrySyntax(args[3]))
	}
	subcommand, _ := retryLiteral(args[4])
	switch {
	case command == "pr" && subcommand == "view":
		return checkRetryPRArgs(args[4:])
	case command == "run" && (subcommand == "list" || subcommand == "view"):
		if subcommand == "view" && !ciHasLogFailed(args[5:]) {
			return errors.New("run view must carry the literal --log-failed")
		}
		return nil
	default:
		return fmt.Errorf("unverified or mutating CI read command %q %s", command, retrySyntax(args[4]))
	}
}

func ciHasLogFailed(args []ast.Expr) bool {
	for _, arg := range args {
		if literal, ok := retryLiteral(arg); ok && literal == "--log-failed" {
			return true
		}
	}
	return false
}

func TestReadRetryIngressFixtures(t *testing.T) {
	const wrapper = `func (c *Client) apiGET(ctx Context, repo Repo, path string, args ...string) {
		return c.runReadOnly(ctx, repo, append([]string{"api", "--hostname", "github.com", path, "--method", "GET"}, args...)...)
	}
	`
	for _, tc := range []struct {
		name, code, want string
	}{
		{"plain GET", `c.runReadOnly(ctx, repo, "api", "user")`, ""},
		{"explicit GET with fields", `c.runReadOnly(ctx, repo, "api", "user", "-f", "key=value", "--method", "GET")`, ""},
		{"short explicit GET", `c.runReadOnly(ctx, repo, "api", "user", "-XGET", "--field=x=1")`, ""},
		{"inline explicit GET", `c.runReadOnly(ctx, repo, "api", "user", "--method=GET", "-F", field)`, ""},
		{"REST write", `c.runReadOnly(ctx, repo, "api", "issues/17", "--method", "PATCH")`, `"PATCH"`},
		{"other non-GET", `c.runReadOnly(ctx, repo, "api", "issues/17", "-X", "HEAD")`, `"HEAD"`},
		{"method long form", `c.runReadOnly(ctx, repo, "api", "issues/17", "--method=DELETE")`, `"DELETE"`},
		{"method short form", `c.runReadOnly(ctx, repo, "api", "issues/17", "-XPOST")`, `"POST"`},
		{"method built from literals", `c.runReadOnly(ctx, repo, "api", "issues/17", "-X", "PU"+"T")`, `"PUT"`},
		{"method dynamic", `c.runReadOnly(ctx, repo, "api", "issues/17", "-X", method)`, "unverified HTTP method"},
		{"implicit POST raw field", `c.runReadOnly(ctx, repo, "api", "issues/17", "-f", "title=x")`, "implies POST"},
		{"implicit POST typed field", `c.runReadOnly(ctx, repo, "api", "issues/17", "-Fcount=1")`, "implies POST"},
		{"implicit POST long field", `c.runReadOnly(ctx, repo, "api", "issues/17", "--field", "count=1")`, "implies POST"},
		{"implicit POST long raw field", `c.runReadOnly(ctx, repo, "api", "issues/17", "--raw-field=title=x")`, "implies POST"},
		{"unknown flag", `c.runReadOnly(ctx, repo, "api", "issues/17", "--input", "body.json")`, "unverified API option"},
		{"unknown option expression", `c.runReadOnly(ctx, repo, "api", "issues/17", flag)`, "unverified API option"},
		{"mutating CLI", `c.runReadOnly(ctx, repo, "pr", "edit", "17")`, "mutating pr subcommand"},
		{"unknown CLI", `c.runReadOnly(ctx, repo, "issue", "close", "17")`, "unverified retry command"},
		{"ordinary CLI read", `c.runReadOnly(ctx, repo, "pr", "view", strconv.Itoa(number), "--json", fields)`, ""},
		{"unverified spread", `c.runReadOnly(ctx, repo, args...)`, "unverified variadic"},
		{"method value", `invoke := c.runReadOnly; invoke(ctx, repo, "pr", "merge", "17")`, "must be called directly"},
		{"wrapper GET fields", `c.apiGET(ctx, repo, path, "-f", field)`, ""},
		{"wrapper method override", `c.apiGET(ctx, repo, path, "--method=POST")`, "cannot override"},
		{"wrapper other override", `c.apiGET(ctx, repo, path, "-X", "PUT")`, "cannot override"},
		{"wrapper hostname override", `c.apiGET(ctx, repo, path, "--hostname", host)`, "cannot override the hostname"},
		{"wrapper missing endpoint", `c.apiGET(ctx, repo, "--method=POST")`, "invalid API endpoint"},
		{"wrapper unknown spread", `c.apiGET(ctx, repo, path, args...)`, "unverified variadic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "package github\n" + wrapper + "func fixture() {\n" + tc.code + "\n}"
			assertRetryIngressFixture(t, src, tc.want)
		})
	}

	const pagination = `func fetchPages[T any](ctx Context, c *Client, repo Repo, path string, fields ...string) {
		args := []string{"--paginate", "--slurp", "-f", "per_page=100"}
		for _, field := range fields {
			args = append(args, "-f", field)
		}
		out, err := c.apiGET(ctx, repo, path, args...)
	}
	`
	for _, tc := range []struct{ name, code, want string }{
		{"fixed wrapper", wrapper, ""},
		{"changed wrapper method", strings.Replace(wrapper, `"GET"`, `"POST"`, 1), "unverified variadic"},
		{"unverified extra wrapper call", strings.Replace(wrapper, "return c.runReadOnly", "c.runReadOnly(ctx, repo, args...)\nreturn c.runReadOnly", 1), "unverified variadic"},
		{"fixed pagination forwarding", pagination, ""},
		{"changed pagination forwarding", strings.Replace(pagination, `args, "-f", field`, `args, field`, 1), "unverified variadic"},
		{"parse failure", "func f( {", "parse retry ingress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertRetryIngressFixture(t, "package github\n"+tc.code, tc.want)
		})
	}

	// Legitimate CI reads are exact literals in production and stay covered
	// by TestReadRetryIngress and the real CI behavior tests; only the
	// mutation rejection needs a fixture here.
	t.Run("CI mutating run rejected", func(t *testing.T) {
		assertRetryIngressFixture(t, "package github\nfunc fixture() {\n"+
			`c.readCIEvidenceRetried(ctx, env, limit, "run", "delete", "41")`+"\n}",
			"mutating CI read command")
	})
}

func assertRetryIngressFixture(t *testing.T, source, want string) {
	t.Helper()
	got := retryIngressViolations("fixture.go", []byte(source))
	if want == "" {
		if len(got) != 0 {
			t.Fatalf("read ingress was rejected: %v", got)
		}
		return
	}
	if joined := strings.Join(got, "\n"); !strings.Contains(joined, want) || !strings.Contains(joined, "fixture.go:") {
		t.Fatalf("want file and line diagnostic containing %q, got %v", want, got)
	}
}
