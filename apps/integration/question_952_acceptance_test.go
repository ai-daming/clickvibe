package integration

// Combined #952 acceptance over the production stack. The conversation is
// the same one the #556 handoff fixture exercises: a real server.Server desk
// backed by a local Git host, the public console HTTP entry, a real Intake
// process, and a deterministic model double standing in for the real LLM.
// The issue is then delivered to a genuinely merged and closed state by a
// real Runner with deterministic Team model CLIs (the local_test delivery
// template). Only after that do the consecutive post-merge Web questions
// start: each round travels HTTP → Connector → Intake → the authorized Desk
// reads, and the assertions check the shared entry's actual history, the
// verifiable provenance of the answers, the untouched issue state and zero
// unintended comments.
//
// The model double replaces the real LLM. It is a deterministic shell
// script bound to the Intake MCP endpoint: for the creation rounds it reads
// the cited material locator and creates the issue exactly like the #556
// fixture double; for the post-merge rounds it answers only from what the
// round's authorized tools and the carried history return, and it echoes
// the raw tool output so the test can verify the provenance of every claim.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// q952Model is the deterministic Intake model double. The authorization
// probe sees only the current words; discussion rounds branch on the
// current message under ## Current Message and read the carried history
// separately (a recap question quotes the earlier question, so a
// whole-prompt match would reroute Q2 into Q1).
func q952Model(t *testing.T, dir string) []string {
	t.Helper()
	return fake(t, dir, "q952.sh", `set -eu
prompt=$(cat)
call(){
 curl --noproxy '*' -fsS -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$1"'","arguments":'"$2"'}}' "$CLICKVIBE_MCP"
}
id=$(printf '%s\n' "$prompt" | sed -n 's/^> .*material_id=\([a-zA-Z0-9_-]*\).*/\1/p' | head -1)
# Real Intake renders carried history under ## Recent Conversation and the
# round's own words under ## Current Message: the history must never
# select the branch (a recap question quotes the earlier question, so a
# whole-prompt match would reroute Q2 into Q1). The branch keys on the
# current message only; the carried history is read separately for the
# recap and the associated issue identity.
current=$(printf '%s\n' "$prompt" | sed -n '/^## Current Message$/,$p' | grep '^> ' || true)
hist=$(printf '%s\n' "$prompt" | sed -n '1,/^## Current Message$/p')
case "$prompt" in
  *cv_authorize_issue*)
    # Authorization sees only the proposer's current words enclosed by
    # the <<<USER ... USER>>> markers; system-provided scope data and the
    # trailing instruction stay outside the matched region.
    authmsg=$(printf '%s\n' "$prompt" | sed -n '/^<<<USER$/,/^USER>>>$/p' | sed '1d;$d')
    case "$authmsg" in *按这个开始吧*) call cv_authorize_issue '{}' >/dev/null;; esac;;
  *)
case "$current" in
  *产品完成度*)
    # Answer only from the round's authorized reads: the issue record(s)
    # themselves, echoed verbatim inside <record>…</record> so the test
    # can check the provenance of the echo separately from the generated
    # answer lines. The carried history states the issue identity as
    # #<id> (creation receipt and delivery events); read that exact
    # record by ID — from history, never from the current question.
    rid=$(printf '%s\n' "$hist" | sed -n 's/^.*#\([0-9a-f]\{12,\}\).*$/\1/p' | head -1)
    if [ -n "$rid" ]; then
      record=$(call cv_issues "{\"id\":\"$rid\"}")
    else
      record=$(call cv_issues '{}')
    fi
    # Every claim below is derived from the exact projection fields of the
    # echoed record: merge from the PR merged=true field, testing from the
    # actually-executed check lines in the delivery evidence, default and
    # actual model separately from their named evidence gaps, deployment
    # from its always-present gap. Nothing is claimed that the record does
    # not carry.
    echo "<record>$record</record>"
    if printf '%s' "$record" | grep -q 'merged=true'; then
      comp=$(printf '%s' "$record" | grep -o 'Completion: [^\\n"]*' | head -1)
      echo "合并：PR 字段 merged=true。${comp}"
    else
      echo "合并：记录未见 merged=true 字段，合并状态未能核实。"
    fi
    checks=$(printf '%s' "$record" | grep -o 'check [0-9]* passed ([^)"]*)' | tr '\n' '；')
    if [ -n "$checks" ]; then
      echo "测试：交付证据中已执行的检查：${checks}。"
    else
      echo "测试：交付证据未见已执行的检查记录，Configured checks 仅是配置数量。"
    fi
    if printf '%s' "$record" | grep -q 'config.default_model'; then
      echo "模型（默认）：记录将 config.default_model 列为证据缺口，默认模型无据可查。"
    else
      echo "模型（默认）：记录未携带默认模型信息，无法核实。"
    fi
    model_use=$(printf '%s' "$record" | grep -o 'source=[a-z-]*[^\\n"]*' | head -2 | tr '\n' '；')
    if [ -n "$model_use" ]; then
      echo "模型（实际）：记录的实际模型行：${model_use}。"
    elif printf '%s' "$record" | grep -q 'runtime.model'; then
      echo "模型（实际）：记录将 runtime.model 列为证据缺口，实际执行模型无据可查。"
    else
      echo "模型（实际）：记录未携带实际模型信息，无法核实。"
    fi
    if printf '%s' "$record" | grep -q 'deployment'; then
      echo "上线：记录将 deployment 列为证据缺口，无上线记录可查。"
    else
      echo "上线：记录未观测到上线证据。"
    fi;;
  *刚才问了什么*)
    asked=$(printf '%s\n' "$hist" | grep '^> .*产品完成度怎么样' | head -1)
    echo "你刚才问过：${asked#> }"
    echo "以上来自本会话的真实历史。";;
  *按这个开始吧*)
    [ -n "$id" ] || exit 21
    call cv_prepare_issue '{}' >/dev/null
    receipt=$(call cv_create_issue '{"title":"修复登录拒绝连接","body":"## Problem & Evidence\n- 材料 material_id='"$id"' `+handoffLocator+` 核对：登录失败为拒绝连接\n\n## Goal\n- 按拒绝连接修复\n\n## Acceptance Criteria\n- [ ] 登录失败时明确提示拒绝连接\n\n## Dependencies\n- None\n\nArchitecture impact: none"}')
    # The receipt is echoed verbatim so the issue identity reaches the
    # carried history of every later round.
    echo "已按更正提交。建单回执：$receipt";;
  *material_id*)
    [ -n "$id" ] || exit 22
    call cv_material '{"id":"'"$id"'","locate":{"lines":"3"}}' | grep -q '拒绝连接' || exit 23
    echo 好;;
  *) echo 这是测试;;
esac;;
esac`)
}

