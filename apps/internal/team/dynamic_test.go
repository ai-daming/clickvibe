package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// teamResult returns the text of the given member's n-th cv_team tool result,
// so a test can assert what that member actually saw. The kinds diagnosis is
// rendered after the lock is released: sink.kinds locks the same mutex.
func teamResult(t *testing.T, sink *memSink, agent string, n int) string {
	t.Helper()
	var text string
	sink.mu.Lock()
	seen := 0
	for _, e := range sink.events {
		if e.Kind == "tool_result" && e.Agent == agent && e.To == "cv_team" {
			seen++
			if seen == n {
				text = e.Text
			}
		}
	}
	sink.mu.Unlock()
	if text == "" {
		t.Fatalf("%s made fewer than %d cv_team calls: %v\nlast events:\n%s", agent, n, sink.kinds(), eventTail(t, sink, 40))
	}
	return text
}

// stagedScript writes a specialist model command that keeps its own round
// counter in a private data directory, runs one shell case per round and
// fails loudly once the staged rounds are exhausted. `call` inside the body
// invokes one team tool with a fresh incrementing request ID — a real client
// never reuses an ID within a session — and fails on an MCP isError result,
// so a rejected or failed tool call cannot pass silently. Every stdin payload
// is saved as in-<n>.md in the data directory. Every member gets its own
// command, so no outcome depends on a shared round counter or on goroutine
// scheduling order.
func stagedScript(t *testing.T, bin, data, rounds string) []string {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=0
if [ -f "$d/n" ]; then read -r n < "$d/n" || n=0; fi
n=$((n+1)); echo "$n" > "$d/n"
cat > "$d/in-$n.md"
call() { id=0; if [ -f "$d/req" ]; then read -r id < "$d/req" || id=0; fi; id=$((id+1)); echo "$id" > "$d/req"; resp=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$id,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}" "$CLICKVIBE_MCP") || exit 23; case $resp in *'"isError":true'*) printf '%%s\n' "$resp" >&2; exit 26 ;; esac; }
case $n in
%s
*) echo "unexpected round $n" >&2; exit 13 ;;
esac
`, data, rounds)
	script := filepath.Join(bin, filepath.Base(data))
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// TestLeadComposesDynamicSpecialists runs the real entry with no role
// bindings: the Lead composes the team itself from the visible definitions —
// it staffs one designer instance first, discusses with it once it is done,
// then adds a second designer instance and one member of a second specialty
// that keeps the role's default model command — and finally integrates code
// and a commit-free report and delivers under the single reviewer. It checks
// the visible specialist list, the independent instances, the frozen
// identity versions, the adoption records (real commits for code,
// "commits none" for the report) and the retained artifact.
func TestLeadComposesDynamicSpecialists(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	base := headSHA(t, repo)

	skillDir := filepath.Join(t.TempDir(), "host-skills")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(skillDir, "design-checklist.md")
	skillBody := "技能内容标记：收尾前核对间距、对比度与层级。"
	if err := os.WriteFile(skillPath, []byte(skillBody), 0o600); err != nil {
		t.Fatal(err)
	}

	archive := t.TempDir()
	// The staffing is deterministic without any sleep: assigning ui alone
	// returns once ui finished, so the following cv_talk always reaches an
	// idle member with a completed result; the second batch staffs the
	// remaining two members.
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_team","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"ui","task":"visual","specialist":"designer"}]}}`,
		`{"name":"cv_talk","arguments":{"to":"ui","message":"为何栅格优先于弹性布局?"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"ui2","task":"visual two","specialist":"designer"},{"id":"research","task":"investigate","specialist":"investigator"}]}}`,
		`{"name":"cv_team","arguments":{}}`,
		`{"name":"cv_review","arguments":{"summary":"deliver both designs and the report"}}`,
	})
	// The investigator keeps the worker role's default command and delivers a
	// commit-free report into the shared artifact directory.
	worker := fakeModelIn(t, bin, "worker", `printf 'field report body' > "$CV_ARTIFACT_DIR/report.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"field report"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"both designs and the report"}}`,
	})
	models := p.Models{
		Lead: lead, Worker: worker, Reviewer: reviewer,
		MaxWorkers: 2, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "designer", Name: "设计师", Description: "界面与视觉实现",
				Prompt: "以栅格系统为先，遵循现有设计语言。",
				Model:  designerModel(t, bin, skillBody),
				Skills: []string{skillPath},
				Tools:  []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}},
			{ID: "investigator", Name: "调查员", Description: "只做调查与报告，不改代码",
				Prompt: "先核实现有事实，再给出有出处的结论。"},
		},
	}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/dynamic"
	job.Board = true
	sink := &memSink{repo: repo, artifactRoot: filepath.Join(archive, "issue")}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v\nlast events:\n%s", err, res, eventTail(t, sink, 200))
	}

	// The first roster already lists every definition the Lead may staff with.
	first := teamResult(t, sink, "lead", 1)
	for _, want := range []string{"available specialists:", "designer (设计师) — 界面与视觉实现", "investigator (调查员) — 只做调查与报告，不改代码"} {
		if !strings.Contains(first, want) {
			t.Fatalf("roster misses %q:\n%s", want, first)
		}
	}
	// The second roster shows each instance with its own specialty.
	second := teamResult(t, sink, "lead", 2)
	for _, want := range []string{"ui (worker, ", "ui2 (worker, ", "specialist designer", "research (worker, ", "specialist investigator"} {
		if !strings.Contains(second, want) {
			t.Fatalf("roster misses %q:\n%s", want, second)
		}
	}

	// The Lead prompt carries the specialist list; a worker's does not.
	leadIn := fakeInput(t, bin, "lead", "2")
	for _, want := range []string{"# Specialists", "designer (设计师)", "specialist field", "new member ID"} {
		if !strings.Contains(leadIn, want) {
			t.Fatalf("lead prompt misses %q:\n%s", want, leadIn)
		}
	}
	researchIn := fakeInput(t, bin, "worker", "1")
	if !strings.Contains(researchIn, "Agent: research") || !strings.Contains(researchIn, "## Specialist Guidance: 调查员") || !strings.Contains(researchIn, "先核实现有事实") {
		t.Fatalf("researcher ran without its definition:\n%s", researchIn)
	}
	if strings.Contains(researchIn, "General Engineer") || strings.Contains(researchIn, "# Specialists") {
		t.Fatalf("researcher input stacks defaults or gains lead-only sections:\n%s", researchIn)
	}

	// Two instances of one definition are independent members with the same
	// frozen snapshot; the second definition froze to its own version.
	vd := profileText(t, sink, "ui")
	if !strings.HasPrefix(vd, "specialist designer version ") || profileText(t, sink, "ui2") != vd {
		t.Fatalf("designer instances disagree: %q vs %q", vd, profileText(t, sink, "ui2"))
	}
	vr := profileText(t, sink, "research")
	if !strings.HasPrefix(vr, "specialist investigator version ") || vr == vd {
		t.Fatalf("investigator profile: %q", vr)
	}

	// The Lead's question reached the actual specialist member, and the
	// member's reply reached the Lead: direct discussion needs no relay, and
	// a Lead follow-up to a delivered member may resume its formal checkout
	// round with the same frozen identity.
	if _, err := os.Stat(filepath.Join(bin, "designer.data", "ui.in-2.md")); err != nil {
		t.Fatalf("ui never finished its formal phase\nlast events:\n%s", eventTail(t, sink, 300))
	}
	if _, err := os.Stat(filepath.Join(bin, "designer.data", "ui.in-3.md")); err != nil {
		t.Fatalf("ui reply round missing\nlast events:\n%s", eventTail(t, sink, 300))
	}
	uiReply := designerInput(t, bin, "ui", "3")
	if !strings.Contains(uiReply, "private discussion") || !strings.Contains(uiReply, "为何栅格优先于弹性布局?") {
		t.Fatalf("specialist member missed the direct message:\n%s", uiReply)
	}
	if got := profileText(t, sink, "ui"); vd != got {
		t.Fatalf("reply round drifted from the frozen identity: %q vs %q", vd, got)
	}
	leadIn4 := fakeInput(t, bin, "lead", "4")
	if !strings.Contains(leadIn4, "From ui: kept the grid, adjusted contrast") {
		t.Fatalf("lead never received the specialist's reply:\n%s", leadIn4)
	}

	// Delivery came from each member's resolved command: both designer files
	// were produced by the definition's own model, the report is a retained
	// commit-free result.
	for _, id := range []string{"ui", "ui2"} {
		got, err := exec.Command("git", "-C", repo, "show", res.Head+":design-"+id+".txt").Output()
		if err != nil || string(got) != id+"-designed\n" {
			t.Fatalf("delivery of %s: %q %v", id, got, err)
		}
	}
	entries, err := os.ReadDir(sink.artifactRoot)
	if err != nil || len(entries) == 0 {
		t.Fatalf("report artifact not archived: %v", err)
	}
	report := strings.Contains(sinkEvent(t, sink, "artifact", "research"), "report.md")
	if !report {
		t.Fatalf("artifact event missing for the report: %v", sink.kinds())
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(sink.artifactRoot, e.Name()))
		if err == nil && string(b) == "field report body" {
			report = true
		}
	}
	if !report {
		t.Fatalf("archived report content missing in %s", sink.artifactRoot)
	}

	// Every adopted result — including the commit-free report — has a
	// queryable adoption record naming its source, the real merged versions
	// and the version base. Code results keep their commits in the log; only
	// the report records "commits none".
	shaLine := regexp.MustCompile(`commits [0-9a-f]{10}, based on [0-9a-f]{10}`)
	var ui, ui2, research bool
	for _, e := range sink.events {
		if e.Kind != "adopt" {
			continue
		}
		switch e.To {
		case "ui", "ui2":
			if !strings.Contains(e.Text, "self-reported summary") || !strings.Contains(e.Text, "designed") ||
				!shaLine.MatchString(e.Text) || strings.Contains(e.Text, "commits none") {
				t.Fatalf("adopt event for %s lost the real commits: %+v", e.To, e)
			}
			if e.To == "ui" {
				ui = true
			} else {
				ui2 = true
			}
		case "research":
			if !strings.Contains(e.Text, "commits none, based on") || !strings.Contains(e.Text, "field report") {
				t.Fatalf("commit-free adopt event wrong: %+v", e)
			}
			research = true
		}
	}
	if !ui || !ui2 || !research {
		t.Fatalf("adoption records incomplete: %v", sink.kinds())
	}

	// The reviewer saw both adopted code contributions against the candidate.
	revIn := fakeInput(t, bin, "reviewer", "1")
	if !strings.Contains(revIn, "worker ui") || !strings.Contains(revIn, "worker ui2") {
		t.Fatalf("reviewer missed the adopted instances:\n%s", revIn)
	}
	if !strings.Contains(res.Evidence, "designed") {
		t.Fatalf("final evidence misses the delivered work: %s", res.Evidence)
	}

	// Structured collaboration facts: one non-secret session marker groups
	// the run, every member instance carries its frozen professional
	// identity, and each actual delegation, result and adoption is
	// machine-readable without parsing log wording. The claim credential
	// never appears in any recorded field.
	assertSessionMarker(t, sink, job.Claim)
	if inst := profileInstance(t, sink, "lead"); inst.Specialist != "builtin" {
		t.Fatalf("lead identity: %+v", inst)
	}
	if inst := profileInstance(t, sink, "review"); inst.Specialist != "builtin" {
		t.Fatalf("reviewer identity: %+v", inst)
	}
	for agent, want := range map[string]p.MemberInstance{
		"ui":       {Specialist: "designer", Name: "设计师"},
		"ui2":      {Specialist: "designer", Name: "设计师"},
		"research": {Specialist: "investigator", Name: "调查员"},
	} {
		if got := profileInstance(t, sink, agent); got.Specialist != want.Specialist || got.Name != want.Name || got.Version == "" {
			t.Fatalf("member %s identity = %+v, want %+v with a version", agent, got, want)
		}
	}
	if got, want := profileInstance(t, sink, "ui").Version, strings.TrimPrefix(vd, "specialist designer version "); got != want {
		t.Fatalf("structured designer version %q disagrees with the guidance version %q", got, want)
	}
	var assigns []p.Event
	for _, e := range eventsOfKind(t, sink, "assign") {
		if e.Agent != "lead" || e.To == "" || e.Text == "" || e.Delegation != 1 {
			t.Fatalf("assign event malformed: %+v", e)
		}
		assigns = append(assigns, e)
	}
	if len(assigns) != 3 {
		t.Fatalf("want the three actual delegations recorded, got %d: %+v", len(assigns), assigns)
	}
	doneCommits := map[string][]string{}
	for _, e := range eventsOfKind(t, sink, "done") {
		if e.Delegation != 1 {
			t.Fatalf("done event of %s lost its delegation: %+v", e.Agent, e)
		}
		for _, c := range e.Commits {
			if len(c) != 40 {
				t.Fatalf("done event of %s carries a partial SHA %q", e.Agent, c)
			}
		}
		doneCommits[e.Agent] = e.Commits
	}
	if len(doneCommits["ui"]) == 0 || len(doneCommits["ui2"]) == 0 {
		t.Fatalf("code results lost their commits: %+v", doneCommits)
	}
	if len(doneCommits["research"]) != 0 {
		t.Fatalf("commit-free report invented commits: %+v", doneCommits["research"])
	}
	for _, e := range eventsOfKind(t, sink, "adopt") {
		if e.Candidate != res.Head {
			t.Fatalf("adopt event for %s binds candidate %q, delivered %q", e.To, e.Candidate, res.Head)
		}
		if e.Delegation != 1 {
			t.Fatalf("adopt event for %s lost its delegation: %+v", e.To, e)
		}
		if e.To == "research" && len(e.Commits) != 0 {
			t.Fatalf("commit-free adoption invented commits: %+v", e)
		}
		if (e.To == "ui" || e.To == "ui2") && !slices.Equal(e.Commits, doneCommits[e.To]) {
			t.Fatalf("adoption of %s disagrees with the delivered commits: %+v vs %+v", e.To, e.Commits, doneCommits[e.To])
		}
	}
	// The reviewer's conclusion event links its member instance to the
	// formal round it recorded — the structured attribution a Server-side
	// projection reads, by session and member id, never by name or wording.
	decisions := 0
	for _, e := range eventsOfKind(t, sink, "decision") {
		if e.Role != "reviewer" {
			continue // the Lead's own decisions carry no review-round linkage
		}
		if e.Agent != "review" || e.ReviewRound != 1 {
			t.Fatalf("reviewer decision not linked to its member and formal round: %+v", e)
		}
		decisions++
	}
	if decisions != 1 {
		t.Fatalf("want the one recorded conclusion linked, got %d: %v", decisions, sink.kinds())
	}
	// #618 lifecycle fact, written through the real production logging
	// path: the review batch opening is one fixed-kind event authored by
	// the lead role, so the Server's milestone projection can render it
	// without parsing any wording. This run's review is the builtin
	// default reviewer, which never records an invitation round — the
	// event still records the batch opening itself.
	invites := eventsOfKind(t, sink, "review_invite")
	if len(invites) != 1 || invites[0].Agent != "lead" || invites[0].Role != "lead" {
		t.Fatalf("want the one review start recorded as review_invite: %+v", invites)
	}
	assertNoLogLeak(t, sink, "private-model-flag", skillDir)
}

