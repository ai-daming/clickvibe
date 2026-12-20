package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func defNames(s *toolSession) []string {
	names := make([]string, 0, len(s.defs))
	for _, d := range s.defs {
		names = append(names, d.Name)
	}
	return names
}

func TestDefaultProfessionalSections(t *testing.T) {
	worker := memberInstructions(&team{}, &member{id: "w", role: "worker"})
	if !strings.Contains(worker, "## 专业说明：通用工程师") || !strings.Contains(worker, "使用真实入口验证用户能否完成操作") {
		t.Fatal("unbound worker misses the generic engineer default", worker)
	}
	review := memberInstructions(&team{}, &member{id: "review", role: "reviewer"})
	if !strings.Contains(review, "## 专业说明：独立评审") || !strings.Contains(review, "亲自做有区分度的验证") {
		t.Fatal("unbound reviewer misses its embedded professional spec", review)
	}
	if strings.Contains(memberInstructions(&team{}, &member{id: "lead", role: "lead"}), "## 专业说明") {
		t.Fatal("lead must carry no professional section by default")
	}
}

// TestNarrowedLeadResetPrompt: a full Lead keeps the design-reset paragraph,
// while a Lead whose allowlist narrows cv_reset away — an allowlist written
// before the tool existed binds unchanged — is never told the tool exists:
// no reset paragraph, no cv_reset mention, every other formal handoff kept.
func TestNarrowedLeadResetPrompt(t *testing.T) {
	full := memberInstructions(&team{}, &member{id: "lead", role: "lead"})
	if !strings.Contains(full, "cv_reset") || !strings.Contains(full, "系统性返工") {
		t.Fatal("a full Lead keeps the design-reset paragraph", full)
	}
	allow := []string{"cv_team", "cv_talk", "cv_inbox", "cv_assign", "cv_stop", "cv_wait",
		"cv_integrate", "cv_review", "cv_needs_input", "cv_comment", "cv_no_changes"}
	sp, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "narrow-lead", Tools: allow}}}, "narrow-lead", map[string][]skill{})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRoleTools("lead", &sp); err != nil {
		t.Fatal("the pre-reset allowlist keeps binding for the lead role:", err)
	}
	narrow := memberInstructions(&team{}, &member{id: "lead", role: "lead", prof: &sp})
	if strings.Contains(narrow, "cv_reset") {
		t.Fatalf("a narrowed Lead must not be told cv_reset is available: %s", narrow)
	}
	for _, kept := range []string{"cv_integrate", "cv_review", "cv_needs_input"} {
		if !strings.Contains(narrow, kept) {
			t.Fatalf("the narrowed Lead keeps its other formal handoffs (%s): %s", kept, narrow)
		}
	}
}

func TestSpecialistSectionReplacesDefaultAndCarriesSkills(t *testing.T) {
	skillDir := filepath.Join(t.TempDir(), "host-skills")
	path := filepath.Join(skillDir, "design-checklist.md")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("收尾前核对间距、对比度与层级。"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{
		ID: "designer", Name: "设计师", Prompt: "以栅格系统为先。", Skills: []string{path},
	}}}, "designer", map[string][]skill{})
	if err != nil {
		t.Fatal(err)
	}
	prof := &sp
	m := &member{id: "w", role: "worker", prof: prof}
	text := memberInstructions(&team{}, m)
	for _, want := range []string{"## 专业说明：设计师", "ID designer，版本 ", prof.version, "以栅格系统为先。", "### 技能：design-checklist.md", "收尾前核对间距、对比度与层级。"} {
		if !strings.Contains(text, want) {
			t.Fatalf("specialist section misses %q:\n%s", want, text)
		}
	}
	for _, banned := range []string{"通用工程师", skillDir} {
		if strings.Contains(text, banned) {
			t.Fatalf("specialist section leaks or stacks %q:\n%s", banned, text)
		}
	}
}

