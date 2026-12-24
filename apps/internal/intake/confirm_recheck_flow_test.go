package intake

// End-to-end confirmation flow for #874: the open-issue recheck answers with
// matching IDs only, the user-confirmed draft and request identity are carried
// over programmatically, and creation happens at the desk exactly as counted
// by the fake desk server.
import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func recheckFlowItems() []protocol.Item {
	return []protocol.Item{
		{Project: "demo", Issue: protocol.Issue{ID: "700", Title: "旧工单", Body: "旧正文"}},
	}
}

func postDiscuss(t *testing.T, h http.Handler, q dialog.Request) dialog.Response {
	t.Helper()
	body, _ := json.Marshal(q)
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	var resp dialog.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp
}

func recheckConfirmRequest(pending *dialog.Draft, ack []string, seq int64) dialog.Request {
	return dialog.Request{
		Scope: "callback-scope", IntakeScope: &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"},
		ArchiveToken: "archive-token-1", ArchiveSeq: seq,
		Project: "demo", NextVersion: 3, Confirm: true,
		Pending: pending, Ack: ack,
	}
}

func recheckArchivedCalls(rows []protocol.IntakeRecord) []protocol.IntakeRecord {
	var out []protocol.IntakeRecord
	for _, rec := range rows {
		if rec.Call != nil && rec.Call.Kind == "duplicate_recheck" {
			out = append(out, rec)
		}
	}
	return out
}

const duplicateCandidateScriptBody = `
printf 'launch\n' >> "$0.log"
cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_recheck_duplicates","arguments":{"duplicates":["701"]}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
printf '找到重复。'`

// Unchanged open set: no recheck model call, one create with the confirmed
// draft and the original request ID.
func TestConfirmUnchangedSkipsRecheckAndCreatesOriginalDraft(t *testing.T) {
	items := recheckFlowItems()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setItems(items)
	script := writeFakeCLI(t, "norecheck", "exit 9") // any model launch must fail the round
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	pending := &dialog.Draft{Version: 2, RequestID: "req-keep", Title: "原稿标题", Body: "原稿正文", IssueDigest: issueDigest(items)}
	resp := postDiscuss(t, Handler(cfg, "intake-token"), recheckConfirmRequest(pending, nil, 60))
	if resp.Conflict != "" || resp.Draft == nil {
		t.Fatalf("response = %+v", resp)
	}
	_, _, creates := fake.snapshot()
	if creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}
	calls := fake.createCalls
	if len(calls) != 1 || calls[0].Title != "原稿标题" || calls[0].Body != "原稿正文" || calls[0].RequestID != "req-keep" {
		t.Fatalf("create calls = %+v", calls)
	}
	if rows, _, _ := fake.snapshot(); len(recheckArchivedCalls(rows)) != 0 {
		t.Fatalf("unexpected recheck archived: %+v", rows)
	}
}

