package team

// Native tool evidence wiring (#642): every non-cv_* native tool call the
// Pi extension reports through the tool endpoint records one
// shared-contract evidence record (kind tool) that a query can read back —
// CLI-visible arguments, raw result, file-operation summary, checkout
// before/after, and correlation to the member and its actual CLI launch —
// with concurrent same-name calls paired by their CLI call id, reviewer
// tools recorded under the reviewer's identity, and an interrupted call
// recovered as an explicitly interrupted record instead of a silent hole.

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// native642Team builds a team whose durable journal is attached, plus
// one member with a real worktree and a live tool session, so tool
// reports flow through the production handler.
func native642Team(t *testing.T, id, role string) (*team, *member, *toolSession, *memSink, string) {
	t.Helper()
	repo := initRepoIn(t, t.TempDir())
	sink := &memSink{repo: repo}
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), base: base, members: map[string]*member{}, sink: sink,
		session: "sess", inbox: map[string][]msg{}}
	// The claim directory name is the claim credential: give it a
	// production-shaped key, because a plain t.TempDir base can be as
	// short as a random timestamp digit that collides with generated
	// worktree names and turns the boundary assertions below flaky.
	claim := filepath.Join(tm.dir, "claim-0f1e2d3c4b5a69788796a5b4c3d2e1f0a1b2c3d4")
	if err := os.MkdirAll(claim, 0o700); err != nil {
		t.Fatal(err)
	}
	tm.dir = claim
	tm.job = baseJob(repo)
	sink.artifactRoot = t.TempDir()
	tm.launch = newDurableJournal(tm)
	t.Cleanup(func() { tm.cleanup(context.Background()) })
	wt, err := tm.worktree(t.Context(), base, id)
	if err != nil {
		t.Fatal(err)
	}
	m := &member{id: id, role: role, wt: wt}
	tm.members[id] = m
	return tm, m, newSession(t.Context(), tm, m, false), sink, wt
}

func native642ReportTool(t *testing.T, s *toolSession, params string) bool {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest("POST", "/",
		strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/clickvibe/tool","params":`+params+`}`)))
	if rec.Code != 202 {
		t.Fatalf("tool report rejected: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("ClickVibe-Inbox") == "pending"
}

func native642Summaries(t *testing.T, sink *memSink) []protocol.JournalSummary {
	t.Helper()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var out []protocol.JournalSummary
	for _, e := range sink.events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("summary: %v", err)
		}
		out = append(out, js)
	}
	return out
}

func native642SummariesFor(t *testing.T, sink *memSink, memberID string) []protocol.JournalSummary {
	t.Helper()
	var out []protocol.JournalSummary
	for _, js := range native642Summaries(t, sink) {
		if js.Member == memberID && js.Kind == EvidenceTool {
			out = append(out, js)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Launch < out[j].Launch })
	return out
}

func native642Body(t *testing.T, tm *team, js protocol.JournalSummary, rel string) string {
	t.Helper()
	for _, en := range js.Files {
		if en.Rel != rel {
			continue
		}
		got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), en.Digest)
		if int64(len(got)) != en.Size {
			t.Fatalf("%s: read %d bytes, recorded %d", rel, len(got), en.Size)
		}
		return string(got)
	}
	t.Fatalf("%s missing from summary files: %+v", rel, js.Files)
	return ""
}

func native642BodyJSON(t *testing.T, tm *team, js protocol.JournalSummary, rel string, out any) {
	t.Helper()
	raw := native642Body(t, tm, js, rel)
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatalf("%s is not JSON: %v; %q", rel, err, raw)
	}
}

func native642HasFile(js protocol.JournalSummary, rel string) bool {
	for _, en := range js.Files {
		if en.Rel == rel {
			return true
		}
	}
	return false
}