func TestBindRolesValidatesRoleTools(t *testing.T) {
	skill := filepath.Join(t.TempDir(), "skill.md")
	if err := os.WriteFile(skill, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	comm := []string{"cv_team", "cv_talk", "cv_inbox"}
	cases := []struct {
		name   string
		models p.Models
		want   string
	}{
		{"unknown role", p.Models{Bindings: map[string]string{"designer": "x"}}, `binding "designer": unknown role`},
		{"unknown reference", p.Models{Bindings: map[string]string{"worker": "ghost"}}, `binding "worker": references undefined specialist "ghost"`},
		{"missing skill", p.Models{Specialists: []p.Specialist{{ID: "d", Skills: []string{filepath.Join(t.TempDir(), "absent.md")}}}, Bindings: map[string]string{"worker": "d"}}, "absent.md"},
		{"strips worker handoff", p.Models{Specialists: []p.Specialist{{ID: "d", Tools: comm}}, Bindings: map[string]string{"worker": "d"}}, "cv_done"},
		{"foreign tool", p.Models{Specialists: []p.Specialist{{ID: "d", Tools: append(comm, "cv_approve")}}, Bindings: map[string]string{"worker": "d"}}, "never offers"},
		{"strips reviewer handoff", p.Models{Specialists: []p.Specialist{{ID: "r", Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_changes"}}}, Bindings: map[string]string{"reviewer": "r"}}, "cv_approve"},
		{"strips reviewer wait", p.Models{Specialists: []p.Specialist{{ID: "r", Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_approve", "cv_changes"}}}, Bindings: map[string]string{"reviewer": "r"}}, "cv_wait"},
		{"strips lead handoff", p.Models{Specialists: []p.Specialist{{ID: "l", Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_stop", "cv_wait", "cv_integrate", "cv_review", "cv_needs_input", "cv_comment", "cv_no_changes"}}}, Bindings: map[string]string{"lead": "l"}}, "cv_assign"},
	}
	for _, tc := range cases {
		if _, err := bindRoles(tc.models, newSkillCache()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want error containing %q", tc.name, err, tc.want)
		}
	}
	// A valid allowlist may name board tools and the shell fallback: the role
	// can be offered them, and the runtime grants only what actually exists.
	ok := p.Models{Specialists: []p.Specialist{{ID: "d", Tools: []string{
		"cv_team", "cv_talk", "cv_inbox", "cv_done", "cv_board_read", "cv_board_post", "cv_exec",
	}}}, Bindings: map[string]string{"worker": "d"}}
	binds, err := bindRoles(ok, newSkillCache())
	if err != nil {
		t.Fatalf("bindRoles: %v", err)
	}
	if binds["worker"].prof == nil || binds["worker"].argv != nil || binds["lead"].prof != nil || binds["reviewer"].prof != nil {
		t.Fatalf("wrong binding result: %+v", binds)
	}
}

// TestCrossRoleReuseAndDisplayNameCollisions covers one definition serving
// several roles — the role always decides tools and authority — and two
// definitions sharing one display name: resolution is by ID alone, so equal
// names never merge unequal guidance.
func TestCrossRoleReuseAndDisplayNameCollisions(t *testing.T) {
	skill := filepath.Join(t.TempDir(), "shared.md")
	if err := os.WriteFile(skill, []byte("通用方法论：先复现再修改。"), 0o600); err != nil {
		t.Fatal(err)
	}
	models := p.Models{
		Specialists: []p.Specialist{
			{ID: "build", Name: "工程师", Prompt: "以构建速度为先。", Skills: []string{skill}},
			{ID: "thorough", Name: "工程师", Prompt: "以完备证据为先。"},
		},
		Bindings: map[string]string{"worker": "build", "reviewer": "thorough", "lead": "thorough"},
	}
	binds, err := bindRoles(models, newSkillCache())
	if err != nil {
		t.Fatal(err)
	}
	if binds["lead"].prof.version != binds["reviewer"].prof.version {
		t.Fatal("the same definition froze twice with different versions")
	}
	noBoard := &team{}
	w := defNames(newSession(t.Context(), noBoard, &member{id: "w", role: "worker", prof: binds["worker"].prof}, false))
	if !slices.Contains(w, "cv_done") || slices.Contains(w, "cv_approve") {
		t.Fatalf("worker authority changed by cross-role reuse: %v", w)
	}
	r := defNames(newSession(t.Context(), noBoard, &member{id: "review", role: "reviewer", prof: binds["reviewer"].prof}, false))
	if !slices.Contains(r, "cv_approve") || slices.Contains(r, "cv_done") {
		t.Fatalf("reviewer authority changed by cross-role reuse: %v", r)
	}
	if binds["worker"].prof.version == binds["reviewer"].prof.version {
		t.Fatal("distinct definitions sharing a display name froze to one version")
	}
	wt := memberInstructions(noBoard, &member{id: "w", role: "worker", prof: binds["worker"].prof})
	if !strings.Contains(wt, "ID build，版本") || !strings.Contains(wt, "以构建速度为先") || !strings.Contains(wt, "通用方法论") {
		t.Fatalf("worker section wrong:\n%s", wt)
	}
	rt := memberInstructions(noBoard, &member{id: "review", role: "reviewer", prof: binds["reviewer"].prof})
	if !strings.Contains(rt, "ID thorough，版本") || !strings.Contains(rt, "以完备证据为先") || strings.Contains(rt, "通用方法论") {
		t.Fatalf("reviewer section wrong:\n%s", rt)
	}
}

// TestSnapshotIsolationAndNewTeamSeesNewVersion verifies that editing a
// definition, its skill file or a role command after a team started never
// rewrites the running members' guidance, version or command — not even by
// mutating the configured slices in place. Only a newly bound team sees the
// new content, and the version moves with a command change even when the
// definition rides on the role's default model.
func TestSnapshotIsolationAndNewTeamSeesNewVersion(t *testing.T) {
	skill := filepath.Join(t.TempDir(), "guide.md")
	if err := os.WriteFile(skill, []byte("第一版方法论。"), 0o600); err != nil {
		t.Fatal(err)
	}
	models := p.Models{
		Worker:      []string{"worker-cli"}, // the definition rides on the role default
		Specialists: []p.Specialist{{ID: "designer", Name: "设计师", Prompt: "第一版指引。", Skills: []string{skill}}},
		Bindings:    map[string]string{"worker": "designer"},
	}
	oldBinds, err := bindRoles(models, newSkillCache())
	if err != nil {
		t.Fatal(err)
	}
	oldMember := bindMember("w1", "worker", "task", oldBinds)

	// Mutate the configured slices in place and rewrite the definition and
	// the skill file: history and the current task keep the frozen guidance,
	// version and command.
	models.Worker[0] = "mutated-cli"
	models.Specialists[0].Prompt = "第二版指引。"
	if err := os.WriteFile(skill, []byte("第二版方法论。"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldText := memberInstructions(&team{}, oldMember)
	for _, banned := range []string{"第二版指引", "第二版方法论"} {
		if strings.Contains(oldText, banned) {
			t.Fatalf("snapshot polluted by later edits:\n%s", oldText)
		}
	}
	for _, want := range []string{"第一版指引。", "第一版方法论。"} {
		if !strings.Contains(oldText, want) {
			t.Fatalf("snapshot lost %q:\n%s", want, oldText)
		}
	}
	if !slices.Equal(oldMember.argv, []string{"worker-cli"}) {
		t.Fatalf("member command changed after in-place config edit: %v", oldMember.argv)
	}

	// A new team sees the new guidance and the new command.
	textBinds, err := bindRoles(models, newSkillCache())
	if err != nil {
		t.Fatal(err)
	}
	if textBinds["worker"].prof.version == oldBinds["worker"].prof.version {
		t.Fatal("edited guidance kept the old version")
	}
	if !slices.Equal(textBinds["worker"].argv, []string{"mutated-cli"}) {
		t.Fatalf("new binding did not follow the command edit: %v", textBinds["worker"].argv)
	}
	newText := memberInstructions(&team{}, bindMember("w2", "worker", "task", textBinds))
	for _, want := range []string{"第二版指引。", "第二版方法论。"} {
		if !strings.Contains(newText, want) {
			t.Fatalf("new team misses %q:\n%s", want, newText)
		}
	}

	// A command-only change also moves the version and the resolved command.
	models.Worker[0] = "second-cli"
	cmdBinds, err := bindRoles(models, newSkillCache())
	if err != nil {
		t.Fatal(err)
	}
	if cmdBinds["worker"].prof.version == textBinds["worker"].prof.version {
		t.Fatal("command-only change kept the old version")
	}
	m := bindMember("w3", "worker", "task", cmdBinds)
	if !slices.Equal(m.argv, []string{"second-cli"}) {
		t.Fatalf("new member did not run the new command: %v", m.argv)
	}
}

func TestAllowlistNarrowsRepliesBoardAndFallback(t *testing.T) {
	tm := &team{job: p.Job{Board: true}, models: p.Models{ShellFallback: []string{"/opt/bin/wrapper"}}}
	comm := []string{"cv_team", "cv_talk", "cv_inbox"}
	loaded := map[string][]skill{}
	sp, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "d", Tools: comm}}}, "d", loaded)
	if err != nil {
		t.Fatal(err)
	}
	bound := &member{id: "w", role: "worker", prof: &sp, argv: []string{"/opt/bin/wrapper"}}
	plain := &member{id: "p", role: "worker", argv: []string{"/opt/bin/wrapper"}}

	formal := defNames(newSession(t.Context(), tm, bound, false))
	if !slices.Equal(formal, []string{"cv_team", "cv_talk", "cv_inbox"}) {
		t.Fatalf("allowlist must strip board and fallback from formal rounds: %v", formal)
	}
	reply := defNames(newSession(t.Context(), tm, bound, true))
	if !slices.Equal(reply, formal) {
		t.Fatalf("allowlist must apply to reply rounds too: %v", reply)
	}
	if got := defNames(newSession(t.Context(), tm, plain, false)); !slices.Contains(got, "cv_board_read") || !slices.Contains(got, "cv_exec") || !slices.Contains(got, "cv_done") {
		t.Fatalf("unbound member keeps the role set: %v", got)
	}
	if got := defNames(newSession(t.Context(), tm, plain, true)); slices.Contains(got, "cv_done") || !slices.Contains(got, "cv_board_post") {
		t.Fatalf("reply rounds keep communication only: %v", got)
	}
	// An allowlist may include what the role is offered; cv_exec appears only
	// when the command opts into the fallback.
	sp2, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "d2", Tools: []string{
		"cv_team", "cv_talk", "cv_inbox", "cv_done", "cv_board_read", "cv_exec",
	}}}}, "d2", loaded)
	if err != nil {
		t.Fatal(err)
	}
	wide := &member{id: "w2", role: "worker", prof: &sp2, argv: []string{"/opt/bin/wrapper"}}
	got := defNames(newSession(t.Context(), tm, wide, false))
	for _, want := range []string{"cv_board_read", "cv_exec", "cv_done"} {
		if !slices.Contains(got, want) {
			t.Fatalf("allowlist lost %s: %v", want, got)
		}
	}
	if slices.Contains(got, "cv_board_post") {
		t.Fatalf("unlisted tool present: %v", got)
	}
	// A definition without tools keeps the role set untouched.
	sp3, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "d3"}}}, "d3", loaded)
	if err != nil {
		t.Fatal(err)
	}
	loose := &member{id: "w3", role: "worker", prof: &sp3, argv: []string{"/opt/bin/wrapper"}}
	if got := defNames(newSession(t.Context(), tm, loose, false)); !slices.Contains(got, "cv_board_read") || !slices.Contains(got, "cv_exec") {
		t.Fatalf("empty allowlist must not narrow: %v", got)
	}
}

// designerModel writes the specialist's own fake model command. It derives
// the member from the prompt, requires the designer guidance, the frozen
// skill content and the snapshot version in every round — formal and reply
// alike, with no formal operation on a reply round — attempts a narrowed-out
// board read in round one, hands off with cv_done in round two and answers a
// reply round through cv_talk. Every stdin payload is saved under the data
// directory and every assertion failure reports its cause on stderr, which
// the harness carries in the worker failure diagnosis. Every member derives
// from its own prompt header, so no round of one instance depends on another
// instance's progress or on scheduling order.
func designerModel(t *testing.T, skillBody string) []string {
	t.Helper()
	bin := filepath.Join(os.Getenv("GOCACHE"), "fakebin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(bin, "designer.data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
input=$(cat)
id=$(printf '%%s\n' "$input" | sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo 'no Agent header in prompt' >&2; exit 1; }
n=$(cat "$d/$id.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$d/$id.n"
printf '%%s\n' "$input" > "$d/$id.in-$n.md"
f="$d/$id.in-$n.md"
grep -q '## 专业说明：设计师' "$f" || { echo "round $n: designer section missing" >&2; exit 7; }
grep -q '以栅格系统为先' "$f" || { echo "round $n: designer prompt missing" >&2; exit 8; }
grep -q '%s' "$f" || { echo "round $n: skill content missing" >&2; exit 9; }
grep -q '通用工程师' "$f" && { echo "round $n: default worker section leaked" >&2; exit 10; }
grep -q '独立评审' "$f" && { echo "round $n: default reviewer section leaked" >&2; exit 14; }
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}" "$CLICKVIBE_MCP" >/dev/null || { echo "round $n: tool call failed" >&2; exit 23; }; }
case $n in
1) printf '%%s\n' "$id-designed" > "design-$id.txt"
   call cv_board_read '{}' ;;
2) call cv_done '{"summary":"designed"}' ;;
3) grep -q 'private discussion' "$f" || { echo "round $n: reply notice missing" >&2; exit 11; }
   call cv_talk '{"to":"lead","message":"kept the grid, adjusted contrast"}' ;;
*) echo "unexpected round $n" >&2; exit 13 ;;
esac
echo 'turn finished'
`, data, skillBody)
	script := filepath.Join(bin, "designer")
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	// The extra argv token is private configuration and must never reach a log.
	return []string{script, "--profile=private-model-flag"}
}

func readMemberInput(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fakeInput(t *testing.T, name, n string) string {
	t.Helper()
	return readMemberInput(t, filepath.Join(os.Getenv("GOCACHE"), "fakebin", name+".lines.in-"+n+".md"))
}

func designerInput(t *testing.T, id, n string) string {
	t.Helper()
	return readMemberInput(t, filepath.Join(os.Getenv("GOCACHE"), "fakebin", "designer.data", id+".in-"+n+".md"))
}

// profileText returns the single profile event text for one agent; every
// rebinding of the same role within a run must agree.
func profileText(t *testing.T, sink *memSink, agent string) string {
	t.Helper()
	var text string
	for _, e := range sink.events {
		if e.Kind == "profile" && e.Agent == agent {
			if text != "" && text != e.Text {
				t.Fatalf("agent %s has conflicting profile events: %q vs %q", agent, text, e.Text)
			}
			text = e.Text
		}
	}
	if text == "" {
		t.Fatalf("agent %s has no profile event", agent)
	}
	return text
}

func assertNoLogLeak(t *testing.T, sink *memSink, secrets ...string) {
	t.Helper()
	for _, e := range sink.events {
		for _, s := range secrets {
			if strings.Contains(e.Text, s) {
				t.Fatalf("log leaks private configuration %q: %+v", s, e)
			}
		}
	}
}

func hasToolError(t *testing.T, sink *memSink, agent, tool string) bool {
	t.Helper()
	for _, e := range sink.events {
		if e.Kind == "tool_error" && e.Agent == agent && e.To == tool {
			return true
		}
	}
	return false
}

// eventTail renders the most recent events (kind/agent/target and a bounded
// text) so a failed Run can be attributed to the phase that actually broke.
func eventTail(t *testing.T, sink *memSink, n int) string {
	t.Helper()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var b strings.Builder
	for i, e := range sink.events {
		if i < len(sink.events)-n {
			continue
		}
		fmt.Fprintf(&b, "%d %s %s %s->%s: %.200s\n", i, e.Kind, e.Role, e.Agent, e.To, e.Text)
	}
	return b.String()
}

// TestTeamRunRoleBindingsEvidence runs the real entry with role bindings:
// two workers share one specialist (independent identities, sessions and
// worktrees), the reviewer runs its own definition, and the Lead keeps the
// built-in defaults. It checks the guidance actually received, the frozen
// versions, the narrowed tools, the reply round and the log attribution.
func TestTeamRunRoleBindingsEvidence(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)

	// Trusted skill file provided by the Runner configuration.
	skillDir := filepath.Join(t.TempDir(), "host-skills")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(skillDir, "design-checklist.md")
	skillBody := "技能内容标记：收尾前核对间距、对比度与层级。"
	if err := os.WriteFile(skillPath, []byte(skillBody), 0o600); err != nil {
		t.Fatal(err)
	}

	defaultWorkerRan := filepath.Join(os.Getenv("GOCACHE"), "default-worker-ran")
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"design a"},{"id":"w2","task":"design b"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_talk","arguments":{"to":"w1","message":"question about the design"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo default-ran > '`+defaultWorkerRan+`'`, []string{
		`{"name":"cv_done","arguments":{"summary":"must not run"}}`,
	})
	reviewer := fakeModel(t, dir, "reviewer", `grep -q '## 专业说明：复核评审' "$d.in-$n.md" || exit 4
grep -q '先独立复跑项目检查' "$d.in-$n.md" || exit 5
grep -q '独立评审' "$d.in-$n.md" && exit 6`, []string{
		`{"name":"cv_changes","arguments":{"summary":"fix the contrast"}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok now"}}`,
	})
	models := p.Models{
		Lead: lead, Worker: worker, Reviewer: reviewer,
		MaxWorkers: 2, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "designer", Name: "设计师", Description: "界面与视觉实现",
				Prompt: "以栅格系统为先，遵循现有设计语言。",
				Model:  designerModel(t, skillBody),
				Skills: []string{skillPath},
				Tools:  []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}},
			{ID: "auditor", Name: "复核评审", Prompt: "先独立复跑项目检查，再核对差异与需求。"},
		},
		Bindings: map[string]string{"worker": "designer", "reviewer": "auditor"},
	}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/specialist"
	job.Board = true
	sink := &memSink{repo: repo}
	// The Lead keeps taking turns once its scripted operations run out; a
	// bug in the handoff flow would otherwise spin until the package timeout.
	// A short context ends the run in time to diagnose the real phase below.
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v\nlast events:\n%s", err, res, eventTail(t, sink, 30))
	}

	// Both instances of the same definition carry the same frozen version and
	// received their own professional section with the loaded skill content.
	vw := profileText(t, sink, "w1")
	if !strings.HasPrefix(vw, "specialist designer version ") {
		t.Fatalf("worker profile: %q", vw)
	}
	if got := profileText(t, sink, "w2"); got != vw {
		t.Fatalf("instances of one definition disagree: %q vs %q", vw, got)
	}
	// The structured identity record: role-bound members carry their
	// definition's ID, display name and frozen version; the Lead carries
	// the role's built-in guidance with its own version.
	assertSessionMarker(t, sink, job.Claim)
	if got := profileInstance(t, sink, "w1"); got.Specialist != "designer" || got.Name != "设计师" || got.Version == "" {
		t.Fatalf("w1 identity: %+v", got)
	}
	if got, want := profileInstance(t, sink, "w2"), profileInstance(t, sink, "w1"); got != want {
		t.Fatalf("instances disagree: %+v vs %+v", got, want)
	}
	if got := profileInstance(t, sink, "review"); got.Specialist != "auditor" || got.Name != "复核评审" || got.Version == "" {
		t.Fatalf("reviewer identity: %+v", got)
	}
	if got := profileInstance(t, sink, "lead"); got.Specialist != "builtin" || got.Version == "" {
		t.Fatalf("lead identity: %+v", got)
	}
	w1 := designerInput(t, "w1", "1")
	for _, want := range []string{"## 专业说明：设计师", "以栅格系统为先", skillBody, strings.TrimPrefix(vw, "specialist designer version ")} {
		if !strings.Contains(w1, want) {
			t.Fatalf("worker guidance misses %q", want)
		}
	}
	for _, banned := range []string{"通用工程师", "独立评审", skillDir} {
		if strings.Contains(w1, banned) {
			t.Fatalf("worker guidance carries %q", banned)
		}
	}
	// The allowlist drops the board tools, so neither the invitation nor the
	// status line offers them, and the refused call confirms the prompt told
	// the truth.
	for _, banned := range []string{"留言板", "cv_board_read", "Board: enabled"} {
		if strings.Contains(w1, banned) {
			t.Fatalf("board-less worker input advertises %q:\n…%s", banned, banned)
		}
	}
	if !strings.Contains(w1, "Board: disabled") {
		t.Fatal("board-less worker input lacks its board status", w1)
	}
	if w2 := designerInput(t, "w2", "1"); !strings.Contains(w2, strings.TrimPrefix(vw, "specialist designer version ")) || !strings.Contains(w2, "Agent: w2") {
		t.Fatal("second instance is not an independent member with the same snapshot")
	}

	// The reviewer ran on its own definition, not the embedded default.
	vr := profileText(t, sink, "review")
	if !strings.HasPrefix(vr, "specialist auditor version ") || strings.HasSuffix(vr, strings.TrimPrefix(vw, "specialist designer version ")) {
		t.Fatalf("reviewer profile: %q", vr)
	}
	revIn := fakeInput(t, "reviewer", "1")
	if !strings.Contains(revIn, "## 专业说明：复核评审") || !strings.Contains(revIn, "先独立复跑项目检查") || strings.Contains(revIn, "亲自做有区分度的验证") {
		t.Fatal("bound reviewer kept the built-in default instead of its definition")
	}
	// The unbound-role reviewer keeps the full board invitation and status.
	if !strings.Contains(revIn, "这里有一块留言板") || !strings.Contains(revIn, "使用 cv_board_post 留下自己的文字") || !strings.Contains(revIn, "Board: enabled\n") {
		t.Fatal("full-permission reviewer lost the board invitation", revIn)
	}
	if got := profileText(t, sink, "lead"); !strings.HasPrefix(got, "built-in lead guidance version ") {
		t.Fatalf("lead profile: %q", got)
	}
	if leadIn := fakeInput(t, "lead", "1"); strings.Contains(leadIn, "## 专业说明") {
		t.Fatal("unbound lead gained a professional section")
	}

	// The allowlist truly restricts formal rounds: the board read is refused.
	if !hasToolError(t, sink, "w1", "cv_board_read") || !hasToolError(t, sink, "w2", "cv_board_read") {
		t.Fatal("narrowed members could use a tool outside the allowlist")
	}

	// The reply round is discussion-only — no formal role text, no formal
	// operation — but still carries the professional section with the same
	// frozen version, so every round records its guidance identity. Its
	// board status matches its narrowed tools too.
	reply := designerInput(t, "w1", "3")
	if !strings.Contains(reply, "private discussion") || !strings.Contains(reply, "## 专业说明：设计师") {
		t.Fatalf("reply round input unexpected:\n%s", reply)
	}
	if strings.Contains(reply, "用 cv_done 交回") {
		t.Fatalf("reply round kept the formal worker text:\n%s", reply)
	}
	if strings.Contains(reply, "Board: enabled") || strings.Contains(reply, "留言板") {
		t.Fatalf("reply round advertises board tools the member lacks:\n%s", reply)
	}
	if !strings.Contains(reply, "Board: disabled") {
		t.Fatal("reply round lacks its board status")
	}

	// Delivered work came from the specialist's own model command.
	for _, id := range []string{"w1", "w2"} {
		got, err := exec.Command("git", "-C", repo, "show", res.Head+":design-"+id+".txt").Output()
		if err != nil || string(got) != id+"-designed\n" {
			t.Fatalf("delivery of %s: %q %v", id, got, err)
		}
	}
	if _, err := os.Stat(defaultWorkerRan); !os.IsNotExist(err) {
		t.Fatal("the role default model ran although a specialist was bound")
	}
	assertNoLogLeak(t, sink, "private-model-flag", skillDir)
}