// q952Start mirrors handoffStart with the #952 model double: the full
// production stack with a live Intake process over the shared registry.
func q952Start(t *testing.T, pr p.Project, hostRoot, archive, dataDir, modelDir string) (string, *server.Server) {
	t.Helper()
	h, err := host.Open(pr, hostRoot)
	if err != nil {
		t.Fatal(err)
	}
	desk, err := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	registry := intakeapi.NewRegistry(handoffToken)
	callbacks := httptest.NewServer(registry)
	discussion := httptest.NewServer(intake.Handler(intake.Config{DataDir: t.TempDir(), Server: callbacks.URL, Model: q952Model(t, modelDir)}, handoffToken))
	ui, err := connector.New(desk, connector.Config{
		DataDir:       dataDir,
		Registry:      registry,
		Token:         handoffToken,
		WebDiscussion: true, // server.json 顶层 web_discussion → connector.Config
		Intake:        connector.Endpoint{URL: discussion.URL, Timeout: 120},
	})
	if err != nil {
		t.Fatal(err)
	}
	console := httptest.NewServer(desk.Handler(handoffExec, "admin", handoffConsole, ui))
	t.Cleanup(console.Close)
	t.Cleanup(callbacks.Close)
	t.Cleanup(discussion.Close)
	// Production wiring (clickvibe-server main.go): the connector's
	// persistent material store backs the claim-bound evidence entry.
	desk.SetEvidenceSource(ui)
	return console.URL, desk
}

