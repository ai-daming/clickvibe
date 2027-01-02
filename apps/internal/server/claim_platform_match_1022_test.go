package server

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func platformLinuxProject(t *testing.T, s *Server, pr p.Project) {
	t.Helper()
	pr.Checks = [][]string{{"npm", "ci"}}
	s.projects[pr.Name] = pr
	write(t, pr.Path, "package.json", `{"engines":{"os":["linux"]}}`)
}

func TestPlatformAliases(t *testing.T) {
	t.Parallel()
	if got := osAliases("windows"); got[0] != "windows" || got[1] != "win32" {
		t.Fatalf("windows aliases: %v", got)
	}
	if got := osAliases("linux"); len(got) != 1 || got[0] != "linux" {
		t.Fatalf("linux aliases: %v", got)
	}
	if got := cpuAliases("amd64"); got[0] != "amd64" || got[1] != "x64" {
		t.Fatalf("amd64 aliases: %v", got)
	}
	if got := cpuAliases("386"); got[0] != "386" || got[1] != "ia32" {
		t.Fatalf("386 aliases: %v", got)
	}
	if got := cpuAliases("mipsle"); got[0] != "mipsle" || got[1] != "mipsel" {
		t.Fatalf("mipsle aliases: %v", got)
	}
	if got := cpuAliases("riscv64"); len(got) != 1 || got[0] != "riscv64" {
		t.Fatalf("identity aliases: %v", got)
	}
}

func TestPlatformDispatchBlock(t *testing.T) {
	t.Parallel()
	hard := func(constraint, file string, entry int) checkenv.Fact {
		return checkenv.Fact{Kind: checkenv.FactHard, Tool: "platform",
			Constraint: constraint, Origin: checkenv.Origin{File: file, Entry: entry}}
	}
	linux := p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}

	// No proved platform condition never blocks — not even undeclared.
	onlyVersions := checkenv.Snapshot{Facts: []checkenv.Fact{
		{Kind: checkenv.FactHard, Tool: "node", Constraint: "20", Origin: checkenv.Origin{File: ".node-version", Entry: 0}},
		{Kind: checkenv.FactHard, Tool: "npm", Constraint: "lockfile package-lock.json", Origin: checkenv.Origin{File: "package-lock.json", Entry: 0}},
	}}
	if got := platformDispatchBlock(onlyVersions, linux, false); got != "" {
		t.Fatalf("version-only snapshot must not block: %q", got)
	}

	// Equivalence maps: a Node-named pin admits its Go-named platform.
	nodeNamed := checkenv.Snapshot{Facts: []checkenv.Fact{hard("os=win32", "package.json", 0)}}
	if got := platformDispatchBlock(nodeNamed, p.RunnerPlatform{GOOS: "windows", GOARCH: "amd64"}, true); got != "" {
		t.Fatalf("win32 must admit windows: %q", got)
	}
	x64 := checkenv.Snapshot{Facts: []checkenv.Fact{hard("cpu=x64", "package.json", 1)}}
	if got := platformDispatchBlock(x64, linux, true); got != "" {
		t.Fatalf("x64 must admit amd64: %q", got)
	}

	// Inclusion and exclusion both refuse a mismatched machine, with the
	// entry and file kept in the reason.
	incl := checkenv.Snapshot{Facts: []checkenv.Fact{hard("os=linux|darwin", "web/package.json", 2)}}
	if got := platformDispatchBlock(incl, p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, true); got != "" {
		t.Fatalf("a listed alternative admits the machine: %q", got)
	}
	got := platformDispatchBlock(incl, p.RunnerPlatform{GOOS: "freebsd", GOARCH: "arm64"}, true)
	if got == "" || !strings.Contains(got, "freebsd/arm64 不满足") ||
		!strings.Contains(got, "os=linux|darwin file=web/package.json entry=2") {
		t.Fatalf("mismatch reason must name machine, condition and origin: %q", got)
	}
	excl := checkenv.Snapshot{Facts: []checkenv.Fact{hard("os!=linux", "scripts/package.json", 3)}}
	got = platformDispatchBlock(excl, linux, true)
	if got == "" || !strings.Contains(got, "os!=linux file=scripts/package.json entry=3") {
		t.Fatalf("exclusion hit reason: %q", got)
	}
	if got := platformDispatchBlock(excl, p.RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"}, true); got != "" {
		t.Fatalf("exclusion must admit other platforms: %q", got)
	}

	// An undeclared machine blocks only when a proved condition exists,
	// and its reason says 机器未声明, not 不匹配.
	got = platformDispatchBlock(incl, p.RunnerPlatform{}, false)
	if got == "" || !strings.Contains(got, "未声明平台") || strings.Contains(got, "不满足") {
		t.Fatalf("undeclared reason: %q", got)
	}
	if got := platformDispatchBlock(checkenv.Snapshot{}, p.RunnerPlatform{}, false); got != "" {
		t.Fatalf("undeclared without conditions must not block: %q", got)
	}

	// Unknowns never block a dispatch, declared or not. Since #1222 the
	// retained unknown causes are real bounded-read failures only — the
	// unparsed kind (script-source guessing noise) is retired — and both
	// stay non-gating.
	unknowns := checkenv.Snapshot{Unknowns: []checkenv.Unknown{
		{Tool: "platform", Cause: checkenv.UnknownTruncated, Origin: checkenv.Origin{File: "web/package.json", Entry: 1}},
	}}
	if got := platformDispatchBlock(unknowns, p.RunnerPlatform{}, false); got != "" {
		t.Fatalf("unknowns must not block: %q", got)
	}

	// The reason stays one bounded redacted line even with many facts.
	many := checkenv.Snapshot{}
	for i := 0; i < 10; i++ {
		many.Facts = append(many.Facts, hard("os=win32", "p.json", i))
	}
	got = platformDispatchBlock(many, linux, true)
	if strings.Contains(got, "\n") || len([]rune(got)) > 401 {
		t.Fatalf("reason must stay a bounded single line: %q", got)
	}
	if !strings.Contains(got, "下次领取请求将重新判断") {
		t.Fatalf("reason must promise re-judgment: %q", got)
	}
}

