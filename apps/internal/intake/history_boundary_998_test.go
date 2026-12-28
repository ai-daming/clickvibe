package intake

// Handler-level contrast for the shared ordinary/Start archive boundary
// (#998), driven through the real HTTP handler with a scripted fake Codex
// CLI (never a live model):
//   - a new session's bootstrap reads the full trigger-bounded archive even
//     when the carried request window is far below the recentWindow cutoff;
//   - a resumed native session's catch-up starts strictly after its seen
//     record (ArchiveRecords is inclusive), excludes replies it already
//     delivered in its own earlier rounds, excludes the current trigger and
//     any queued successor records at or above ArchiveSeq, and carries
//     genuinely unseen accepted user input exactly once — with its
//     attachment actually readable through the round's cv_material tool;
//   - the seen boundary advances only through consumed input (queued
//     successors stay unseen for the next round);
//   - an incomplete catch-up read fails the round before spawn with the
//     user input preserved and the cursor unmoved;
//   - missing or repeated archive page markers are incomplete reads: both
//     the new-session bootstrap and native catch-up fail closed before any
//     CLI spawn with the cursor unmoved.
//
// What this does NOT prove: real model reasoning or live CLI behaviour —
// the scripted CLI is a deterministic fake.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boundaryFake is a fake Codex CLI: it dumps its stdin prompt to
// $PROMPT_DUMP, records its argv, optionally performs one tool call whose
// RPC payload is read from $FAKE_TOOL_RPC_FILE, creates the native rollout
// file on a start round, echoes the resumed thread id, and prints a short
// reply.
const boundaryFake = `prompt=$(cat)
printf '%s' "$prompt" > "$PROMPT_DUMP"
echo "ARGV $*" >> "$FAKE_ARGV_LOG"
if [ -n "$FAKE_TOOL_RPC_FILE" ] && [ -f "$FAKE_TOOL_RPC_FILE" ]; then
  mcp=""
  for a in "$@"; do
    case "$a" in
      *mcp_servers.clickvibe.url=*) mcp=${a#*mcp_servers.clickvibe.url=} ;;
    esac
  done
  mcp=$(printf '%s' "$mcp" | tr -d '"')
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data @"$FAKE_TOOL_RPC_FILE" "$mcp" >/dev/null || exit 23
fi
id=""; mode="start"
for a in "$@"; do
  if [ "$a" = "resume" ]; then mode="resume"; continue; fi
  if [ "$mode" = "resume" ] && [ -z "$id" ]; then id="$a"; fi
done
mkdir -p "$CODEX_HOME/sessions"
echo '{"type":"session_meta"}' > "$CODEX_HOME/sessions/rollout-1-$FAKE_THREAD.jsonl"
if [ "$mode" = "resume" ]; then
  if [ ! -f "$CODEX_HOME/sessions/rollout-1-$id.jsonl" ]; then
    echo "ERROR: No session found for thread id $id" >&2
    exit 1
  fi
  echo "{\"type\":\"thread.started\",\"thread_id\":\"$id\"}"
else
  echo "{\"type\":\"thread.started\",\"thread_id\":\"$FAKE_THREAD\"}"
fi
echo '{"type":"item.completed","item":{"type":"agent_message","text":"本轮回复"}}'
echo '{"type":"turn.completed"}'
`

func boundaryPromptDump(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read prompt dump %s: %v", path, err)
	}
	return string(raw)
}

func boundarySeen(t *testing.T, dataDir string) int64 {
	t.Helper()
	scope := &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-boundary", Project: "demo"}
	key := sessionScopeKey(dialog.Request{IntakeScope: scope})
	return metaOnDisk(t, filepath.Join(dataDir, "native-sessions"), key).LastSeenSeq
}

// boundaryFixture builds the archive, oldest first:
//
//	seq 2  unseen earlier user input (round-1 bootstrap carries it),
//	seq 3  round-1 trigger (ArchiveSeq of round 1),
//	seq 4  round-1 reply — delivered by the session itself,
//	seq 6  unseen accepted user input with an attachment (its round failed
//	       after acceptance; the round-2 catch-up carries it once),
//	seq 8  round-2 trigger (ArchiveSeq of round 2),
//	seq 9  queued successor — a later round must own it.
func boundaryFixture() []protocol.IntakeRecord {
	return []protocol.IntakeRecord{
		msgRecord("m-early", 2, "in", "user", "早期约定：部署必须使用内网镜像源"),
		msgRecord("m-t1", 3, "in", "user", "第一轮消息：先看下现状"),
		msgRecord("m-r1", 4, "out", "assistant", "第一轮回复：现状已经梳理完"),
		msgRecord("m-carry", 6, "in", "user", "补发输入：附件里的部署清单要看", "att-mat-9"),
		attRecord("att-mat-9", "部署清单.txt"),
		msgRecord("m-t2", 8, "in", "user", "第二轮消息：继续"),
		msgRecord("m-queued", 9, "in", "user", "排队中的后续消息：以后再谈"),
	}
}