// A completed call pairs with its own started report by call id: the
// record lands byte-exact in the store, carries the CLI-visible arguments,
// raw result, both checkout observations, the correlation to the launch
// and role guidance, and names its coverage gaps. A completion without a
// started report is still recorded with the pairing gap named.
func TestNativeToolEvidencePairsAndRecordsRawBodies(t *testing.T) {
	t.Parallel()
	tm, m, s, sink, wt := native642Team(t, "w", "worker")
	span := tm.startLaunch(m, []string{"pi", "--provider", "prov", "--model", "mod"}, 1, "prompt", "", launchSwitch{}, launchSelection{})
	if err := os.WriteFile(filepath.Join(wt, "draft"), []byte("wip"), 0600); err != nil {
		t.Fatal(err)
	}
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"call-1","source":"pi-extension","args":{"command":"go test ./...","timeout":30}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"bash","call_id":"call-1","source":"pi-extension","args":{"command":"go test ./...","timeout":30},"result":{"content":[{"type":"text","text":"ok pass 1"}],"details":{"exitCode":0},"structuredContent":{"exit_code":0,"wall_time_seconds":0.2},"isError":false},"is_error":false,"duration_ms":123,"duration_source":"reporter-elapsed"}`)
	native642ReportTool(t, s, `{"stage":"failed","tool":"bash","call_id":"call-2","source":"pi-extension","args":{"command":"echo missing"},"result":{"content":[{"type":"text","text":"boom"}],"isError":true},"is_error":true}`)
	tm.finishLaunch(span, LaunchOK, "", "done", false)

	sums := native642SummariesFor(t, sink, "w")
	if len(sums) != 2 {
		t.Fatalf("two tool records expected, got %d: %+v", len(sums), sums)
	}
	first, second := sums[0], sums[1]
	if first.Kind != EvidenceTool || first.Outcome != "ok" || first.Role != "worker" {
		t.Fatalf("first record wrong: %+v", first)
	}
	if first.Launch != 1 || second.Launch != 2 {
		t.Fatalf("per-member sequence: %+v %+v", first, second)
	}
	if second.Outcome != "fail" || !strings.Contains(strings.Join(second.Gaps, "; "), "no started report matched") {
		t.Fatalf("unmatched completion must name its pairing gap: %+v", second)
	}
	for _, js := range []protocol.JournalSummary{first, second} {
		joined := strings.Join(js.Gaps, "; ")
		if !strings.Contains(joined, "file operations are limited") || !strings.Contains(joined, "Pi extension") {
			t.Fatalf("coverage gaps must be named: %+v", js.Gaps)
		}
		if native642HasFile(js, "bodies/args.json") == false || native642HasFile(js, "bodies/result.json") == false || native642HasFile(js, "bodies/correlation.json") == false || native642HasFile(js, "bodies/checkout-end.json") == false {
			t.Fatalf("required bodies missing: %+v", js.Files)
		}
	}
	if native642HasFile(first, "bodies/checkout-start.json") == false || native642HasFile(first, "bodies/files.json") {
		t.Fatalf("paired shell record bodies wrong: %+v", first.Files)
	}
	if native642HasFile(second, "bodies/checkout-start.json") {
		t.Fatalf("unmatched completion must not invent a before-observation: %+v", second.Files)
	}

	var args map[string]any
	native642BodyJSON(t, tm, first, "bodies/args.json", &args)
	if args["command"] != "go test ./..." || args["timeout"] != float64(30) {
		t.Fatalf("CLI-visible args not preserved: %+v", args)
	}
	var result map[string]any
	native642BodyJSON(t, tm, first, "bodies/result.json", &result)
	content := result["content"].([]any)[0].(map[string]any)
	if content["text"] != "ok pass 1" || result["structuredContent"].(map[string]any)["exit_code"] != float64(0) {
		t.Fatalf("raw result not preserved: %+v", result)
	}
	var start, end nativeCheckoutSnapshot
	native642BodyJSON(t, tm, first, "bodies/checkout-start.json", &start)
	native642BodyJSON(t, tm, first, "bodies/checkout-end.json", &end)
	if start.Head == "" || start.Head != end.Head || !strings.Contains(start.Status, "draft") || start.Status != end.Status {
		t.Fatalf("checkout observations wrong: %+v %+v", start, end)
	}
	var corr nativeToolCorrelation
	native642BodyJSON(t, tm, first, "bodies/correlation.json", &corr)
	if corr.Source != "pi-extension" || corr.Tool != "bash" || corr.CallID != "call-1" {
		t.Fatalf("correlation identity wrong: %+v", corr)
	}
	if corr.MemberLaunch != 1 || corr.LaunchAttempt != 1 || corr.CLI != "pi" || corr.Model != "prov/mod" || corr.ArgvKey == "" || corr.Wrapper != "pi" {
		t.Fatalf("correlation to the actual CLI launch wrong: %+v", corr)
	}
	if !strings.HasPrefix(corr.ExecDir, "wt/") || strings.Contains(corr.ExecDir, tm.dir) {
		t.Fatalf("exec dir must be claim-relative: %+v", corr)
	}
	if corr.GuidanceID != "builtin" || corr.GuidanceVersion == "" {
		t.Fatalf("role guidance version must be correlated: %+v", corr)
	}
	if corr.DurationMS == nil || *corr.DurationMS != 123 || corr.DurationSource != "reporter-elapsed" || corr.IsError == nil || *corr.IsError {
		t.Fatalf("completion meta wrong: %+v", corr)
	}
	// The confirmed spools are gone; only the store keeps the bytes.
	entries, err := os.ReadDir(filepath.Join(tm.dir, protocol.JournalRoot))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, en := range entries {
		if strings.Contains(en.Name(), "evd-tool") {
			t.Fatalf("confirmed evidence spool must be removed: %s", en.Name())
		}
	}
	// Clearing the workspace does not lose the archived bodies.
	tm.cleanup(context.Background())
	if got := native642Body(t, tm, first, "bodies/result.json"); !strings.Contains(got, "ok pass 1") {
		t.Fatalf("result lost after workspace cleanup: %q", got)
	}
}

// Long results keep their middle byte-exact. When the CLI truncates its
// result and saves the full output to a named temp file, the extension
// preserves those bytes as their own body instead of losing the middle.
func TestNativeToolEvidenceLongResultMiddleAndFullOutput(t *testing.T) {
	t.Parallel()
	tm, _, s, sink, _ := native642Team(t, "w", "worker")
	long := "START " + strings.Repeat("a", 5000) + " MIDDLE-MARKER-642 " + strings.Repeat("b", 5000) + " END"
	result, _ := json.Marshal(map[string]any{
		"content": []map[string]any{{"type": "text", "text": "truncated tail only"}},
		"details": map[string]any{"truncation": map[string]any{"truncated": true}},
	})
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"long-1","source":"pi-extension","args":{"command":"cat big.log"}}`)
	params, _ := json.Marshal(map[string]any{
		"stage": "completed", "tool": "bash", "call_id": "long-1", "source": "pi-extension",
		"args": map[string]any{"command": "cat big.log"}, "result": json.RawMessage(result),
		"full_output": long, "is_error": false,
	})
	native642ReportTool(t, s, string(params))

	sums := native642SummariesFor(t, sink, "w")
	if len(sums) != 1 {
		t.Fatalf("one record expected: %+v", sums)
	}
	js := sums[0]
	if got := native642Body(t, tm, js, "bodies/full-output.txt"); got != long {
		t.Fatalf("full output middle lost: len=%d", len(got))
	}
	if strings.Contains(strings.Join(js.Gaps, "; "), "no started report") {
		t.Fatalf("the full body should still be recorded: %+v", js.Gaps)
	}
	// A large ordinary result body also preserves its middle byte-exact.
	longResult, _ := json.Marshal(map[string]any{
		"content": []map[string]any{{"type": "text", "text": long}},
		"isError": false,
	})
	native642ReportTool(t, s, `{"stage":"started","tool":"read","call_id":"long-2","source":"pi-extension","args":{"path":"big.log"}}`)
	params, _ = json.Marshal(map[string]any{
		"stage": "completed", "tool": "read", "call_id": "long-2", "source": "pi-extension",
		"args": map[string]any{"path": "big.log"}, "result": json.RawMessage(longResult),
	})
	native642ReportTool(t, s, string(params))
	sums = native642SummariesFor(t, sink, "w")
	if len(sums) != 2 {
		t.Fatalf("second record expected: %+v", sums)
	}
	got := native642Body(t, tm, sums[1], "bodies/result.json")
	if !strings.Contains(got, "MIDDLE-MARKER-642") || len(got) <= 10000 {
		t.Fatalf("long result middle lost: len=%d", len(got))
	}
}

