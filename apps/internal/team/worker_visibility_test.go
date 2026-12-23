package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// promptSection returns one level-one section of a rendered member prompt.
func promptSection(text, heading string) string {
	marker := "\n" + heading + "\n"
	i := strings.Index(text, marker)
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	if j := strings.Index(rest, "\n# "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// TestTalkReceiptDoesNotPromptInboxCheck: a delivered private message reports
// only that it was sent. The message still reaches the recipient's ordered
// inbox and an active cv_inbox can read it once; delivery itself is unchanged.
func TestTalkReceiptDoesNotPromptInboxCheck(t *testing.T) {
	tm, _, _ := evidenceTeam(t)
	api := tm.members["api"]
	sess := newSession(context.Background(), tm, api, false)
	reply := sess.call("r1", "cv_talk", json.RawMessage(`{"to":"lead","message":"still here"}`))
	if reply.IsError {
		t.Fatalf("cv_talk failed: %v", reply.Content)
	}
	text := reply.Content[0]["text"]
	if !strings.Contains(text, "Message sent") {
		t.Fatalf("receipt must confirm the successful send: %q", text)
	}
	if strings.Contains(strings.ToLower(text), "inbox") || strings.Contains(strings.ToLower(text), "check") {
		t.Fatalf("successful send must not prompt an inbox check: %q", text)
	}
	if len(tm.inbox["lead"]) != 1 || tm.inbox["lead"][0].Text != "still here" {
		t.Fatalf("message was not delivered exactly once: %+v", tm.inbox["lead"])
	}
	lead := newSession(context.Background(), tm, tm.members["lead"], false)
	if got := lead.claimNow(); !strings.Contains(got, "still here") {
		t.Fatalf("active cv_inbox missed the delivered message: %q", got)
	}
	if got := lead.claimNow(); got != "" {
		t.Fatalf("the delivered message was consumed twice: %q", got)
	}
}

// TestLeadSeesReturnedThenIntegratedWorker: a single worker's result becomes
// visible in the Lead's per-turn input as soon as it is handed back, before
// and without any cv_team call; cv_team reports the same state, and both
// move the member to integrated after adoption.
func TestLeadSeesReturnedThenIntegratedWorker(t *testing.T) {
	repo, bin, dir := sandboxAwareLaunchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/visibility-single"
	leadData := filepath.Join(bin, "marks", "single-lead")
	lead := stagedScript(t, bin, leadData, `1) call cv_assign '{"assignments":[{"id":"w","task":"edit file"}]}' ;;
2) call cv_team '{}'
   call cv_team '{"member":"w"}'
   call cv_integrate '{"integrate":["w"]}' ;;
3) call cv_team '{}'
   call cv_team '{"member":"w"}'
   call cv_review '{}' ;;`)
	worker := fakeModelIn(t, bin, "w", `echo fixed > fixed.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"made change"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f fixed.txt || exit 21`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 20}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\n%s", err, r, eventTail(t, sink, 100))
	}
	in2, err := os.ReadFile(filepath.Join(leadData, "in-2.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"w:worker [returned, awaiting integration",
		"# Returned work (awaiting integration)",
		"worker w (item ",
		"self-reported summary",
		"made change",
	} {
		if !strings.Contains(string(in2), want) {
			t.Fatalf("Lead turn 2 input missing %q:\n%s", want, in2)
		}
	}
	in3, err := os.ReadFile(filepath.Join(leadData, "in-3.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"w:worker [integrated",
		"# Integrated work",
		"made change",
	} {
		if !strings.Contains(string(in3), want) {
			t.Fatalf("Lead turn 3 input missing %q:\n%s", want, in3)
		}
	}
	if strings.Contains(string(in3), "# Returned work") {
		t.Fatalf("integrated result remained in returned work:\n%s", in3)
	}
	first := teamResult(t, sink, "lead", 1)
	if !strings.Contains(first, "w (worker, returned, awaiting integration)") {
		t.Fatalf("first cv_team roster disagrees with Lead input:\n%s", first)
	}
	query := teamResult(t, sink, "lead", 2)
	if !strings.Contains(query, "last result (item ") ||
		!strings.Contains(query, "awaiting integration") || !strings.Contains(query, "made change") {
		t.Fatalf("cv_team member query disagrees with Lead input:\n%s", query)
	}
	second := teamResult(t, sink, "lead", 3)
	if !strings.Contains(second, "w (worker, integrated)") {
		t.Fatalf("second cv_team roster did not show integration:\n%s", second)
	}
	queryIntegrated := teamResult(t, sink, "lead", 4)
	if !strings.Contains(queryIntegrated, "integrated") || !strings.Contains(queryIntegrated, "made change") {
		t.Fatalf("cv_team member query did not show integration:\n%s", queryIntegrated)
	}
}

// TestLeadSeesParallelReturnedPartialIntegrationAndContinuation: two workers
// run in parallel, the Lead sees both returned results, adopts only one, then
// continues the other in the same team session. The returned list and cv_team
// state follow the actual current delegation: partial adoption keeps the
// other result pending, and the continuation round replaces the pending
// visibility with working and then the new result.
func TestLeadSeesParallelReturnedPartialIntegrationAndContinuation(t *testing.T) {
	repo, bin, dir := sandboxAwareLaunchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/visibility-partial"
	mark := filepath.Join(bin, "partial-marks")
	if err := os.MkdirAll(mark, 0o755); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(mark, "w2-started")
	goMarker := filepath.Join(mark, "go")
	releaseMarker := filepath.Join(mark, "release")
	w1 := stagedScript(t, bin, filepath.Join(mark, "w1"), fmt.Sprintf(`1) i=0
   until [ -f %q ] || [ $i -ge 400 ]; do i=$((i+1)); sleep 0.025; done
   [ -f %q ] || exit 21
   echo one > one.txt
   call cv_done '{"summary":"w1 first"}' ;;`, started, started))
	w2 := stagedScript(t, bin, filepath.Join(mark, "w2"), fmt.Sprintf(`1) touch %q
   i=0
   until [ -f %q ] || [ $i -ge 400 ]; do i=$((i+1)); sleep 0.025; done
   [ -f %q ] || exit 22
   echo two > two.txt
   call cv_done '{"summary":"w2 first"}' ;;
2) call cv_talk '{"to":"lead","message":"w2 second running"}'
   i=0
   until [ -f %q ] || [ $i -ge 400 ]; do i=$((i+1)); sleep 0.025; done
   [ -f %q ] || exit 23
   echo second >> two.txt
   call cv_done '{"summary":"w2 second"}' ;;`,
		started, goMarker, goMarker, releaseMarker, releaseMarker))
	leadData := filepath.Join(bin, "partial-marks", "lead")
	lead := stagedScript(t, bin, leadData, fmt.Sprintf(`1) call cv_assign '{"assignments":[{"id":"w1","task":"one","specialist":"s1"},{"id":"w2","task":"two","specialist":"s2"}]}' ;;
2) call cv_team '{}'
   touch %q
   call cv_wait '{}' ;;
3) call cv_team '{}'
   call cv_integrate '{"integrate":["w1"]}' ;;
4) call cv_team '{}'
   call cv_assign '{"assignments":[{"id":"w2","task":"w2 second"}]}' ;;
5) touch %q
   call cv_wait '{}' ;;
6) call cv_team '{}'
   call cv_team '{"member":"w2"}'
   call cv_review '{}' ;;`, goMarker, releaseMarker))
	reviewer := fakeModelIn(t, bin, "review", `test -f one.txt && test -f two.txt && grep -q second two.txt || exit 24`, []string{
		`{"name":"cv_approve","arguments":{"summary":"all merged"}}`,
	})
	staff := func(id, argvName string, argv []string) p.Specialist {
		return p.Specialist{ID: id, Name: argvName, Model: argv, Tools: []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}}
	}
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{
		Lead: lead, Worker: []string{"true"}, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 25,
		Specialists: []p.Specialist{staff("s1", "w1", w1), staff("s2", "w2", w2)},
	}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\n%s", err, r, eventTail(t, sink, 150))
	}
	readIn := func(n int) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(leadData, fmt.Sprintf("in-%d.md", n)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	in2 := readIn(2)
	for _, want := range []string{
		"w1:worker (specialist s1) [returned, awaiting integration",
		"w2:worker (specialist s2) [working",
		"# Returned work (awaiting integration)",
		"w1 first",
	} {
		if !strings.Contains(in2, want) {
			t.Fatalf("turn 2 input missing %q:\n%s", want, in2)
		}
	}
	if strings.Contains(in2, "w2 first") {
		t.Fatalf("turn 2 input presented unfinished w2 as returned:\n%s", in2)
	}
	in3 := readIn(3)
	for _, want := range []string{
		"w1:worker (specialist s1) [returned, awaiting integration",
		"w2:worker (specialist s2) [returned, awaiting integration",
		"w1 first",
		"w2 first",
	} {
		if !strings.Contains(in3, want) {
			t.Fatalf("turn 3 input missing %q:\n%s", want, in3)
		}
	}
	in4 := readIn(4)
	for _, want := range []string{
		"w1:worker (specialist s1) [integrated",
		"w2:worker (specialist s2) [returned, awaiting integration",
		"# Integrated work",
		"# Returned work (awaiting integration)",
		"w2 first",
	} {
		if !strings.Contains(in4, want) {
			t.Fatalf("turn 4 input missing %q:\n%s", want, in4)
		}
	}
	if strings.Contains(promptSection(in4, "# Returned work (awaiting integration)"), "w1 first") {
		t.Fatalf("partial adoption left w1 in returned work:\n%s", in4)
	}
	in5 := readIn(5)
	for _, want := range []string{"w2:worker (specialist s2) [working", "round 2"} {
		if !strings.Contains(in5, want) {
			t.Fatalf("turn 5 continuation input missing %q:\n%s", want, in5)
		}
	}
	if promptSection(in5, "# Returned work (awaiting integration)") != "" {
		t.Fatalf("continuation kept the superseded result pending:\n%s", in5)
	}
	in6 := readIn(6)
	for _, want := range []string{
		"w2:worker (specialist s2) [returned, awaiting integration",
		"w2 second",
		"round 2",
	} {
		if !strings.Contains(in6, want) {
			t.Fatalf("turn 6 continuation result input missing %q:\n%s", want, in6)
		}
	}
	if strings.Contains(promptSection(in6, "# Returned work (awaiting integration)"), "w2 first") {
		t.Fatalf("continuation result list kept the superseded first round:\n%s", in6)
	}

	first := teamResult(t, sink, "lead", 1)
	if !strings.Contains(first, "w1 (worker, returned, awaiting integration, specialist s1)") ||
		!strings.Contains(first, "w2 (worker, working, specialist s2)") {
		t.Fatalf("first cv_team roster disagrees with turn 2 input:\n%s", first)
	}
	second := teamResult(t, sink, "lead", 2)
	if !strings.Contains(second, "w1 (worker, returned, awaiting integration, specialist s1)") ||
		!strings.Contains(second, "w2 (worker, returned, awaiting integration, specialist s2)") {
		t.Fatalf("second cv_team roster disagrees with turn 3 input:\n%s", second)
	}
	third := teamResult(t, sink, "lead", 3)
	if !strings.Contains(third, "w1 (worker, integrated, specialist s1)") ||
		!strings.Contains(third, "w2 (worker, returned, awaiting integration, specialist s2)") {
		t.Fatalf("third cv_team roster disagrees with partial adoption:\n%s", third)
	}
	fourth := teamResult(t, sink, "lead", 4)
	if !strings.Contains(fourth, "w2 (worker, returned, awaiting integration, specialist s2)") {
		t.Fatalf("fourth cv_team roster did not show the continuation result:\n%s", fourth)
	}
	query := teamResult(t, sink, "lead", 5)
	if !strings.Contains(query, "round: 2") || !strings.Contains(query, "awaiting integration") ||
		!strings.Contains(query, "w2 second") || strings.Contains(query, "w2 first") {
		t.Fatalf("cv_team member query kept the superseded result:\n%s", query)
	}
}

// TestBusyWorkerFollowupDeliveredWithoutInboxNag: a Lead message appended to
// a working member reaches that member's next inbox read exactly once, the
// sender's receipt no longer tells it to poll an inbox, and the Lead's wait
// still receives the resulting handback and integrates it.
func TestBusyWorkerFollowupDeliveredWithoutInboxNag(t *testing.T) {
	repo, bin, dir := sandboxAwareLaunchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/visibility-busy-append"
	leadData := filepath.Join(bin, "marks", "busy-lead")
	lead := stagedScript(t, bin, leadData, `1) call cv_assign '{"assignments":[{"id":"w","task":"write"}]}' ;;
2) call cv_talk '{"to":"w","message":"append requirement"}'
   call cv_wait '{}' ;;
3) call cv_review '{}' ;;`)
	workerData := filepath.Join(bin, "marks", "busy-worker")
	worker := stagedScript(t, bin, workerData, `1) callraw() { id=$(cat "$d/req" 2>/dev/null || echo 1000); id=$((id+1)); echo "$id" > "$d/req"; curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$id,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}" "$CLICKVIBE_MCP"; }
   callraw cv_talk '{"to":"lead","message":"worker busy"}' >/dev/null
   i=0
   while :; do
     resp=$(callraw cv_inbox '{}') || exit 24
     case $resp in *"append requirement"*) break ;; esac
     i=$((i+1)); [ $i -lt 400 ] || exit 31; sleep 0.025
   done
   echo appended > appended.txt
   call cv_done '{"summary":"folded append"}' ;;`)
	reviewer := fakeModelIn(t, bin, "review", `test -f appended.txt || exit 25`, []string{
		`{"name":"cv_approve","arguments":{"summary":"append folded"}}`,
	})
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{
		Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 25,
	}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v\n%s", err, r, eventTail(t, sink, 150))
	}
	talkReceipts := 0
	for _, e := range sink.events {
		if e.Kind == "tool_result" && e.Agent == "lead" && e.To == "cv_talk" {
			talkReceipts++
			if strings.Contains(strings.ToLower(e.Text), "inbox") || strings.Contains(strings.ToLower(e.Text), "check") {
				t.Fatalf("cv_talk receipt still prompts an inbox check: %q", e.Text)
			}
			if !strings.Contains(e.Text, "Message sent") {
				t.Fatalf("cv_talk receipt lost successful-send confirmation: %q", e.Text)
			}
		}
	}
	if talkReceipts != 1 {
		t.Fatalf("expected one delivered cv_talk receipt, got %d", talkReceipts)
	}
	inboxReads := 0
	for _, e := range sink.events {
		if e.Kind == "tool_result" && e.Agent == "w" && e.To == "cv_inbox" &&
			strings.Contains(e.Text, "append requirement") {
			inboxReads++
		}
	}
	if inboxReads != 1 {
		t.Fatalf("busy-time append must be delivered once, got %d inbox reads containing it: %v", inboxReads, sink.kinds())
	}
	if !sink.hasEvent("done", "folded append") {
		t.Fatalf("worker handback after append missing: %v", sink.kinds())
	}
}