// TestNativeSessionBoundaryOrdinaryHandler seals the first passing handler
// contrast: short-window bootstrap, post-seen catch-up exclusions, one-time
// carry with a readable attachment, consumed-input cursor, incomplete read.
func TestNativeSessionBoundaryOrdinaryHandler(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setMaterials(map[string][]byte{"mat-9": []byte("补发附件原始内容：部署清单")})
	backend.setRecords(boundaryFixture()...)

	fake := issueTestWriteScript(t, "codex", boundaryFake)
	dataDir := t.TempDir()
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	rpcFile := filepath.Join(t.TempDir(), "rpc.json")
	prompt1 := filepath.Join(t.TempDir(), "prompt1.txt")
	prompt2 := filepath.Join(t.TempDir(), "prompt2.txt")
	t.Setenv("FAKE_THREAD", "T-BOUNDARY")
	t.Setenv("FAKE_ARGV_LOG", argvLog)
	t.Setenv("FAKE_TOOL_RPC_FILE", rpcFile)
	t.Setenv("PROMPT_DUMP", prompt1)

	scope := &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-boundary", Project: "demo"}
	h := Handler(Config{Server: srv, DataDir: dataDir, Model: []string{fake, "exec", "--json"}, ModelTimeout: 20}, issueTestToken)

	// Round 1 — new-session bootstrap. The request window carries ONLY the
	// trigger (one message, far below recentWindow=20): the prompt must
	// still carry the earlier archived agreement, and never later records.
	q1 := dialog.Request{
		Scope: "scope-boundary-1", Project: "demo", NextVersion: 1,
		Capabilities: []string{dialog.CapabilityNativeSession},
		Trigger:      dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-t1"},
		ArchiveSeq:   3, ArchiveToken: "at-boundary", IntakeScope: scope,
		Messages: []dialog.Message{{ID: "m-t1", Seq: 3, Role: "user", Text: "第一轮消息：先看下现状"}},
	}
	resp1 := issueTestPostOK(t, h, issueTestToken, q1)
	if resp1.Conflict != "" || resp1.Question == "" {
		t.Fatalf("round 1 must complete cleanly: %+v", resp1)
	}
	p1 := boundaryPromptDump(t, prompt1)
	if !strings.Contains(p1, "早期约定：部署必须使用内网镜像源") {
		t.Fatalf("new-session bootstrap must carry archived history beyond the short request window: %s", p1)
	}
	if strings.Contains(p1, "补发输入") || strings.Contains(p1, "排队中的后续消息") {
		t.Fatalf("bootstrap must stop at the round trigger, never carry later records: %s", p1)
	}
	if got := boundarySeen(t, dataDir); got != 3 {
		t.Fatalf("after round 1 the cursor must sit at the consumed trigger boundary 3, got %d", got)
	}

	// Round 2 — native resume. The catch-up range is (seen=3, trigger=8]:
	// the seen record seq 3 and the delivered round-1 reply seq 4 stay out,
	// the unseen user input seq 6 rides exactly once with its attachment
	// readable through cv_material, and the queued successor seq 9 stays
	// out. The round-2 fake CLI calls cv_material for the carried material.
	if err := os.WriteFile(rpcFile, []byte(issueTestRPC(t, 1, "cv_material", `{"id":"mat-9"}`)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROMPT_DUMP", prompt2)
	q2 := q1
	q2.Scope = "scope-boundary-2"
	q2.Trigger = dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-t2"}
	q2.ArchiveSeq = 8
	q2.Messages = []dialog.Message{{ID: "m-t2", Seq: 8, Role: "user", Text: "第二轮消息：继续"}}
	resp2 := issueTestPostOK(t, h, issueTestToken, q2)
	if resp2.Conflict != "" || resp2.Question == "" {
		t.Fatalf("round 2 must complete cleanly: %+v", resp2)
	}
	if backend.materialReads() == 0 {
		t.Fatalf("carried catch-up attachment must be readable through the round cv_material tool")
	}
	p2 := boundaryPromptDump(t, prompt2)
	if !strings.Contains(p2, "补发输入：附件里的部署清单要看") {
		t.Fatalf("native catch-up must carry genuinely unseen user input: %s", p2)
	}
	if strings.Count(p2, "补发输入：附件里的部署清单要看") != 1 {
		t.Fatalf("unseen input must ride exactly once: %s", p2)
	}
	if strings.Contains(p2, "第一轮回复：现状已经梳理完") {
		t.Fatalf("replies the session delivered in its own earlier round must stay out: %s", p2)
	}
	if strings.Contains(p2, "排队中的后续消息") {
		t.Fatalf("queued successors at or above ArchiveSeq must stay out of this round: %s", p2)
	}
	if !strings.Contains(p2, "本会话尚未见过以下 1 条早前对话") {
		t.Fatalf("the one-time catch-up note must name the carried range: %s", p2)
	}
	if got := boundarySeen(t, dataDir); got != 8 {
		t.Fatalf("the cursor must advance through consumed input (trigger boundary 8), never past it into queued records: got %d", got)
	}

	// Round 3 — the catch-up read fails: the round fails before spawn (502,
	// user input preserved), the fake CLI is never launched again, and the
	// cursor stays at the round-2 boundary so no accepted message is lost.
	backend.setFailArchiveRecords(true)
	q3 := q2
	q3.Scope = "scope-boundary-3"
	spawns := argvCount(t, argvLog)
	code, _ := issueTestPost(t, h, issueTestToken, q3)
	if code != http.StatusBadGateway {
		t.Fatalf("incomplete catch-up must fail the round before spawn with 502, got %d", code)
	}
	if got := argvCount(t, argvLog); got != spawns {
		t.Fatalf("an incomplete catch-up must never spawn the CLI: %d extra runs", got-spawns)
	}
	if got := boundarySeen(t, dataDir); got != 8 {
		t.Fatalf("incomplete read must not advance the cursor: got %d, want 8", got)
	}
}

func argvCount(t *testing.T, log string) int {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "ARGV ") {
			n++
		}
	}
	return n
}

