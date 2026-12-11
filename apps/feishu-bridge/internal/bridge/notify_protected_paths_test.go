package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestProtectedPathsApprovalOnFeishuWire(t *testing.T) {
	const prefix = "保护路径审批 · "
	for _, tt := range []struct {
		name, reason, want string
		approver           bool
	}{
		{"match", `命中受保护路径 "protected/schema  v2.sql"`, "protected/schema  v2.sql", true},
		{"failed lookup", "无法核实 PR 变更文件。 HTTP 503 token=ghp_fixture_private " +
			"<at id=" + fixtureRequester + "></at> " + strings.Repeat("x", 900), "HTTP 503", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route := approverRouteConfig()
			var mentions []string
			if tt.approver {
				mentions = []string{fixtureApprover}
			}
			route.MergeApprovers = mentions
			svc := &Service{Config: &config.Config{Routes: []config.Route{route}}}
			detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
			detail.PRURL = prLink
			detail.ReviewReport = "审查摘要 " + strings.Repeat("长", 5000) + "\n\n## 技术证据附录\n补充证据"
			attention := daemonclient.Attention{ID: 12, Kind: kindReadyToMerge,
				PromptText: prefix + tt.reason + "\n审查已通过，请确认是否合并。\n/resolve-unmerged /resume /retry-merge"}
			payload := decodePayload(t, svc.attentionOutbox(attentionSenderBinding(), detail, attention))
			if payload.AttentionCard == nil || payload.AttentionCard.Link != prLink || payload.AttentionCard.Appendix != "补充证据" {
				t.Fatalf("approval card lost its review appendix or link: %+v", payload.AttentionCard)
			}
			// Issue #440: protected-path approvals deliver as the actionable
			// text first through the same durable attention journal.
			if payload.AttentionDelivery != store.AttentionTextPending {
				t.Fatalf("protected-path approval must start text-first, got %q", payload.AttentionDelivery)
			}

			mock := newMockFeishu(t)
			client := mock.client()
			card := feishu.AttentionCardContent(*payload.AttentionCard)
			if _, err := client.SendAttentionCard(t.Context(), "oc_chat", "protected:card", card, payload.MentionOpenIDs, nil); err != nil {
				t.Fatal(err)
			}
			cardWire := cardElements(t, wireTextContent(t, mock.createBody(t)))
			if _, err := client.SendAttentionText(t.Context(), "oc_chat", "protected:text", payload.Text, payload.MentionOpenIDs, nil); err != nil {
				t.Fatal(err)
			}
			textWire := wireTextBody(t, mock.createBody(t))
			for _, wire := range []string{cardWire, textWire} {
				assertApprovalWire(t, wire, mentions, tt.approver)
				reason, review := strings.Index(wire, prefix), strings.Index(wire, "审查摘要")
				if reason < 0 || review <= reason || !strings.Contains(wire[reason:review], tt.want) {
					t.Fatal("expected the protected paths reason before verbose reviewer content")
				}
				if tt.approver && !strings.Contains(wire, "历史审批的路径列表可能不完整") {
					t.Fatal("legacy path summary was presented as complete")
				}
				for _, bad := range []string{"ghp_fixture_private", "<at id=" + fixtureRequester, strings.Repeat("x", 600),
					"/resolve-unmerged", "/resume", "/retry-merge"} {
					if strings.Contains(wire, bad) {
						t.Fatalf("approval contains unsafe or unrelated text %q", bad)
					}
				}
			}
		})
	}
}

func TestApprovalIgnoresNonPolicyPrompt(t *testing.T) {
	detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
	detail.PRURL = prLink
	detail.ReviewReport = "普通审查摘要"
	prompt := "审查已通过，请确认是否合并。\n保护路径审批 · 不应显示的正文"
	payload := decodePayload(t, approverService().attentionOutbox(attentionSenderBinding(), detail,
		daemonclient.Attention{ID: 12, Kind: kindReadyToMerge, PromptText: prompt}))
	for _, text := range []string{payload.Text, payload.AttentionCard.Core} {
		if !strings.Contains(text, detail.ReviewReport) || strings.Contains(text, "不应显示") {
			t.Fatalf("unexpected manual approval text %q", text)
		}
	}
}

