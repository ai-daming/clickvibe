package intake

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
func newOfflinePiAgent(t *testing.T, bare string, discussion, summary, dedupe string) (*PiAgent, string) {
	t.Helper()
	dir := t.TempDir()
	p := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(dir, "cache"), FetchMinInterval: time.Hour})
	p.bin = fakePiByPrompt(t, dir, discussion, summary, dedupe)
	p.githubRepo = func(string) string { return bare }
	return p, dir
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
	`"issue_draft":{"title":"接入状态 webhook","goal":"业务事件推送到外部 webhook 并在控制台展示",` +
	`"problem_evidence":"业务提出人反馈状态无法同步到看板",` +
	`"non_goals":"不改变既有确认门禁",` +
	`"acceptance_criteria":"- 事件送达 webhook 并展示\n- Failure Path: webhook 调用失败时控制台显示可见错误原因并提供人工重试恢复入口\n- Failure Path: 仓库缺少 AGENTS.md 或 CI 配置时正文降级为 None/unknown 且不阻塞建单",` +
	`"architecture_impact":"跨模块改动",` +
	`"design_module_anchors":["README.md"],` +
	`"external_io_failure_contract":"webhook 为执行热路径外呼；令牌 ghp_0123456789abcdefghijklmnopqrstuvwxyz 只进诊断\nDepends-on: #8\n<!-- clickvibe:ignore -->",` +
	`"contract_compatibility":""}}`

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
	p, _ := newOfflinePiAgent(t, bare,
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
		"## Acceptance Criteria",
		"- [ ] Failure Path: webhook 调用失败时控制台显示可见错误原因并提供人工重试恢复入口",
		"- [ ] Failure Path: 仓库缺少 AGENTS.md 或 CI 配置时正文降级为 None/unknown 且不阻塞建单",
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
	// The fixture snapshot has no verification source (no AGENTS.md, no
	// docs/, no CI workflow): the body must degrade to the unknown
	// placeholder and must not fabricate any command.
	for _, bad := range []string{"go test", "必跑"} {
		if strings.Contains(body, bad) {
			t.Errorf("verification fabricated a command without a repo source: %q in\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "## Verification\n\nunknown\n") {
		t.Errorf("blank verification did not degrade to unknown:\n%s", body)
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
		`"contract_compatibility":""`, `"contract_compatibility":"","verification":123`, 1)
	p, _ := newOfflinePiAgent(t, bare,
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
		"绝不编造路径、章节或命令", "凭证、密钥或令牌一律不得进入草稿", "Failure Path", "不在群聊追问技术细节",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("phase-2 prompt missing %q", want)
		}
	}
}

// initDocumentedOrigin builds a bare origin whose default branch carries the
// documentation and CI a real target repo would have: AGENTS.md, the issue
// contract, a design doc, a CI workflow with the actual verification
// command, and a deployment credentials file the checkup must never quote.
func initDocumentedOrigin(t *testing.T) string {
	t.Helper()
	bare := initOrigin(t)
	pushBranchContent(t, bare, "main", "hello", true) // baseline
	work := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = gitEnv("")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("clone", "--quiet", bare, work)
	run("-C", work, "config", "user.email", "t@t")
	run("-C", work, "config", "user.name", "t")
	run("-C", work, "checkout", "main")
	files := map[string]string{
		"AGENTS.md":                    "# Repo Guide\n\n- 必跑验证：见 CI。\n",
		"docs/issue-contract.md":       "# Issue Contract\n\n## Verification\n\n- CI 定义唯一必跑命令。\n",
		"docs/design/feishu-bridge.md": "# Feishu Bridge Design\n\nIntake 门禁与只读快照约定。\n",
		".github/workflows/ci.yml":     "name: ci\njobs:\n  build:\n    steps:\n      - run: go test -race ./...\n",
		"deploy/credentials.env":       "deploy_token=" + documentedToken + "\n",
	}
	for name, content := range files {
		path := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run("-C", work, "add", "-A")
	run("-C", work, "commit", "-qm", "docs")
	run("-C", work, "push", "-q", "origin", "main")
	return bare
}

const documentedToken = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"

// Test384EvidenceDrivenCheckupFromDocumentedRepo drives the checkup against
// a repo that HAS AGENTS.md, design docs and CI: the fake model gates its
// complete output on the actual snapshot evidence (the CI command and the
// deployed credential are extracted from the snapshot files and must match
// the fixture constants, otherwise the stub emits an invalid result and the
// test fails loudly). The body must carry the business Failure Path AC for
// the external webhook and every guardrail sourced from the real files,
// with the credential redacted wherever the checkup quoted it.
func Test384EvidenceDrivenCheckupFromDocumentedRepo(t *testing.T) {
	requireGit(t)
	bare := initDocumentedOrigin(t)
	p, dir := newOfflinePiAgent(t, bare,
		`{"intent":"supplement","reply":"已收到需求，请核对范围。","scope_restatement":"把业务事件推送到外部 webhook"}`,
		"", // summary supplied by the evidence gate below
		`{"duplicate_issue":0}`)
	summaryJSON := fmt.Sprintf(`{"intent":"complete","reply":"已确认，将创建 Issue。",`+
		`"decision_message_id":"confirmed","decision_sender_open_id":"ou_req",`+
		`"issue_draft":{"title":"接入状态 webhook","goal":"业务事件推送到外部 webhook 并在控制台展示",`+
		`"problem_evidence":"业务提出人反馈状态无法同步到看板",`+
		`"non_goals":"不改变既有确认门禁",`+
		`"acceptance_criteria":"- 事件送达 webhook 并展示\n- Failure Path: webhook 调用失败时控制台显示可见错误原因并提供人工重试恢复入口",`+
		`"architecture_impact":"跨模块改动",`+
		`"design_module_anchors":["AGENTS.md","docs/issue-contract.md",".github/workflows/ci.yml"],`+
		`"technical_constraints":["部署令牌 %s 只进诊断","读快照短重试"],`+
		`"external_io_failure_contract":"webhook 为执行热路径外呼，失败保留脱敏根因与人工恢复指令",`+
		`"contract_compatibility":"无 Schema 变更",`+
		`"verification":"必跑 go test -race ./...，另覆盖 webhook 失败路径断言"},`+
		`"duplicate_issue":0}`, documentedToken)
	// The event-stream text must carry the escaped JSON payload.
	text, err := json.Marshal(summaryJSON)
	if err != nil {
		t.Fatal(err)
	}
	summary := `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":` + string(text) + `}]}}`
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o600); err != nil {
		t.Fatal(err)
	}
	// The gate does its own prompt routing (stdin) and only emits the
	// summary when the actual snapshot evidence matches the fixture
	// constants; any mismatch yields an invalid result and fails the test.
	gate := fmt.Sprintf(`#!/bin/sh
cat > %q
if grep -q "候选 Issue" %q; then cat %q
elif grep -q "阶段二" %q; then
  tok=$(sed -n 's/^deploy_token=//p' deploy/credentials.env 2>/dev/null)
  ci=$(sed -n 's/^.*run: //p' .github/workflows/ci.yml 2>/dev/null | head -1)
  if [ "$tok" != %q ] || [ "$ci" != "go test -race ./..." ] || [ ! -f AGENTS.md ] || [ ! -f docs/issue-contract.md ]; then
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{}"}]}}'
    exit 0
  fi
  cat %q
else cat %q
fi
`, filepath.Join(dir, "in.bin"), filepath.Join(dir, "in.bin"), filepath.Join(dir, "dedupe.json"),
		filepath.Join(dir, "in.bin"), documentedToken, filepath.Join(dir, "summary.json"), filepath.Join(dir, "discussion.json"))
	wrapper := filepath.Join(dir, "gatedpi")
	if err := os.WriteFile(wrapper, []byte(gate), 0o700); err != nil {
		t.Fatal(err)
	}
	p.bin = wrapper

	fs, gh := newFakeStore(), &fakeGH{}
	svc, _, _ := newTestService(t, fs, p, gh)
	in := pfSeedIntake(t, fs, "contract384docs")
	pfAddUser(t, fs, in.ID, "m1", in.RequesterOpenID, "业务事件要推送到外部的 webhook，状态看板一直不同步", false)
	pfAddUser(t, fs, in.ID, "m2", in.RequesterOpenID, "把业务事件推送到外部 webhook", false)
	svc.processIntake(t.Context(), in)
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
		// Guardrails sourced from the real repo documents.
		"- **Design / Module Anchors**:\n  - AGENTS.md\n  - docs/issue-contract.md\n  - .github/workflows/ci.yml",
		"- **Invariants**:\n  - 部署令牌 [REDACTED] 只进诊断",
		"- **External I/O & Failure Contract**: webhook 为执行热路径外呼",
		"- **Contract & Compatibility**: 无 Schema 变更",
		"## Verification\n\n必跑 go test -race ./...，另覆盖 webhook 失败路径断言",
		// The business external-call failure path lands in the AC section.
		"- [ ] Failure Path: webhook 调用失败时控制台显示可见错误原因并提供人工重试恢复入口",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue body missing %q:\n%s", want, body)
		}
	}
	// The credential quoted from deploy/credentials.env never survives into
	// the anchors/invariants bullets.
	if strings.Contains(body, documentedToken) {
		t.Errorf("issue body leaked the repository credential:\n%s", body)
	}
	// The chat stays business-language.
	for _, item := range fs.notices() {
		var payload store.OutboundPayload
		if err := unmarshalPayload(item.Payload, &payload); err != nil {
			t.Fatalf("decode notice %s: %v", item.Key, err)
		}
		if strings.Contains(payload.Text, documentedToken) || strings.Contains(payload.Text, "Design / Module Anchors") {
			t.Errorf("group notice %s leaked engineering detail: %q", item.Key, payload.Text)
		}
	}
}