// Reviewer native tools record under the reviewer's own identity, and
// file tools expose the CLI-visible args/result plus an explicit
// file-operation summary derived from those args.
func TestNativeToolEvidenceReviewerAndFileOperations(t *testing.T) {
	t.Parallel()
	tm, _, s, sink, _ := native642Team(t, "rev", "reviewer")
	native642ReportTool(t, s, `{"stage":"started","tool":"write","call_id":"w1","source":"pi-extension","args":{"path":"notes.txt","content":"hello from reviewer"}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"write","call_id":"w1","source":"pi-extension","args":{"path":"notes.txt","content":"hello from reviewer"},"result":{"content":[{"type":"text","text":"Successfully wrote notes.txt"}]},"is_error":false}`)
	native642ReportTool(t, s, `{"stage":"started","tool":"read","call_id":"r1","source":"pi-extension","args":{"path":"notes.txt"}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"read","call_id":"r1","source":"pi-extension","args":{"path":"notes.txt"},"result":{"content":[{"type":"text","text":"hello from reviewer"}]},"is_error":false}`)

	sums := native642SummariesFor(t, sink, "rev")
	if len(sums) != 2 {
		t.Fatalf("two reviewer records expected: %+v", sums)
	}
	for i, js := range sums {
		if js.Role != "reviewer" || js.Delegation != 0 || js.Outcome != "ok" {
			t.Fatalf("reviewer record %d identity/outcome wrong: %+v", i, js)
		}
	}
	var args map[string]any
	native642BodyJSON(t, tm, sums[0], "bodies/args.json", &args)
	if args["path"] != "notes.txt" || args["content"] != "hello from reviewer" {
		t.Fatalf("write args missing: %+v", args)
	}
	var ops struct {
		Source     string             `json:"source"`
		Operations []nativeToolFileOp `json:"operations"`
	}
	native642BodyJSON(t, tm, sums[0], "bodies/files.json", &ops)
	if ops.Source != "tool-args" || len(ops.Operations) != 1 || ops.Operations[0].Tool != "write" || ops.Operations[0].Op != "write" || ops.Operations[0].Path != "notes.txt" {
		t.Fatalf("write file ops wrong: %+v", ops)
	}
	native642BodyJSON(t, tm, sums[1], "bodies/files.json", &ops)
	if len(ops.Operations) != 1 || ops.Operations[0].Op != "read" || ops.Operations[0].Path != "notes.txt" {
		t.Fatalf("read file ops wrong: %+v", ops)
	}
	if got := native642Body(t, tm, sums[1], "bodies/result.json"); !strings.Contains(got, "hello from reviewer") {
		t.Fatalf("read result missing: %q", got)
	}
}

