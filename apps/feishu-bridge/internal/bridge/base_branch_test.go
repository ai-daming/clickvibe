package bridge

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
)

func TestTaskBranchDelivery(t *testing.T) {
	route := testRoute("compact")
	svc, st := newTestService(t, route)
	seedBinding(t, st, testIssue, testRequester, stateQueued)
	client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("execution queried %s %s", r.Method, r.URL.Path)
		return nil, nil
	})})
	svc.Owners[strings.ToLower(route.Repo)] = client
	node := &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
	task := revTask(4, stateRunning)
	task.DefaultBaseBranch = "dev"
	task.BaseBranch = "release/2.x"
	if err := svc.processSnapshotTask(t.Context(), node, &task); err != nil {
		t.Fatal(err)
	}
	item, err := st.OutboxItem(t.Context(), notifyKey(task.IssueKey, "start", ""))
	if err != nil {
		t.Fatal(err)
	}
	if got := decodePayload(t, item).Text; !strings.Contains(got, "release/2.x") || !strings.Contains(got, "待") {
		t.Errorf("unbound declaration start notice = %q", got)
	}
	sendRunFrame(t, svc, node, "11", "run.started", daemonclient.RunLifecycle{TaskID: task.ID, Role: "lead"})
	_, prior := latestExecutionCard(t, st, executionCardKey(testIssue))
	if rendered, _ := json.Marshal(prior.IntakeCard); !strings.Contains(string(rendered), "release/2.x") {
		t.Errorf("unbound progress lacks declaration: %s", rendered)
	}
	task.Revision++
	task.EffectiveBaseBranch = "release/3.x"
	sendRunFrame(t, svc, node, "12", "task.updated", map[string]any{"task": task})
	_, latest := latestExecutionCard(t, st, executionCardKey(testIssue))
	rendered, _ := json.Marshal(latest.IntakeCard)
	if strings.Contains(string(rendered), "release/2.x") || !strings.Contains(string(rendered), "release/3.x") {
		t.Errorf("same-phase binding did not replace the declaration: %s", rendered)
	}
}

func TestTaskBranchApprovalWire(t *testing.T) {
	for _, tc := range []struct {
		name, branch, protected string
		paths, approver         bool
		want, absent            string
	}{
		{name: "legacy", absent: "目标分支", approver: true},
		{name: "invalid", branch: "release/../oops", protected: "bad\nbranch", absent: "目标分支", approver: true},
		{name: "non-default", branch: "release/2.x", want: "release/2.x", absent: "受保护分支", approver: true},
		{name: "protected default", branch: "main", protected: "main", want: "受保护分支", approver: true},
		{name: "protected with paths", branch: "release/2.x", protected: "release/2.x", want: "受保护分支", paths: true, approver: true},
		{name: "redacted evidence", protected: "release/[REDACTED]", want: "release/[REDACTED]", approver: true},
		{name: "no approved audience", branch: "main", protected: "main", want: "受保护分支", absent: "/approve"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := approverRouteConfig()
			if !tc.approver {
				route.MergeApprovers = nil
			}
			svc, _ := newTestService(t, route)
			detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
			detail.PRURL = prLink
			detail.ReviewReport = "审查摘要\n\n## 技术证据附录\n验证记录"
			detail.DefaultBaseBranch = "main"
			detail.EffectiveBaseBranch = daemonclient.TaskBranch(tc.branch)
			attention := testAttention(kindReadyToMerge, 12, 2)
			attention.ExternalRefs = map[string]string{"protected_branch": tc.protected}
			if tc.paths {
				attention.ProtectedPaths = &daemonclient.ApprovalPaths{Paths: []string{"protected/schema.sql"}, Total: 1}
			}
			payload := decodePayload(t, svc.attentionOutbox(attentionSenderBinding(), detail, *attention))
			card, err := feishu.RenderAttentionCard(feishu.AttentionCardContent(*payload.AttentionCard), payload.MentionOpenIDs)
			if err != nil {
				t.Fatal(err)
			}
			for _, output := range []string{card, payload.Text} {
				if tc.want != "" && !strings.Contains(output, tc.want) {
					t.Errorf("missing %q in %s", tc.want, output)
				}
				if tc.absent != "" && strings.Contains(output, tc.absent) {
					t.Errorf("unexpected %q in %s", tc.absent, output)
				}
				for _, kept := range []string{"审查摘要", "/reply", prLink} {
					if !strings.Contains(output, kept) {
						t.Errorf("lost %q in %s", kept, output)
					}
				}
				if tc.paths && !strings.Contains(output, "protected/schema.sql") {
					t.Errorf("lost protected path in %s", output)
				}
				if tc.approver && tc.protected != "" && tc.name != "invalid" && !strings.Contains(output, "批准将改动合入上述受保护分支") {
					t.Errorf("approval does not identify what replying approves: %s", output)
				}
			}
			if tc.approver != slices.Contains(payload.MentionOpenIDs, fixtureApprover) ||
				slices.Contains(payload.MentionOpenIDs, fixtureRequester) {
				t.Fatalf("approval audience = %v", payload.MentionOpenIDs)
			}
		})
	}
}