// TestNativeSessionBootstrapLongHistoryMidCorrection covers a new-session
// bootstrap over a >60-message archive with a mid-conversation correction:
// the prompt carries the early original agreement AND the later correction
// in order, even though the request window carries only the tail plus the
// trigger — and the trigger itself and any queued successor stay out.
func TestNativeSessionBootstrapLongHistoryMidCorrection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	backend, srv := newIssueTestBackend(t, "demo")
	var records []protocol.IntakeRecord
	var messages []dialog.Message
	// 71 archived messages, oldest first. Seq 5 holds the original
	// agreement, seq 40 a mid-conversation correction, seq 70 the trigger.
	// Only seq 66..70 ride the request window.
	texts := map[int64]string{}
	seq := int64(1)
	for i := 0; i <= 70; i++ {
		var id, text string
		switch {
		case seq == 5:
			id, text = "m-orig", "原始诉求：导出要带完整审计日志"
		case seq == 40:
			id, text = "m-fix", "更正：审计日志默认脱敏，导出时勾选才带原文"
		case seq == 70:
			id, text = "m-trigger", "触发消息：按说定的范围准备"
		case seq == 71:
			id, text = "m-queued", "排队中的后续消息：另外再改权限"
		default:
			id, text = fmt.Sprintf("m-%02d", seq), fmt.Sprintf("常规消息%d", seq)
		}
		role := "user"
		if seq%2 == 0 && seq != 40 && seq != 70 {
			role = "assistant"
		}
		records = append(records, msgRecord(id, seq, "in", role, text))
		texts[seq] = text
		if seq >= 66 && seq <= 70 {
			messages = append(messages, dialog.Message{ID: id, Seq: seq, Role: role, Text: text})
		}
		seq++
	}
	backend.setRecords(records...)

	fake := issueTestWriteScript(t, "codex", boundaryFake)
	dataDir := t.TempDir()
	prompt1 := filepath.Join(t.TempDir(), "prompt1.txt")
	t.Setenv("FAKE_THREAD", "T-LONG")
	t.Setenv("FAKE_ARGV_LOG", filepath.Join(t.TempDir(), "argv.log"))
	t.Setenv("FAKE_TOOL_RPC_FILE", filepath.Join(t.TempDir(), "rpc.json"))
	t.Setenv("PROMPT_DUMP", prompt1)
	scope := &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-long", Project: "demo"}
	h := Handler(Config{Server: srv, DataDir: dataDir, Model: []string{fake, "exec", "--json"}, ModelTimeout: 20}, issueTestToken)
	q := dialog.Request{
		Scope: "scope-long", Project: "demo", NextVersion: 1,
		Capabilities: []string{dialog.CapabilityNativeSession},
		Trigger:      dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-trigger"},
		ArchiveSeq:   70, ArchiveToken: "at-long", IntakeScope: scope,
		Messages: messages,
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" || resp.Question == "" {
		t.Fatalf("long bootstrap round must complete cleanly: %+v", resp)
	}
	p := boundaryPromptDump(t, prompt1)
	origIdx := strings.Index(p, "原始诉求：导出要带完整审计日志")
	fixIdx := strings.Index(p, "更正：审计日志默认脱敏，导出时勾选才带原文")
	if origIdx < 0 || fixIdx < 0 {
		t.Fatalf("bootstrap must carry the >60-message archive including the early agreement and the mid-correction: %s", p)
	}
	if origIdx > fixIdx {
		t.Fatalf("the mid-conversation correction must follow the original agreement: %s", p)
	}
	if strings.Contains(p, "排队中的后续消息") {
		t.Fatalf("queued successors must stay out of the bootstrap: %s", p)
	}
	if strings.Count(p, "触发消息：按说定的范围准备") != 1 {
		t.Fatalf("the trigger renders once, as the current event only: %s", p)
	}
	if got := boundarySeenLong(t, dataDir); got != 70 {
		t.Fatalf("cursor must advance to the consumed trigger boundary 70, got %d", got)
	}
}

