package intake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func submitBranchTestTurn(t *testing.T, e *promotionEnv, id, text, sender, kind string) {
	t.Helper()
	err := e.svc.Submit(t.Context(), testRoute, feishu.Message{
		MessageID: id, RootID: e.intake.RootMessageID, ChatID: e.intake.ChatID,
		SenderOpenID: sender, Kind: kind, Text: text, CreatedAt: time.Now().Add(-time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func deliverBranchTestScope(t *testing.T, e *promotionEnv, through, target string) {
	t.Helper()
	ctx := t.Context()
	key := "notice:intake:" + e.intake.ID + ":scope:" + through
	item, err := e.db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload.Text, "release/from-model") {
		t.Fatalf("model supplied a target heading: %q", payload.Text)
	}
	if target == "" {
		if strings.Contains(payload.Text, "【目标分支】") {
			t.Fatalf("default scope shows unexpected override: %q", payload.Text)
		}
	} else if !strings.HasPrefix(payload.Text, "【目标分支】"+target+"\n") {
		t.Fatalf("override missing from start of scope: %q", payload.Text)
	}
	if err := e.db.CompleteOutbox(ctx, key, "om_delivered_"+through); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE intake_messages SET created_at=? WHERE intake_id=? AND message_id=?",
			pfReceiptAt().UnixMilli(), e.intake.ID, store.IntakeScopeReceiptMessageID(key))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func branchTestScope() Result {
	return Result{Intent: IntentSupplement, ScopeRestatement: "修复登录跳转。", Reply: "仅调整登录后的行为。"}
}

func TestTargetBranchAcceptsExactShortGitRefsThroughConfirmation(t *testing.T) {
	for _, branch := range []string{"release/2.x+hotfix", "release/维护", "release/维护。"} {
		t.Run(branch, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			reads := useRepoConfigFixture(t, e, 0, func(w http.ResponseWriter, _ *http.Request) { writeRepoConfig(w, "v2") })
			origin := initOrigin(t)
			pushBranchContent(t, origin, branch, "exact target", true)
			dir := t.TempDir()
			p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
			p.githubRepo = func(string) string { return origin }
			p.bin = filepath.Join(dir, "fakepi")
			e.svc.opts.Agent = p

			writePiResult := func(result Result, wantSnapshot string) {
				t.Helper()
				data, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				event := fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, data)
				fakePi(t, dir, event)
				script := fmt.Sprintf("#!/bin/sh\n[ \"$(cat README.md)\" = %q ] || exit 1\nexec cat %q\n",
					wantSnapshot, filepath.Join(dir, "stdout.bin"))
				if err := os.WriteFile(p.bin, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			writePiResult(branchTestScope(), "exact target")
			submitBranchTestTurn(t, e, "m1", "/base-branch "+branch+"\n修复登录跳转", attRequester, "text")
			e.svc.processIntake(t.Context(), e.intake)
			deliverBranchTestScope(t, e, "m1", branch)
			if e.gh.attempts != 0 {
				t.Fatal("create attempted before requester confirmation")
			}

			pushBranchContent(t, origin, branch, "updated exact target", false)
			writePiResult(completeResult("m2"), "updated exact target")
			submitBranchTestTurn(t, e, "m2", confirmIssueText, attRequester, "text")
			e.svc.processIntake(t.Context(), e.intake)
			if reads.Load() != 2 || e.gh.attempts != 1 || e.gh.createCount() != 1 {
				t.Fatalf("confirmed target resulted in %d config reads, %d attempts and %d creates", reads.Load(), e.gh.attempts, e.gh.createCount())
			}
			body := e.gh.created[0].Body
			if !strings.HasPrefix(body, "Base Branch: "+branch+"\n\n") || strings.Count(body, "Base Branch:") != 1 {
				t.Fatalf("unexpected Issue metadata: %q", body)
			}
		})
	}
}

func TestTargetBranchChangeRequiresFreshDeliveredScopeAfterRestart(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	firstScope := branchTestScope()
	firstScope.ScopeRestatement = "【目标分支】release/from-model\n" + firstScope.ScopeRestatement
	e.ag.results = []Result{firstScope, branchTestScope(), completeResult("m4")}
	submitBranchTestTurn(t, e, "m1", "目标分支：release/2.x\n修复登录后跳回首页的问题", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	deliverBranchTestScope(t, e, "m1", "release/2.x")
	submitBranchTestTurn(t, e, "m2", "/base-branch release/3.x", attRequester, "text")
	submitBranchTestTurn(t, e, "m3", confirmIssueText, attRequester, "text")
	e.svc = New(e.svc.opts)
	e.svc.opts.Debounce = 0
	e.svc.processIntake(t.Context(), e.intake)
	if e.gh.createCount() != 0 || e.ag.calls[1].phase != phaseDiscussion || e.ag.calls[1].BaseBranch != "release/3.x" {
		t.Fatalf("stale confirmation crossed target change: calls=%+v creates=%d", e.ag.calls, e.gh.createCount())
	}
	deliverBranchTestScope(t, e, "m3", "release/3.x")
	submitBranchTestTurn(t, e, "m4", confirmIssueText, attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	if e.gh.createCount() != 1 || e.ag.calls[2].phase != phaseSummary || e.ag.calls[2].BaseBranch != "release/3.x" {
		t.Fatalf("confirmed target did not reach create: calls=%+v creates=%d", e.ag.calls, e.gh.createCount())
	}
	body := e.gh.created[0].Body
	if !strings.HasPrefix(body, "Base Branch: release/3.x\n\n") || strings.Count(body, "Base Branch:") != 1 {
		t.Fatalf("unexpected issue metadata: %q", body)
	}
}

func TestTargetBranchIgnoresUntrustedAndIncidentalMentions(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	e.ag.results = []Result{branchTestScope(), completeResult("m4")}
	submitBranchTestTurn(t, e, "m1", "/base-branch release/from-post", attRequester, "post")
	submitBranchTestTurn(t, e, "m2", "目标分支：release/from-participant", "ou_other", "text")
	_, err := e.db.AddMessage(t.Context(), store.Message{
		IntakeID: e.intake.ID, MessageID: "model", Role: RoleAssistant, Text: "/base-branch release/from-assistant",
	})
	if err != nil {
		t.Fatal(err)
	}
	submitBranchTestTurn(t, e, "m3", "修复 release/2.x 文档提到的登录问题\n/base-branch release/from-second-line", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	deliverBranchTestScope(t, e, "m3", "")
	submitBranchTestTurn(t, e, "m4", confirmIssueText, attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	if e.gh.createCount() != 1 {
		t.Fatalf("default request created %d issues", e.gh.createCount())
	}
	for _, call := range e.ag.calls {
		if call.BaseBranch != "main" || call.explicitBranch {
			t.Fatalf("untrusted text selected the target: %+v", call)
		}
	}
	if strings.Contains(e.gh.created[0].Body, "Base Branch:") {
		t.Fatalf("default flow wrote branch metadata: %q", e.gh.created[0].Body)
	}
}

func assertBlockedBranchNotice(t *testing.T, e *promotionEnv, through, cause string) {
	t.Helper()
	key := "notice:intake:" + e.intake.ID + ":reply:" + through
	item, err := e.db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	diagnostic, hasPhase := strings.CutPrefix(payload.Text, "建单目标分支校验失败（")
	diagnostic, hasCorrection := strings.CutSuffix(diagnostic, "）。"+targetBranchCorrection)
	if !hasPhase || !hasCorrection ||
		!strings.Contains(strings.ToLower(diagnostic), strings.ToLower(cause)) ||
		strings.Contains(payload.Text, "secret-branch-fixture") || strings.ContainsAny(payload.Text, "\r\n") ||
		utf8.RuneCountInString(diagnostic) > 241 {
		t.Fatalf("unexpected branch failure notice: %q", payload.Text)
	}
	if e.gh.attempts != 0 {
		t.Fatalf("branch failure dispatched create %d times", e.gh.attempts)
	}
}

func TestTargetBranchDeletedAfterScopeCannotCreateFromWarmCache(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	bare := initOrigin(t)
	dir := t.TempDir()
	result := `{"intent":"supplement","scope_restatement":"修复登录跳转。","reply":"仅调整登录后的行为。"}`
	fakePi(t, dir, fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, result))
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
	p.githubRepo = func(string) string { return bare }
	p.bin = filepath.Join(dir, "fakepi")
	e.svc.opts.Agent = p

	submitBranchTestTurn(t, e, "m1", "/base-branch v2\n修复登录后的跳转", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	deliverBranchTestScope(t, e, "m1", "v2")
	if cmd := exec.Command("git", "--git-dir", bare, "update-ref", "-d", "refs/heads/v2"); cmd.Run() != nil {
		t.Fatal("could not delete fixture ref")
	}

	for _, id := range []string{"m2", "m3"} {
		submitBranchTestTurn(t, e, id, confirmIssueText, attRequester, "text")
		e.svc.processIntake(t.Context(), e.intake)
		assertBlockedBranchNotice(t, e, id, "couldn't find remote ref")
	}
}

func TestTargetBranchValidationFailureStopsCreation(t *testing.T) {
	longBranch := "release/" + strings.Repeat("a", 240-len("release/"))
	for _, tc := range []struct {
		name, selection, fetchAction, cause string
	}{
		{"malformed", "/base-branch v2 extra", "", "分支"},
		{"unicode whitespace", "/base-branch v2\u2003extra", "", "分支"},
		{"metadata comment", "/base-branch release/v2<!--hidden-->", "", "分支"},
		{"illegal ref", "/base-branch bad..ref", "", "branch"},
		{"authentication", "/base-branch v2", "printf '%s\\n' 'authentication failed' 'Authorization: Bearer secret-branch-fixture' >&2; exit 1", "authentication failed"},
		{"timeout", "/base-branch v2", "exec sleep 5", "deadline exceeded"},
		{"long ref authentication", "/base-branch " + longBranch, "printf '%s\\n' 'authentication failed' 'Authorization: Bearer secret-branch-fixture' >&2; exit 1", "authentication failed"},
		{"long ref timeout", "/base-branch " + longBranch, "exec sleep 5", "deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			dir := t.TempDir()
			if tc.fetchAction != "" {
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(git, filepath.Join(dir, "real-git")); err != nil {
					t.Fatal(err)
				}
				script := "#!/bin/sh\ncase \" $* \" in *' fetch '*) " + tc.fetchAction + ";; esac\nexec \"${0%/*}/real-git\" \"$@\"\n"
				if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 350 * time.Millisecond})
			p.githubRepo = func(string) string { return dir }
			p.bin = filepath.Join(dir, "unused-pi")
			e.svc.opts.Agent = p
			for _, turn := range [][2]string{{"m1", tc.selection}, {"m2", confirmIssueText}} {
				submitBranchTestTurn(t, e, turn[0], turn[1], attRequester, "text")
				e.svc.processIntake(t.Context(), e.intake)
				assertBlockedBranchNotice(t, e, turn[0], tc.cause)
			}
		})
	}
}

func TestTargetBranchMalformedSelectionCanResetToDefault(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	e.ag.results = []Result{branchTestScope(), completeResult("m3")}
	submitBranchTestTurn(t, e, "m1", "目标分支：", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	assertBlockedBranchNotice(t, e, "m1", "分支")
	if e.ag.callCount() != 0 {
		t.Fatal("malformed target reached the agent")
	}
	submitBranchTestTurn(t, e, "m2", "/base-branch --default\n修复登录跳转", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	deliverBranchTestScope(t, e, "m2", "")
	submitBranchTestTurn(t, e, "m3", confirmIssueText, attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	if e.gh.attempts != 1 || strings.Contains(e.gh.created[0].Body, "Base Branch:") {
		t.Fatalf("default correction created unexpected issue: %v", e.gh.created)
	}
}

func TestTargetBranchSurvivesDuplicateDecision(t *testing.T) {
	for _, choice := range []string{DupChoiceNew, DupChoiceReuse} {
		t.Run(choice, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			e.gh.issues = []IssueRef{{Number: 42, Title: "Existing login issue", URL: "https://github.com/1b-coach/mr-1b/issues/42"}}
			e.ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
				return DedupeResult{DuplicateIssue: 42}, nil
			}
			final := completeResult("m3")
			final.DuplicateChoice = choice
			reply := "新建"
			if choice == DupChoiceReuse {
				final.DuplicateIssue = 42
				reply = "沿用"
			}
			e.ag.results = []Result{branchTestScope(), completeResult("m2"), final}
			submitBranchTestTurn(t, e, "m1", "请将目标分支设为 release/2.x。\n修复登录跳转", attRequester, "text")
			e.svc.processIntake(t.Context(), e.intake)
			deliverBranchTestScope(t, e, "m1", "release/2.x")
			submitBranchTestTurn(t, e, "m2", confirmIssueText, attRequester, "text")
			e.svc.processIntake(t.Context(), e.intake)
			deliverBranchTestScope(t, e, "m2", "release/2.x")
			if e.gh.attempts != 0 {
				t.Fatal("created before requester selected new or reuse")
			}
			submitBranchTestTurn(t, e, "m3", reply, attRequester, "text")
			e.svc.processIntake(t.Context(), e.intake)
			if choice == DupChoiceReuse {
				if e.gh.attempts != 0 || e.gh.getCalled != 1 {
					t.Fatalf("reuse looked up %d issues and attempted %d creates", e.gh.getCalled, e.gh.attempts)
				}
				if _, err := e.db.BindingByIssue(t.Context(), issueKey(e.intake.Repo, 42)); err != nil {
					t.Fatalf("reuse did not bind existing Issue: %v", err)
				}
			} else if e.gh.createCount() != 1 || !strings.HasPrefix(e.gh.created[0].Body, "Base Branch: release/2.x\n\n") {
				t.Fatalf("new issue lost reviewed target: %+v", e.gh.created)
			}
		})
	}
}

func TestCodexSnapshotFailureNotice(t *testing.T) {
	for _, tc := range []struct {
		name, branch, phase, branchCause string
		proxy, summary                   bool
	}{
		{name: "proxy clarification", branch: "v2", phase: "需求澄清", proxy: true},
		{name: "proxy authorized summary", branch: "v2", phase: "建单摘要", proxy: true, summary: true},
		{name: "missing branch", branch: "release/missing", branchCause: "couldn't find remote ref"},
		{name: "invalid branch", branch: "release/.invalid", branchCause: "invalid branch name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			agent, dir := newFakeCodex(t, "summary", "")
			codexTestRepo(t, agent, dir)
			submitBranchTestTurn(t, e, "m1", "/base-branch "+tc.branch+"\n修复登录跳转", attRequester, "text")
			through := "m1"
			if tc.summary {
				e.ag.results = []Result{branchTestScope()}
				e.svc.processIntake(t.Context(), e.intake)
				deliverBranchTestScope(t, e, "m1", tc.branch)
				through = "m2"
				submitBranchTestTurn(t, e, through, confirmIssueText, attRequester, "text")
			}
			if tc.proxy {
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				fetches := filepath.Join(dir, "fetches")
				script := "#!/bin/sh\nif [ \"$7\" = fetch ]; then echo attempt >> " + shellQuoteCodex(fetches) +
					"\nprintf '%s\\n' 'fatal: unable to access https://user:secret-branch-fixture@example.test/repo: CONNECT tunnel failed, response 407' 'Authorization: Bearer secret-branch-fixture' >&2\nexit 128\nfi\nexec " + shellQuoteCodex(git) + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				defer func() {
					got, err := os.ReadFile(fetches)
					if err != nil || string(got) != "attempt\n" {
						t.Errorf("proxy authentication fetch attempts = %q, %v", got, err)
					}
				}()
			}
			e.svc.opts.Agent = agent
			e.svc.processIntake(t.Context(), e.intake)
			if !tc.proxy {
				assertBlockedBranchNotice(t, e, through, tc.branchCause)
				return
			}
			replyKey := "notice:intake:" + e.intake.ID + ":reply:" + through
			key := replyKey
			if tc.summary {
				key = intakeAnalysisFailureKey(e.intake.ID, through)
			}
			item, err := e.db.OutboxItem(t.Context(), key)
			if err != nil {
				branchItem, _ := e.db.OutboxItem(t.Context(), replyKey)
				t.Fatalf("missing infrastructure notice: %v, branch reply: %s", err, branchItem.Payload)
			}
			var payload store.OutboundPayload
			if err := json.Unmarshal(item.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(payload.Text, tc.phase) || !strings.Contains(payload.Text, "407") ||
				!strings.Contains(payload.Text, "检查代理认证") || !strings.Contains(payload.Text, "恢复后") ||
				strings.Contains(payload.Text, targetBranchCorrection) || strings.Contains(payload.Text, "/base-branch") ||
				strings.Contains(payload.Text, "secret-branch-fixture") || strings.Contains(payload.Text, "example.test") ||
				strings.ContainsAny(payload.Text, "\r\n") || utf8.RuneCountInString(payload.Text) > 350 {
				t.Fatalf("unexpected infrastructure notice: %q", payload.Text)
			}
			e.svc.processIntake(t.Context(), e.intake)
			if e.gh.attempts != 0 {
				t.Fatalf("snapshot failure dispatched create %d times", e.gh.attempts)
			}
			if tc.summary {
				submitBranchTestTurn(t, e, "m3", confirmIssueText, attRequester, "text")
				e.ag.results = append(e.ag.results, completeResult("m3"))
				e.svc.opts.Agent = e.ag
				e.svc.processIntake(t.Context(), e.intake)
				if len(e.ag.calls) != 2 || e.ag.calls[1].phase != phaseSummary ||
					e.ag.calls[1].authority.messageID != "m3" || e.gh.attempts != 1 {
					t.Fatalf("repeat did not resume authorized summary: analysis calls=%d create attempts=%d", len(e.ag.calls), e.gh.attempts)
				}
			}
		})
	}
}

const codexProviderRetry401 = `{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":true,"error":{"codexErrorInfo":{"responseStreamDisconnected":{"httpStatusCode":401}},"message":"Reconnecting... 1/5","additionalDetails":"PRIVATE-fixture-never-report"}}}`

// Terminal failed turn/completed emitted by the pinned CLI (codex-cli
// 0.174.0) when the model provider answers HTTP 5xx: codexErrorInfo carries
// the internalServerError enum variant, while message and additionalDetails
// hold provider-controlled text that must never reach Feishu.
const codexProviderServerFailedTurn = `{"method":"turn/completed","params":{"threadId":"thread","turnId":"turn","turn":{"id":"turn","status":"failed","error":{"codexErrorInfo":"internalServerError","message":"POST https://user:` + codexSecretFixture + `@provider.example.invalid/v1/responses returned 503 server-details-fixture","additionalDetails":"` + codexSecretFixture + ` server-body-fixture"}}}}`

func TestCodexProviderAuthPersistsFeishuNotice(t *testing.T) {
	for _, tt := range []struct {
		name, phase, events, cause, advice, action, cardPhase string
		summary                                               bool
	}{
		{"clarification", "需求澄清", codexProviderRetry401, "HTTP 401", "请联系管理员检查 Codex 服务密钥", "恢复后，请重新发送需求。", "", false},
		{"authorized summary", "建单摘要", codexProviderRetry401, "HTTP 401", "请联系管理员检查 Codex 服务密钥", "需求提出人原样重发刚才的确认消息", summaryProviderAuthRetryPhase, true},
		{"server clarification", "需求澄清", codexProviderServerFailedTurn, "Codex model provider server error (HTTP 500-599)", "", "恢复后，请重新发送需求。", "", false},
		{"server authorized summary", "建单摘要", codexProviderServerFailedTurn, "Codex model provider server error (HTTP 500-599)", "", "需求提出人原样重发刚才的确认消息", summaryProviderServerRetryPhase, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			agent, dir := newFakeCodex(t, "provider-events", tt.events)
			codexTestRepo(t, agent, dir)
			ctx := t.Context()
			submitBranchTestTurn(t, e, "m1", "/base-branch v2\n修复登录跳转", attRequester, "text")
			through := "m1"
			if tt.summary {
				e.ag.results = []Result{branchTestScope()}
				e.svc.processIntake(ctx, e.intake)
				deliverBranchTestScope(t, e, "m1", "v2")
				through = "m2"
				submitBranchTestTurn(t, e, through, confirmIssueText, attRequester, "text")
			}
			e.svc.opts.Agent = agent
			e.svc.processIntake(ctx, e.intake)
			key := "notice:intake:" + e.intake.ID + ":reply:" + through
			if tt.summary {
				key = intakeAnalysisFailureKey(e.intake.ID, through)
			}
			item, err := e.db.OutboxItem(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			var payload store.OutboundPayload
			if err := json.Unmarshal(item.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(payload.Text, tt.phase) || !strings.Contains(payload.Text, tt.cause) ||
				(tt.advice != "" && !strings.Contains(payload.Text, tt.advice)) ||
				(tt.advice == "" && strings.Contains(payload.Text, "服务密钥")) ||
				!strings.Contains(payload.Text, tt.action) ||
				strings.Contains(payload.Text, codexSecretFixture) ||
				strings.Contains(payload.Text, "provider.example.invalid") ||
				strings.Contains(payload.Text, "server-details-fixture") ||
				strings.Contains(payload.Text, "server-body-fixture") ||
				strings.ContainsAny(payload.Text, "\r\n") {
				t.Fatalf("unexpected persisted Feishu notice: %q", payload.Text)
			}
			if tt.summary && (payload.IntakeCard == nil || payload.IntakeCard.Phase != tt.cardPhase) {
				t.Fatalf("summary did not preserve the exact requester recovery path: %s", item.Payload)
			}
			// Reprocessing the persisted failure must not run the agent again.
			e.svc.opts.Agent = nil
			e.svc.processIntake(ctx, e.intake)
			fresh, err := e.db.IntakeByID(ctx, e.intake.ID)
			if err != nil || fresh.State != StateCollecting || e.gh.attempts != 0 || len(e.gh.cfgDirs) != 0 {
				t.Fatalf("provider failure reached GitHub or promotion: state=%+v err=%v GitHub=%v creates=%d",
					fresh, err, e.gh.cfgDirs, e.gh.attempts)
			}
		})
	}
}
