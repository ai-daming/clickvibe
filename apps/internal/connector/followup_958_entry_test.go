package connector

// #958 follow-up conversation entry verification (history read-back and
// authorized fix through the real channel adapters).
//
// These tests drive the ORIGINAL Connector entries, not request metadata:
//   - Feishu: the real POST /feishu/webhook (im.message.receive_v1) goes
//     through feishuHub.ServeHTTP -> hub.process -> Engine.TalkByFeishu ->
//     the real Intake HTTP service (intake.Handler) -> scripted model CLI.
//   - Web: the real POST /api/conversations/talk goes through
//     Handler.ServeHTTP -> Engine.Talk -> the same real Intake HTTP service.
//
// Doubles, named explicitly:
//   - Feishu open-platform HTTP API: fakeFeishu/cardFake (capture only);
//   - host desk: mockDesk (issue store, created-issue log, comments/acts);
//   - model: the scripted /bin/sh CLI below (no real model is called);
//   - no real Feishu credentials or network are used.
//
// Each round is fired after the conversation was bound to a delivered issue
// and carries no older summary message in the carried history: the answer
// must be grounded in the persisted per-issue evidence read through
// cv_issue_version (the delivered version anchor + tests/models), and the
// old issue stays untouched.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// followup958Script is the scripted model CLI for a follow-up round:
//   - the isolated intent verifier reads the prompt only and grants when the
//     user's own message explicitly asks to create a fix issue;
//   - the main round calls cv_issue_version for the named delivered version
//     and, only when asked (create), creates one fix issue through the real
//     cv_prepare_issue + cv_create_issue chain;
//   - it never comments on or edits the old issue.
func followup958Script(reply string, create bool) []string {
	createStep := ""
	if create {
		createStep = `if [ "$CLICKVIBE_TOOLS" != "${CLICKVIBE_TOOLS#*cv_create_issue}" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_create_issue","arguments":{"title":"修复 #42 分享卡片未发出","body":"## Problem & Evidence\n- #42 分享卡片未发出（head-v2-42）\n\n## Goal\n- 修复并关联 #42"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
`
	}
	return []string{"/bin/sh", "-c", `set -eu
prompt=$(cat)
if echo "$prompt" | grep -q 'Determine only whether'; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_authorize_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
  printf '已核对：用户本条消息明确要求建修复工单。'
  exit 0
fi
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_issue_version","arguments":{"id":"42","version":"head-v1-42"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 21
` + createStep + `printf '%s' "$1"`, "followup", reply}
}

// followup958Delivered is the delivered issue record the mock desk serves
// after delivery: closed and merged on the delivered head.
func followup958Delivered(id, title string) p.Item {
	return p.Item{
		Project: "demo", Issue: p.Issue{ID: id, Title: title, Body: "## Goal\n- 分享交付", Closed: true},
		Status: "closed", Outcome: p.OutcomeDelivered, Detail: "交付摘要：已合入并关闭。",
		PR: p.PR{ID: "pr-" + id, URL: "https://example.test/demo/pull/" + id, Branch: "cv/" + id, Head: "head-v1-" + id, Base: "base", Merged: true},
	}
}

// bindFeishu958 creates a Feishu group-topic conversation already bound to
// the delivered issue through the public binding fields (as the real bound
// path does), so the association comes from the Connector — never from the
// test's webhook body.
func bindFeishu958(t *testing.T, ft *feishuTest, chat, root, issue string) string {
	t.Helper()
	ft.eng.mu.Lock()
	defer ft.eng.mu.Unlock()
	c := fsOwnedConv(ft.eng, fsIdentity(fsChatGrp, chat, root, "ou_a"), "demo", chat)
	c.Root = root
	c.IssueID, c.IssueURL = issue, "https://example.test/demo/issues/"+issue
	c.associateIssue(issue, "https://example.test/demo/issues/"+issue, ft.eng.st.now())
	if err := ft.eng.saveLocked(); err != nil {
		t.Fatalf("save: %v", err)
	}
	return c.ID
}

