package intake

// #958 follow-up history read-back (#948): after the conversation's history
// window was trimmed, a later round still answers about a delivered version
// from persistent Server evidence — the delivery record's own PR version
// anchor and test/model facts — through the real Intake HTTP entry and the
// real /api/v1/intake callback path. The tests below prove:
//
//   - matching version: the current record is confirmed as that version;
//   - moved version: the current record belongs to another version and the
//     named version's test/model facts are explicitly reported missing;
//   - anchor absent: the delivery record has no version to compare;
//   - trimmed window: the old summary message is absent from the request,
//     the whole conversation is only the new question, yet the answer cites
//     the version facts read through the tool;
//   - nothing is written and the version check itself is read-only.
//
// Test doubles: the Intake HTTP handler (issueTestHandler) is the real
// intake.Handler; the model is the scripted CLI double; the Server is
// issueTestBackend, the callback server double mirroring the Server's
// /api/v1/intake item-with-evidence projection (delivery.pr_head/count).
// No real Feishu/Web connector entry runs here — the dialog.Request is the
// request shape those channels send.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// followupVersionFixture is one delivered issue whose delivery record pins
// its own PR version anchor (the delivered round's PR head/base), independent
// of the issue's current PR (which may have moved on).
func followupVersionFixture(id, anchorHead, anchorBase string, merged bool) intakeapi.IssueEvidence {
	return intakeapi.IssueEvidence{
		Issue:            id,
		ConfiguredChecks: 2,
		Delivery: &intakeapi.DeliveryEvidence{
			Summary:  "交付摘要：已合入。",
			Evidence: "go test ./... passed; deployment not performed",
			Review: &intakeapi.ReviewEvidence{
				Decision: "approve", Head: anchorHead, Base: anchorBase,
				PendingEvidenceKnown: true, Evidence: "unit tests passed",
			},
			PRHead:   anchorHead,
			PRBase:   anchorBase,
			PRMerged: merged,
		},
		Models: []intakeapi.ModelObservation{{
			Model: "zai/glm-5.3", Provider: "zai", Source: "last-reported",
			Role: "worker", OccurredAt: "2026-03-01T02:03:00Z",
		}},
		Gaps: []protocol.LogGap{{Scope: "deployment", Reason: "没有上线/部署记录证据。"}},
	}
}