// A failed call keeps ordinary text from the raw result in its body while
// the claim path, standalone claim key, known credentials and the bounded
// summary cause all stay redacted.
func TestNativeToolEvidenceFailedRawBodyRedactedCauseAndClaimBoundary(t *testing.T) {
	tm, _, s, sink, wt := native642Team(t, "w", "worker")
	t.Setenv("CV_TEST_TOKEN", "env-secret-value")
	secret := "token=notpublic"
	msg := "timeout " + secret + " env=env-secret-value at " + wt + "/file"
	result, _ := json.Marshal(map[string]any{
		"content": []map[string]any{{"type": "text", "text": msg}},
		"isError": true,
	})
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"f1","source":"pi-extension","args":{"command":"cat `+wt+`/file `+secret+`"}}`)
	params, _ := json.Marshal(map[string]any{
		"stage": "failed", "tool": "bash", "call_id": "f1", "source": "pi-extension",
		"args":   map[string]any{"command": "cat " + wt + "/file " + secret},
		"result": json.RawMessage(result), "is_error": true,
	})
	native642ReportTool(t, s, string(params))

	sums := native642SummariesFor(t, sink, "w")
	if len(sums) != 1 {
		t.Fatalf("one record expected: %+v", sums)
	}
	js := sums[0]
	if js.Outcome != "fail" || js.Cause == "" {
		t.Fatalf("failed outcome/cause: %+v", js)
	}
	for _, bad := range []string{"notpublic", "env-secret-value", tm.dir} {
		if strings.Contains(js.Cause, bad) || strings.Contains(strings.Join(js.Gaps, "; "), bad) {
			t.Fatalf("summary leaked %q: cause=%q gaps=%v", bad, js.Cause, js.Gaps)
		}
	}
	rawResult := native642Body(t, tm, js, "bodies/result.json")
	for _, bad := range []string{"notpublic", "env-secret-value", tm.dir, filepath.Base(tm.dir)} {
		if strings.Contains(rawResult, bad) {
			t.Fatalf("raw result body leaked %q: %q", bad, rawResult)
		}
	}
	for _, good := range []string{"timeout", "file", "[claim]/wt/", "[redacted]"} {
		if !strings.Contains(rawResult, good) {
			t.Fatalf("raw result body must keep ordinary text and sentinels (%q): %q", good, rawResult)
		}
	}
	if strings.Contains(rawResult, tm.dir) || !strings.Contains(rawResult, "[claim]/wt/") {
		t.Fatalf("raw body must scrub the claim path: %q", rawResult)
	}
	rawArgs := native642Body(t, tm, js, "bodies/args.json")
	if strings.Contains(rawArgs, tm.dir) || !strings.Contains(rawArgs, "[claim]/wt/") {
		t.Fatalf("args body must scrub the claim path: %q", rawArgs)
	}
	assertNoClaimPath(t, tm, sink, "tool evidence")
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, e := range sink.events {
		if strings.Contains(e.Text, "notpublic") || strings.Contains(e.Text, "env-secret-value") {
			t.Fatalf("outbound event leaked a credential: %s %s", e.Kind, e.Text)
		}
	}
}

// JSON bodies and the archived full output scrub the claim path, the
// standalone claim key and known credential environment values — including a
// credential in its JSON-escaped form inside a string literal — while
// ordinary text, file references and the JSON structure survive byte-exact.
func TestNativeToolBodiesScrubClaimKeyCredentialsAndFullOutput(t *testing.T) {
	tm, _, s, sink, _ := native642Team(t, "w", "worker")
	claimKey := strings.Repeat("ab", 24) // claim-key shaped: 48 hex chars
	tm.job.Claim = claimKey
	t.Setenv("CV_TEST_TOKEN", `tok"envalue`)
	full := "plain keep " + tm.dir + " key=" + claimKey + ` cred=tok"envalue middle`
	startedArgs, _ := json.Marshal(map[string]any{"path": tm.dir + "/notes.txt", "content": "normal content " + claimKey})
	native642ReportTool(t, s, `{"stage":"started","tool":"write","call_id":"j1","source":"pi-extension","args":`+string(startedArgs)+`}`)
	params, _ := json.Marshal(map[string]any{
		"stage": "completed", "tool": "write", "call_id": "j1", "source": "pi-extension",
		"args": map[string]any{"path": tm.dir + "/notes.txt", "content": "normal content " + claimKey},
		"result": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "wrote file `tok\"envalue` ok"}}},
		"full_output": full,
	})
	native642ReportTool(t, s, string(params))

	sums := native642SummariesFor(t, sink, "w")
	if len(sums) != 1 {
		t.Fatalf("one record expected: %+v", sums)
	}
	leaks := []string{tm.dir, claimKey, `tok"envalue`, `tok\"envalue`}
	keep := map[string][]string{
		"bodies/args.json":       {"normal content", "[claim]/notes.txt", "[claim]"},
		"bodies/result.json":     {"wrote file", "[redacted]", "ok"},
		"bodies/full-output.txt": {"plain keep", "[claim]", "[redacted]", "middle"},
	}
	for rel, wants := range keep {
		body := native642Body(t, tm, sums[0], rel)
		for _, bad := range leaks {
			if strings.Contains(body, bad) {
				t.Fatalf("%s leaked %q: %q", rel, bad, body)
			}
		}
		for _, good := range wants {
			if !strings.Contains(body, good) {
				t.Fatalf("%s must keep %q: %q", rel, good, body)
			}
		}
	}
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	native642BodyJSON(t, tm, sums[0], "bodies/args.json", &args)
	if args.Path != "[claim]/notes.txt" || !strings.Contains(args.Content, "normal content [claim]") {
		t.Fatalf("args JSON must stay parseable with sentinels: %+v", args)
	}
}

