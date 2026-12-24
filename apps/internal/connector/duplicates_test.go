package connector

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestSemanticCheckModelUserChoice(t *testing.T) {
	for _, tc := range []struct {
		title, input string
		expectN      int
	}{
		{"修复登录超时", testDraftJSON, 0},
		{"刷新凭证后一段时间无法进入首页", strings.TrimSuffix(testDraftJSON, "}") + `,"duplicates":["d4","d4"]}`, 1},
	} {
		t.Run(tc.title, func(t *testing.T) {
			d := newMockDesk()
			d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d4", Title: tc.title}})
			e := mustEngine(t, d, draftScript(tc.input), "")
			turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
			if err != nil || turn.Draft == nil || len(turn.Draft.Duplicates) != tc.expectN {
				t.Fatalf("turn=%+v draft=%+v err=%v", turn, turn.Draft, err)
			}
			if tc.expectN > 0 && (turn.Draft.Duplicates[0].Title != tc.title || turn.Draft.Duplicates[0].ID != "d4") {
				t.Fatal(turn.Draft.Duplicates)
			}
		})
	}
}

func TestSemanticNoChangeReusesModelDecision(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "404 first"}})
	d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d2", Title: "403 second"}})
	tmp := t.TempDir()
	e := mustEngine(t, d, draftScript(testDraftJSON), tmp)
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.Draft == nil {
		t.Fatal(turn, err)
	}
	d.items["demo"][0], d.items["demo"][1] = d.items["demo"][1], d.items["demo"][0]
	d.items["demo"][0].Detail = "status changed"
	e = mustEngine(t, d, []string{"sh", "-c", "exit 99"}, tmp)
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, turn.Draft.Version, nil); err != nil || len(d.created) != 1 {
		t.Fatal(err, len(d.created))
	}
}

func TestSemanticDuplicateIDBlocksAutoCreate(t *testing.T) {
	for _, tc := range []struct{ name, id string }{
		{"cross-project", "x1"},
		{"closed", "d1"},
		{"empty", ""},
		{"unknown", "404"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desk := newMockDesk()
			desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "已关闭旧单", Closed: true}})
			desk.addItem("other", protocol.Item{Issue: protocol.Issue{ID: "x1", Title: "别的项目"}})
			e := mustEngine(t, desk, discussionDraftModel(t, duplicateDraftJSON(tc.id)), "")
			turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "按这个方案开始吧"})
			if err == nil || len(desk.created) != 0 {
				t.Fatalf("turn=%+v err=%v created=%d", turn, err, len(desk.created))
			}
		})
	}
}

// recheckScript answers the duplicate recheck stage with the given IDs via
// the cv_recheck_duplicates read-only tool (Issue #874 protocol).
func recheckScript(t *testing.T, ids ...string) []string {
	t.Helper()
	buf, err := json.Marshal(ids)
	if err != nil {
		t.Fatal(err)
	}
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_recheck_duplicates","arguments":{"duplicates":'"$1"'}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
echo 复核结果已提交。`, "recheck", string(buf)}
}

func TestSemanticRecheckOnDigestChange(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d2", Title: "403 second"}})
	e := mustEngine(t, desk, draftScript(testDraftJSON), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.Draft == nil || len(turn.Draft.Duplicates) != 0 {
		t.Fatal(turn, err)
	}

	// The open-issue set changed after the draft; the stored digest is stale.
	desk.items["demo"][0].Issue.Body = "status changed"
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d9", Title: "登录超时旧单"}})

	// Recheck model returns prose only and never calls cv_draft: confirm must
	// fail with no write reaching the desk.
	e.cfg.setModel(t, []string{"/bin/sh", "-c", `cat >/dev/null; echo 我看没有相似的工单。`, "prose"})
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, turn.Draft.Version, nil); err == nil || len(desk.created) != 0 {
		t.Fatalf("err=%v created=%d", err, len(desk.created))
	}

	// Retry: the recheck model answers via cv_recheck_duplicates with the
	// matching issue only. Confirm must demand an explicit ack first, and the
	// original draft title must survive the recheck untouched.
	e.cfg.setModel(t, recheckScript(t, "d9"))
	if _, err := e.Confirm(context.Background(), "alice", turn.ConversationID, turn.Draft.Version, nil); err == nil || !strings.Contains(err.Error(), "d9") || len(desk.created) != 0 {
		t.Fatalf("ack expected: err=%v created=%d", err, len(desk.created))
	}
	issue, err := e.Confirm(context.Background(), "alice", turn.ConversationID, turn.Draft.Version, []string{"d9"})
	if err != nil || len(desk.created) != 1 || issue.Title != "修复登录超时" {
		t.Fatalf("issue=%+v err=%v created=%+v", issue, err, desk.created)
	}
	if again, err := e.Confirm(t.Context(), "alice", turn.ConversationID, turn.Draft.Version, []string{"d9"}); err != nil || issue.ID == "" || again.ID != issue.ID || len(desk.created) != 1 {
		t.Fatalf("replayed confirmation: %+v %v", again, err)
	}
}
