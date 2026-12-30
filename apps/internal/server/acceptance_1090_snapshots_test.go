package server

// #1090 snapshot acceptance (design §2.3, §3 运行期冻结快照, §5, §7):
//
//  1. Multi-stack isolation & custom identities: a Go project and a frontend
//     project inherit the same global identities while appending different
//     project snippets. The Server resolves and freezes each project's
//     effective identities onto the claimed Job; the two snapshots never
//     contaminate each other. Adding design-reviewer (reviewer) and
//     integrator (worker) to the Go project makes both visible and usable in
//     the Lead's "# Specialists" list through the real Server claim and real
//     Team consumption boundary.
//
//  2. Global append vs clone override + in-flight freeze: after an actual
//     global snippet body update through the admin HTTP API, a default-append
//     project's next claim picks up the new snippet content, a clone-override
//     project's snapshot is byte-identical to its pre-update snapshot, and an
//     already running Team keeps consuming the original frozen snapshot
//     digest and content (no mid-flight drift).
//
// Everything travels through the ordinary entry points: catalog and snippet
// writes use the real HTTP admin handler, Jobs are claimed through the real
// Runner HTTP client, and the Team runs through node.Execute with minimal
// fake-model scripts that capture the prompts the models actually receive.
// The fixtures supply only the Git host and the scripted model turns; all
// identity resolution, snapshot freezing, validation and Team binding code is
// the product implementation.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

type snap1090ProjectDef struct {
	name   string
	issues []string
}

type snap1090Env struct {
	s      *Server
	h      http.Handler
	httpd  *httptest.Server
	client *node.Client
	bin    string
}

