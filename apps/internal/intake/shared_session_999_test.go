package intake

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regressions for the shared Feishu group-topic session boundary (#999):
// the shared key is topic-derived and disjoint from per-conversation keys,
// and the shared bootstrap carries only the Connector-rendered disclosable
// transcript — never a member's private archive.

func TestSessionScopeKeySharedTopicDisjoint(t *testing.T) {
	scopeA := &protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-a", Project: "demo"}
	scopeB := &protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-b", Project: "demo"}
	shared := "cli_a\x00oc_g\x00om_root"

	// Two members of the same topic, different private scopes and
	// conversations: the shared SessionKey collapses both onto exactly one
	// session boundary, so the topic's rounds serialize and reuse one
	// native session.
	qa := dialog.Request{IntakeScope: scopeA, SessionKey: shared}
	qb := dialog.Request{IntakeScope: scopeB, SessionKey: shared}
	if sessionScopeKey(qa) == "" || sessionScopeKey(qa) != sessionScopeKey(qb) {
		t.Fatalf("same topic must share one session key: %q vs %q", sessionScopeKey(qa), sessionScopeKey(qb))
	}
	if !sharedSessionRound(qa) || !sharedSessionRound(qb) {
		t.Fatal("SessionKey rounds must be recognized as shared")
	}
	// The shared keyspace stays disjoint from any per-conversation key, so
	// a topic and a member conversation can never collide onto one session.
	plain := dialog.Request{IntakeScope: scopeA}
	if sessionScopeKey(plain) == sessionScopeKey(qa) {
		t.Fatalf("shared key %q must never equal a per-conversation key", sessionScopeKey(qa))
	}
	// Without SessionKey the legacy scope key is unchanged.
	if want := scopeA.Channel + "\x00" + scopeA.Conversation + "\x00" + scopeA.Project; sessionScopeKey(plain) != want {
		t.Fatalf("legacy key = %q, want %q", sessionScopeKey(plain), want)
	}
	// A round without any scope keeps the empty key.
	if got := sessionScopeKey(dialog.Request{}); got != "" {
		t.Fatalf("scopeless key = %q, want empty", got)
	}
}

func TestSharedSessionBootstrapUsesTranscriptOnly(t *testing.T) {
	mem := []dialog.Message{
		{ID: "om_1", Role: "user", Text: "成员 ID 尾号 1111：登录超时"},
		{ID: "om_2", Role: "assistant", Text: "助手回复：先复现"},
		// Defensive intake filtering: non-conversation roles, attachment-
		// bearing entries, record rides and spoken-boundary entries never
		// enter the shared bootstrap, and oversized text is clipped.
		{ID: "om_3", Role: "server", Text: "服务通知不该进共享记忆"},
		{ID: "om_4", Role: "user", Text: "带附件的发言", Attachments: []dialog.Attachment{{ID: "att1"}}},
		{ID: "om_5", Role: "user", Text: "前缀", SpokenFrom: func() *int { i := 6; return &i }()},
	}
	q := dialog.Request{SessionKey: "cli_a\x00oc_g\x00om_root", SharedMemory: mem}

	rec := sharedSessionRecovery(q, true)
	if !rec.Complete {
		t.Fatal("shared bootstrap must not fail on completeness: an empty transcript is a valid empty topic")
	}
	if len(rec.Hist) != 2 {
		t.Fatalf("bootstrap hist = %d entries, want only the 2 disclosable ones: %+v", len(rec.Hist), rec.Hist)
	}
	if rec.Hist[0].Text != mem[0].Text || rec.Hist[1].Role != "assistant" {
		t.Fatalf("bootstrap entries changed: %+v", rec.Hist)
	}
	for _, m := range rec.Hist {
		if strings.Contains(m.Text, "私聊里说的成本上限") || strings.Contains(m.Text, "服务通知") || strings.Contains(m.Text, "带附件") {
			t.Fatalf("private or filtered content entered the shared bootstrap: %q", m.Text)
		}
		if len(m.Attachments) != 0 {
			t.Fatalf("attachments never ride the shared bootstrap: %+v", m)
		}
	}
	// Long entries are clipped defensively even if a future Connector bug
	// stops bounding them.
	long := []dialog.Message{{ID: "om_big", Role: "user", Text: strings.Repeat("长", sharedMemoryEntryRunes+500)}}
	rec2 := sharedSessionRecovery(dialog.Request{SessionKey: "k", SharedMemory: long}, true)
	// ClipRunes may append an ellipsis, so allow one extra rune.
	if len(rec2.Hist) != 1 || len([]rune(rec2.Hist[0].Text)) > sharedMemoryEntryRunes+1 {
		t.Fatalf("oversized entry must be clipped: %d runes", len([]rune(rec2.Hist[0].Text)))
	}
	// Entry cap keeps the newest.
	many := make([]dialog.Message, sharedMemoryMaxEntries+30)
	for i := range many {
		many[i] = dialog.Message{ID: "om_i", Role: "user", Text: "条目"}
	}
	rec3 := sharedSessionRecovery(dialog.Request{SessionKey: "k", SharedMemory: many}, true)
	if len(rec3.Hist) != sharedMemoryMaxEntries {
		t.Fatalf("entry cap: %d, want %d", len(rec3.Hist), sharedMemoryMaxEntries)
	}

	// A resumed shared session reads nothing: no private catch-up may
	// happen, because archive records are private per member.
	recLive := sharedSessionRecovery(q, false)
	if !recLive.Complete || len(recLive.Hist) != 0 || len(recLive.CatchUp) != 0 {
		t.Fatalf("resumed shared round must carry no history: %+v", recLive)
	}
}

// ---- Handler-level acceptance (#999): two real members resume one shared
// ---- native session; private per-sender context never enters it; a
// ---- one-shot invalidation rebuilds the generation from the ledger-only
// ---- transcript. The CLI is a scripted claude stand-in (no live model);
// ---- the desk is the fake archive server double; the adapter, HTTP
// ---- handler, session manager and prompt assembly are the real ones.

func sharedSessionMemberRequest(scope *protocol.IntakeScope, sessionKey string, seq int64, mem []dialog.Message, opts func(*dialog.Request)) dialog.Request {
	q := dialog.Request{
		Scope:        "callback-scope",
		IntakeScope:  scope,
		Project:      "demo",
		NextVersion:  1,
		ArchiveSeq:   1,
		Capabilities: []string{dialog.CapabilityNativeSession},
		Feishu:       true,
		SessionKey:   sessionKey,
		SharedMemory: mem,
		Messages: []dialog.Message{{
			ID:   "om_cur",
			Seq:  seq,
			Role: "user",
			Text: "成员 ID 尾号 3333：本轮发言",
		}},
	}
	if opts != nil {
		opts(&q)
	}
	return q
}

func postSharedRound(t *testing.T, h http.Handler, token string, q dialog.Request) (int, dialog.Response) {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var resp dialog.Response
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp
}

func TestSharedSessionTwoMemberResumeAndRebuild999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	scopeA := &protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-topic-a", User: "ou_A", Project: "demo"}
	scopeB := &protocol.IntakeScope{Channel: protocol.IntakeChannelFeishu, Conversation: "conv-topic-b", User: "ou_B", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{
		"archive-token-a": *scopeA,
		"archive-token-b": *scopeB,
	})
	fake.mu.Lock()
	fake.scopeSessions["callback-scope"] = *scopeA
	fake.mu.Unlock()
	log := filepath.Join(t.TempDir(), "fake.log")
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("FAKE_LOG", log)
	t.Setenv("PROMPT_DUMP", prompt)
	t.Setenv("FAKE_REPLACE_ID", "")
	t.Setenv("FAKE_EXIT", "")
	t.Setenv("FAKE_OUT_FILE", "")
	t.Setenv("FAKE_REJECT_DUPLICATE", "")
	t.Setenv("HOME", ambientHome(t))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	script := issueTestWriteScript(t, "claude", claudeEntryFakeBody)
	h := Handler(Config{Server: srvURL, DataDir: t.TempDir(), Model: []string{script, "-p"}, ModelTimeout: 20}, "intake-token")

	const key = "cli_a\x00oc_g\x00om_root"
	mem := []dialog.Message{
		{ID: "om_1", Role: "user", Text: "成员 ID 尾号 1111：登录超时"},
		{ID: "om_2", Role: "assistant", Text: "先复现，再对比前后端超时配置"},
	}

	// Round 1 — member A, carrying private per-sender facts that must stay
	// out of the shared session: a private associated issue and a history
	// attachment from A's own conversation.
	qa := sharedSessionMemberRequest(scopeA, key, 1, mem, func(q *dialog.Request) {
		q.Issues = []string{"ISS-PRIVATE-A"}
		// An older history entry of A's own conversation, with an
		// attachment that must stay out of the shared session.
		q.Messages = append([]dialog.Message{{
			ID: "om_hist_a", Role: "user", Text: "A 的历史",
			Attachments: []dialog.Attachment{{ID: "mat-private-a", Name: "a.png", ContentType: "image/png"}},
		}}, q.Messages...)
		boundary := 0
		q.Messages[1].SpokenFrom = &boundary
	})
	if code, resp := postSharedRound(t, h, "intake-token", qa); code != 200 || resp.Question == "" || !resp.ModelReply {
		t.Fatalf("round A must return explicit raw model reply provenance: %d %+v", code, resp)
	}
	dump := readFile(t, prompt)
	if !strings.Contains(dump, "成员 ID 尾号 1111：登录超时") || !strings.Contains(dump, "先复现") {
		t.Fatalf("shared bootstrap must carry the disclosable transcript: %q", dump)
	}
	if strings.Contains(dump, "ISS-PRIVATE-A") || strings.Contains(dump, "mat-private-a") {
		t.Fatalf("per-sender private facts must never enter the shared session prompt: %q", dump)
	}
	argv1 := logValue(t, log, "ARGV", 1)
	id1 := claudeArgvFlag(argv1, "--session-id")
	if id1 == "" || strings.Contains(argv1, "--resume") {
		t.Fatalf("round A must start a new session: %q", argv1)
	}

	// Round 2 — member B resumes the SAME shared native session: the topic
	// memory is one session across members.
	qb := sharedSessionMemberRequest(scopeB, key, 2, nil, func(q *dialog.Request) {
		q.Messages[0].Text = "成员 ID 尾号 2222：按李四刚才的建议继续"
		boundary := len("成员 ID 尾号 2222：")
		q.Messages[0].SpokenFrom = &boundary
	})
	if code, _ := postSharedRound(t, h, "intake-token", qb); code != 200 {
		t.Fatalf("round B: %d", code)
	}
	argv2 := logValue(t, log, "ARGV", 2)
	if got := claudeArgvFlag(argv2, "--resume"); got != id1 || strings.Contains(argv2, "--session-id") {
		t.Fatalf("member B must resume member A's shared session %s: %q", id1, argv2)
	}
	dump2 := readFile(t, prompt)
	if !strings.Contains(dump2, "按李四刚才的建议继续") {
		t.Fatalf("round B prompt must carry B's current words: %q", dump2)
	}
	// A resumed shared round needs no history section: the session carries
	// the topic memory, and no private archive read happens.
	if strings.Contains(dump2, "## Recent Conversation") {
		t.Fatalf("resumed shared round must not re-read any archive history: %q", dump2)
	}

	// Round 3 — one-shot invalidation: the connector recorded that a prior
	// shared reply was never provably delivered, so the generation is
	// rebuilt and re-bootstrapped from the ledger-only transcript.
	qc := sharedSessionMemberRequest(scopeA, key, 3, mem, func(q *dialog.Request) {
		q.ArchiveSeq = 3
		q.Messages[0].Text = "成员 ID 尾号 1111：继续"
		q.SharedRebuild = true
	})
	if code, _ := postSharedRound(t, h, "intake-token", qc); code != 200 {
		t.Fatalf("round C: %d", code)
	}
	argv3 := logValue(t, log, "ARGV", 3)
	id3 := claudeArgvFlag(argv3, "--session-id")
	if id3 == "" || id3 == id1 || strings.Contains(argv3, "--resume") {
		t.Fatalf("invalidated shared session must rebuild with a new identity: %q (old %s)", argv3, id1)
	}
	dump3 := readFile(t, prompt)
	if !strings.Contains(dump3, "成员 ID 尾号 1111：登录超时") {
		t.Fatalf("rebuilt shared session must re-bootstrap from the ledger transcript: %q", dump3)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// The shared round's media boundary: with no disclosable attachment inputs,
// the round offers no cv_material tool and every material id is refused —
// a member's private material can never be pulled into the shared session
// through a tool result.
func TestSharedRoundMaterialRefused999(t *testing.T) {
	shared := &materialTurn{inputs: map[string]dialog.Attachment{}, limit: 1 << 20}
	if got := shared.read("mat-private-a"); !got.IsError || !strings.Contains(got.Content[0]["text"], "附件不在当前会话中") {
		t.Fatalf("private material id must be refused on a shared round: %+v", got)
	}
	if got := shared.readLocated("mat-private-a", json.RawMessage(`{"lines":"1-2"}`)); !got.IsError || !strings.Contains(got.Content[0]["text"], "附件不在当前会话中") {
		t.Fatalf("private material locate must be refused on a shared round: %+v", got)
	}
}