// stagedInput returns the member input saved by stagedScript in its own
// data directory, so a test can assert what that member actually saw.
func stagedInput(t *testing.T, data, n string) string {
	t.Helper()
	return readMemberInput(t, filepath.Join(data, "in-"+n+".md"))
}

// sinkEvent returns the first event text matching kind and agent.
func sinkEvent(t *testing.T, sink *memSink, kind, agent string) string {
	t.Helper()
	for _, e := range sink.events {
		if e.Kind == kind && e.Agent == agent {
			return e.Text
		}
	}
	t.Fatalf("no %s event for %s: %v", kind, agent, sink.kinds())
	return ""
}

// TestSpecialtyChangeNeedsNewMember: a member ID stays with one specialty for
// the whole run. Re-assignment without a specialist reuses the frozen
// identity — the Lead never repeats the definition to continue a member —
// while an explicit specialty change, an unknown definition, an allowlist the
// worker role can never satisfy and an unreadable skill file are each
// rejected as a whole batch entry with a redacted diagnosis, and a new member
// ID composes freely.
func TestSpecialtyChangeNeedsNewMember(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/recompose"
	absent := filepath.Join(t.TempDir(), "absent.md")
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"t1","specialist":"designer"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"t2"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"t3","specialist":"planner"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"c","task":"t4","specialist":"ghost"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"d","task":"t5","specialist":"hobby"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"e","task":"t6","specialist":"broken"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"b","task":"plan it","specialist":"planner"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"probed staffing"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `if [ "$n" = 1 ]; then echo v1 > f.txt
elif [ "$n" = 2 ]; then echo v2 > f.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"v1 done"}}`,
		`{"name":"cv_done","arguments":{"summary":"v2 done"}}`,
		`{"name":"cv_done","arguments":{"summary":"plan done"}}`,
	})
	models := p.Models{
		Lead: lead, Worker: worker, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "designer", Name: "设计师", Prompt: "以栅格系统为先。"},
			{ID: "planner", Name: "规划师", Prompt: "先拆解目标再动手。"},
			{ID: "hobby", Name: "业余", Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_approve"}},
			{ID: "broken", Name: "残缺", Skills: []string{absent}},
		},
	}
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	res, err := Run(ctx, j, models, dir, sink)
	assertAsked(t, sink, res, err, "probed staffing")
	// #618: the cv_needs_input ask is its own structured kind, authored by
	// the lead role — never a decision, whose kind stays reserved for
	// reviewer conclusions.
	asks := eventsOfKind(t, sink, "asked")
	if len(asks) != 1 || asks[0].Agent != "lead" || asks[0].Role != "lead" {
		t.Fatalf("want the one cv_needs_input ask recorded as asked: %+v", asks)
	}

	notes := map[string]bool{}
	var requestID string
	for _, e := range sink.events {
		if e.Kind == "tool_call" && e.To == "cv_assign" {
			requestID = e.ID
		}
		if e.Kind == "note" && e.To == "lead" {
			text := e.Text
			if strings.Contains(text, "rejected worker id") {
				item, reason, ok := strings.Cut(text, ": ")
				if !ok || requestID == "" || item != "item "+requestID+"/1" {
					t.Fatalf("rejection %q does not match assignment %q", text, requestID)
				}
				text = reason
			}
			notes[text] = true
		}
	}
	// Only the explicit specialty change rejects member "a"; the rework
	// without a specialist reused the frozen identity.
	var aRejects []string
	for text := range notes {
		if strings.HasPrefix(text, `rejected worker id "a":`) {
			aRejects = append(aRejects, text)
		}
	}
	if len(aRejects) != 1 || !strings.Contains(aRejects[0], "specialty change on an existing member") {
		t.Fatalf("member a rejections wrong: %q", aRejects)
	}
	if !notes[`rejected worker id "c": unknown specialist "ghost"`] {
		t.Fatalf("unknown specialist not rejected: %v", notes)
	}
	var overBroad, brokenSkill bool
	for text := range notes {
		if strings.HasPrefix(text, `rejected worker id "d":`) && strings.Contains(text, "never offers") {
			overBroad = true
		}
		if strings.HasPrefix(text, `rejected worker id "e":`) && strings.Contains(text, "absent.md") {
			brokenSkill = true
		}
	}
	if !overBroad || !brokenSkill {
		t.Fatalf("over-broad or broken definitions not rejected: %v", notes)
	}
	// Only actual delegations are recorded: the rejected batch entries (a's
	// specialty change, c, d, e) leave no assign event, while a's accepted
	// rework is its second delegation under the frozen identity.
	assertSessionMarker(t, sink, j.Claim)
	var assigns []p.Event
	for _, e := range eventsOfKind(t, sink, "assign") {
		assigns = append(assigns, e)
		switch {
		case e.To == "a" && e.Delegation == 1 && e.Text == "t1":
		case e.To == "a" && e.Delegation == 2 && e.Text == "t2":
		case e.To == "b" && e.Delegation == 1 && e.Text == "plan it":
		default:
			t.Fatalf("unexpected or rejected assignment recorded: %+v", e)
		}
	}
	if len(assigns) != 3 {
		t.Fatalf("only the three accepted delegations must be recorded: %+v", assigns)
	}
	// The rework round still ran the frozen definition: same identity, same
	// version, no default stacking.
	if got := profileText(t, sink, "a"); !strings.HasPrefix(got, "specialist designer version ") {
		t.Fatalf("member a profile: %q", got)
	}
	version := strings.TrimPrefix(profileText(t, sink, "a"), "specialist designer version ")
	aIn2 := fakeInput(t, bin, "worker", "2")
	if !strings.Contains(aIn2, "ID designer, version "+version) || strings.Contains(aIn2, "General Engineer") {
		t.Fatalf("rework did not reuse the frozen specialty:\n%s", aIn2)
	}
	// The same ID reworked under the same specialty; the new ID composed the
	// other definition. Each identity carries exactly one profile.
	if got := profileText(t, sink, "b"); !strings.HasPrefix(got, "specialist planner version ") {
		t.Fatalf("member b profile: %q", got)
	}
	bIn := fakeInput(t, bin, "worker", "3")
	if !strings.Contains(bIn, "Agent: b") || !strings.Contains(bIn, "## Specialist Guidance: 规划师") || !strings.Contains(bIn, "先拆解目标再动手") {
		t.Fatalf("new member did not run its own definition:\n%s", bIn)
	}
}