func newSnap1090Env(t *testing.T, defs ...snap1090ProjectDef) *snap1090Env {
	t.Helper()
	projects := make([]p.Project, 0, len(defs))
	hosts := map[string]p.Host{}
	for _, d := range defs {
		pr, f := boardRepo(t, d.name, d.issues...)
		projects = append(projects, pr)
		hosts[d.name] = f
	}
	root := t.TempDir()
	s, err := New(root, projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	h := acc639Handler(t, s)
	httpd := httptest.NewServer(h)
	t.Cleanup(httpd.Close)
	return &snap1090Env{
		s:      s,
		h:      h,
		httpd:  httpd,
		client: node.NewClient(httpd.URL, "exec-secret", "", filepath.Join(t.TempDir(), "claimer")),
		bin:    progressTeamModelBin(t),
	}
}

func snap1090Body(t *testing.T, body any) string {
	t.Helper()
	switch v := body.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func (e *snap1090Env) admin(t *testing.T, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return acc639Do(t, e.h, method, target, snap1090Body(t, body), true)
}

func (e *snap1090Env) adminOK(t *testing.T, method, target string, body any, out any) {
	t.Helper()
	rec := e.admin(t, method, target, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s: status %d body %s", method, target, rec.Code, rec.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("decode %s %s: %v body %s", method, target, err, rec.Body.String())
		}
	}
}

func snap1090Snapshot(t *testing.T, job p.Job) *p.IdentitySnapshot {
	t.Helper()
	snap := job.IdentitySnapshot
	if snap == nil {
		t.Fatalf("claim for %s/%s carried no IdentitySnapshot", job.Project.Name, job.Issue.ID)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot for %s/%s invalid: %v", job.Project.Name, job.Issue.ID, err)
	}
	if snap.Version == "" || snap.Version != p.SnapshotDigest(*snap) {
		t.Fatalf("snapshot version %q does not seal %s/%s", snap.Version, job.Project.Name, job.Issue.ID)
	}
	return snap
}

func snap1090Frozen(t *testing.T, snap *p.IdentitySnapshot, id string) p.FrozenIdentity {
	t.Helper()
	for _, v := range snap.Identities {
		if v.ID == id {
			return v
		}
	}
	t.Fatalf("snapshot %q has no identity %q: %v", snap.Version, id, frozenIDs(*snap))
	return p.FrozenIdentity{}
}

func snap1090HasIdentity(snap *p.IdentitySnapshot, id string) bool {
	for _, v := range snap.Identities {
		if v.ID == id {
			return true
		}
	}
	return false
}

func (e *snap1090Env) claim(t *testing.T, project, issue string) p.Job {
	t.Helper()
	job, err := e.client.Claim(t.Context(), p.ClaimWork, true)
	if err != nil || job.Claim == "" {
		t.Fatalf("claim for %s/%s: %+v %v", project, issue, job, err)
	}
	if job.Project.Name != project || job.Issue.ID != issue {
		t.Fatalf("claim routed to %s/%s, want %s/%s", job.Project.Name, job.Issue.ID, project, issue)
	}
	snap1090Snapshot(t, job)
	return job
}

func snap1090JSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func snap1090ToolCall(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	return shellSingleQuote(snap1090JSON(t, map[string]any{"name": name, "arguments": args}))
}

func snap1090GuidanceVersion(prompt, id string) string {
	re := regexp.MustCompile(`\(ID ` + regexp.QuoteMeta(id) + `, version ([0-9a-f]{16})\)`)
	m := re.FindStringSubmatch(prompt)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

func snap1090StartTeam(t *testing.T, ctx context.Context, e *snap1090Env, job p.Job, models p.Models, runtime string) <-chan error {
	t.Helper()
	if err := os.MkdirAll(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- node.Execute(ctx, node.Config{Server: e.httpd.URL, Runtime: runtime, Models: models}, "exec-secret", job, team.Dispatch)
	}()
	return done
}

func snap1090WaitTeam(t *testing.T, done <-chan error, limit time.Duration, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("%s did not finish within %s", what, limit)
		return nil
	}
}

func snap1090StandardScripts(t *testing.T, e *snap1090Env, prefix string) p.Models {
	t.Helper()
	lead := writeProgressTeamModel(t, e.bin, prefix+"-lead", `
cat > "$CV_ARTIFACT_DIR/lead-$n.md" || exit 21
case "$n" in
1) call '{"name":"cv_team","arguments":{}}' ;;
2) call '{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add feature file"}]}}' ;;
3) call '{"name":"cv_review","arguments":{}}' ;;
*) exit 30 ;;
esac
`)
	worker := writeProgressTeamModel(t, e.bin, prefix+"-worker", `
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
echo feature > feature.txt
call '{"name":"cv_done","arguments":{"summary":"added feature.txt"}}'
`)
	reviewer := writeProgressTeamModel(t, e.bin, prefix+"-reviewer", `
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
call '{"name":"cv_approve","arguments":{"summary":"verified feature.txt"}}'
`)
	return p.Models{Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer}, MaxWorkers: 2, TimeoutSeconds: 90}
}

func snap1090ReadCaptured(t *testing.T, runtime, member, name string) string {
	t.Helper()
	return waitCapturedFile(t, runtime, filepath.Join("artifacts", member, name), 10*time.Second)
}