func TestTaskBranchColdStart(t *testing.T) {
	route := testRoute("compact")
	svc, st := newTestService(t, route)
	seedBinding(t, st, testIssue, testRequester, stateRunning)
	daemon := newMockDaemon()
	task := revTask(7, stateRunning)
	task.DefaultBaseBranch = "main"
	task.EffectiveBaseBranch = "release/2.x"
	daemon.setTask(task, nil)
	reads := 0
	client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		reads++
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/"+task.ID {
			t.Fatalf("unexpected hydration request %s %s", r.Method, r.URL.Path)
		}
		return daemon.transport(nil).RoundTrip(r)
	})})
	svc.Owners[strings.ToLower(route.Repo)] = client
	node := &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
	for _, id := range []string{"20", "21"} {
		sendRunFrame(t, svc, node, id, "run.started", daemonclient.RunLifecycle{TaskID: task.ID, Role: "lead"})
	}
	_, payload := latestExecutionCard(t, st, executionCardKey(testIssue))
	rendered, _ := json.Marshal(payload.IntakeCard)
	if reads != 1 || strings.Count(string(rendered), "release/2.x") != 1 {
		t.Fatalf("cold-start hydration reads = %d, card = %s", reads, rendered)
	}
}

func TestTaskBranchApprovalFromSnapshotAndAttentionEvent(t *testing.T) {
	for _, bound := range []bool{true, false} {
		name := "unbound snapshot"
		if bound {
			name = "bound attention event"
		}
		t.Run(name, func(t *testing.T) {
			route := approverRouteConfig()
			svc, st := newTestService(t, route)
			if bound {
				seedBinding(t, st, testIssue, fixtureRequester, stateReviewing)
			}
			task := revTask(7, stateReadyMerge)
			if bound {
				if err := st.UpdateBindingTask(t.Context(), testIssue, testNode, task.ID); err != nil {
					t.Fatal(err)
				}
			}
			task.DefaultBaseBranch = "main"
			task.EffectiveBaseBranch = "release/2.x"
			attention := testAttention(kindReadyToMerge, 12, task.Revision)
			attention.ExternalRefs = map[string]string{"protected_branch": "release/2.x"}
			daemon := newMockDaemon()
			daemon.setTask(task, attention)
			client := daemon.roundTripperClient()
			svc.Owners[strings.ToLower(route.Repo)] = client
			node := &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
			if bound {
				event := *attention
				event.ExternalRefs = map[string]string{"protected_branch": "old-target"}
				sendRunFrame(t, svc, node, "11", "attention.changed", event)
			} else {
				if err := svc.processSnapshotTask(t.Context(), node, &task); err != nil {
					t.Fatal(err)
				}
			}
			item, err := st.OutboxItem(t.Context(), notifyKey(task.IssueKey, kindReadyToMerge, "12"))
			if err != nil {
				t.Fatal(err)
			}
			payload := decodePayload(t, item)
			if item.Root == bound || !strings.Contains(payload.Text, "release/2.x") ||
				!strings.Contains(payload.Text, "受保护分支") || strings.Contains(payload.Text, "old-target") {
				t.Fatalf("incorrect approval delivery, root=%t, text=%q", item.Root, payload.Text)
			}
		})
	}
}

func TestTaskBranchHighlightRequiresValidWireBranches(t *testing.T) {
	svc := &Service{}
	for _, tc := range []struct {
		name, wire, want string
	}{
		{"legacy", `{"base_branch":"dev"}`, ""},
		{"malformed default", `{"base_branch":"release","default_base_branch":[]}`, ""},
		{"invalid default", `{"base_branch":"release","default_base_branch":"bad..ref"}`, ""},
		{"legacy shorthand default", `{"base_branch":"release","default_base_branch":"@"}`, ""},
		{"legacy full ref default", `{"base_branch":"release","default_base_branch":"ReFs/heads/dev"}`, ""},
		{"legacy format character in default", `{"base_branch":"release","default_base_branch":"dev\u200d"}`, ""},
		{"missing target", `{"default_base_branch":"dev"}`, ""},
		{"malformed binding", `{"base_branch":"release","effective_base_branch":17,"default_base_branch":"dev"}`, ""},
		{"invalid bound target", `{"base_branch":"release","effective_base_branch":"bad..ref","default_base_branch":"dev"}`, ""},
		{"unbound on default", `{"base_branch":"dev","default_base_branch":"dev"}`, ""},
		{"unbound off default", `{"base_branch":"release","default_base_branch":"dev"}`, "🎯 声明的非默认目标分支（待验证）：release"},
		{"bound on default", `{"base_branch":"release","effective_base_branch":"dev","default_base_branch":"dev"}`, ""},
		{"bound off default", `{"base_branch":"dev","effective_base_branch":"release","default_base_branch":"dev"}`, "🎯 非默认目标分支：release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var task daemonclient.Task
			if err := json.Unmarshal([]byte(tc.wire), &task); err != nil {
				t.Fatal(err)
			}
			if got := svc.taskBranchHighlight(task); got != tc.want {
				t.Fatalf("highlight = %q, want %q", got, tc.want)
			}
		})
	}
}