// Concurrent same-name calls across two members and within one member pair
// by the CLI call id, never crosswise even when completions arrive out of
// start order. A caller without call ids still pairs per occurrence FIFO.
func TestNativeToolEvidenceConcurrentSameNameCallsPair(t *testing.T) {
	t.Parallel()
	tm, _, sA, sink, _ := native642Team(t, "a", "worker")
	wtB, err := tm.worktree(t.Context(), tm.base, "b")
	if err != nil {
		t.Fatal(err)
	}
	mB := &member{id: "b", role: "worker", wt: wtB}
	tm.members["b"] = mB
	sB := newSession(t.Context(), tm, mB, false)

	var wg sync.WaitGroup
	steps := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	steps(func() {
		native642ReportTool(t, sA, `{"stage":"started","tool":"bash","call_id":"a1","source":"pi-extension","args":{"command":"make build"}}`)
	})
	steps(func() {
		native642ReportTool(t, sB, `{"stage":"started","tool":"bash","call_id":"b1","source":"pi-extension","args":{"command":"make build"}}`)
	})
	steps(func() {
		native642ReportTool(t, sA, `{"stage":"started","tool":"bash","call_id":"a2","source":"pi-extension","args":{"command":"make build"}}`)
	})
	wg.Wait()
	steps(func() {
		native642ReportTool(t, sA, `{"stage":"completed","tool":"bash","call_id":"a2","source":"pi-extension","args":{"command":"make build"},"result":{"content":[{"type":"text","text":"a second"}]},"is_error":false}`)
	})
	steps(func() {
		native642ReportTool(t, sB, `{"stage":"completed","tool":"bash","call_id":"b1","source":"pi-extension","args":{"command":"make build"},"result":{"content":[{"type":"text","text":"b only"}]},"is_error":false}`)
	})
	steps(func() {
		native642ReportTool(t, sA, `{"stage":"completed","tool":"bash","call_id":"a1","source":"pi-extension","args":{"command":"make build"},"result":{"content":[{"type":"text","text":"a first"}]},"is_error":false}`)
	})
	wg.Wait()

	byCall := map[string]string{}
	for _, js := range append(native642SummariesFor(t, sink, "a"), native642SummariesFor(t, sink, "b")...) {
		var corr nativeToolCorrelation
		native642BodyJSON(t, tm, js, "bodies/correlation.json", &corr)
		var result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		native642BodyJSON(t, tm, js, "bodies/result.json", &result)
		byCall[corr.CallID] = result.Content[0].Text
		if corr.CallID == "" || corr.Tool != "bash" {
			t.Fatalf("correlation lost call id: %+v", corr)
		}
	}
	if len(byCall) != 3 || byCall["a1"] != "a first" || byCall["a2"] != "a second" || byCall["b1"] != "b only" {
		t.Fatalf("same-name calls paired crosswise: %+v", byCall)
	}
	gotA, gotB := native642SummariesFor(t, sink, "a"), native642SummariesFor(t, sink, "b")
	if len(gotA) != 2 || len(gotB) != 1 {
		t.Fatalf("per-member record counts: a=%d b=%d", len(gotA), len(gotB))
	}
	if gotA[0].Launch != 1 || gotA[1].Launch != 2 || gotB[0].Launch != 1 {
		t.Fatalf("per-member sequences must stay independent: %+v %+v", gotA, gotB)
	}

	// No call ids: FIFO per occurrence, never a lost second report.
	sC := newSession(t.Context(), tm, mB, false)
	native642ReportTool(t, sC, `{"stage":"started","tool":"bash","source":"pi-extension","args":{"command":"echo same"}}`)
	native642ReportTool(t, sC, `{"stage":"started","tool":"bash","source":"pi-extension","args":{"command":"echo same"}}`)
	native642ReportTool(t, sC, `{"stage":"completed","tool":"bash","source":"pi-extension","args":{"command":"echo same"},"result":{"content":[{"type":"text","text":"first"}]},"is_error":false}`)
	native642ReportTool(t, sC, `{"stage":"completed","tool":"bash","source":"pi-extension","args":{"command":"echo same"},"result":{"content":[{"type":"text","text":"second"}]},"is_error":false}`)
	gotB = native642SummariesFor(t, sink, "b")
	if len(gotB) != 3 {
		t.Fatalf("FIFO records: %+v", gotB)
	}
	for i, want := range []string{"first", "second"} {
		var result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		native642BodyJSON(t, tm, gotB[len(gotB)-2+i], "bodies/result.json", &result)
		if result.Content[0].Text != want {
			t.Fatalf("FIFO occurrence %d paired wrong: %q", i, result.Content[0].Text)
		}
	}
}