func boundarySeenLong(t *testing.T, dataDir string) int64 {
	t.Helper()
	scope := &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-long", Project: "demo"}
	key := sessionScopeKey(dialog.Request{IntakeScope: scope})
	return metaOnDisk(t, filepath.Join(dataDir, "native-sessions"), key).LastSeenSeq
}

// TestNativeSessionBoundaryIncompletePaginationFailsBeforeSpawn seals the
// archive paging boundary for the shared ordinary/Start session entry. A
// full page whose last record carries no next cursor (missing marker), or
// the same cursor it was requested with (repeated marker), cannot prove
// coverage: the read must be incomplete and the round must fail before any
// CLI spawn, keeping the prior seen cursor so the input is retried later.
func TestNativeSessionBoundaryIncompletePaginationFailsBeforeSpawn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	cases := []struct {
		name      string
		phase     string
		marker    string
		wantPages int32
	}{
		{"bootstrap missing marker", "bootstrap", "", 1},
		{"bootstrap repeated marker", "bootstrap", "stalled-cursor", 2},
		{"start catch-up missing marker", "catchup", "", 1},
		{"start catch-up repeated marker", "catchup", "stalled-cursor", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var inject atomic.Bool
			inject.Store(true)
			var pageCalls atomic.Int32
			backend, _ := newIssueTestBackend(t, "demo")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				isMessage := strings.HasSuffix(r.URL.Path, "/archive/records") &&
					r.URL.Query().Get("kind") == protocol.IntakeKindMessage
				from := r.URL.Query().Get("from_seq")
				hit := false
				if inject.Load() {
					if tc.phase == "bootstrap" {
						hit = isMessage && from == ""
					} else {
						hit = isMessage && from == "9"
					}
				}
				if hit {
					pageCalls.Add(1)
					page := make([]protocol.IntakeRecord, recoverPageSize)
					for i := range page {
						page[i] = msgRecord(fmt.Sprintf("page-%d", i), int64(20+i), "in", "user", "已接受的发言")
					}
					page[len(page)-1].Key = tc.marker
					_ = json.NewEncoder(w).Encode(map[string]any{"records": page})
					return
				}
				backend.serve(w, r)
			}))
			t.Cleanup(server.Close)
			backend.setMaterials(map[string][]byte{"mat-9": []byte("补发附件原始内容：部署清单")})
			backend.setRecords(boundaryFixture()...)

			fake := issueTestWriteScript(t, "codex", boundaryFake)
			dataDir := t.TempDir()
			argvLog := filepath.Join(t.TempDir(), "argv.log")
			rpcFile := filepath.Join(t.TempDir(), "rpc.json")
			prompt1 := filepath.Join(t.TempDir(), "prompt1.txt")
			prompt2 := filepath.Join(t.TempDir(), "prompt2.txt")
			prompt3 := filepath.Join(t.TempDir(), "prompt3.txt")
			t.Setenv("FAKE_THREAD", "T-BOUNDARY")
			t.Setenv("FAKE_ARGV_LOG", argvLog)
			t.Setenv("FAKE_TOOL_RPC_FILE", rpcFile)
			t.Setenv("PROMPT_DUMP", prompt1)

			scope := &protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-boundary", Project: "demo"}
			h := Handler(Config{Server: server.URL, DataDir: dataDir, Model: []string{fake, "exec", "--json"}, ModelTimeout: 20}, issueTestToken)
			q1 := dialog.Request{
				Scope: "scope-boundary-1", Project: "demo", NextVersion: 1,
				Capabilities: []string{dialog.CapabilityNativeSession},
				Trigger:      dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-t1"},
				ArchiveSeq:   3, ArchiveToken: "at-boundary", IntakeScope: scope,
				Messages: []dialog.Message{{ID: "m-t1", Seq: 3, Role: "user", Text: "第一轮消息：先看下现状"}},
			}
			if tc.phase == "bootstrap" {
				code, _ := issueTestPost(t, h, issueTestToken, q1)
				if code != http.StatusBadGateway {
					t.Fatalf("incomplete bootstrap must fail before spawn with 502, got %d", code)
				}
				if got := argvCount(t, argvLog); got != 0 {
					t.Fatalf("incomplete bootstrap must never spawn the CLI: %d runs", got)
				}
				if got := pageCalls.Load(); got != tc.wantPages {
					t.Fatalf("page requests = %d, want %d", got, tc.wantPages)
				}
				if got := boundarySeen(t, dataDir); got != 0 {
					t.Fatalf("incomplete bootstrap must leave the cursor at 0, got %d", got)
				}
				return
			}

			// Round 1 — new-session bootstrap reaches the consumed trigger
			// boundary. Round 2 — Start catch-up consumes seq 6 and advances
			// to ArchiveSeq 8, leaving seq 9+ unseen.
			resp1 := issueTestPostOK(t, h, issueTestToken, q1)
			if resp1.Conflict != "" || resp1.Question == "" {
				t.Fatalf("round 1 must complete cleanly: %+v", resp1)
			}
			if got := boundarySeen(t, dataDir); got != 3 {
				t.Fatalf("after round 1 the cursor must sit at 3, got %d", got)
			}
			if err := os.WriteFile(rpcFile, []byte(issueTestRPC(t, 1, "cv_material", `{"id":"mat-9"}`)), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PROMPT_DUMP", prompt2)
			q2 := q1
			q2.Scope = "scope-boundary-2"
			q2.Start = true
			q2.Trigger = dialog.Trigger{Kind: dialog.TriggerStart}
			q2.ArchiveSeq = 8
			q2.Messages = q1.Messages
			resp2 := issueTestPostOK(t, h, issueTestToken, q2)
			if resp2.Conflict != "" || resp2.Question == "" {
				t.Fatalf("round 2 must complete cleanly: %+v", resp2)
			}
			if got := boundarySeen(t, dataDir); got != 8 {
				t.Fatalf("after round 2 the cursor must sit at 8, got %d", got)
			}

			// Round 3 — Start catch-up reads a full page from unseen seq 9
			// with a missing or repeated cursor marker. It must fail closed
			// before spawning the model and leave the cursor at 8, preserving
			// the accepted input for a later successful round.
			if err := os.Remove(rpcFile); err != nil {
				t.Fatal(err)
			}
			q3 := q2
			q3.Scope = "scope-boundary-3"
			q3.ArchiveSeq = 500
			spawns := argvCount(t, argvLog)
			code, _ := issueTestPost(t, h, issueTestToken, q3)
			if code != http.StatusBadGateway {
				t.Fatalf("incomplete catch-up must fail the round before spawn with 502, got %d", code)
			}
			if got := argvCount(t, argvLog); got != spawns {
				t.Fatalf("an incomplete catch-up must never spawn the CLI: %d extra runs", got-spawns)
			}
			if got := pageCalls.Load(); got != tc.wantPages {
				t.Fatalf("page requests = %d, want %d", got, tc.wantPages)
			}
			if got := boundarySeen(t, dataDir); got != 8 {
				t.Fatalf("incomplete read must not advance the cursor: got %d, want 8", got)
			}

			// The preserved input is not lost: once the archive pages
			// normally again, retrying the same Start round succeeds and
			// carries the still-unseen accepted message exactly once.
			inject.Store(false)
			t.Setenv("PROMPT_DUMP", prompt3)
			q4 := q3
			q4.Scope = "scope-boundary-4"
			resp4 := issueTestPostOK(t, h, issueTestToken, q4)
			if resp4.Conflict != "" || resp4.Question == "" {
				t.Fatalf("retry after paging failure must complete cleanly: %+v", resp4)
			}
			p3 := boundaryPromptDump(t, prompt3)
			if strings.Count(p3, "排队中的后续消息：以后再谈") != 1 {
				t.Fatalf("retry must carry the still-unseen accepted input exactly once: %s", p3)
			}
		})
	}
}