// Changed open set with an explicit empty answer: the recheck model call sees
// the new open issue and the confirmed draft, creation still uses the
// original draft content and request ID.
func TestConfirmChangedSetEmptyRecheckCreatesOriginalDraft(t *testing.T) {
	items := recheckFlowItems()
	changed := append(append([]protocol.Item{}, items...), protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "701", Title: "新工单", Body: "新正文"}})
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setItems(changed)
	longBody := "【长稿开头】\n" + strings.Repeat("这是用于验证确认草稿完整沿用的中文长正文。\n", 200) + "【长稿结尾】"
	script := writeFakeCLI(t, "emptyrecheck", `
cat > "$0.prompt"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_recheck_duplicates","arguments":{"duplicates":[]}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
printf '无重复。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	pending := &dialog.Draft{Version: 2, RequestID: "req-changed", Title: "复核草稿", Body: longBody, IssueDigest: issueDigest(items)}
	resp := postDiscuss(t, Handler(cfg, "intake-token"), recheckConfirmRequest(pending, nil, 61))
	if resp.Conflict != "" {
		t.Fatalf("response = %+v", resp)
	}
	_, _, creates := fake.snapshot()
	if creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}
	if len(fake.createCalls) != 1 || fake.createCalls[0].Title != "复核草稿" || fake.createCalls[0].Body != longBody || fake.createCalls[0].RequestID != "req-changed" {
		t.Fatalf("create calls = %+v", fake.createCalls)
	}
	rows, _, _ := fake.snapshot()
	calls := recheckArchivedCalls(rows)
	if len(calls) != 1 || calls[0].Call.Decision != "none" || calls[0].Call.DraftVersion != 2 || calls[0].Call.Issue != "641" {
		t.Fatalf("recheck archived = %+v", calls)
	}
	prompt, err := os.ReadFile(script + ".prompt")
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	p := string(prompt)
	if !strings.Contains(p, "### Issue 701") || !strings.Contains(p, "复核草稿") {
		t.Fatalf("recheck prompt missing new issue or confirmed draft: %s", p)
	}
	if !strings.Contains(p, longBody) || !strings.Contains(p, "【长稿开头】") || !strings.Contains(p, "【长稿结尾】") {
		t.Fatalf("recheck prompt missing full long draft (len %d runes / %d bytes): %s", len([]rune(longBody)), len(longBody), p)
	}
}

// The open set changes again between the recheck answer and the final
// snapshot: the round reports conflict "changed" and no create is issued.
func TestConfirmSetChangedDuringRecheckReportsChangedWithoutCreate(t *testing.T) {
	items := recheckFlowItems()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setItems(items)
	fake.itemsHook = func(n int) {
		if n == 2 { // the post-recheck snapshot
			fake.setItems(append(items, protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "702", Title: "再变", Body: "又变"}}))
		}
	}
	script := writeFakeCLI(t, "midrecheck", `
cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_recheck_duplicates","arguments":{"duplicates":[]}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
printf '无重复。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	pending := &dialog.Draft{Version: 2, RequestID: "req-mid", Title: "复核草稿", Body: "复核正文", IssueDigest: issueDigest([]protocol.Item{})}
	resp := postDiscuss(t, Handler(cfg, "intake-token"), recheckConfirmRequest(pending, nil, 62))
	if resp.Conflict != "changed" {
		t.Fatalf("conflict = %q, want changed", resp.Conflict)
	}
	_, _, creates := fake.snapshot()
	if creates != 0 || len(fake.createCalls) != 0 {
		t.Fatalf("create calls = %+v", fake.createCalls)
	}
	rows, _, _ := fake.snapshot()
	calls := recheckArchivedCalls(rows)
	if len(calls) != 1 || calls[0].Call.Decision != "none" || calls[0].Call.Issue != "" {
		t.Fatalf("recheck archived = %+v", calls)
	}
}

// New duplicate candidates: an unacked match blocks creation; after the user
// acks the carried-over decision, the next round creates without a second
// recheck model call.
func TestConfirmNewDuplicateBlocksThenAckedCreatesOnce(t *testing.T) {
	items := recheckFlowItems()
	changed := append(append([]protocol.Item{}, items...), protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "701", Title: "重复候选", Body: "同需求"}})
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setItems(changed)
	script := writeFakeCLI(t, "duprecheck", duplicateCandidateScriptBody)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	pending := &dialog.Draft{Version: 2, RequestID: "req-dup-flow", Title: "复核草稿", Body: "复核正文", IssueDigest: issueDigest(items)}
	resp := postDiscuss(t, h, recheckConfirmRequest(pending, nil, 63))
	if resp.Conflict != "duplicates" || resp.Draft == nil {
		t.Fatalf("first round = %+v", resp)
	}
	dups := resp.Draft.Duplicates
	if len(dups) != 1 || dups[0].ID != "701" || dups[0].Title != "重复候选" {
		t.Fatalf("duplicates = %+v", dups)
	}
	if resp.Draft.IssueDigest != issueDigest(changed) {
		t.Fatalf("digest not refreshed: %q", resp.Draft.IssueDigest)
	}
	if _, _, creates := fake.snapshot(); creates != 0 {
		t.Fatalf("blocked round created %d issues", creates)
	}
	// Second round: same draft, acked, unchanged set. No model may run.
	rowsBefore, _, _ := fake.snapshot()
	resp2 := postDiscuss(t, h, recheckConfirmRequest(resp.Draft, []string{"701"}, 64))
	if resp2.Conflict != "" {
		t.Fatalf("second round = %+v", resp2)
	}
	_, _, creates := fake.snapshot()
	if creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}
	if len(fake.createCalls) != 1 || fake.createCalls[0].Title != "复核草稿" || fake.createCalls[0].RequestID != "req-dup-flow" {
		t.Fatalf("create calls = %+v", fake.createCalls)
	}
	rows, _, _ := fake.snapshot()
	if got := recheckArchivedCalls(rows); len(got) != len(recheckArchivedCalls(rowsBefore)) {
		t.Fatalf("second round launched a recheck: %+v", got)
	}
}