// TestFollowup958TrimmedHistoryVersionReadBack drives the real Intake HTTP
// entry with a trimmed request window (only the new question; the old
// summary message with v1's head is gone). The model asks cv_issue_version
// for the named old version; matching anchor -> confirmed as that version,
// moved anchor -> explicit gap, no anchor -> no comparison possible.
func TestFollowup958TrimmedHistoryVersionReadBack(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	// #42: the delivery record still anchors head-v1-42 -> a question naming
	// head-v1-42 is confirmed against the current record.
	// #71: the delivery record now anchors head-v2-71 -> a question naming
	// head-v1-71 must report the mismatch, not reuse the current record.
	// #88: the delivery record has no version anchor at all.
	backend.setItems("demo",
		deliveredIssueFixture("42"), deliveredIssueFixture("71"), deliveredIssueFixture("88"))
	backend.setEvidence("demo", "42", followupVersionFixture("42", "head-v1-42", "base", true))
	backend.setEvidence("demo", "71", followupVersionFixture("71", "head-v2-71", "base", true))
	noAnchor := followupEvidenceFixture("88", "", "no-anchor summary", "2026-03-01T02:03:00Z")
	backend.setEvidence("demo", "88", noAnchor)

	// Trimmed window: the earlier summary (which reported v1 heads) is not in
	// the carried history. Only the new user message is present.
	q := dialog.Request{
		Scope: "scope-958-trimmed", Project: "demo", NextVersion: 1,
		Issues: []string{"42", "71", "88"},
		Messages: []dialog.Message{{
			ID: "m-now", At: time.Now(), Role: "user",
			Text: "几天前那次交付的测试和模型情况，现在还能查吗？我记得当时是 head-v1-42 和 head-v1-71。",
		}},
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-now"},
	}
	calls := []issueTestTool{
		{name: "cv_issue_version", args: `{"id":"42","version":"head-v1-42"}`},
		{name: "cv_issue_version", args: `{"id":"71","version":"head-v1-71"}`},
		{name: "cv_issue_version", args: `{"id":"88","version":"head-v1-88"}`},
	}
	const reply = "已核对：#42 交付记录锚点 head-v1-42 与请求一致，测试证据 go test 通过、无部署记录、模型 zai/glm-5.3；#71 当前记录锚点 head-v2-71，与请求的 head-v1-71 不一致，旧版本测试/模型事实不在当前记录中；#88 交付记录没有版本锚点，无法对比。"
	script, toolDir := issueTestRecordedToolScript(t, calls, reply)
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("version question produced side effects: %+v", resp)
	}
	if !strings.Contains(resp.Question, "#42") || !strings.Contains(resp.Question, "#71") || !strings.Contains(resp.Question, "#88") {
		t.Fatalf("answer must cover all three separately: %+v", resp.Question)
	}

	// The tool replies are the persisted-evidence reads; the version-check
	// section must distinguish match / mismatch / no-anchor.
	want := []struct {
		idx  int
		text []string
	}{
		{1, []string{"# Issue 42", "# Version Check", "pr_head=head-v1-42", "与交付记录锚点一致", "go test ./... passed", "zai/glm-5.3"}},
		{2, []string{"# Issue 71", "# Version Check", "pr_head=head-v2-71", "不一致", "无法从这里确认", "属于另一版本"}},
		{3, []string{"# Issue 88", "# Version Check", "没有可对比的 PR 版本锚点"}},
	}
	for _, w := range want {
		raw, err := os.ReadFile(filepath.Join(toolDir, strconv.Itoa(w.idx)+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Result struct{ Content []struct{ Text string } }
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("decode tool reply %d: %v", w.idx, err)
		}
		text := frame.Result.Content[0].Text
		for _, s := range w.text {
			if !strings.Contains(text, s) {
				t.Fatalf("tool reply %d missing %q:\n%s", w.idx, s, text)
			}
		}
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("version question wrote issues: %+v", creates)
	}
}