// A completion that carried no result body is never recorded as a success:
// the record names the missing result as a gap and its outcome is
// incomplete rather than ok.
func TestNativeToolEvidenceCompletionWithoutResultIsIncomplete(t *testing.T) {
	t.Parallel()
	_, _, s, sink, _ := native642Team(t, "w", "worker")
	native642ReportTool(t, s, `{"stage":"started","tool":"read","call_id":"nr1","source":"pi-extension","args":{"path":"notes.txt"}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"read","call_id":"nr1","source":"pi-extension","args":{"path":"notes.txt"},"is_error":false}`)
	sums := native642SummariesFor(t, sink, "w")
	if len(sums) != 1 {
		t.Fatalf("one record expected: %+v", sums)
	}
	if sums[0].Outcome != "incomplete" || !strings.Contains(strings.Join(sums[0].Gaps, "; "), "no tool result body") {
		t.Fatalf("missing result must not be marked success: %+v", sums[0])
	}
	if native642HasFile(sums[0], "bodies/result.json") {
		t.Fatalf("missing result must not fabricate a result body: %+v", sums[0].Files)
	}
}

// An interrupted call — started, then the member died — leaves an open
// spool that recovery salvages as an explicitly interrupted tool record;
// the captured fragments stay byte-exact, no result is invented, and a
// replay adds nothing.
func TestNativeToolEvidenceInterruptionSalvages(t *testing.T) {
	t.Parallel()
	tm, _, s, sink, _ := native642Team(t, "w", "worker")
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"cut-1","source":"pi-extension","args":{"command":"make check"}}`)
	// The kill: no completed or failed report ever arrives.
	root := filepath.Join(tm.dir, protocol.JournalRoot)
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		t.Fatalf("open tool spool must exist after started report: %v %v", err, entries)
	}
	spool := filepath.Join(root, entries[0].Name())
	if _, err := os.Stat(filepath.Join(spool, protocol.JournalOpenName)); err != nil {
		t.Fatalf("open marker must survive the kill: %v", err)
	}

	recoverClaimSpools(context.Background(), &journalCore{claimDir: tm.dir, publish: testPublisher(tm.sink.(*memSink)),
		session: "sess", sink: sink.Log, note: func(member, text string) {}})
	sums := native642SummariesFor(t, sink, "w")
	if len(sums) != 1 {
		t.Fatalf("salvage summary: %+v", sums)
	}
	js := sums[0]
	if js.Kind != EvidenceTool || js.Outcome != LaunchInterrupted {
		t.Fatalf("interrupted record: %+v", js)
	}
	if !strings.Contains(strings.Join(js.Gaps, "; "), "interrupted") {
		t.Fatalf("interruption must be a named gap: %+v", js.Gaps)
	}
	if native642HasFile(js, "bodies/result.json") {
		t.Fatalf("interruption must not invent a result: %+v", js.Files)
	}
	args := native642Body(t, tm, js, "bodies/args.json")
	if !strings.Contains(args, "make check") {
		t.Fatalf("salvaged args: %q", args)
	}
	native642Body(t, tm, js, "bodies/checkout-start.json")
	native642Body(t, tm, js, "bodies/correlation.json")
	before := len(sink.events)
	recoverClaimSpools(context.Background(), &journalCore{claimDir: tm.dir, publish: testPublisher(tm.sink.(*memSink)),
		session: "sess", sink: sink.Log, note: func(member, text string) {}})
	if len(sink.events) != before {
		t.Fatalf("replayed recovery must be a no-op: %d -> %d", before, len(sink.events))
	}
}

// Without an attached launch journal (direct construction in this test, no
// capture path), the observation path records no tool evidence and keeps the
// existing command display.
func TestNativeToolEvidenceOptOutRecordsNothing(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	sink := &memSink{repo: repo}
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), base: base, members: map[string]*member{}, sink: sink,
		session: "sess", inbox: map[string][]msg{}}
	t.Cleanup(func() { tm.cleanup(context.Background()) })
	wt, err := tm.worktree(t.Context(), base, "w")
	if err != nil {
		t.Fatal(err)
	}
	m := &member{id: "w", role: "worker", wt: wt}
	tm.members["w"] = m
	s := newSession(t.Context(), tm, m, false)
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"n1","source":"pi-extension","args":{"command":"go test ./..."}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"bash","call_id":"n1","source":"pi-extension","args":{"command":"go test ./..."},"result":{"content":[{"type":"text","text":"ok"}]},"is_error":false}`)
	for _, js := range native642Summaries(t, sink) {
		if js.Kind == EvidenceTool {
			t.Fatalf("opted-out run must record no tool evidence: %+v", js)
		}
	}
	if len(m.progress) != 2 {
		t.Fatalf("existing command progress display must remain: %v", m.progress)
	}
	entries, err := os.ReadDir(filepath.Join(tm.dir, protocol.JournalRoot))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, en := range entries {
		if strings.Contains(en.Name(), "evd-tool") {
			t.Fatalf("opted-out run must not create tool spools: %s", en.Name())
		}
	}
}