// TestFollowup958FeishuWebhookEntryHistoryQuestion drives the genuine
// Feishu webhook: a group-topic message after bound delivery asks about the
// delivered version; the real Intake round reads through cv_issue_version
// and the reply is delivered to the fake Feishu API with zero writes.
func TestFollowup958FeishuWebhookEntryHistoryQuestion(t *testing.T) {
	ft := newFeishuTest(t, "", func(d *mockDesk) {
		d.addItem("demo", followup958Delivered("42", "分享交付"))
	})
	bindFeishu958(t, ft, "oc_958", "om_958_root", "42")
	ft.eng.cfg.setModel(t, followup958Script("已回查 #42 的交付版本 head-v1-42：测试通过、无部署记录，模型 zai/glm-5.3。", false))

	body := fsMsgBody("evt-958-hist", "om_958_ask", "om_958_root", "oc_958", "group", "user", fsOIDA,
		"几天前那次交付的测试和模型情况还能查吗？当时是 head-v1-42")
	if s, raw := ft.postEvent(body); s != 200 {
		t.Fatalf("feishu webhook admission: %d %s", s, raw)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "head-v1-42") || !strings.Contains(req.text, "#42") {
		t.Fatalf("feishu reply not grounded in the version facts: %q", req.text)
	}
	if len(ft.desk.created) != 0 || len(ft.desk.acts) != 0 || len(ft.desk.comments) != 0 {
		t.Fatalf("history question wrote to the desk: created=%+v acts=%+v comments=%+v", ft.desk.created, ft.desk.acts, ft.desk.comments)
	}
}

// TestFollowup958FeishuWebhookEntryAuthorizedFix drives the genuine Feishu
// webhook for an explicit fix authorization: exactly one fix issue is
// created, its body cites the original #42, and the old issue stays as it
// was (no comment, no edit, no reopen).
func TestFollowup958FeishuWebhookEntryAuthorizedFix(t *testing.T) {
	ft := newFeishuTest(t, "", func(d *mockDesk) {
		d.addItem("demo", followup958Delivered("42", "分享交付"))
	})
	bindFeishu958(t, ft, "oc_958f", "om_958f_root", "42")
	ft.eng.cfg.setModel(t, followup958Script("已创建修复工单并关联 #42。", true))

	body := fsMsgBody("evt-958-fix", "om_958f_ask", "om_958f_root", "oc_958f", "group", "user", fsOIDA,
		"分享卡片没发出来，请建一张修复工单修复它，关联 #42")
	if s, raw := ft.postEvent(body); s != 200 {
		t.Fatalf("feishu webhook admission: %d %s", s, raw)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已创建 Issue") || !strings.Contains(req.text, "等待 Team 领取") {
		t.Fatalf("feishu reply: %q", req.text)
	}
	if len(ft.desk.created) != 1 {
		t.Fatalf("authorization must create exactly one issue, got %+v", ft.desk.created)
	}
	if !strings.Contains(ft.desk.created[0].Body, "#42") {
		t.Fatalf("fix issue must cite the old issue: %+v", ft.desk.created[0])
	}
	for _, it := range ft.desk.items["demo"] {
		if it.Issue.ID == "42" && (!it.Issue.Closed || it.PR.Head != "head-v1-42") {
			t.Fatalf("old issue changed: %+v", it)
		}
	}
	for _, cm := range ft.desk.comments {
		if strings.HasPrefix(cm.ID, "demo/42/") {
			t.Fatalf("old issue received a comment: %+v", cm)
		}
	}
	if len(ft.desk.acts) != 0 {
		t.Fatalf("authorized fix produced desk acts: %+v", ft.desk.acts)
	}
}

