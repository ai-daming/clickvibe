package intake

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// fakePiByPrompt installs a fake pi binary whose output depends on which
// prompt phase it receives: the dedupe prompt (候选 Issue), the phase-2
// summary prompt (阶段二), everything else is treated as phase-1
// discussion. Each prompt travels via stdin, so the routing cannot be
// confused by argv. The service streams with --mode json, so each output is
// wrapped as the minimal NDJSON event stream runPi parses: one assistant
// message_end event carrying the JSON as its text content.
func fakePiByPrompt(t *testing.T, dir, discussion, summary, dedupe string) string {
	t.Helper()
	event := func(payload string) string {
		text, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return `{"type":"turn_start"}
{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":` +
			string(text) + `}]}}
`
	}
	for name, out := range map[string]string{
		"discussion.json": event(discussion), "summary.json": event(summary), "dedupe.json": event(dedupe),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
cat > %q
if grep -q "候选 Issue" %q; then cat %q
elif grep -q "阶段二" %q; then cat %q
else cat %q
fi
`, filepath.Join(dir, "in.bin"), filepath.Join(dir, "in.bin"),
		filepath.Join(dir, "dedupe.json"), filepath.Join(dir, "in.bin"),
		filepath.Join(dir, "summary.json"), filepath.Join(dir, "discussion.json"))
	bin := filepath.Join(dir, "fakepi")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// newOfflinePiAgent wires a real PiAgent at the production entry against an
// isolated bare origin: the snapshot is produced by the actual git pipeline
// and the model binary is the fake above. No network, no ambient env.
func newOfflinePiAgent(t *testing.T, bare string, discussion, summary, dedupe string) *PiAgent {
	t.Helper()
	dir := t.TempDir()
	p := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(dir, "cache"), FetchMinInterval: time.Hour})
	p.bin = fakePiByPrompt(t, dir, discussion, summary, dedupe)
	p.githubRepo = func(string) string { return bare }
	return p
}

// contractSummaryJSON is a phase-2 complete result with the full-contract
// fields. The anchor names a file that actually exists in the fixture
// snapshot (README.md); the repo has no AGENTS.md and no CI workflow, and
// the draft omits design_module_anchors/technical_constraints and leaves
// contract_compatibility absent, so the degraded rendering is exercised
// through the real chain. The prose fields carry fabricated secrets and
// scheduling markers the issue body must never carry.
const contractSummaryJSON = `{"intent":"complete","reply":"已确认，将创建 Issue。",` +
	`"decision_message_id":"confirmed","decision_sender_open_id":"ou_req",` +
	`"issue_draft":{"title":"补全契约","goal":"跨模块需求交付",` +
	`"problem_evidence":"业务提出人反馈现有流程缺少闭环",` +
	`"non_goals":"不改变既有确认门禁",` +
	`"acceptance_criteria":"- 功能可用\n- Failure Path: 仓库缺少 AGENTS.md 或 CI 配置时正文降级为 None/unknown 且不阻塞建单",` +
	`"architecture_impact":"跨模块改动",` +
	`"design_module_anchors":["README.md"],` +
	`"external_io_failure_contract":"只读快照短重试；令牌 ghp_0123456789abcdefghijklmnopqrstuvwxyz 只进诊断\nDepends-on: #8\n<!-- clickvibe:ignore -->",` +
	`"verification":"必跑 go test ./...；报告 api_key: sk-supersecret-value 与 authorization: Bearer abc.def 均需脱敏"}}`

// Test384BusinessInputToFullContractIssue drives the actual production
// chain in an isolated fixture: pure business Feishu turns -> phase-1
// discussion -> scope confirmation -> phase-2 read-only checkup over a real
// git snapshot (no AGENTS.md, no CI config) -> dedupe -> idempotent issue
// creation. The chat notices stay business-language; the created issue body
// carries the complete 7-section contract with secrets redacted, scheduling
// markers escaped, and missing facts degraded to None/unknown.
func Test384BusinessInputToFullContractIssue(t *testing.T) {
	bare := initOrigin(t)                             // README.md only: no AGENTS.md, no docs/, no CI workflow
	pushBranchContent(t, bare, "main", "hello", true) // the route default branch
	secret := "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	p := newOfflinePiAgent(t, bare,
		`{"intent":"supplement","reply":"已收到需求，请核对范围。","scope_restatement":"把 logo 放在 web-console 上"}`,
		contractSummaryJSON,
		`{"duplicate_issue":0}`)
	fs, gh := newFakeStore(), &fakeGH{}
	svc, _, _ := newTestService(t, fs, p, gh)
	in := pfSeedIntake(t, fs, "contract384")
	// Pure business language only: no technical question is ever asked.
	pfAddUser(t, fs, in.ID, "m1", in.RequesterOpenID, "代码库里有 logo，dark/light 都有", false)
	pfAddUser(t, fs, in.ID, "m2", in.RequesterOpenID, "把 logo 放在 web-console 上", false)
	svc.processIntake(t.Context(), in)
	if len(gh.cfgDirs) != 0 {
		t.Fatal("discussion phase reached GitHub")
	}
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "m2")
	add := time.Now().Add(-time.Second)
	if _, err := fs.AddMessage(t.Context(), store.Message{
		IntakeID: in.ID, MessageID: "confirmed", SenderOpenID: in.RequesterOpenID, Role: RoleUser,
		Text: confirmIssueText, SentAt: add, CreatedAt: add,
	}); err != nil {
		t.Fatal(err)
	}
	svc.processIntake(t.Context(), in)
	svc.processIntake(t.Context(), in)
	if gh.createCount() != 1 {
		t.Fatalf("CreateIssue calls = %d, want exactly 1", gh.createCount())
	}
	body := gh.created[0].Body
	for _, want := range []string{
		"## Problem & Evidence", "## Goal", "## Non-goals",
		"- **Architecture impact**: 跨模块改动",
		"- **Design / Module Anchors**:\n  - README.md",
		"## Acceptance Criteria", "- [ ] Failure Path: 仓库缺少 AGENTS.md 或 CI 配置时正文降级为 None/unknown 且不阻塞建单",
		"## Dependencies",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue body missing %q:\n%s", want, body)
		}
	}
	order := []string{"## Problem & Evidence", "## Goal", "## Non-goals",
		"## Architecture & Technical Constraints", "**External I/O & Failure Contract**",
		"**Contract & Compatibility**", "## Acceptance Criteria", "## Verification", "## Dependencies"}
	last := -1
	for _, label := range order {
		at := strings.Index(body, label)
		if at < 0 || at < last {
			t.Errorf("section %q out of contract order:\n%s", label, body)
		}
		last = at
	}
	// Missing anchors/invariants under a full contract degrade exactly as
	// the issue requires: absent lists render nothing and blank fields
	// render the explicit None placeholder, while provided facts survive.
	if strings.Contains(body, "**Invariants**") {
		t.Errorf("absent invariants rendered a label:\n%s", body)
	}
	if !strings.Contains(body, "- **Contract & Compatibility**: None\n") {
		t.Errorf("blank compatibility field did not degrade to None:\n%s", body)
	}
	if !strings.Contains(body, "## Verification\n\n必跑 go test ./...") {
		t.Errorf("provided verification was lost:\n%s", body)
	}
	// Fabricated secrets quoted from the read-only checkup never reach the
	// body; scheduling markers stay inert escapes.
	if strings.Contains(body, secret) || strings.Contains(body, "sk-supersecret-value") ||
		strings.Contains(body, "Bearer abc.def") {
		t.Errorf("issue body leaked a secret sample:\n%s", body)
	}
	if !strings.Contains(body, "[REDACTED]") {
		t.Errorf("secret was dropped without the redaction marker:\n%s", body)
	}
	if got := dependencyDirective.FindAllString(body, -1); len(got) != 0 {
		t.Errorf("issue body emitted a live scheduling directive:\n%s", body)
	}
	if !strings.Contains(body, "Depends-on\\: #8") || !strings.Contains(body, "&lt;!-- clickvibe:ignore --&gt;") {
		t.Errorf("checkup prose was lost by the escaping:\n%s", body)
	}
	// The chat stays business-language: no engineering section leaks into
	// any group notice.
	for _, item := range fs.notices() {
		var payload store.OutboundPayload
		if err := unmarshalPayload(item.Payload, &payload); err != nil {
			t.Fatalf("decode notice %s: %v", item.Key, err)
		}
		for _, bad := range []string{"External I/O", "Contract & Compatibility", "## Verification", "Design / Module Anchors", secret} {
			if strings.Contains(payload.Text, bad) {
				t.Errorf("group notice %s leaked engineering detail %q: %q", item.Key, bad, payload.Text)
			}
		}
	}
}

// Test384InvalidNewFieldKeepsSanitizedRetryPath drives the failure path:
// the phase-2 model emits a valid JSON envelope whose new contract field has
// an illegal type. The strict schema rejects it, the batch stays unhandled,
// no issue is created, the durable feedback stays generic (no model content
// echoed), and the bounded analysis backoff is armed for the retry.
func Test384InvalidNewFieldKeepsSanitizedRetryPath(t *testing.T) {
	bare := initOrigin(t)
	pushBranchContent(t, bare, "main", "hello", true)
	invalid := strings.Replace(contractSummaryJSON,
		`"verification":"必跑`, `"verification":123,"x":"必跑`, 1)
	p := newOfflinePiAgent(t, bare,
		`{"intent":"supplement","reply":"请核对范围。","scope_restatement":"把 logo 放在 web-console 上"}`,
		invalid,
		`{"duplicate_issue":0}`)
	fs, gh := newFakeStore(), &fakeGH{}
	svc, _, _ := newTestService(t, fs, p, gh)
	in := pfSeedIntake(t, fs, "contract384bad")
	pfAddUser(t, fs, in.ID, "m1", in.RequesterOpenID, "把 logo 放在 web-console 上", false)
	svc.processIntake(t.Context(), in)
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "m1")
	add := time.Now().Add(-time.Second)
	if _, err := fs.AddMessage(t.Context(), store.Message{
		IntakeID: in.ID, MessageID: "confirmed", SenderOpenID: in.RequesterOpenID, Role: RoleUser,
		Text: confirmIssueText, SentAt: add, CreatedAt: add,
	}); err != nil {
		t.Fatal(err)
	}
	svc.processIntake(t.Context(), in)
	// Schema failure: no GitHub write, the rejected summary is durably
	// recorded with the current-state recovery action (re-verify scope, then
	// requester re-confirms), and the batch advances only after delivery.
	if gh.attempts != 0 || gh.createCount() != 0 {
		t.Fatalf("failed analysis reached GitHub: attempts=%d creates=%d", gh.attempts, gh.createCount())
	}
	got, err := fs.IntakeByID(t.Context(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	var failure store.Message
	rows, err := fs.Messages(t.Context(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Role == RoleAssistant && r.Intent == summaryFailureIntent && r.MessageID == summaryFailurePrefix+"confirmed" {
			failure = r
		}
	}
	if failure.MessageID == "" {
		t.Fatal("rejected summary was not durably recorded")
	}
	if !strings.Contains(failure.Text, "建单摘要") || !strings.Contains(failure.Text, "请补充信息") ||
		!strings.Contains(failure.Text, "确认建单") {
		t.Errorf("summary failure text lacks the phase and recovery action: %q", failure.Text)
	}
	if item, err := fs.OutboxItem(t.Context(), intakeAnalysisFailureKey(in.ID, "confirmed")); err != nil ||
		(item.Status != store.OutboxPending && item.Status != store.OutboxSent) {
		t.Fatalf("failure notice not enqueued: item=%+v err=%v", item, err)
	}
	for _, item := range fs.notices() {
		var payload store.OutboundPayload
		if err := unmarshalPayload(item.Payload, &payload); err != nil {
			t.Fatalf("decode notice %s: %v", item.Key, err)
		}
		if !strings.Contains(payload.Text, "建单摘要：") {
			continue // the failure feedback is the only notice under test
		}
		for _, bad := range []string{"123", "verification", "sk-supersecret", "必跑"} {
			if strings.Contains(payload.Text, bad) {
				t.Errorf("failure feedback leaked model content %q: %q", bad, payload.Text)
			}
		}
		if strings.ContainsAny(payload.Text, "\n") {
			t.Errorf("failure cause is not single-line in %s: %q", item.Key, payload.Text)
		}
	}
	// A replay after the failure neither writes nor double-fires.
	svc.processIntake(t.Context(), in)
	if gh.attempts != 0 || gh.createCount() != 0 {
		t.Fatalf("replay after failed analysis reached GitHub: attempts=%d creates=%d", gh.attempts, gh.createCount())
	}
}

// Test384SnapshotStaysReadOnlyAndScoped asserts the prompt/runtime contract
// of the phase-2 checkup over a real snapshot: the pi invocation keeps the
// read-only tool set, the scope guard is armed, and the prompt instructs the
// background fill without new I/O or write paths.
func Test384SnapshotStaysReadOnlyAndScoped(t *testing.T) {
	requireGit(t)
	bare := initOrigin(t)
	pushBranchContent(t, bare, "main", "hello", true)
	dir := t.TempDir()
	argsFile, _ := fakePi(t, dir, `{"intent":"complete","reply":"r","decision_message_id":"confirmed","decision_sender_open_id":"ou_req","issue_draft":{"title":"t","goal":"g","problem_evidence":"p","non_goals":"n","acceptance_criteria":"- a","architecture_impact":"unknown"}}`)
	p := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(dir, "cache"), FetchMinInterval: time.Hour})
	p.bin = filepath.Join(dir, "fakepi")
	p.githubRepo = func(string) string { return bare }
	if _, err := p.Intake(t.Context(), Request{Repo: "acme/app", BaseBranch: "v2", phase: phaseSummary,
		checkRepo: true, RequesterOpenID: "ou_req",
		Turns:     []Turn{{MessageID: "confirmed", SenderOpenID: "ou_req", Role: "requester"}},
		authority: summaryAuthority{messageID: "confirmed"}}); err != nil {
		t.Fatal(err)
	}
	argv := readArgv(t, argsFile)
	if !contains(argv, "--no-skills") || !containsPair(argv, "--tools", "read,grep,find,ls") {
		t.Fatalf("checkup lost its read-only scope: %v", argv)
	}
	stdin, err := os.ReadFile(filepath.Join(dir, "stdin.bin"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(stdin)
	for _, want := range []string{
		"AGENTS.md", "docs/issue-contract.md", "docs/design/", "CI 工作流",
		"external_io_failure_contract", "contract_compatibility", "verification",
		"绝不编造路径、章节或命令", "Failure Path", "不在群聊追问技术细节",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("phase-2 prompt missing %q", want)
		}
	}
}