// TestStopQueuedMemberTakesEffectImmediately: with the single worker slot
// held by a member that coordinates through real messages, cv_stop withdraws
// a queued member at once — its model never starts, the Lead keeps control
// without waiting for capacity, and the other members' work still integrates
// without mixing in the withdrawn one. The three members run three distinct
// specialist commands and write real files, so every assertion reads an
// actual outcome rather than a scheduling order.
func TestStopQueuedMemberTakesEffectImmediately(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/queued-stop"
	mark := filepath.Join(bin, "queued-marks")
	// w1 holds the only slot and drives the Lead through its rounds: round 1
	// asks the Lead to staff another member, round 2 waits for w2's
	// registration worktree, reports the roster and asks for the stop, and
	// round 3 hands off once the Lead's final assignment round begins.
	w1 := stagedScript(t, bin, filepath.Join(mark, "w1"), `1) echo one > w1.txt
   call cv_talk '{"to":"lead","message":"w1 phase one done; staff the next member"}' ;;
2) i=0; until [ -f '`+filepath.Join(bin, "w2-assigned")+`' ] || [ $i -gt 1200 ]; do sleep 0.05; i=$((i+1)); done
   [ -f '`+filepath.Join(bin, "w2-assigned")+`' ] || exit 24
   call cv_team '{}'
   call cv_talk '{"to":"lead","message":"w2 registered and queued; stop it now"}' ;;
3) i=0; until [ -f "$d/go" ] || [ $i -gt 1200 ]; do sleep 0.05; i=$((i+1)); done
   [ -f "$d/go" ] || exit 25
   call cv_done '{"summary":"w1 done"}' ;;`)
	// w2 must never reach a model session: any invocation leaves the marker.
	w2 := stagedScript(t, bin, filepath.Join(mark, "w2"), `*) touch "$d/ran"
   echo w2 > w2.txt
   call cv_done '{"summary":"w2 done"}' ;;`)
	w3 := stagedScript(t, bin, filepath.Join(mark, "w3"), `1) echo three > w3.txt
   call cv_done '{"summary":"w3 done"}' ;;`)
	// The lead's fifth round releases w1 only after the stop round took
	// effect, so w2 is provably queued behind w1's slot when it is stopped.
	lead := fakeModelIn(t, bin, "lead", fmt.Sprintf("if [ \"$n\" = 5 ]; then touch %q; fi", filepath.Join(mark, "w1", "go")), []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"first slice","specialist":"s1"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w2","task":"queued slice","specialist":"s2"}]}}`,
		`{"name":"cv_stop","arguments":{"to":"w2","summary":"not needed"}}`,
		`{"name":"cv_team","arguments":{"member":"w2"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w3","task":"after stop","specialist":"s3"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f w1.txt && test -f w3.txt && test ! -e w2.txt || exit 21`, []string{
		`{"name":"cv_approve","arguments":{"summary":"kept going"}}`,
	})
	staff := func(id string, argv []string) p.Specialist {
		return p.Specialist{ID: id, Name: id, Prompt: "按派工完成你这部分。",
			Model: argv, Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}}
	}
	models := p.Models{
		Lead: lead, Reviewer: reviewer, TimeoutSeconds: 30, MaxWorkers: 1,
		Specialists: []p.Specialist{staff("s1", w1), staff("s2", w2), staff("s3", w3)},
	}
	sink := &memSink{repo: repo}
	// The host fixture observes the queued member worktree appearing and
	// signals w1 through the shared writable GOCACHE fixture bin; the
	// sandboxed w1 no longer reads team runtime directories directly.
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			entries, _ := os.ReadDir(filepath.Join(dir, "wt"))
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "w2-") {
					_ = os.WriteFile(filepath.Join(bin, "w2-assigned"), []byte("1\n"), 0o644)
					return
				}
			}
			select {
			case <-watchDone:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	r, err := Run(ctx, j, models, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\nlast events:\n%s", err, r, eventTail(t, sink, 200))
	}
	// The queued member's model never started, and no session ever ran for it.
	if _, err := os.Stat(filepath.Join(mark, "w2", "ran")); !os.IsNotExist(err) {
		t.Fatal("the queued member's model started despite the immediate stop")
	}
	for _, e := range sink.events {
		if e.Kind == "model_in" && e.Agent == "w2" {
			t.Fatalf("queued member reached a model session: %+v", e)
		}
	}
	// Its identity was still recognized at registration time.
	if got := profileText(t, sink, "w2"); !strings.HasPrefix(got, "specialist s2 version ") {
		t.Fatalf("queued member identity not recorded: %q", got)
	}
	if !sink.hasEvent("note", "worker w2 failed: stopped before start") {
		t.Fatalf("queued stop not reported to the Lead: %v", sink.kinds())
	}
	if !sink.hasEvent("stop", "not needed") {
		t.Fatalf("stop decision not logged: %v", sink.kinds())
	}
	// While w1 held the only slot, the roster told the working and the queued
	// member apart; after the stop the member query shows stopped.
	roster := teamResult(t, sink, "w1", 1)
	for _, want := range []string{"workers active: 2, capacity: 1", "w1 (worker, working, specialist s1)", "w2 (worker, queued, specialist s2)"} {
		if !strings.Contains(roster, want) {
			t.Fatalf("roster misses %q:\n%s", want, roster)
		}
	}
	queried := teamResult(t, sink, "lead", 1)
	if !strings.Contains(queried, "w2 (worker, specialist s2, stopped)") {
		t.Fatalf("stopped member query wrong:\n%s", queried)
	}
	// The withdrawn result never mixed into delivery; both valid results did.
	if strings.Contains(r.Evidence, "w2 done") {
		t.Fatalf("withdrawn result mixed into delivery: %s", r.Evidence)
	}
	for _, want := range []string{"w1 done", "w3 done"} {
		if !strings.Contains(r.Evidence, want) {
			t.Fatalf("valid result %q lost: %s", want, r.Evidence)
		}
	}
	// Real files prove the surviving members' work.
	for id, want := range map[string]string{"w1": "one\n", "w3": "three\n"} {
		got, err := exec.Command("git", "-C", repo, "show", r.Head+":"+id+".txt").Output()
		if err != nil || string(got) != want {
			t.Fatalf("delivery of %s: %q %v", id, got, err)
		}
	}
}

