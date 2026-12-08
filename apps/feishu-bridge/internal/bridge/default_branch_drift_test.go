package bridge

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

func TestTaskBranchRuntimeDefaultDrift(t *testing.T) {
	route := testRoute("compact")
	svc, st := newTestService(t, route)
	seedBinding(t, st, testIssue, testRequester, stateQueued)
	client := daemonclient.New(testNode, "http://daemon", "test-token", &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("notification queried %s %s", r.Method, r.URL.Path)
		return nil, nil
	})})
	svc.Owners[strings.ToLower(route.Repo)] = client
	node := &nodeState{client: client, revs: map[string]int64{}, taskIndex: map[string]taskRef{}}
	task := revTask(4, stateRunning)
	if err := json.Unmarshal([]byte(`{"effective_base_branch":"dev","default_base_branch":"dev"}`), &task); err != nil {
		t.Fatal(err)
	}
	if err := svc.processSnapshotTask(t.Context(), node, &task); err != nil {
		t.Fatal(err)
	}
	item, err := st.OutboxItem(t.Context(), notifyKey(task.IssueKey, "start", ""))
	if err != nil {
		t.Fatal(err)
	}
	if got := decodePayload(t, item).Text; strings.Contains(got, "非默认目标分支") {
		t.Fatalf("current Daemon default dev was highlighted: %q", got)
	}
}