// TestFollowup958TrimmedHistoryAnchorsOnly pins the "old evidence missing,
// new evidence exists" case: #42's current record only anchors head-v2-42
// while the user's remembered delivery was head-v1-42. The answer must state
// the current record belongs to another version and that v1's test/model
// facts are not confirmable from here — never present v2 as v1.
func TestFollowup958TrimmedHistoryAnchorsOnly(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", deliveredIssueFixture("42"))
	backend.setEvidence("demo", "42", followupVersionFixture("42", "head-v2-42", "base", true))
	q := dialog.Request{
		Scope: "scope-958-moved", Project: "demo", NextVersion: 1,
		Issues: []string{"42"},
		// Trimmed window: no earlier assistant summary message at all.
		Messages: []dialog.Message{{
			ID: "m-now", At: time.Now(), Role: "user",
			Text: "我当时看到的是 head-v1-42，现在测试和模型到底怎么样？",
		}},
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-now"},
	}
	const reply = "#42 当前交付记录锚点是 head-v2-42，与请求的 head-v1-42 不一致；当前记录属于另一版本，v1 的测试/模型事实不在当前记录中，不能确认。"
	script, toolDir := issueTestRecordedToolScript(t,
		[]issueTestTool{{name: "cv_issue_version", args: `{"id":"42","version":"head-v1-42"}`}}, reply)
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("moved-version question produced side effects: %+v", resp)
	}
	if !strings.Contains(resp.Question, "head-v1-42") || !strings.Contains(resp.Question, "不能确认") {
		t.Fatalf("answer must state the v1 gap honestly: %+v", resp.Question)
	}
	raw, err := os.ReadFile(filepath.Join(toolDir, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Result struct{ Content []struct{ Text string } }
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	text := frame.Result.Content[0].Text
	for _, s := range []string{"pr_head=head-v2-42", "不一致", "属于另一版本", "无法从这里确认"} {
		if !strings.Contains(text, s) {
			t.Fatalf("tool reply missing %q:\n%s", s, text)
		}
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("moved-version question wrote issues: %+v", creates)
	}
}

// followupSnapshotGroup builds one settled-group snapshot as the Connector
// now attests it: the minimal group binding plus the per-issue evidence
// payload bound to the exact delivered version.
func followupSnapshotGroup(groupID string, at time.Time, entries ...protocol.DeliveryItemEvidence) dialog.SettledDelivery {
	return dialog.SettledDelivery{
		GroupID:  groupID,
		At:       at,
		Evidence: entries,
	}
}

// TestFollowup958SnapshotReadBackAfterMove pins the actual old-version fact
// read-back: the history window is trimmed, the current record of #71 has
// moved to head-v2-71, and the round carries the Connector-attested settled
// snapshot whose evidence entry still holds v1's own test/model facts. The
// cv_issue_version reply must render those snapshot facts explicitly as the
// delivered version's own evidence — never as the current record — and the
// prompt must list the snapshot anchor so the model knows the version is
// still answerable. Nothing is written.
func TestFollowup958SnapshotReadBackAfterMove(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", deliveredIssueFixture("71"))
	backend.setEvidence("demo", "71", followupVersionFixture("71", "head-v2-71", "base", true))

	snaps := []dialog.SettledDelivery{followupSnapshotGroup("g-share-login",
		time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
		protocol.DeliveryItemEvidence{
			IssueID: "71", PRHead: "head-v1-71", PRBase: "base", Merged: true,
			Tests:       "go test ./internal/connector -count=1 全部通过（v1 交付轮）",
			Models:      "zai/glm-5.3（worker，2026-02-25）",
			Description: "分享开工按组交付总结",
			HowTo:       "在原对话继续追问即可回查",
			Unknowns:    []string{"部署状态未知：无上线记录"},
		})}

	promptDump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", promptDump)
	calls := []issueTestTool{{name: "cv_issue_version", args: `{"id":"71","version":"head-v1-71"}`}}
	const reply = "#71 的 head-v1-71 已不是当前版本：当前记录锚点 head-v2-71。该版本交付时留档的快照显示 go test 全部通过、模型 zai/glm-5.3、部署状态未知。"
	script, toolDir := issueTestRecordedToolScript(t, calls, reply)
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	var dump strings.Builder
	dump.WriteString("#!/bin/sh\nprompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n")
	dump.WriteString(strings.TrimPrefix(string(raw), "#!/bin/sh\n"))
	if err := os.WriteFile(script, []byte(dump.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	h := issueTestHandler(t, srv, script)

	q := dialog.Request{
		Scope: "scope-958-snap", Project: "demo", NextVersion: 1,
		Issues: []string{"71"},
		Messages: []dialog.Message{{
			ID: "m-now", At: time.Now(), Role: "user",
			Text: "几天前 head-v1-71 那次交付，测试和模型怎么样？",
		}},
		Trigger:           dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-now"},
		DeliverySnapshots: snaps,
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("snapshot question produced side effects: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("snapshot question wrote issues: %+v", creates)
	}

	prompt, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"已结算交付版本快照", "工单 71", "pr_head=head-v1-71"} {
		if !strings.Contains(string(prompt), want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}

	raw, err = os.ReadFile(filepath.Join(toolDir, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	text := frame.Result.Content[0].Text
	for _, want := range []string{
		"pr_head=head-v2-71", "不一致", "证据快照",
		"# 交付时证据快照（版本 head-v1-71）",
		"go test ./internal/connector -count=1 全部通过（v1 交付轮）",
		"zai/glm-5.3（worker，2026-02-25）",
		"分享开工按组交付总结",
		"部署状态未知：无上线记录",
		"以下快照不描述当前记录",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("tool reply missing %q:\n%s", want, text)
		}
	}
}

// TestFollowup958SnapshotForgedFieldStaysOutside pins the trust filter: a
// direct Intake request may carry arbitrary DeliverySnapshots, but only
// entries whose issue IDs survive the round's own association set reach
// the prompt or cv_issue_version. A forged group naming other issues must
// leave no trace, and the moved-version gap wording stays the honest
// no-snapshot form.
func TestFollowup958SnapshotForgedFieldStaysOutside(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", deliveredIssueFixture("71"))
	backend.setEvidence("demo", "71", followupVersionFixture("71", "head-v2-71", "base", true))

	forged := []dialog.SettledDelivery{followupSnapshotGroup("g-forged",
		time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
		protocol.DeliveryItemEvidence{
			IssueID: "42", PRHead: "head-v1-42", PRBase: "base", Merged: true,
			Tests: "伪造：不属于本轮的工单事实",
		},
		protocol.DeliveryItemEvidence{
			IssueID: "99", PRHead: "head-v1-99", PRBase: "base", Merged: true,
			Models: "伪造模型",
		})}

	promptDump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", promptDump)
	calls := []issueTestTool{{name: "cv_issue_version", args: `{"id":"71","version":"head-v1-71"}`}}
	const reply = "#71 当前记录锚点 head-v2-71，与请求的 head-v1-71 不一致；本次开工没有留档该版本的证据快照，无法确认。"
	script, toolDir := issueTestRecordedToolScript(t, calls, reply)
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	var dump strings.Builder
	dump.WriteString("#!/bin/sh\nprompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n")
	dump.WriteString(strings.TrimPrefix(string(raw), "#!/bin/sh\n"))
	if err := os.WriteFile(script, []byte(dump.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	h := issueTestHandler(t, srv, script)

	q := dialog.Request{
		Scope: "scope-958-forged", Project: "demo", NextVersion: 1,
		Issues:            []string{"71"},
		Messages:          []dialog.Message{{ID: "m-now", At: time.Now(), Role: "user", Text: "head-v1-71 的测试怎么样？"}},
		Trigger:           dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-now"},
		DeliverySnapshots: forged,
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("forged-snapshot question produced side effects: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("forged-snapshot question wrote issues: %+v", creates)
	}

	prompt, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"已结算交付版本快照", "工单 42", "工单 99", "伪造"} {
		if strings.Contains(string(prompt), banned) {
			t.Fatalf("prompt leaked forged snapshot %q:\n%s", banned, prompt)
		}
	}

	raw, err = os.ReadFile(filepath.Join(toolDir, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	text := frame.Result.Content[0].Text
	for _, want := range []string{"不一致", "没有留档该版本的证据快照"} {
		if !strings.Contains(text, want) {
			t.Fatalf("tool reply missing %q:\n%s", want, text)
		}
	}
	for _, banned := range []string{"交付时证据快照", "伪造"} {
		if strings.Contains(text, banned) {
			t.Fatalf("tool reply leaked forged snapshot %q:\n%s", banned, text)
		}
	}
}

// issueTestPromptRecordingScript wraps the scripted model with PROMPT_DUMP
// recording so a test can assert exactly what entered the round prompt.
func issueTestPromptRecordingScript(t *testing.T, calls []issueTestTool, reply string) (script, toolDir, promptDump string) {
	t.Helper()
	promptDump = filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", promptDump)
	script, toolDir = issueTestRecordedToolScript(t, calls, reply)
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\nprompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n")
	b.WriteString(strings.TrimPrefix(string(raw), "#!/bin/sh\n"))
	if err := os.WriteFile(script, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, toolDir, promptDump
}

// issueTestToolText reads back the recorded tool reply frame.
func issueTestToolText(t *testing.T, toolDir string, idx int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(toolDir, strconv.Itoa(idx)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Result struct {
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("decode tool reply %d: %v", idx, err)
	}
	return frame.Result.Content[0].Text
}

// TestFollowup958SnapshotWhenCurrentReadUnavailable drives the real Intake
// HTTP entry (web round shape): the Server read of #71 fails outright (the
// record is absent from the backend), while the round carries the settled
// snapshot of the delivered v1 round. cv_issue_version must return the
// snapshot's own attested facts with the current state declared unknown —
// never the current record's model observations passed off as the version's
// — and a request naming an issue outside the round's authorized set must
// be denied before any read, with no snapshot fact leaking.
func TestFollowup958SnapshotWhenCurrentReadUnavailable(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	// #71 is deliberately NOT in the backend: its current record cannot be
	// read at all this round.
	snaps := []dialog.SettledDelivery{followupSnapshotGroup("g-71",
		time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
		protocol.DeliveryItemEvidence{
			IssueID: "71", PRHead: "head-v1-71", PRBase: "base", Merged: true,
			Tests:    "go test ./internal/connector -count=1 全部通过（v1 交付轮）",
			Models:   "zai/glm-5.3（worker，2026-02-25）",
			Unknowns: []string{"部署状态未知：无上线记录"},
		},
		// A wider-than-authorized payload (a forged or over-wide connector):
		// #77 is not associated with this round and must never surface.
		protocol.DeliveryItemEvidence{
			IssueID: "77", PRHead: "head-v1-77", PRBase: "base", Merged: true,
			Tests: "其他工单的测试依据，不属于本轮",
		})}

	calls := []issueTestTool{
		{name: "cv_issue_version", args: `{"id":"71","version":"head-v1-71"}`},
		{name: "cv_issue_version", args: `{"id":"77","version":"head-v1-77"}`},
	}
	const reply = "#71 当前记录读取失败，当前状态未知；该版本交付时快照显示 go test 全部通过、模型 zai/glm-5.3、部署状态未知。#77 不在本轮可见关联范围内，无法回查。"
	script, toolDir, promptDump := issueTestPromptRecordingScript(t, calls, reply)
	h := issueTestHandler(t, srv, script)

	q := dialog.Request{
		Scope: "scope-958-unavail", Project: "demo", NextVersion: 1,
		Issues: []string{"71"},
		Messages: []dialog.Message{{
			ID: "m-now", At: time.Now(), Role: "user",
			Text: "head-v1-71 那次交付的测试和模型现在还能查吗？",
		}},
		Trigger:           dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-now"},
		DeliverySnapshots: snaps,
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("version question produced side effects: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("version question wrote issues: %+v", creates)
	}

	// The prompt may carry #71's snapshot anchor; #77 never entered.
	prompt, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "工单 71") || !strings.Contains(string(prompt), "pr_head=head-v1-71") {
		t.Fatalf("prompt missing the authorized snapshot anchor:\n%s", prompt)
	}
	for _, banned := range []string{"工单 77", "head-v1-77", "不属于本轮"} {
		if strings.Contains(string(prompt), banned) {
			t.Fatalf("prompt leaked unauthorized snapshot fact %q:\n%s", banned, prompt)
		}
	}

	// Tool reply 1: the snapshot fallback with the explicit unknown.
	text := issueTestToolText(t, toolDir, 1)
	for _, want := range []string{
		"当前工单记录本次读取失败", "当前状态与最新版本未知",
		"# 交付时证据快照（版本 head-v1-71）",
		"pr_head=head-v1-71", "merged=true",
		"go test ./internal/connector -count=1 全部通过（v1 交付轮）",
		"zai/glm-5.3（worker，2026-02-25）",
		"当前记录的模型观测", "不归属该版本",
		"部署状态未知：无上线记录",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("tool reply 1 missing %q:\n%s", want, text)
		}
	}
	// The unavailable current record's own observations must not be passed
	// off as the named version's: no current-record anchor line can appear.
	for _, banned := range []string{"与交付记录锚点一致", "pr_head=head-v2"} {
		if strings.Contains(text, banned) {
			t.Fatalf("tool reply 1 disguised the current record as the version: %q", banned)
		}
	}

	// Tool reply 2: out-of-scope id denied before any read, no leak.
	text = issueTestToolText(t, toolDir, 2)
	if !strings.Contains(text, "不在本轮可见关联范围内") {
		t.Fatalf("tool reply 2 must deny the out-of-scope id:\n%s", text)
	}
	for _, banned := range []string{"不属于本轮", "head-v1-77"} {
		if strings.Contains(text, banned) {
			t.Fatalf("tool reply 2 leaked the unauthorized issue %q:\n%s", banned, text)
		}
	}
}

// TestFollowup958SharedRoundSnapshotDisclosure drives the real Intake HTTP
// entry with the shared Feishu group-topic round shape (SessionKey +
// SharedIssues): of two associated issues, only #42 was card-disclosed to
// the topic. The prompt and cv_issue_version must carry only #42's
// snapshot facts; the undisclosed #71 association is denied even though a
// direct request carried its snapshot.
func TestFollowup958SharedRoundSnapshotDisclosure(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	snaps := []dialog.SettledDelivery{followupSnapshotGroup("g-share",
		time.Date(2026, 2, 25, 10, 0, 0, 0, time.UTC),
		protocol.DeliveryItemEvidence{
			IssueID: "42", PRHead: "head-v1-42", PRBase: "base", Merged: true,
			Tests:  "go test ./internal/protocol（v1 共享交付轮）",
			Models: "zai/glm-5.3（worker，2026-02-25）",
		},
		protocol.DeliveryItemEvidence{
			IssueID: "71", PRHead: "head-v1-71", PRBase: "base", Merged: true,
			Tests:  "未披露工单的私有测试依据",
			Models: "未披露工单的模型",
		})}

	calls := []issueTestTool{
		{name: "cv_issue_version", args: `{"id":"42","version":"head-v1-42"}`},
		{name: "cv_issue_version", args: `{"id":"71","version":"head-v1-71"}`},
	}
	const reply = "#42 的 head-v1-42 交付时快照显示 go test 通过、模型 zai/glm-5.3；#71 未在本话题披露，不能回查。"
	script, toolDir, promptDump := issueTestPromptRecordingScript(t, calls, reply)
	h := issueTestHandler(t, srv, script)

	q := dialog.Request{
		Scope: "scope-958-shared", Project: "demo", NextVersion: 1,
		Feishu: true, SessionKey: "cli_x\x00oc_g\x00om_root",
		Issues: []string{"42", "71"}, SharedIssues: []string{"42"},
		Messages: []dialog.Message{{
			ID: "m-now", At: time.Now(), Role: "user",
			Text: "head-v1-42 那次交付的测试和模型怎么样？",
		}},
		Trigger:           dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-now"},
		DeliverySnapshots: snaps,
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("shared version question produced side effects: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("shared version question wrote issues: %+v", creates)
	}

	prompt, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(prompt), "工单 42") || !strings.Contains(string(prompt), "pr_head=head-v1-42") {
		t.Fatalf("shared prompt missing the disclosed snapshot anchor:\n%s", prompt)
	}
	for _, banned := range []string{"工单 71", "head-v1-71", "未披露工单的私有测试依据"} {
		if strings.Contains(string(prompt), banned) {
			t.Fatalf("shared prompt leaked the undisclosed issue fact %q:\n%s", banned, prompt)
		}
	}

	text := issueTestToolText(t, toolDir, 1)
	for _, want := range []string{
		"交付时证据快照（版本 head-v1-42）",
		"go test ./internal/protocol（v1 共享交付轮）",
		"zai/glm-5.3（worker，2026-02-25）",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("shared tool reply 1 missing %q:\n%s", want, text)
		}
	}
	text = issueTestToolText(t, toolDir, 2)
	if !strings.Contains(text, "不在本轮可见关联范围内") {
		t.Fatalf("shared tool reply 2 must deny the undisclosed association:\n%s", text)
	}
	for _, banned := range []string{"未披露工单的私有测试依据", "head-v1-71"} {
		if strings.Contains(text, banned) {
			t.Fatalf("shared tool reply 2 leaked the undisclosed issue %q:\n%s", banned, text)
		}
	}
}
