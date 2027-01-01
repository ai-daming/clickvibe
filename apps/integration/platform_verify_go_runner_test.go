package integration

import (
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Only the originating Team is scripted. The helper fetches the committed Go
// module and executes it through the production Serve loop and sandbox.
func TestPlatformVerifyGoCasesThroughRunner(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("platform verification sandbox is supported on Linux and macOS")
	}
	const pkg = "example.org/platformcheck"
	f := newPvFixture(t)
	script := &pvOriginScript{
		facts:    make(chan pvOriginFacts, 1),
		release2: make(chan struct{}),
		Files: map[string]string{
			"apps/go.mod": "module " + pkg + "\n\ngo 1.22\n",
			"apps/candidate_test.go": `package platformcheck

import "testing"

func TestPass(t *testing.T) {}
func TestFail(t *testing.T) { t.Fatal("candidate assertion failed") }
func TestSkip(t *testing.T) { t.Skip("fixture required case skipped") }
func TestParent(t *testing.T) {
	t.Run("child", func(t *testing.T) { t.Skip("fixture child skipped") })
}
func TestSkippedParent(t *testing.T) {
	t.Skip("fixture parent skipped")
	t.Run("child", func(t *testing.T) { t.Fatal("skipped parent reached its child") })
}
`,
		},
	}
	origin := f.startRunner(pvOriginRunnerName, true, script.run())
	var facts pvOriginFacts
	select {
	case facts = <-script.facts:
	case <-origin.ready:
		t.Fatalf("origin Runner ended before uploading the Go candidate: %v", origin.err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	client := f.client(facts.Claim)
	target := p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}
	helper := f.startRunner(pvHelperRunnerName, false, nil)
	f.awaitRunnerOnline(pvHelperRunnerName, target)

	type scenario struct {
		id, pattern, state string
		exit               int
		cases              []p.PlatformVerifyGoCaseResult
	}
	caseResult := func(name, outcome, cause string) p.PlatformVerifyGoCaseResult {
		return p.PlatformVerifyGoCaseResult{Package: pkg, Test: name, Outcome: outcome, Cause: cause}
	}
	pass := caseResult("TestPass", p.PlatformVerifyPassed, "")
	skipped := caseResult("TestSkip", p.PlatformVerifyUntested, "skip")
	zeroMatch := "zero-match"
	scenarios := []scenario{
		{"all-pass", "^TestPass$", p.PlatformVerifyPassed, 0, []p.PlatformVerifyGoCaseResult{pass}},
		{"failure-and-skip", "^Test(Pass|Fail|Skip)$", p.PlatformVerifyFailed, 1, []p.PlatformVerifyGoCaseResult{
			pass, caseResult("TestFail", p.PlatformVerifyFailed, "fail"), skipped,
		}},
		{zeroMatch, "^TestDoesNotExist$", p.PlatformVerifyUntested, 0, []p.PlatformVerifyGoCaseResult{
			caseResult("TestPass", p.PlatformVerifyUntested, "match"),
		}},
		{"required-child-and-parent", "^Test(Parent|SkippedParent)$/^child$", p.PlatformVerifyUntested, 0, []p.PlatformVerifyGoCaseResult{
			caseResult("TestParent", p.PlatformVerifyPassed, ""),
			caseResult("TestParent/child", p.PlatformVerifyUntested, "skip"),
			caseResult("TestSkippedParent", p.PlatformVerifyUntested, "skip"),
			caseResult("TestSkippedParent/child", p.PlatformVerifyUntested, "skip"),
		}},
		{"optional-skip", "^Test(Pass|Skip)$", p.PlatformVerifyPassed, 0, []p.PlatformVerifyGoCaseResult{pass}},
	}
	submit := func(sc scenario) p.PlatformVerifyRequest {
		t.Helper()
		var required []p.PlatformVerifyGoCase
		for _, c := range sc.cases {
			required = append(required, p.PlatformVerifyGoCase{Package: c.Package, Test: c.Test})
		}
		return f.request(client, sc.id, facts.Binding, target, 120, p.PlatformVerifyCommand{
			Name: "go-test", Argv: []string{"go", "-C", "apps", "test", "-run", sc.pattern, "."}, Required: required,
		})
	}
	check := func(t *testing.T, req p.PlatformVerifyRequest, sc scenario) p.PlatformVerifyStatus {
		t.Helper()
		st := f.await(client, req.RequestID, func(st p.PlatformVerifyStatus) bool {
			return st.Receipt != nil || st.State == p.PlatformVerifyUntested
		}, "terminal Go-case receipt")
		r := st.Receipt
		if r == nil || len(r.Commands) != 1 {
			t.Fatalf("missing command receipt: %+v; receipt: %+v", st, r)
		}
		if !reflect.DeepEqual(st.Request, req) || !st.Applicable || st.StaleReason != "" || st.Attempt != 1 ||
			r.RequestID != req.RequestID || r.Binding != facts.Binding || r.Attempt != st.Attempt ||
			r.Actual != target || r.Scope != req.Scope || r.Entry != p.PlatformVerifyEntry {
			t.Fatalf("request, candidate, platform or attempt changed: %+v; receipt: %+v", st, r)
		}
		cmd := r.Commands[0]
		execution := p.PlatformVerifyPassed
		if sc.exit != 0 {
			execution = p.PlatformVerifyFailed
		}
		if cmd.Name != req.Commands[0].Name || !slices.Equal(cmd.Argv, req.Commands[0].Argv) ||
			cmd.ExitCode == nil || *cmd.ExitCode != sc.exit || r.Outcome != execution || cmd.Outcome != execution ||
			cmd.StartedAt.IsZero() || cmd.EndedAt.Before(cmd.StartedAt) {
			t.Fatalf("wanted exit %d and execution %s, got command %+v and receipt %s (%s)",
				sc.exit, execution, cmd, r.Outcome, r.Cause)
		}
		t.Logf("head=%s base=%s digest=%s attempt=%d platform=%+v exit=%d command=%s acceptance=%s cases=%+v",
			r.Binding.Head, r.Binding.Base, r.Binding.Digest, r.Attempt, r.Actual,
			*cmd.ExitCode, cmd.Outcome, st.State, cmd.GoCases)
		if st.State != sc.state || len(cmd.GoCases) != len(sc.cases) {
			t.Fatalf("wanted acceptance %s with facts %+v, got %s with %+v", sc.state, sc.cases, st.State, cmd.GoCases)
		}
		for _, want := range sc.cases {
			i := slices.IndexFunc(cmd.GoCases, func(got p.PlatformVerifyGoCaseResult) bool {
				return got.Package == want.Package && got.Test == want.Test
			})
			if i < 0 || cmd.GoCases[i].Outcome != want.Outcome ||
				!strings.Contains(strings.ToLower(cmd.GoCases[i].Cause), want.Cause) ||
				(want.Cause == "" && cmd.GoCases[i].Cause != "") {
				t.Errorf("wanted case %+v, got %+v", want, cmd.GoCases)
			}
		}
		return st
	}

	requests := make([]p.PlatformVerifyRequest, len(scenarios))
	for i, sc := range scenarios {
		requests[i] = submit(sc)
	}
	var original p.PlatformVerifyStatus
	for i, sc := range scenarios {
		t.Run(sc.id, func(t *testing.T) {
			got := check(t, requests[i], sc)
			if sc.id == zeroMatch {
				original = got
			}
		})
	}
	t.Run("follow-up", func(t *testing.T) {
		followUp := scenarios[0]
		followUp.id = "zero-match-follow-up"
		check(t, submit(followUp), followUp)
		if original.Receipt == nil {
			t.Fatal("no original zero-match receipt to compare")
		}
		if got := f.pvGoQuery(client, zeroMatch); !reflect.DeepEqual(got, original) {
			t.Fatalf("follow-up changed the original result: before %+v; after %+v", original, got)
		}
	})
	f.stopRunner(helper)
	close(script.release2)
	f.finishRunner(origin, 30*time.Second)
}