// q952Deliver drives the created issue through a real Runner with
// deterministic Team model CLIs to a genuinely merged and closed state
// (the local_test delivery template, minimal single-file scope).
func q952Deliver(t *testing.T, desk *server.Server, consoleURL string, pr p.Project, issueID string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(pr.Path, "feature.txt")); err == nil {
		t.Fatal("feature.txt exists before delivery")
	}
	bin := t.TempDir()
	models := p.Models{
		Lead: fake(t, bin, "lead", `cat >/dev/null
if test -f "$TMPDIR/assigned"; then
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"integrate"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
else
 touch "$TMPDIR/assigned"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"one","task":"create feature.txt"}],"spec":"one file"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
fi
`),
		Worker: fake(t, bin, "worker", `cat >/dev/null
echo complete > feature.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"wrote feature.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`),
		Reviewer: fake(t, bin, "reviewer", `cat >/dev/null
test -f feature.txt || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified feature.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`),
		TimeoutSeconds: 30,
	}
	cfg := node.Config{Server: consoleURL, Runtime: t.TempDir(), Models: models}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := node.Serve(ctx, cfg, handoffExec, "", true, team.Run); err != nil {
		logs, _ := desk.Logs(t.Context(), pr.Name, issueID)
		dump, _ := json.Marshal(logs)
		if len(dump) > 2000 {
			dump = dump[len(dump)-2000:]
		}
		t.Fatal(err, string(dump))
	}
}