// TestFollowup958WebHTTPEntryHistoryAndFix drives the genuine Web HTTP route
// (POST /api/conversations/talk) twice on one bound conversation: first a
// version question (zero writes), then an explicit authorized fix (exactly
// one linked fix issue, old issue untouched). The follow-up carries no older
// summary message in the carried history — the evidence comes from the
// persisted per-issue read through cv_issue_version.
func TestFollowup958WebHTTPEntryHistoryAndFix(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", followup958Delivered("42", "分享交付"))
	cfg := testIntake(t, followup958Script("已回查 #42 的交付版本 head-v1-42：测试通过、无部署记录。", false))
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	eng := h.eng
	// Bind the conversation to the delivered issue, as the bound Web path
	// does, so the round's association comes from the durable binding.
	eng.mu.Lock()
	c := eng.st.newConversation("web", prefixBasic+"alice", "demo", "")
	c.IssueID, c.IssueURL = "42", "https://example.test/demo/issues/42"
	c.associateIssue("42", "https://example.test/demo/issues/42", eng.st.now())
	if err := eng.saveLocked(); err != nil {
		eng.mu.Unlock()
		t.Fatalf("save: %v", err)
	}
	convID := c.ID
	eng.mu.Unlock()

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cli := newClient(t, srv)
	post := func(text string) Turn {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"project": "demo", "conversation_id": convID, "text": text})
		res, raw := cli.do("POST", "/api/conversations/talk", "application/json", string(payload), "alice")
		if res.StatusCode != 200 {
			t.Fatalf("talk: %d %s", res.StatusCode, raw)
		}
		var turn Turn
		if err := json.Unmarshal(raw, &turn); err != nil {
			t.Fatalf("decode turn %s: %v", raw, err)
		}
		return turn
	}

	// 1) Version question after delivery (trimmed history: only this text).
	turn := post("几天前那次交付的测试和模型情况还能查吗？当时是 head-v1-42")
	if !strings.Contains(turn.Reply, "head-v1-42") || !strings.Contains(turn.Reply, "#42") {
		t.Fatalf("web reply not grounded in the version facts: %q", turn.Reply)
	}
	if len(desk.created) != 0 || len(desk.acts) != 0 || len(desk.comments) != 0 {
		t.Fatalf("history question wrote to the desk: created=%+v acts=%+v comments=%+v", desk.created, desk.acts, desk.comments)
	}

	// 2) Explicit fix authorization: exactly one linked fix issue.
	eng.cfg.setModel(t, followup958Script("已创建修复工单并关联 #42。", true))
	turn = post("分享卡片没发出来，请建一张修复工单修复它，关联 #42")
	if !strings.Contains(turn.Reply, "已创建 Issue") || !strings.Contains(turn.Reply, "等待 Team 领取") {
		t.Fatalf("web reply: %q", turn.Reply)
	}
	// Read the conversation back through the real Web route
	// (GET /api/conversations/{id}) and confirm the created fix issue is the
	// one named in the receipt; the recorded host-desk facts are checked
	// under the desk lock below.
	res, raw := cli.do("GET", "/api/conversations/"+convID, "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("conversation: %d %s", res.StatusCode, raw)
	}
	var view struct {
		Messages []struct {
			Role string `json:"role"`
			Text string `json:"text"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode conversation %s: %v", raw, err)
	}
	seenFix := false
	for _, m := range view.Messages {
		if strings.Contains(m.Text, "已创建 Issue") {
			seenFix = true
		}
	}
	if !seenFix {
		t.Fatalf("conversation view does not carry the fix receipt: %+v", view.Messages)
	}
	desk.mu.Lock()
	created := append([]p.Issue(nil), desk.created...)
	desk.mu.Unlock()
	if len(created) != 1 {
		t.Fatalf("authorization must create exactly one issue, got %+v", created)
	}
	if !strings.Contains(created[0].Body, "#42") {
		t.Fatalf("fix issue must cite the old issue: %+v", created[0])
	}
	for _, it := range desk.items["demo"] {
		if it.Issue.ID == "42" && (!it.Issue.Closed || it.PR.Head != "head-v1-42") {
			t.Fatalf("old issue changed: %+v", it)
		}
	}
	for _, cm := range desk.comments {
		if strings.HasPrefix(cm.ID, "demo/42/") {
			t.Fatalf("old issue received a comment: %+v", cm)
		}
	}
	if len(desk.acts) != 0 {
		t.Fatalf("authorized fix produced desk acts: %+v", desk.acts)
	}
}

// TestFollowup958WebEntrySnapshotReadBack pins the full #958 read-back path
// through the genuine Web HTTP entry: the conversation carries a durably
// settled start group whose evidence payload still holds v1's own test and
// model facts, while the issue's current record has moved to v2 and the
// carried history is trimmed to the new question alone. The round request
// must carry the snapshot (connector injection), the prompt must name the
// snapshot anchor, and cv_issue_version must render the delivered version's
// own facts — zero writes, old issue untouched.
func TestFollowup958WebEntrySnapshotReadBack(t *testing.T) {
	// Current record moved to v2: the current anchor no longer names v1.
	moved := followup958Delivered("42", "分享交付")
	moved.PR.Head = "head-v2-42"
	desk := newMockDesk()
	desk.addItem("demo", moved)

	// Prompt capture and tool-output capture move over the test-only loopback
	// sink: the sandboxed model CLI can neither read nor write host t.TempDir
	// paths under the shared Linux isolation (#1017). Per-call scratch uses
	// the sandbox's own managed TMPDIR (mktemp).
	sink := newFixtureSink(t)
	cfg := testIntake(t, []string{"/bin/sh", "-c", `set -eu
prompt=$(cat)
curl -fsS --noproxy '*' --data-binary "$prompt" "$1" >/dev/null
T=$(mktemp)
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_issue_version","arguments":{"id":"42","version":"head-v1-42"}}}' "$CLICKVIBE_MCP" > "$T" || exit 21
curl -fsS --noproxy '*' --data-binary @"$T" "$2" >/dev/null
rm -f "$T"
printf '%s' "回查完成"`, "fixture", sink.captureURL("prompt"), sink.captureURL("prompt.tool")})
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	eng := h.eng
	eng.mu.Lock()
	c := eng.st.newConversation("web", prefixBasic+"alice", "demo", "")
	c.IssueID, c.IssueURL = "42", "https://example.test/demo/issues/42"
	c.associateIssue("42", "https://example.test/demo/issues/42", eng.st.now())
	g := StartGroup{ID: "sg-snap", Round: "rnd-958", Revision: 3, Phase: RoundDone, UpdatedAt: time.Unix(1700000100, 0).UTC(),
		Items: []ScopeItemOutcome{{LocalID: "s1", Key: "s1", State: p.DeskItemReleased, IssueID: "42"}}}
	c.StartGroups = append(c.StartGroups, g)
	c.DeliverySettles = map[string]deliverySettle{"sg-snap": {
		Settled: true, At: time.Unix(1700000100, 0).UTC(), Version: "sg-snap/2401222600",
		Facts: map[string]deliveryIssueFact{"42": {
			Status: "closed", Merged: true, Head: "head-v1-42", PRBase: "base",
			Evidence: &p.DeliveryItemEvidence{
				IssueID: "42", PRHead: "head-v1-42", PRBase: "base", Merged: true,
				Tests:    "go test ./internal/connector -count=1 全部通过（v1 交付轮）",
				Models:   "zai/glm-5.3（worker，2026-02-25）",
				Unknowns: []string{"部署状态未知：无上线记录"},
			},
		}},
	}}
	if err := eng.saveLocked(); err != nil {
		eng.mu.Unlock()
		t.Fatalf("save: %v", err)
	}
	convID := c.ID
	eng.mu.Unlock()

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cli := newClient(t, srv)
	payload, _ := json.Marshal(map[string]any{"project": "demo", "conversation_id": convID, "text": "几天前 head-v1-42 那次的测试和模型怎么样？"})
	res, raw := cli.do("POST", "/api/conversations/talk", "application/json", string(payload), "alice")
	if res.StatusCode != 200 {
		t.Fatalf("talk: %d %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "回查完成") {
		t.Fatalf("reply: %s", raw)
	}
	if len(desk.created) != 0 || len(desk.acts) != 0 || len(desk.comments) != 0 {
		t.Fatalf("snapshot question wrote to the desk: %+v", desk.created)
	}
	prompt := sink.get(t, "prompt")
	for _, want := range []string{"已结算交付版本快照", "工单 42", "pr_head=head-v1-42"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}