func TestAcceptance1090SnapshotsProjectIsolationAndCustomSpecialists(t *testing.T) {
	e := newSnap1090Env(t,
		snap1090ProjectDef{name: "clickvibe", issues: []string{"go-task"}},
		snap1090ProjectDef{name: "mamamate", issues: []string{"web-task"}},
	)

	const (
		goSnippetID      = "go-test-discipline"
		webSnippetID     = "browser-vitest-acceptance"
		goSnippetBody    = "GO_TEST_DISCIPLINE_V1 运行 go test ./... 与 gofmt。"
		webSnippetBody   = "WEB_BROWSER_QA_V1 使用真实浏览器验收前端。"
		goPromptAppend   = "GO_PROJECT_APPEND_V1 仅 Go 项目追加。"
		webPromptAppend  = "WEB_PROJECT_APPEND_V1 仅前端项目追加。"
		designPrompt     = "DESIGN_REVIEWER_DISCIPLINE 独立检查设计一致性。"
		integratorPrompt = "INTEGRATOR_DISCIPLINE 整合 Go 变更并核对测试。"
	)

	// Write the two mounted snippets and both projects' overlays through
	// the real admin HTTP API. The first two are the shipped factory
	// snippets, edited through the same PUT an administrator uses.
	e.adminOK(t, "PUT", "/api/snippets/"+goSnippetID, map[string]any{
		"name": "Go 测试纪律", "body": goSnippetBody,
	}, nil)
	e.adminOK(t, "PUT", "/api/snippets/"+webSnippetID, map[string]any{
		"name": "前端浏览器验收", "body": webSnippetBody,
	}, nil)
	e.adminOK(t, "PUT", "/api/projects/clickvibe/identities/worker/overlay", p.IdentityOverlay{
		Mode: p.IdentityOverlayAppend, PromptAppend: goPromptAppend,
		SnippetIDsAppend: []string{goSnippetID},
	}, nil)
	e.adminOK(t, "PUT", "/api/projects/mamamate/identities/worker/overlay", p.IdentityOverlay{
		Mode: p.IdentityOverlayAppend, PromptAppend: webPromptAppend,
		SnippetIDsAppend: []string{webSnippetID},
	}, nil)

	// The Go project's two custom identities, with declared scopes.
	goDesign := p.TeamIdentity{
		ID: "design-reviewer", Name: "Design Reviewer", Description: "Go 项目设计评审",
		Role: p.IdentityRoleReviewer, Prompt: designPrompt,
	}
	goIntegrator := p.TeamIdentity{
		ID: "integrator", Name: "Integrator", Description: "Go 项目集成者",
		Role: p.IdentityRoleWorker, Prompt: integratorPrompt,
		SnippetIDs: []string{goSnippetID},
	}
	e.adminOK(t, "POST", "/api/projects/clickvibe/identities", goDesign, nil)
	e.adminOK(t, "POST", "/api/projects/clickvibe/identities", goIntegrator, nil)

	// Normal Server dispatch: the first two claims walk the two sorted
	// projects (clickvibe then mamamate) and freeze each project's own
	// effective snapshot.
	goJob := e.claim(t, "clickvibe", "go-task")
	webJob := e.claim(t, "mamamate", "web-task")

	goSnap := goJob.IdentitySnapshot
	goWorker := snap1090Frozen(t, goSnap, "worker")
	for _, want := range []string{goSnippetBody, goPromptAppend} {
		if !strings.Contains(goWorker.Prompt, want) {
			t.Fatalf("Go worker snapshot prompt misses %q:\n%s", want, goWorker.Prompt)
		}
	}
	for _, unwanted := range []string{webSnippetBody, webPromptAppend} {
		if strings.Contains(goWorker.Prompt, unwanted) {
			t.Fatalf("Go worker snapshot leaked frontend content %q:\n%s", unwanted, goWorker.Prompt)
		}
	}
	goFrozenDesign := snap1090Frozen(t, goSnap, "design-reviewer")
	if goFrozenDesign.Role != p.IdentityRoleReviewer || goFrozenDesign.Name != "Design Reviewer" ||
		!strings.Contains(goFrozenDesign.Prompt, designPrompt) {
		t.Fatalf("frozen design-reviewer = %+v", goFrozenDesign)
	}
	goFrozenIntegrator := snap1090Frozen(t, goSnap, "integrator")
	if goFrozenIntegrator.Role != p.IdentityRoleWorker || goFrozenIntegrator.Name != "Integrator" ||
		!strings.Contains(goFrozenIntegrator.Prompt, integratorPrompt) ||
		!strings.Contains(goFrozenIntegrator.Prompt, goSnippetBody) {
		t.Fatalf("frozen integrator = %+v", goFrozenIntegrator)
	}

	webSnap := webJob.IdentitySnapshot
	webWorker := snap1090Frozen(t, webSnap, "worker")
	for _, want := range []string{webSnippetBody, webPromptAppend} {
		if !strings.Contains(webWorker.Prompt, want) {
			t.Fatalf("frontend worker snapshot prompt misses %q:\n%s", want, webWorker.Prompt)
		}
	}
	for _, unwanted := range []string{goSnippetBody, goPromptAppend} {
		if strings.Contains(webWorker.Prompt, unwanted) {
			t.Fatalf("frontend worker snapshot leaked Go content %q:\n%s", unwanted, webWorker.Prompt)
		}
	}
	for _, id := range []string{"design-reviewer", "integrator"} {
		if snap1090HasIdentity(webSnap, id) {
			t.Fatalf("frontend snapshot must not contain Go project-local identity %q: %v", id, frozenIDs(*webSnap))
		}
	}
	if goSnap.Version == webSnap.Version {
		t.Fatal("the two projects' frozen snapshots must carry distinct content digests")
	}

	// ---- Team consumption: Go project staffs both custom identities ----
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	goModels := p.Models{}
	{
		lead := writeProgressTeamModel(t, e.bin, "1090-go-lead", `
cat > "$CV_ARTIFACT_DIR/lead-$n.md" || exit 21
case "$n" in
1) call `+snap1090ToolCall(t, "cv_team", map[string]any{})+` ;;
2) call `+snap1090ToolCall(t, "cv_assign", map[string]any{
			"assignments": []map[string]any{{"id": "w1", "task": "add go feature", "specialist": "integrator"}},
		})+` ;;
3) call `+snap1090ToolCall(t, "cv_review", map[string]any{
			"reviewers": []map[string]any{{"id": "rev1", "specialist": "design-reviewer"}},
		})+` ;;
*) exit 30 ;;
esac
`)
		worker := writeProgressTeamModel(t, e.bin, "1090-go-worker", `
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
echo "go feature" > go-feature.txt
call `+snap1090ToolCall(t, "cv_done", map[string]any{"summary": "added go-feature.txt"})+`
`)
		reviewer := writeProgressTeamModel(t, e.bin, "1090-go-reviewer", `
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
call `+snap1090ToolCall(t, "cv_approve", map[string]any{"summary": "verified go-feature.txt"})+`
`)
		goModels = p.Models{Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer}, MaxWorkers: 2, TimeoutSeconds: 90}
	}
	goRuntime := filepath.Join(t.TempDir(), "runner-go")
	if err := snap1090WaitTeam(t, snap1090StartTeam(t, ctx, e, goJob, goModels, goRuntime), 120*time.Second, "Go Team run"); err != nil {
		t.Fatalf("Go Team run failed: %v", err)
	}
	goLeadPrompt := snap1090ReadCaptured(t, goRuntime, "lead", "lead-1.md")
	for _, want := range []string{
		"# Specialists",
		"integrator (Integrator) [worker]",
		"design-reviewer (Design Reviewer) [reviewer]",
		"Go 项目集成者",
		"Go 项目设计评审",
	} {
		if !strings.Contains(goLeadPrompt, want) {
			t.Fatalf("Go Lead prompt misses %q:\n%s", want, goLeadPrompt)
		}
	}
	goWorkerPrompt := snap1090ReadCaptured(t, goRuntime, "w1", "in.md")
	for _, want := range []string{
		"## Specialist Guidance: Integrator",
		"ID integrator, version ",
		integratorPrompt,
		goSnippetBody,
	} {
		if !strings.Contains(goWorkerPrompt, want) {
			t.Fatalf("Go integrator worker prompt misses %q:\n%s", want, goWorkerPrompt)
		}
	}
	if strings.Contains(goWorkerPrompt, webSnippetBody) {
		t.Fatalf("Go integrator worker prompt leaked frontend snippet:\n%s", goWorkerPrompt)
	}
	goReviewerPrompt := snap1090ReadCaptured(t, goRuntime, "rev1", "in.md")
	for _, want := range []string{
		"## Specialist Guidance: Design Reviewer",
		"ID design-reviewer, version ",
		designPrompt,
	} {
		if !strings.Contains(goReviewerPrompt, want) {
			t.Fatalf("Go design-reviewer prompt misses %q:\n%s", want, goReviewerPrompt)
		}
	}
	if strings.Contains(goReviewerPrompt, webSnippetBody) {
		t.Fatalf("Go design-reviewer prompt leaked frontend snippet:\n%s", goReviewerPrompt)
	}

	// ---- Team consumption: frontend project stays isolated ----
	webModels := snap1090StandardScripts(t, e, "1090-web")
	webRuntime := filepath.Join(t.TempDir(), "runner-web")
	if err := snap1090WaitTeam(t, snap1090StartTeam(t, ctx, e, webJob, webModels, webRuntime), 120*time.Second, "frontend Team run"); err != nil {
		t.Fatalf("frontend Team run failed: %v", err)
	}
	webWorkerPrompt := snap1090ReadCaptured(t, webRuntime, "w1", "in.md")
	for _, want := range []string{webSnippetBody, webPromptAppend} {
		if !strings.Contains(webWorkerPrompt, want) {
			t.Fatalf("frontend worker prompt misses %q:\n%s", want, webWorkerPrompt)
		}
	}
	for _, unwanted := range []string{goSnippetBody, goPromptAppend, "ID integrator", "ID design-reviewer"} {
		if strings.Contains(webWorkerPrompt, unwanted) {
			t.Fatalf("frontend worker prompt contains cross-project content %q:\n%s", unwanted, webWorkerPrompt)
		}
	}
	webLeadPrompt := snap1090ReadCaptured(t, webRuntime, "lead", "lead-1.md")
	for _, unwanted := range []string{"integrator (Integrator)", "design-reviewer (Design Reviewer)"} {
		if strings.Contains(webLeadPrompt, unwanted) {
			t.Fatalf("frontend Lead prompt leaked Go project-local identity %q:\n%s", unwanted, webLeadPrompt)
		}
	}
}