// An ordinary claim refuses an incompatible or undeclared machine before
// any lease exists, keeps the issue available with the blocked entry,
// condition and cause on the original issue page, counts no failure, and
// hands the same issue to a machine that satisfies the condition — the
// next request re-judges, no heartbeat involved.
func TestOrdinaryClaimPlatformMatch(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	platformLinuxProject(t, s, pr)
	f.base = commitAll(t, pr)
	ctx := t.Context()

	// A machine that cannot satisfy the proved condition gets no lease.
	mac := claimContext(ctx, "darwin/arm64")
	job, err := s.claim(mac, p.ClaimAny)
	if err != nil || job.Claim != "" {
		t.Fatalf("incompatible claim must drop silently without a failure: %+v %v", job, err)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "blocked" ||
		!strings.Contains(it.Detail, "darwin/arm64 不满足") ||
		!strings.Contains(it.Detail, "os=linux file=package.json entry=0") {
		t.Fatalf("blocked item must name entry, condition and cause: %+v %v", it, err)
	}

	// An older Runner without a declaration is not a satisfied condition
	// either; its reason distinguishes 机器未声明 from 不匹配.
	job, err = s.Claim(ctx)
	if err != nil || job.Claim != "" {
		t.Fatalf("undeclared claim must drop silently: %+v %v", job, err)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil || !strings.Contains(it.Detail, "未声明平台") {
		t.Fatalf("undeclared reason on the item: %+v %v", it, err)
	}

	// A satisfying machine gets exactly this issue; the note is gone.
	job, err = s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || job.Claim == "" || job.Issue.ID != "opaque" {
		t.Fatalf("compatible claim must dispatch: %+v %v", job, err)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status == "blocked" || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("a successful dispatch must clear the block note: %+v %v", it, err)
	}

	// A baseline that drops the condition dispatches to anyone again.
	write(t, pr.Path, "package.json", `{}`)
	f.base = commitAll(t, pr)
	d, err := readDecision(ctx, pr, job.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.release(ctx, job.Claim, job.Issue, &d); err != nil {
		t.Fatal(err)
	}
	job, err = s.claim(claimContext(ctx, "darwin/arm64"), p.ClaimAny)
	if err != nil || job.Claim == "" || job.Base != f.base {
		t.Fatalf("changed baseline re-judged on the next request: %+v %v", job, err)
	}
}

// The queue refuses to dispatch the head's re-verification to a machine
// the current target baseline excludes: the head keeps its position, no
// failure is charged, the reason is visible on the original issue, and the
// next request — or a satisfying machine — dispatches normally.
func TestQueueClaimPlatformMatch(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	platformLinuxProject(t, s, pr)
	f.base = commitAll(t, pr)
	ctx := t.Context()

	// Park a reviewed candidate behind an advanced target, claimed by a
	// machine the then-baseline admits.
	j, err := s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || j.Claim == "" {
		t.Fatalf("park claim: %+v %v", j, err)
	}
	gitTest(t, pr.Path, "add", "-A")
	tree := gitTest(t, pr.Path, "write-tree")
	h := gitTest(t, pr.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, h)
	resetIndex(t, pr.Path)
	r := p.Result{Status: "ready", Summary: "done", Head: h, Evidence: "checks passed",
		Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j.Base, Digest: j.Digest}}
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}

	// An incompatible machine gets no verify job: the head stays first,
	// the failure count is untouched, and the reason rides on the item.
	incompatible := claimContext(ctx, "darwin/arm64")
	vj, err := s.claim(incompatible, p.ClaimAny)
	if err != nil || vj.Claim != "" || vj.Queue != nil {
		t.Fatalf("incompatible queue claim must drop silently: %+v %v", vj, err)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil || it.Status != "queue" ||
		!strings.Contains(it.Detail, "darwin/arm64 不满足") ||
		!strings.Contains(it.Detail, "os=linux") {
		t.Fatalf("blocked queue item must keep its position and name the cause: %+v %v", it, err)
	}
	if d, err := readDecision(ctx, pr, "opaque"); err != nil || d.Lane == nil ||
		d.Lane.Stage != laneWait || d.Drifts != 0 {
		t.Fatalf("head untouched, no failure charged: %+v %v", d.Lane, err)
	}

	// An undeclared (older) Runner cannot bypass the mandatory condition.
	if vj, err = s.Claim(ctx); err != nil || vj.Claim != "" {
		t.Fatalf("undeclared queue claim must not bypass: %+v %v", vj, err)
	}

	// A satisfying machine dispatches the same head, and the stale block
	// note is cleared from the item.
	vj, err = s.claim(claimContext(ctx, "linux/amd64"), p.ClaimAny)
	if err != nil || vj.Claim == "" || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("compatible queue claim must dispatch the head: %+v %v", vj, err)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil || strings.Contains(it.Detail, "环境条件") {
		t.Fatalf("dispatch clears the block note: %+v %v", it, err)
	}
	// The lane position survived the refused attempts.
	if d, err := readDecision(ctx, pr, "opaque"); err != nil || d.Lane == nil ||
		d.Lane.Claim != vj.Claim || d.Lane.Stage != laneVerify {
		t.Fatalf("the dispatched head holds the lane: %+v %v", d.Lane, err)
	}
}