// TestWorkerAnswerQueuesBehindCapacity: with MaxWorkers=1 the asking worker
// holds the only slot, so the idle teammate's answer round must queue for the
// next free slot — never run past the cap, never block the sender's tool
// call. The answer stays discussion-only, reaches the actual member, and the
// team still delivers both members' work after the queued answer completed.
func TestWorkerAnswerQueuesBehindCapacity(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/queued-answer"
	// The marks live in the shared build cache: members may write there
	// under the sandbox policy, a temp directory they cannot.
	mark := filepath.Join(bin, "queued-answer-marks")
	// b's answer round verifies the discussion notice and the actual question
	// arrived, then answers through cv_talk — the reply toolset offers no
	// formal delivery, so the round cannot hand off.
	b := stagedScript(t, bin, filepath.Join(mark, "b"), `1) echo part > b.txt
   call cv_done '{"summary":"b part ready"}' ;;
2) grep -qF 'private discussion' "$d/in-2.md" || { echo "reply round lost the discussion notice" >&2; exit 21; }
   grep -qF 'From a: a asks b: is the part ready?' "$d/in-2.md" || { echo "reply round missed the actual question" >&2; exit 22; }
   call cv_talk '{"to":"a","message":"answer from b: yes"}' ;;`)
	// a asks b while holding the only slot, checks the roster twice around
	// that question and ends its round; the revived round only proceeds once
	// b's answer is in its prompt.
	a := stagedScript(t, bin, filepath.Join(mark, "a"), `1) echo one > a.txt
   call cv_team '{}'
   call cv_talk '{"to":"b","message":"a asks b: is the part ready?"}'
   call cv_team '{}'
   call cv_done '{"summary":"a done"}' ;;
2) grep -qF 'From b: answer from b: yes' "$d/in-2.md" || { echo "a revival missed b answer" >&2; exit 27; }
   echo more >> a.txt
   call cv_done '{"summary":"a folded the answer"}' ;;`)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"b","task":"produce the part","specialist":"s2"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"coordinate with b","specialist":"s1"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"fold in b answer"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "", []string{
		`{"name":"cv_changes","arguments":{"summary":"fold in b answer first"}}`,
		`{"name":"cv_approve","arguments":{"summary":"all folded"}}`,
	})
	staff := func(id string, argv []string) p.Specialist {
		return p.Specialist{ID: id, Name: id, Prompt: "按派工完成你这部分。",
			Model: argv, Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}}
	}
	models := p.Models{
		Lead: lead, Reviewer: reviewer, TimeoutSeconds: 30, MaxWorkers: 1,
		Specialists: []p.Specialist{staff("s1", a), staff("s2", b)},
	}
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	r, err := Run(ctx, j, models, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\nlast events:\n%s", err, r, eventTail(t, sink, 200))
	}
	// While a held the only slot, the roster showed a working and b with a
	// returned result awaiting integration; after the question the answer
	// round is genuinely queued: counted as active beyond the capacity and
	// visible as queued, not working.
	first := teamResult(t, sink, "a", 1)
	for _, want := range []string{"workers active: 1, capacity: 1", "a (worker, working, specialist s1)", "b (worker, returned, awaiting integration, specialist s2)"} {
		if !strings.Contains(first, want) {
			t.Fatalf("roster before the question misses %q:\n%s", want, first)
		}
	}
	second := teamResult(t, sink, "a", 2)
	for _, want := range []string{"workers active: 2, capacity: 1", "a (worker, working, specialist s1)", "b (worker, queued, specialist s2)"} {
		if !strings.Contains(second, want) {
			t.Fatalf("roster after the question misses %q:\n%s", want, second)
		}
	}
	// The answer round only ran after a's round had fully ended and freed
	// the single slot: b's reply model input follows a's first model output
	// in the event log, so the cap was never exceeded.
	firstOutA, replyInB := -1, -1
	outsA, insB := 0, 0
	sink.mu.Lock()
	for i, e := range sink.events {
		if e.Kind == "model_out" && e.Agent == "a" {
			outsA++
			if outsA == 1 {
				firstOutA = i
			}
		}
		if e.Kind == "model_in" && e.Agent == "b" {
			insB++
			if insB == 2 {
				replyInB = i
			}
		}
	}
	sink.mu.Unlock()
	if firstOutA < 0 || replyInB < 0 || replyInB < firstOutA {
		t.Fatalf("answer round did not queue behind the working member: a model_out at %d, b reply model_in at %d", firstOutA, replyInB)
	}
	// The answer reached the actual member and was sent to the asker; the
	// revived round saw it in its prompt. The reply round could not deliver:
	// b formally handed off exactly once.
	if !sink.hasEvent("message", "answer from b: yes") {
		t.Fatalf("b's answer was never sent: %v\nlast events:\n%s", sink.kinds(), eventTail(t, sink, 200))
	}
	if got := stagedInput(t, filepath.Join(mark, "a"), "2"); !strings.Contains(got, "From b: answer from b: yes") {
		t.Fatalf("a's revival missed the direct answer:\n%s", got)
	}
	var bDone int
	for _, e := range sink.events {
		if e.Kind == "tool_call" && e.Agent == "b" && e.To == "cv_done" {
			bDone++
		}
	}
	if bDone != 1 {
		t.Fatalf("reply round delivered formally %d times", bDone)
	}
	// Both members' work integrated: a twice, b once, and the final tree
	// carries the real files.
	var aAdopt, bAdopt int
	for _, e := range sink.events {
		if e.Kind != "adopt" {
			continue
		}
		switch e.To {
		case "a":
			aAdopt++
		case "b":
			bAdopt++
		}
	}
	if aAdopt != 2 || bAdopt != 1 {
		t.Fatalf("adoption records wrong: a=%d b=%d", aAdopt, bAdopt)
	}
	for id, want := range map[string]string{"a": "one\nmore\n", "b": "part\n"} {
		got, err := exec.Command("git", "-C", repo, "show", r.Head+":"+id+".txt").Output()
		if err != nil || string(got) != want {
			t.Fatalf("delivery of %s: %q %v", id, got, err)
		}
	}
	if !strings.Contains(r.Evidence, "a folded the answer") || !strings.Contains(r.Evidence, "b part ready") {
		t.Fatalf("evidence misses the delivered work: %s", r.Evidence)
	}
}