func TestProtectedPathsCompleteFixtureOnBothFeishuWires(t *testing.T) {
	var paths []string
	for i := 1; i <= 12; i++ {
		paths = append(paths, fmt.Sprintf("apps/core/migrations/customer_account_reconciliation/schema  v2_%02d.sql", i))
	}
	paths = append(paths, "core/ghp_a12345678901234567890123456789012345/evil`\n/approve\n<at id=all></at>&lt;at id=all&gt;.sql")
	detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
	detail.PRURL = prLink
	detail.ReviewReport = strings.Repeat("reviewer prose ", 300)
	attention := testAttention(kindReadyToMerge, 12, 2)
	attention.PromptText = protectedPathsApprovalPrefix + "命中受保护路径\n审查已通过，请确认是否合并。"
	raw, err := json.Marshal(map[string]any{"protected_paths": map[string]any{"paths": paths, "total": len(paths)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, attention); err != nil {
		t.Fatal(err)
	}
	payload := decodePayload(t, approverService().attentionOutbox(attentionSenderBinding(), detail, *attention))
	mock := newMockFeishu(t)
	client := mock.client()
	if _, err := client.SendAttentionCard(t.Context(), "oc_chat", "protected:fixture-card",
		feishu.AttentionCardContent(*payload.AttentionCard), payload.MentionOpenIDs, nil); err != nil {
		t.Fatal(err)
	}
	cardRequest := mock.createBody(t)
	cardWire := cardElements(t, wireTextContent(t, cardRequest))
	if _, err := client.SendAttentionText(t.Context(), "oc_chat", "protected:fixture-text",
		payload.Text, payload.MentionOpenIDs, nil); err != nil {
		t.Fatal(err)
	}
	textWire := wireTextBody(t, mock.createBody(t))
	for _, wire := range []string{cardWire, textWire} {
		assertApprovalWire(t, wire, []string{fixtureApprover, fixtureApproverB}, true)
		previous := -1
		for _, path := range paths[:12] {
			current := strings.Index(wire, path)
			if current <= previous {
				t.Fatalf("missing or out-of-order path %q in %q", path, wire)
			}
			previous = current
		}
		if !strings.Contains(wire, "[REDACTED]") ||
			strings.Contains(wire, "<at id=all>") || strings.Contains(wire, "&lt;at") ||
			strings.Contains(wire, "\n/approve\n") || strings.Contains(wire, "ghp_a123") {
			t.Fatalf("unsafe filename in %q", wire)
		}
	}
	fixture, err := json.Marshal(map[string]any{"paths": paths[:12], "card": cardWire, "text": textWire})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("protected paths browser fixture %s", fixture)
}

func TestProtectedPathsEvidenceDeadlineAndParentCancellation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelParent bool
	}{
		{name: "evidence deadline"},
		{name: "parent cancellation", cancelParent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			parentDeadline, _ := ctx.Deadline()
			svc, st := newTestService(t, testRoute("compact"))
			seedTaskBinding(t, st)
			server := newMockDaemon()
			defer server.close()
			server.setTask(testTask(stateReadyMerge), testAttention(kindReadyToMerge, 12, 7))

			gets := 0
			svc.Owners[testRepo] = daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{
				Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					deadline, hasDeadline := r.Context().Deadline()
					if r.URL.Path == "/api/v1/tasks/t1" {
						if !hasDeadline || !deadline.Equal(parentDeadline) {
							t.Errorf("task GET deadline = %v, want parent deadline %v", deadline, parentDeadline)
						}
						return server.transport(nil).RoundTrip(r)
					}
					if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/t1/approval-paths/7" {
						t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
					}
					gets++
					if !hasDeadline || !deadline.Before(parentDeadline) || time.Until(deadline) > approvalPathsReadTimeout {
						t.Errorf("evidence GET deadline = %v, want a short child deadline", deadline)
					}
					if tc.cancelParent {
						cancel()
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}),
			})

			binding := attentionSenderBinding()
			msg := Message{Bot: testBot, ChatID: testChat, RootID: "omroot_7", ThreadID: "ot_thread_7",
				MessageID: "om_evidence_deadline", SenderOpenID: testRequester, Text: "/approval-paths 7"}
			handled, err := svc.HandleMessage(ctx, msg)
			if !handled || gets != 1 {
				t.Fatalf("handled = %v, evidence GETs = %d, err = %v", handled, gets, err)
			}
			if tc.cancelParent {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("parent cancellation error = %v", err)
				}
			} else if err != nil {
				t.Fatalf("evidence deadline should yield a durable hint, got %v", err)
			}
			items, err := st.PendingOutbox(t.Context(), 20)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if item.Key != outboxKey("hint", binding.IssueKey, "approval-paths", msg.MessageID) {
					continue
				}
				if tc.cancelParent {
					t.Fatal("parent cancellation produced an evidence failure hint")
				}
				hint := decodePayload(t, item).Text
				if !strings.Contains(hint, "读取超时") || !strings.HasSuffix(hint, "\n"+msg.Text) {
					t.Fatalf("unexpected timeout hint: %q", hint)
				}
				return
			}
			if !tc.cancelParent {
				t.Fatal("no durable timeout hint")
			}
		})
	}
}