func TestAcceptance1090SnapshotsGlobalSnippetBoundaries(t *testing.T) {
	e := newSnap1090Env(t,
		snap1090ProjectDef{name: "appendproj", issues: []string{"a-1-inflight", "a-2-next"}},
		snap1090ProjectDef{name: "overrideproj", issues: []string{"o-1-before", "o-2-after"}},
	)

	const (
		globalSnippetID   = "global-shared"
		appendSnippetID   = "append-local"
		overrideSnippetID = "override-only"
		globalV1          = "GLOBAL_SNIPPET_V1 全局共享片段第一版。"
		globalV2          = "GLOBAL_SNIPPET_V2 全局共享片段第二版。"
		appendSnippet     = "APPEND_LOCAL_SNIPPET_V1 默认追加项目专用片段。"
		overrideSnippet   = "OVERRIDE_ONLY_SNIPPET_V1 克隆覆盖项目独立片段。"
		appendPrompt      = "APPEND_PROJECT_PROMPT_V1 默认追加项目说明。"
		overridePrompt    = "OVERRIDE_PROJECT_PROMPT_V1 克隆覆盖项目完整提示词。"
	)

	e.adminOK(t, "POST", "/api/snippets", map[string]any{
		"id": globalSnippetID, "name": "全局共享片段", "body": globalV1,
	}, nil)
	e.adminOK(t, "POST", "/api/snippets", map[string]any{
		"id": appendSnippetID, "name": "追加项目片段", "body": appendSnippet,
	}, nil)
	e.adminOK(t, "POST", "/api/snippets", map[string]any{
		"id": overrideSnippetID, "name": "覆盖项目片段", "body": overrideSnippet,
	}, nil)

	// Mount the shared snippet on the global worker identity itself, so the
	// default-append project inherits it while the clone-override project
	// replaces the whole worker prompt and snippet list.
	var workerIdentity p.TeamIdentity
	e.adminOK(t, "GET", "/api/identities/worker", nil, &workerIdentity)
	workerIdentity.SnippetIDs = []string{globalSnippetID}
	e.adminOK(t, "PUT", "/api/identities/worker", workerIdentity, nil)

	e.adminOK(t, "PUT", "/api/projects/appendproj/identities/worker/overlay", p.IdentityOverlay{
		Mode: p.IdentityOverlayAppend, PromptAppend: appendPrompt,
		SnippetIDsAppend: []string{appendSnippetID},
	}, nil)
	e.adminOK(t, "PUT", "/api/projects/overrideproj/identities/worker/overlay", p.IdentityOverlay{
		Mode: p.IdentityOverlayOverride, Prompt: overridePrompt,
		SnippetIDs: []string{overrideSnippetID},
	}, nil)

	// Pre-update claims: the in-flight append job and the clone-override
	// baseline snapshot.
	inflightJob := e.claim(t, "appendproj", "a-1-inflight")
	oldVersion := inflightJob.IdentitySnapshot.Version
	inflightWorker := snap1090Frozen(t, inflightJob.IdentitySnapshot, "worker")
	for _, want := range []string{globalV1, appendSnippet, appendPrompt} {
		if !strings.Contains(inflightWorker.Prompt, want) {
			t.Fatalf("pre-update append worker prompt misses %q:\n%s", want, inflightWorker.Prompt)
		}
	}

	overrideBeforeJob := e.claim(t, "overrideproj", "o-1-before")
	overrideBeforeVersion := overrideBeforeJob.IdentitySnapshot.Version
	overrideBeforeJSON := snap1090JSON(t, overrideBeforeJob.IdentitySnapshot)
	overrideBeforeWorker := snap1090Frozen(t, overrideBeforeJob.IdentitySnapshot, "worker")
	for _, want := range []string{overridePrompt, overrideSnippet} {
		if !strings.Contains(overrideBeforeWorker.Prompt, want) {
			t.Fatalf("override baseline worker prompt misses %q:\n%s", want, overrideBeforeWorker.Prompt)
		}
	}
	for _, unwanted := range []string{globalV1, appendSnippet, appendPrompt} {
		if strings.Contains(overrideBeforeWorker.Prompt, unwanted) {
			t.Fatalf("override baseline worker prompt must not inherit %q:\n%s", unwanted, overrideBeforeWorker.Prompt)
		}
	}

	// Start the real Team for the append job and hold its first Lead turn
	// until the global snippet update and the post-update claims are done.
	marker := filepath.Join(e.bin, "1090-global-update.done")
	lead := writeProgressTeamModel(t, e.bin, "1090-inflight-lead", `
cat > "$CV_ARTIFACT_DIR/lead-$n.md" || exit 21
case "$n" in
1)
  i=0
  while [ ! -f `+shellSingleQuote(marker)+` ]; do
    i=$((i+1))
    [ "$i" -gt 900 ] && exit 31
    sleep 0.1
  done
  call '{"name":"cv_team","arguments":{}}' ;;
2) call '{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add inflight file"}]}}' ;;
3) call '{"name":"cv_review","arguments":{}}' ;;
*) exit 30 ;;
esac
`)
	worker := writeProgressTeamModel(t, e.bin, "1090-inflight-worker", `
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
echo inflight > inflight.txt
call '{"name":"cv_done","arguments":{"summary":"added inflight.txt"}}'
`)
	reviewer := writeProgressTeamModel(t, e.bin, "1090-inflight-reviewer", `
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
call '{"name":"cv_approve","arguments":{"summary":"verified inflight.txt"}}'
`)
	inflightModels := p.Models{Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{reviewer}, MaxWorkers: 2, TimeoutSeconds: 90}
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	inflightRuntime := filepath.Join(t.TempDir(), "runner-inflight")
	inflightDone := snap1090StartTeam(t, ctx, e, inflightJob, inflightModels, inflightRuntime)
	snap1090ReadCaptured(t, inflightRuntime, "lead", "lead-1.md")

	// Actually update the global snippet body through the admin HTTP API.
	var updatedSnippet p.PromptSnippet
	e.adminOK(t, "PUT", "/api/snippets/"+globalSnippetID, map[string]any{
		"name": "全局共享片段", "body": globalV2,
	}, &updatedSnippet)
	if updatedSnippet.Version != p.SnippetVersion(globalV2) || updatedSnippet.Version == p.SnippetVersion(globalV1) {
		t.Fatalf("global snippet update version = %q, want %q", updatedSnippet.Version, p.SnippetVersion(globalV2))
	}

	// New tasks claimed after the edit: default append sees V2; clone
	// override is byte-identical to its pre-update frozen snapshot.
	nextAppendJob := e.claim(t, "appendproj", "a-2-next")
	if nextAppendJob.IdentitySnapshot.Version == oldVersion {
		t.Fatal("post-update append claim reused the pre-update snapshot digest")
	}
	nextAppendWorker := snap1090Frozen(t, nextAppendJob.IdentitySnapshot, "worker")
	for _, want := range []string{globalV2, appendSnippet, appendPrompt} {
		if !strings.Contains(nextAppendWorker.Prompt, want) {
			t.Fatalf("post-update append worker prompt misses %q:\n%s", want, nextAppendWorker.Prompt)
		}
	}
	if strings.Contains(nextAppendWorker.Prompt, globalV1) {
		t.Fatalf("post-update append worker prompt still carries V1:\n%s", nextAppendWorker.Prompt)
	}

	overrideAfterJob := e.claim(t, "overrideproj", "o-2-after")
	if got := overrideAfterJob.IdentitySnapshot.Version; got != overrideBeforeVersion {
		t.Fatalf("override snapshot digest drifted after global update: %q -> %q", overrideBeforeVersion, got)
	}
	if got := snap1090JSON(t, overrideAfterJob.IdentitySnapshot); got != overrideBeforeJSON {
		t.Fatalf("override snapshot content changed after global update:\nbefore %s\nafter  %s", overrideBeforeJSON, got)
	}
	overrideAfterWorker := snap1090Frozen(t, overrideAfterJob.IdentitySnapshot, "worker")
	for _, want := range []string{overridePrompt, overrideSnippet} {
		if !strings.Contains(overrideAfterWorker.Prompt, want) {
			t.Fatalf("post-update override worker prompt misses %q:\n%s", want, overrideAfterWorker.Prompt)
		}
	}
	for _, unwanted := range []string{globalV1, globalV2, appendSnippet, appendPrompt} {
		if strings.Contains(overrideAfterWorker.Prompt, unwanted) {
			t.Fatalf("post-update override worker prompt picked up %q:\n%s", unwanted, overrideAfterWorker.Prompt)
		}
	}

	// Release the in-flight Team after the update and let it finish.
	if err := os.WriteFile(marker, []byte("updated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := snap1090WaitTeam(t, inflightDone, 120*time.Second, "in-flight Team run"); err != nil {
		t.Fatalf("in-flight Team run failed after global snippet update: %v", err)
	}
	inflightWorkerPrompt := snap1090ReadCaptured(t, inflightRuntime, "w1", "in.md")
	for _, want := range []string{globalV1, appendSnippet, appendPrompt} {
		if !strings.Contains(inflightWorkerPrompt, want) {
			t.Fatalf("in-flight worker prompt drifted and misses frozen %q:\n%s", want, inflightWorkerPrompt)
		}
	}
	if strings.Contains(inflightWorkerPrompt, globalV2) {
		t.Fatalf("in-flight worker prompt picked up the post-claim global update:\n%s", inflightWorkerPrompt)
	}
	oldGuidanceVersion := snap1090GuidanceVersion(inflightWorkerPrompt, "worker")
	if oldGuidanceVersion == "" {
		t.Fatalf("in-flight worker prompt carries no frozen guidance version:\n%s", inflightWorkerPrompt)
	}

	// The archived Team facts bind the in-flight run to the original frozen
	// snapshot digest, not the post-update digest.
	events, err := e.s.Logs(t.Context(), "appendproj", inflightJob.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	sawSnapshotNote, sawWorkerProfile := false, false
	for _, ev := range events {
		if ev.Kind == "note" && ev.Text == "identity snapshot "+oldVersion {
			sawSnapshotNote = true
		}
		if ev.Kind == "profile" && ev.Agent == "w1" && ev.Member != nil && ev.Member.Version == oldVersion {
			sawWorkerProfile = true
		}
	}
	if !sawSnapshotNote || !sawWorkerProfile {
		t.Fatalf("in-flight Team archives must bind the original snapshot %q (note=%t profile=%t): %s",
			oldVersion, sawSnapshotNote, sawWorkerProfile, progressEventTail(events, 12))
	}

	// New default-append task consumed through a fresh real Team run sees
	// the updated global snippet and a new guidance version.
	nextAppendModels := snap1090StandardScripts(t, e, "1090-append-next")
	nextAppendRuntime := filepath.Join(t.TempDir(), "runner-append-next")
	if err := snap1090WaitTeam(t, snap1090StartTeam(t, ctx, e, nextAppendJob, nextAppendModels, nextAppendRuntime), 120*time.Second, "post-update append Team run"); err != nil {
		t.Fatalf("post-update append Team run failed: %v", err)
	}
	nextAppendPrompt := snap1090ReadCaptured(t, nextAppendRuntime, "w1", "in.md")
	for _, want := range []string{globalV2, appendSnippet, appendPrompt} {
		if !strings.Contains(nextAppendPrompt, want) {
			t.Fatalf("post-update append Team worker prompt misses %q:\n%s", want, nextAppendPrompt)
		}
	}
	if strings.Contains(nextAppendPrompt, globalV1) {
		t.Fatalf("post-update append Team worker prompt still carries V1:\n%s", nextAppendPrompt)
	}
	nextGuidanceVersion := snap1090GuidanceVersion(nextAppendPrompt, "worker")
	if nextGuidanceVersion == "" || nextGuidanceVersion == oldGuidanceVersion {
		t.Fatalf("post-update append guidance version = %q, want a fresh version distinct from in-flight %q",
			nextGuidanceVersion, oldGuidanceVersion)
	}

	// Clone-override project consumed through a fresh real Team run stays
	// on its own config even after the global snippet update.
	overrideAfterModels := snap1090StandardScripts(t, e, "1090-override-after")
	overrideAfterRuntime := filepath.Join(t.TempDir(), "runner-override-after")
	if err := snap1090WaitTeam(t, snap1090StartTeam(t, ctx, e, overrideAfterJob, overrideAfterModels, overrideAfterRuntime), 120*time.Second, "override Team run"); err != nil {
		t.Fatalf("override Team run failed: %v", err)
	}
	overridePromptSeen := snap1090ReadCaptured(t, overrideAfterRuntime, "w1", "in.md")
	for _, want := range []string{overridePrompt, overrideSnippet} {
		if !strings.Contains(overridePromptSeen, want) {
			t.Fatalf("override Team worker prompt misses %q:\n%s", want, overridePromptSeen)
		}
	}
	for _, unwanted := range []string{globalV1, globalV2, appendSnippet, appendPrompt} {
		if strings.Contains(overridePromptSeen, unwanted) {
			t.Fatalf("override Team worker prompt picked up %q:\n%s", unwanted, overridePromptSeen)
		}
	}
}