// TestStopClosesInboxAndRevivalIsIsolated: a message queued for a working
// member must vanish with cv_stop — the revival under the same ID runs the
// new task with an empty inbox and no history of the cancelled round, a
// message sent while stopped fails instead of reporting success, the member
// query shows the real state, and the failed round's result never reaches the
// candidate while the integrated and revived work do.
func TestStopClosesInboxAndRevivalIsIsolated(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/stop-inbox"
	stale := "stale instruction for the cancelled round"
	// Round two announces itself to the Lead and then hangs, so the stale
	// message queues while the member is provably busy and the stop cancels
	// a live session.
	w := fakeModelIn(t, bin, "w", `if [ "$n" = 1 ]; then
  echo one > w1.txt
elif [ "$n" = 2 ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"lead","message":"second draft started"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  i=0; until [ $i -gt 1200 ]; do sleep 0.05; i=$((i+1)); done
elif [ "$n" = 3 ]; then
  echo two > w2.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"first draft done"}}`,
		`{"name":"cv_done","arguments":{"summary":"second draft done"}}`,
		`{"name":"cv_done","arguments":{"summary":"third draft done"}}`,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"first draft"}]}}`,
		`{"name":"cv_integrate","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"second draft"}]}}`,
		fmt.Sprintf(`{"name":"cv_talk","arguments":{"to":"w","message":%q}}`, stale),
		`{"name":"cv_stop","arguments":{"to":"w","summary":"not needed any more"}}`,
		`{"name":"cv_talk","arguments":{"to":"w","message":"ping a stopped member"}}`,
		`{"name":"cv_team","arguments":{"member":"w"}}`,
		// The wait returns only once the cancelled round has fully exited
		// (no active worker session), so the revival below never races a
		// member that is still tearing down as busy.
		`{"name":"cv_wait","arguments":{"summary":"let the stop land"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"third draft"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f w1.txt && test -f w2.txt || exit 21`, []string{
		`{"name":"cv_approve","arguments":{"summary":"kept the surviving work"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: w, Reviewer: reviewer, TimeoutSeconds: 30}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	r, err := Run(ctx, j, models, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\nlast events:\n%s", err, r, eventTail(t, sink, 200))
	}
	// The stale message really was pending while the member worked, and the
	// revived round neither saw it nor any cancelled-round history.
	if got := fakeInput(t, bin, "w", "2"); !strings.Contains(got, "second draft") {
		t.Fatalf("cancelled round never ran its task:\n%s", got)
	}
	revived := fakeInput(t, bin, "w", "3")
	for _, banned := range []string{"stale instruction", "second draft"} {
		if strings.Contains(revived, banned) {
			t.Fatalf("revival carries cancelled-round residue %q:\n%s", banned, revived)
		}
	}
	if !strings.Contains(revived, "third draft") {
		t.Fatalf("revival missed its new task:\n%s", revived)
	}
	// Exactly the stale message was ever queued for w: the ping while
	// stopped failed the tool call instead of reporting success, and nothing
	// resurfaced as undelivered at the end.
	var toW int
	for _, e := range sink.events {
		if e.Kind == "message" && e.To == "w" {
			toW++
		}
		if e.Kind == "undelivered" && strings.Contains(e.Text, "stale instruction") {
			t.Fatalf("stale message survived the stop: %+v", e)
		}
	}
	if toW != 1 {
		t.Fatalf("stopped member received %d messages", toW)
	}
	if !hasToolError(t, sink, "lead", "cv_talk") {
		t.Fatalf("talking to a stopped member must fail the tool call: %v", sink.kinds())
	}
	told := false
	for _, e := range sink.events {
		if e.Kind == "tool_error" && e.Agent == "lead" && e.To == "cv_talk" && strings.Contains(e.Text, "stopped") {
			told = true
		}
	}
	if !told {
		t.Fatal("the tool error does not tell the sender the member is stopped")
	}
	// The member query shows the withdrawn state while stopped.
	if queried := teamResult(t, sink, "lead", 1); !strings.Contains(queried, "w (worker, stopped)") {
		t.Fatalf("member query does not show stopped:\n%s", queried)
	}
	// The cancelled round's result never entered the candidate; the
	// integrated and revived work did.
	if strings.Contains(r.Evidence, "second draft done") {
		t.Fatalf("cancelled result mixed into delivery: %s", r.Evidence)
	}
	for _, want := range []string{"first draft done", "third draft done"} {
		if !strings.Contains(r.Evidence, want) {
			t.Fatalf("surviving result %q lost: %s", want, r.Evidence)
		}
	}
	for id, want := range map[string]string{"w1": "one\n", "w2": "two\n"} {
		got, err := exec.Command("git", "-C", repo, "show", r.Head+":"+id+".txt").Output()
		if err != nil || string(got) != want {
			t.Fatalf("delivery of %s: %q %v", id, got, err)
		}
	}
}

// TestLeadCanStopQueuedReply: with MaxWorkers=1 the asking worker a holds
// the only slot, so member b's answer round queues behind it. The Lead's
// cv_stop then withdraws b while the answer is still queued: the reply
// round's model never starts, the queued state is released at once, and b's
// already integrated work survives the withdrawal into the final delivery.
// Every ordering is enforced by data the scripts exchange (roster output,
// a marker the Lead writes only after the stop), never by sleep timing.
func TestLeadCanStopQueuedReply(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/stop-queued-reply"
	// The marks live in the shared build cache: members may write there
	// under the sandbox policy, a temp directory they cannot.
	mark := filepath.Join(bin, "stop-queued-reply-marks")
	// b runs exactly once, delivers a real file and is withdrawn before any
	// reply round could start; a second invocation fails loudly.
	b := stagedScript(t, bin, filepath.Join(mark, "b"), `1) echo part > b.txt
   call cv_done '{"summary":"b part ready"}' ;;`)
	// a only tells the Lead it holds the slot, then waits for the marker:
	// the Lead itself asks b the question and stops b, and a releases its
	// slot only after the Lead confirms the stop through the marker, so the
	// cv_stop's de-registration (which takes effect at the next round's end)
	// can never race with a's slot release.
	a := stagedScript(t, bin, filepath.Join(mark, "a"), `1) echo one > a.txt
   call cv_talk '{"to":"lead","message":"I hold the slot"}'
   i=0; until [ -f '`+filepath.Join(mark, "lead", "stopped")+`' ] || [ $i -gt 1200 ]; do sleep 0.05; i=$((i+1)); done
   [ -f '`+filepath.Join(mark, "lead", "stopped")+`' ] || exit 25
   call cv_done '{"summary":"a done"}' ;;`)
	// The Lead queues b's answer behind a's slot in round 4, stops b, and
	// touches the marker only in round 5 after the member query, so round 4
	// (including the cancellation of the queued reply) has fully ended
	// before a releases its slot — the orderings are strict in the log.
	lead := stagedScript(t, bin, filepath.Join(mark, "lead"), `1) call cv_assign '{"assignments":[{"id":"b","task":"produce the part","specialist":"s2"}]}' ;;