func TestProtectedPathsOverflowRetrievalUsesBoundTopicWithoutAction(t *testing.T) {
	ctx := t.Context()
	svc, st := newTestService(t, testRoute("compact"))
	seedTaskBinding(t, st)
	task := testTask(stateReadyMerge)
	task.PRURL = prLink
	const revision = 7
	task.Revision = revision
	attention := testAttention(kindReadyToMerge, 12, revision)
	attention.PromptText = protectedPathsApprovalPrefix + "命中受保护路径\n审查已通过，请确认是否合并。"
	paths := []string{"core/schema  v2.sql", "core/巨大-" + strings.Repeat("界`<&\\", 400) + "-end.sql"}
	for i := 3; i <= 150; i++ {
		paths = append(paths, fmt.Sprintf("core/%03d_%s.sql", i, strings.Repeat("迁移", 30)))
	}
	projected, err := json.Marshal(map[string]any{"protected_paths": map[string]any{"paths": paths[:20], "total": len(paths)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(projected, attention); err != nil {
		t.Fatal(err)
	}
	detail := daemonclient.TaskDetail{Task: task, Attention: attention}
	binding := attentionSenderBinding()
	notice := decodePayload(t, svc.attentionOutbox(binding, detail, *attention))
	for _, wire := range []string{notice.Text, notice.AttentionCard.Core} {
		if !strings.Contains(wire, "core/schema  v2.sql") ||
			!strings.Contains(wire, "另有 149 条") || !strings.Contains(wire, "/approval-paths 7") ||
			strings.Contains(wire, "-end.sql") {
			t.Fatalf("overflow preview missing exact first path or retrieval instruction: %q", wire)
		}
	}
	if _, err := feishu.RenderAttentionCard(feishu.AttentionCardContent(*notice.AttentionCard), notice.MentionOpenIDs); err != nil {
		t.Fatal(err)
	}

	server := newMockDaemon()
	defer server.close()
	server.setTask(task, attention)
	calls := 0
	status := http.StatusOK
	errorBody := "raw upstream failure ghp_a12345678901234567890123456789012345"
	server.mux.HandleFunc("/api/v1/tasks/t1/approval-paths/7", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(errorBody))
			return
		}
		start, err := strconv.Atoi(r.URL.Query().Get("start"))
		if r.Method != http.MethodGet || err != nil || start < 1 || start > len(paths) {
			t.Errorf("wrong evidence request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"paths": paths[start-1 : min(start+19, len(paths))], "total": len(paths)})
	})
	svc.Owners[testRepo] = server.roundTripperClient()
	continuation := regexp.MustCompile(`/approval-paths 7 [0-9]+(?: [0-9]+)?`)
	seen := make(map[string]bool)
	message := func(index int, command string) string {
		t.Helper()
		id := fmt.Sprintf("om_approval_%d", index)
		handled, err := svc.HandleMessage(ctx, Message{Bot: testBot, ChatID: testChat,
			RootID: "omroot_7", ThreadID: "ot_thread_7", MessageID: id, SenderOpenID: testRequester, Text: command})
		if !handled || err != nil {
			t.Fatalf("command %s: handled=%v err=%v", command, handled, err)
		}
		items, err := st.PendingOutbox(ctx, 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.Key == outboxKey("hint", binding.IssueKey, "approval-paths", id) {
				out := decodePayload(t, item)
				if !feishu.FitsPlainOutgoingBudget(out.Text) || strings.Contains(out.Text, "<at") ||
					strings.Contains(out.Text, "/reply") {
					t.Fatalf("unsafe evidence response: %.200q", out.Text)
				}
				return out.Text
			}
		}
		t.Fatalf("no durable reply for %s", command)
		return ""
	}
	command := "/approval-paths 7"
	var evidence, longLiteral strings.Builder
	fragment := regexp.MustCompile(`(?m)^2\. (?:（从字符 [0-9]+ 续读）)?([^\n]+)$`)
	for i := 1; command != "" && i <= 40; i++ {
		if seen[command] {
			t.Fatalf("continuation loop at %s", command)
		}
		seen[command] = true
		body := message(i, command)
		evidence.WriteString(body)
		for _, match := range fragment.FindAllStringSubmatch(body, -1) {
			longLiteral.WriteString(match[1])
		}
		command = continuation.FindString(body)
	}
	all := evidence.String()
	if command != "" || calls < 3 || !strings.Contains(all, "core/schema  v2.sql") ||
		!strings.Contains(all, "core/巨大-") || !strings.Contains(all, "-end.sql") {
		t.Fatalf("retrieval lost matching filename fragments or stopped early; calls=%d next=%q", calls, command)
	}
	if longLiteral.String() != svc.protectedPathLiteral(paths[1]) {
		t.Fatal("oversized filename was not fully recoverable across continuation replies")
	}
	for _, path := range paths[2:] {
		if !strings.Contains(all, path) {
			t.Fatalf("retrieval lost %q", path)
		}
	}
	before := calls
	if notice := message(98, "/approval-paths 7 2 0"); !strings.Contains(notice, "请单独发送") {
		t.Fatal("malformed command did not get usage guidance")
	}
	message(99, "/approval-paths 6")
	if calls != before || len(server.mutations) != 0 {
		t.Fatal("malformed or stale command read evidence or performed a mutation")
	}
	status = http.StatusNotFound
	if notice := message(100, "/approval-paths 7"); !strings.Contains(notice, "没有可读取") {
		t.Fatal("missing evidence did not get a read-only hint")
	}
	status = http.StatusServiceUnavailable
	const retry = "/approval-paths 7 2 23"
	if hint := message(101, retry); !strings.Contains(hint, "HTTP 503）") || strings.Contains(hint, "raw upstream failure") {
		t.Fatalf("unstructured failure should use the fixed HTTP label: %q", hint)
	}

	const botSecret = "fixture-bot-app-value"
	svc.Config.Bots = map[string]config.Bot{testBot: {AppSecret: botSecret}}
	reason := "evidence/shard-7\n\x1b[31m\x00\u200b<at id=all> &lt; ` pass\x00word=bridge-proof " + botSecret +
		"\n-----BEGIN PRIVATE KEY-----\nfixture-key-content\n-----END PRIVATE KEY----- after-key " + strings.Repeat("界", 600)
	encoded, err := json.Marshal(map[string]map[string]string{"error": {"code": "evidence_unavailable", "message": reason}})
	if err != nil {
		t.Fatal(err)
	}
	errorBody = string(encoded)
	before = calls
	hint := message(102, retry)
	if !strings.Contains(hint, "HTTP 503") || !strings.HasSuffix(hint, "\n"+retry) ||
		!strings.Contains(hint, "evidence/shard-7") || !strings.Contains(hint, "after-key") ||
		!strings.Contains(hint, `\u003cat id=all\u003e \u0026lt; \u0060`) || !strings.Contains(hint, "…）") ||
		strings.Count(hint, "\n") != 1 || strings.ContainsAny(hint, "\r\x00\x1b\u200b<&`") || len(hint) > 600 {
		t.Fatalf("unsafe or incomplete failure hint: %.200q", hint)
	}
	for _, secret := range []string{"bridge-proof", botSecret, "fixture-key-content", "BEGIN PRIVATE KEY"} {
		if strings.Contains(hint, secret) {
			t.Fatal("evidence failure hint exposed credential material")
		}
	}
	if calls != before+1 {
		t.Fatalf("initial failed lookup made %d GETs, want 1", calls-before)
	}
	if replayHint := message(102, retry); replayHint != hint || calls != before+2 || len(server.mutations) != 0 {
		t.Fatalf("evidence replay changed the hint or made unexpected requests: GETs=%d, mutations=%d",
			calls-before-1, len(server.mutations))
	}
	items, err := st.PendingOutbox(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	hints := 0
	for _, item := range items {
		if decodePayload(t, item).Text == hint {
			hints++
		}
	}
	if hints != 1 {
		t.Fatalf("failure hints = %d, want 1 after replay", hints)
	}
}