// A duplicate candidate that is already covered by the user's Ack stays
// covered when an unrelated open issue changes the set: the recheck runs
// again, still matches 701, reuses the ack and creates only once.
func TestConfirmAckedDuplicateReusedAfterUnrelatedSetChange(t *testing.T) {
	items := recheckFlowItems()
	changed := append(append([]protocol.Item{}, items...), protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "701", Title: "重复候选", Body: "同需求"}})
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setItems(changed)
	script := writeFakeCLI(t, "duprecheck", duplicateCandidateScriptBody)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")
	pending := &dialog.Draft{Version: 2, RequestID: "req-dup-reuse", Title: "复核草稿", Body: "复核正文", IssueDigest: issueDigest(items)}
	resp := postDiscuss(t, h, recheckConfirmRequest(pending, nil, 66))
	if resp.Conflict != "duplicates" || resp.Draft == nil {
		t.Fatalf("first round = %+v", resp)
	}
	if len(resp.Draft.Duplicates) != 1 || resp.Draft.Duplicates[0].ID != "701" {
		t.Fatalf("duplicates = %+v", resp.Draft.Duplicates)
	}
	if _, _, creates := fake.snapshot(); creates != 0 {
		t.Fatalf("unacked round created %d issues", creates)
	}

	withUnrelated := append(append([]protocol.Item{}, changed...), protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "702", Title: "无关工单", Body: "无关变更"}})
	fake.setItems(withUnrelated)
	resp2 := postDiscuss(t, h, recheckConfirmRequest(resp.Draft, []string{"701"}, 67))
	if resp2.Conflict != "" || resp2.Draft == nil || resp2.Draft.IssueDigest != issueDigest(withUnrelated) {
		t.Fatalf("second round = %+v", resp2)
	}
	_, _, creates := fake.snapshot()
	if creates != 1 {
		t.Fatalf("creates = %d, want 1", creates)
	}
	if len(fake.createCalls) != 1 || fake.createCalls[0].Title != "复核草稿" || fake.createCalls[0].Body != "复核正文" || fake.createCalls[0].RequestID != "req-dup-reuse" {
		t.Fatalf("create calls = %+v", fake.createCalls)
	}
	launches, err := os.ReadFile(script + ".log")
	if err != nil {
		t.Fatalf("read recheck launches: %v", err)
	}
	if got := strings.Count(string(launches), "launch\n"); got != 2 {
		t.Fatalf("recheck model launches = %d, want 2", got)
	}
	rows, _, _ := fake.snapshot()
	calls := recheckArchivedCalls(rows)
	if len(calls) == 0 || calls[0].Call.Decision != "duplicates:701" {
		t.Fatalf("recheck archived = %+v", calls)
	}
}

// Invalid recheck (null duplicates): no valid answer, no create, the archived
// decision records the failure.
func TestConfirmInvalidRecheckCreatesNothing(t *testing.T) {
	items := recheckFlowItems()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-flow", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.setItems(items)
	script := writeFakeCLI(t, "nullrecheck", `
cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_recheck_duplicates","arguments":{"duplicates":null}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
printf '没答上来。'`)
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script}, ModelTimeout: 10}
	pending := &dialog.Draft{Version: 2, RequestID: "req-invalid", Title: "复核草稿", Body: "复核正文", IssueDigest: issueDigest([]protocol.Item{})}
	body, _ := json.Marshal(recheckConfirmRequest(pending, nil, 65))
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer intake-token")
	w := httptest.NewRecorder()
	Handler(cfg, "intake-token").ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	_, _, creates := fake.snapshot()
	if creates != 0 || len(fake.createCalls) != 0 {
		t.Fatalf("create calls = %+v", fake.createCalls)
	}
	rows, _, _ := fake.snapshot()
	calls := recheckArchivedCalls(rows)
	if len(calls) != 1 || calls[0].Call.Decision != "invalid" || calls[0].Call.Issue != "" {
		t.Fatalf("recheck archived = %+v", calls)
	}
}