2) call cv_integrate '{}' ;;
3) call cv_assign '{"assignments":[{"id":"a","task":"coordinate with b","specialist":"s1"}]}' ;;
4) call cv_team '{}'
   call cv_talk '{"to":"b","message":"is the part ready?"}'
   call cv_team '{}'
   call cv_stop '{"to":"b","summary":"answer not needed"}' ;;
5) call cv_team '{"member":"b"}'
   touch '`+filepath.Join(mark, "lead", "stopped")+`' ;;
6) call cv_review '{"summary":"deliver the kept work"}' ;;`)
	reviewer := fakeModelIn(t, bin, "review", `test -f a.txt && test -f b.txt || exit 21`, []string{
		`{"name":"cv_approve","arguments":{"summary":"kept the integrated work"}}`,
	})
	staff := func(id string, argv []string) p.Specialist {
		return p.Specialist{ID: id, Name: id, Prompt: "Complete your part according to the assignment.",
			Model: argv, Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}}
	}
	models := p.Models{
		Lead: lead, Reviewer: reviewer, TimeoutSeconds: 30, MaxWorkers: 1,
		Specialists: []p.Specialist{staff("s1", a), staff("s2", b)},
	}
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	r, err := Run(ctx, j, models, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\nlast events:\n%s", err, r, eventTail(t, sink, 200))
	}
	// While a held the only slot, the Lead's roster showed a working and b
	// integrated; after the Lead's question the answer round is genuinely
	// queued.
	first := teamResult(t, sink, "lead", 1)
	for _, want := range []string{"workers active: 1, capacity: 1", "a (worker, working, specialist s1)", "b (worker, integrated, specialist s2)"} {
		if !strings.Contains(first, want) {
			t.Fatalf("roster before the question misses %q:\n%s", want, first)
		}
	}
	second := teamResult(t, sink, "lead", 2)
	if !strings.Contains(second, "b (worker, queued, specialist s2)") {
		t.Fatalf("roster does not show the queued reply:\n%s", second)
	}
	// After the stop the member query shows the withdrawn state — the queued
	// reply released its slot and busy state instead of lingering.
	queried := teamResult(t, sink, "lead", 3)
	if !strings.Contains(queried, "b (worker, specialist s2, stopped)") {
		t.Fatalf("stopped member query wrong:\n%s", queried)
	}
	// The queued reply round never started: b reached exactly one model
	// session, its formal delivery round.
	insB := 0
	for _, e := range sink.events {
		if e.Kind == "model_in" && e.Agent == "b" {
			insB++
		}
	}
	if insB != 1 {
		t.Fatalf("b ran %d model sessions; the stopped reply round must never start", insB)
	}
	if !sink.hasEvent("stop", "answer not needed") {
		t.Fatalf("stop decision not logged: %v", sink.kinds())
	}
	// The withdrawn reply left no answer behind, and the member's already
	// integrated work plus a's own result both reached the delivery.
	for _, e := range sink.events {
		if e.Kind == "message" && e.Agent == "b" {
			t.Fatalf("the cancelled reply round still answered: %+v", e)
		}
	}
	for _, want := range []string{"b part ready", "a done"} {
		if !strings.Contains(r.Evidence, want) {
			t.Fatalf("surviving result %q lost: %s", want, r.Evidence)
		}
	}
	for id, want := range map[string]string{"a": "one\n", "b": "part\n"} {
		got, err := exec.Command("git", "-C", repo, "show", r.Head+":"+id+".txt").Output()
		if err != nil || string(got) != want {
			t.Fatalf("delivery of %s: %q %v", id, got, err)
		}
	}
}

// newSkillCache returns the empty per-run skill cache bindRoles expects.
func newSkillCache() map[string][]skill { return map[string][]skill{} }