// q952WaitMerged polls the desk until the issue reports the merged, closed
// terminal state, or fails after a bounded wait.
func q952WaitMerged(t *testing.T, desk *server.Server, pr p.Project, issueID string) p.Item {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		it, err := desk.Item(t.Context(), pr.Name, issueID)
		if err != nil {
			t.Fatal(err)
		}
		if it.Status == "closed" && it.PR.Merged {
			return it
		}
		if time.Now().After(deadline) {
			t.Fatalf("issue never reached merged/closed: %+v", it)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func q952Talk(t *testing.T, consoleURL, convID, project, text string) (int, string) {
	t.Helper()
	res := handoffCall(t, "POST", consoleURL+"/api/conversations/talk", "", "", "admin", handoffConsole,
		map[string]string{"conversation_id": convID, "project": project, "text": text})
	return res.code, string(res.body)
}

// q952AnswerPart splits the reply into the generated answer lines and the
// verbatim record echo: the double fences the echoed cv_issues output in
// <record>…</record>, and every claim assertion below runs on what remains.
// Seeing a field inside the verbatim echo alone can therefore never satisfy
// a generated-line assertion, and a negative sentence mentioning a field
// cannot stand in for the exact positive claim line.
func q952AnswerPart(t *testing.T, reply string) string {
	t.Helper()
	start := strings.Index(reply, "<record>")
	end := strings.Index(reply, "</record>")
	if start < 0 || end < start {
		t.Fatalf("reply carries no fenced record echo:\n%s", reply)
	}
	return reply[:start] + reply[end+len("</record>"):]
}

func TestPostMergeWebQuestions952ThroughProductionPaths(t *testing.T) {
	pr := repo(t)
	// A second existing real Runner check carrying a harmless stable
	// marker: its evidence line ("check 1 passed (... echo
	// q952-check-marker)") is the real check record the testing answer
	// must cite, not a hardcoded claim.
	pr.Checks = append(pr.Checks, []string{"sh", "-c", "echo q952-check-marker"})
	hostRoot, archive, dataDir := t.TempDir(), t.TempDir(), t.TempDir()
	modelDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(modelDir, 0700); err != nil {
		t.Fatal(err)
	}
	consoleURL, desk := q952Start(t, pr, hostRoot, archive, dataDir, modelDir)

	// Round 1: the private log travels as an attachment; the double reads
	// only the corrected locator and never creates from material text.
	res := handoffUpload(t, consoleURL, fmt.Sprintf(`{"project":%q,"text":"帮我看看这份日志，先别动手"}`, pr.Name), "app.log", []byte(handoffLog))
	if res.code != 200 {
		t.Fatalf("round1 %d %s", res.code, res.body)
	}
	var turn struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := json.Unmarshal(res.body, &turn); err != nil || turn.ConversationID == "" {
		t.Fatalf("round1 turn %s %v", res.body, err)
	}
	// Round 2: the proposer authorizes; the issue is created through the
	// real desk, and the double echoes the creation receipt into history.
	res = handoffCall(t, "POST", consoleURL+"/api/conversations/talk", "", "", "admin", handoffConsole,
		map[string]string{"conversation_id": turn.ConversationID, "project": pr.Name, "text": "更正：不是超时，是拒绝连接。按这个开始吧"})
	if res.code != 200 {
		t.Fatalf("round2 %d %s", res.code, res.body)
	}
	items, err := desk.Items(t.Context(), pr.Name)
	if err != nil || len(items) != 1 {
		t.Fatalf("created %d %+v %v", len(items), items, err)
	}
	issue := items[0].Issue

	// A real Runner delivers the issue to the merged, closed terminal state
	// through the production claim path.
	q952Deliver(t, desk, consoleURL, pr, issue.ID)
	merged := q952WaitMerged(t, desk, pr, issue.ID)
	mergedJSON, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}

	// Baseline: the comments the delivery legitimately left on the issue.
	_, baseComments, err := desk.Discussion(t.Context(), pr.Name, issue.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Post-merge question 1: product completeness, testing and model in one
	// consecutive question on the same conversation.
	code, body := q952Talk(t, consoleURL, turn.ConversationID, pr.Name, "这个任务合并了吗？产品完成度怎么样？测试和模型分别用了什么？")
	if code != 200 {
		t.Fatalf("question1 %d %s", code, body)
	}
	var q1 struct {
		ConversationID string `json:"conversation_id"`
		Reply          string `json:"reply"`
	}
	if err := json.Unmarshal([]byte(body), &q1); err != nil {
		t.Fatalf("question1 turn %s %v", body, err)
	}
	if q1.ConversationID != turn.ConversationID {
		t.Fatalf("question1 left the conversation: %s", body)
	}
	// Provenance: the answer must cite the actually merged issue record, so
	// the real issue ID — reachable only through the round's authorized
	// desk read — must appear in the reply alongside the merged status.
	// Provenance distinction (hardened scope): the double generates no
	// issue ID or head in its answer lines — it derives the id from carried
	// history and cites the record via the verbatim <record> echo. So the
	// provenance assertions run on the echoed record, not on the generated
	// answer part; if a future double generates provenance in answer
	// lines, move these assertions onto q952AnswerPart output instead.
	echoStart := strings.Index(q1.Reply, "<record>")
	echoEnd := strings.Index(q1.Reply, "</record>")
	if echoStart >= 0 && echoEnd > echoStart {
		echo := q1.Reply[echoStart:echoEnd]
		if !strings.Contains(echo, issue.ID) {
			t.Fatalf("question1 record echo carries no verifiable issue record: %s", q1.Reply)
		}
		if head := merged.PR.Head; head != "" && !strings.Contains(echo, head) {
			t.Fatalf("question1 record echo does not cite the actual candidate head %s: %s", head, q1.Reply)
		}
	}
	if !strings.Contains(q1.Reply, issue.ID) {
		t.Fatalf("question1 answer carries no verifiable issue record: %s", q1.Reply)
	}
	if head := merged.PR.Head; head != "" && !strings.Contains(q1.Reply, head) {
		t.Fatalf("question1 answer does not cite the actual candidate head %s: %s", head, q1.Reply)
	}
	// Generated answer lines, asserted apart from the verbatim record echo:
	// the merge claim must be the exact positive line derived from the
	// record's merged=true field plus the exact closed+merged completion
	// wording — a negation or a bare field inside the echo proves nothing.
	t.Logf("question1 record echo:\n%s", q1.Reply)
	answer := q952AnswerPart(t, q1.Reply)
	t.Logf("question1 generated answer lines:\n%s", answer)
	if !strings.Contains(answer, "合并：PR 字段 merged=true。") {
		t.Fatalf("question1 answer lines lack the positive merged=true claim; full reply:\n%s", q1.Reply)
	}
	if !strings.Contains(answer, "已完成（PR 已合并且工单已关闭）") {
		t.Fatalf("question1 answer lines lack the exact closed+merged completion line:\n%s", answer)
	}
	// The testing answer must come from the real executed check records,
	// both of the project's configured checks as actually passed in the
	// delivery evidence — not a hardcoded review claim and not a mere
	// configured-check count. Exact logged wording, both commands:
	if !strings.Contains(answer, "测试：交付证据中已执行的检查：") ||
		!strings.Contains(answer, "check 0 passed (test -f feature.txt)") ||
		!strings.Contains(answer, "check 1 passed (sh -c echo q952-check-marker)") {
		t.Fatalf("question1 answer lines do not cite both real executed check records:\n%s", answer)
	}
	// Default and actual model asserted separately from payload facts, each
	// as its own generated line. Neither has an observed source in this
	// delivery (deterministic Team CLIs report no usage; no model config
	// tool exists), so the payload names both gaps exactly, and deployment
	// is explicitly absent.
	if !strings.Contains(answer, "模型（默认）：记录将 config.default_model 列为证据缺口") {
		t.Fatalf("question1 answer lines lack the default-model gap line:\n%s", answer)
	}
	// The actual model has no observed source in this delivery
	// (deterministic Team CLIs report no usage; no model config tool
	// exists), so the payload names the runtime.model gap exactly — a bare
	// 模型（实际）： prefix proves nothing.
	if !strings.Contains(answer, "模型（实际）：记录将 runtime.model 列为证据缺口") {
		t.Fatalf("question1 answer lines lack the exact runtime.model gap line:\n%s", answer)
	}
	if !strings.Contains(answer, "上线：记录将 deployment 列为证据缺口") {
		t.Fatalf("question1 answer lines lack the deployment gap line:\n%s", answer)
	}

	// Post-merge question 2: the follow-up must be answered from the real
	// carried history, quoting the previous question's own wording.
	code, body = q952Talk(t, consoleURL, turn.ConversationID, pr.Name, "刚才问了什么？")
	if code != 200 {
		t.Fatalf("question2 %d %s", code, body)
	}
	var q2 struct {
		Reply string `json:"reply"`
	}
	if err := json.Unmarshal([]byte(body), &q2); err != nil {
		t.Fatalf("question2 turn %s %v", body, err)
	}
	if !strings.Contains(q2.Reply, "你刚才问过：") || !strings.Contains(q2.Reply, "产品完成度怎么样") {
		t.Fatalf("question2 answer does not quote the previous question from history: %s", q2.Reply)
	}
	t.Logf("question2 reply:\n%s", q2.Reply)

	// The questions must not touch the issue: same terminal state, same
	// body, zero unintended comments, and no new issue anywhere.
	now, err := desk.Item(t.Context(), pr.Name, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	nowJSON, err := json.Marshal(now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(nowJSON, mergedJSON) {
		t.Fatalf("post-merge questions changed the issue:\nbefore: %s\nafter:  %s", mergedJSON, nowJSON)
	}
	_, comments, err := desk.Discussion(t.Context(), pr.Name, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != len(baseComments) {
		t.Fatalf("post-merge questions wrote %d unintended comments (baseline %d): %+v",
			len(comments)-len(baseComments), len(baseComments), comments[len(baseComments):])
	}
	items, err = desk.Items(t.Context(), pr.Name)
	if err != nil || len(items) != 1 || items[0].Issue.ID != issue.ID {
		t.Fatalf("post-merge questions changed the project issues: %+v %v", items, err)
	}
}