// Native Pi tools and cv_* tools share one per-member tool-evidence identity
// space: sequences form a single 1-based run across producers, so a member
// mixing both never collides and its claim's event queue stays alive.
func TestNativeAndCVToolEvidenceShareOneSequenceSpace(t *testing.T) {
	t.Parallel()
	tm, m, s, sink, _ := native642Team(t, "w", "worker")
	tm.startLaunch(m, []string{"pi", "--provider", "prov", "--model", "mod"}, 1, "prompt", "", launchSwitch{}, launchSelection{})
	native642ReportTool(t, s, `{"stage":"started","tool":"bash","call_id":"c1","source":"pi-extension","args":{"command":"go test ./..."}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"bash","call_id":"c1","source":"pi-extension","args":{"command":"go test ./..."},"result":{"content":[{"type":"text","text":"ok"}]},"is_error":false}`)
	res := boardCall(t, s, 1, "cv_inbox", `{}`)
	if res.IsError {
		t.Fatalf("cv_inbox failed: %v", res.Content)
	}
	native642ReportTool(t, s, `{"stage":"started","tool":"read","call_id":"c2","source":"pi-extension","args":{"path":"main.go"}}`)
	native642ReportTool(t, s, `{"stage":"completed","tool":"read","call_id":"c2","source":"pi-extension","args":{"path":"main.go"},"result":{"content":[{"type":"text","text":"package main"}]},"is_error":false}`)
	res = boardCall(t, s, 2, "cv_inbox", `{}`)
	if res.IsError {
		t.Fatalf("cv_inbox failed: %v", res.Content)
	}
	seqs := map[int]int{}
	for _, js := range native642SummariesFor(t, sink, m.id) {
		seqs[js.Launch]++
	}
	if len(seqs) != 4 {
		t.Fatalf("four mixed calls must yield four distinct sequences, got %+v", seqs)
	}
	for want := 1; want <= 4; want++ {
		if seqs[want] != 1 {
			t.Fatalf("sequence %d appears %d times, want exactly 1: %+v", want, seqs[want], seqs)
		}
	}
}