// TestTeamRunBindingFailures fails the run at the real entry with a
// diagnosis, before any member, worktree or log event exists.
func TestTeamRunBindingFailures(t *testing.T) {
	repo := initRepo(t)
	base := headSHA(t, repo)
	comm := []string{"cv_team", "cv_talk", "cv_inbox"}
	cases := []struct {
		name   string
		models func(dir string) p.Models
		want   string
	}{
		{"unknown reference", func(string) p.Models { return p.Models{Bindings: map[string]string{"worker": "ghost"}} }, `binding "worker": references undefined specialist "ghost"`},
		{"missing skill file", func(dir string) p.Models {
			return p.Models{Specialists: []p.Specialist{{ID: "d", Skills: []string{filepath.Join(dir, "absent.md")}}}, Bindings: map[string]string{"worker": "d"}}
		}, "absent.md"},
		{"strips worker handoff", func(string) p.Models {
			return p.Models{Specialists: []p.Specialist{{ID: "d", Tools: comm}}, Bindings: map[string]string{"worker": "d"}}
		}, "cv_done"},
		{"foreign tool", func(string) p.Models {
			return p.Models{Specialists: []p.Specialist{{ID: "d", Tools: append(append([]string{}, comm...), "cv_approve")}}, Bindings: map[string]string{"worker": "d"}}
		}, "never offers"},
		{"strips reviewer handoff", func(string) p.Models {
			return p.Models{Specialists: []p.Specialist{{ID: "r", Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_changes"}}}, Bindings: map[string]string{"reviewer": "r"}}
		}, "cv_approve"},
		{"unknown binding role", func(string) p.Models { return p.Models{Bindings: map[string]string{"designer": "x"}} }, `binding "designer": unknown role`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			job := baseJob(repo)
			job.Base = base
			job.Branch = "clickvibe/bindfail"
			sink := &memSink{repo: repo}
			res, err := Run(t.Context(), job, tc.models(dir), dir, sink)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
			if strings.Contains(err.Error(), dir) {
				t.Fatalf("binding diagnosis leaks the private directory: %v", err)
			}
			if res.Status != "" || res.Head != "" {
				t.Fatalf("failed binding returned a result: %+v", res)
			}
			if len(sink.events) != 0 {
				t.Fatalf("failed binding must leave no events: %+v", sink.events)
			}
		})
	}
}
