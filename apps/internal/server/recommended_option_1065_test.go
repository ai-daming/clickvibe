package server

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// teamExited models the Team that asked and then exited: the claim's lease
// has expired, so only the persisted hold and its verified wait identity
// remain. A live (unexpired) claim would route option replies through the
// running-Team branch instead of the persisted fact branch (#1065).
func teamExited(s *Server) {
	s.now = func() time.Time { return time.Now().Add(ttl + time.Minute) }
}

// Issue #1065: the Lead's recommendation travels with the question only
// when it names a real choice, and a user reply never carries ask metadata.
func TestLeadCommentRecommendedOptionValidation(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	id := j.Issue.ID

	// A valid recommendation is stored verbatim with the options.
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q-rec", Role: "lead",
		Text: "选哪个？", NeedsInput: true, Options: []string{"方案 A", " 方案 B "},
		RecommendedOption: " 方案 B "}); err != nil {
		t.Fatal(err)
	}
	stored := f.comments[id]
	if n := len(stored); n != 1 {
		t.Fatalf("one comment expected, got %d", n)
	}
	if stored[0].RecommendedOption != "方案 B" || len(stored[0].Options) != 2 || stored[0].Options[1] != "方案 B" {
		t.Fatalf("stored recommendation/options wrong: %+v", stored[0])
	}

	// A recommendation that names no real option refuses before any write.
	err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q-bad", Role: "lead",
		Text: "选哪个？", NeedsInput: true, Options: []string{"方案 A"},
		RecommendedOption: "方案 C"})
	if err == nil || !strings.Contains(err.Error(), "recommended option") {
		t.Fatalf("out-of-options recommendation must refuse, got %v", err)
	}
	// A recommendation on a free-form question refuses too.
	err = s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q-free", Role: "lead",
		Text: "为什么？", NeedsInput: true, RecommendedOption: "方案 A"})
	if err == nil || !strings.Contains(err.Error(), "recommended option") {
		t.Fatalf("recommendation without options must refuse, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("refusals must not write: %+v", f.comments[id])
	}

	// A user reply is plain text: ask metadata on it is refused.
	err = s.Comment(ctx, pr.Name, id, p.Comment{Role: "user", Text: "补充",
		RequestID: "u1", RecommendedOption: "方案 A"})
	if err == nil {
		t.Fatal("user comment with recommended option must refuse")
	}
	err = s.Comment(ctx, pr.Name, id, p.Comment{Role: "user", Text: "补充",
		RequestID: "u2", Options: []string{"方案 A"}})
	if err == nil {
		t.Fatal("user comment with options must refuse")
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("metadata replies must not write: %+v", f.comments[id])
	}
}

// Issue #1065: a clicked option answers a persisted needs_input hold (the
// ask outlived its Team) exactly like a live question: question_id ==
// expected_wait_id == the hold's verified wait identity, the text must be
// one of the original Lead comment's options, and the answer releases the
// hold. Stale identities, non-member texts and conflicting second answers
// refuse with ErrReplyConflict and never write.
func TestPersistedHoldOptionReply(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	teamExited(s)
	if f.comments == nil {
		f.comments = map[string][]p.Comment{}
	}
	f.comments[id] = append(f.comments[id],
		p.Comment{RequestID: "ask-p", Role: "lead", Text: "选哪个？", NeedsInput: true,
			Options: []string{"方案 A", "方案 B"}, RecommendedOption: "方案 B"})
	d := persistedAskDecision("选哪个？")
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	reply := func(text, requestID, question string) error {
		w := "ask-p"
		a := p.Action{Action: "reply", Project: pr.Name, Issue: id, Text: text,
			RequestID: requestID, QuestionID: question, ExpectedWaitID: &w,
			ExpectedStatus: "needs_input", Source: "feishu"}
		return s.Act(ctx, a)
	}

	// A non-member text refuses without any write.
	err := reply("方案 C", "click-1", "ask-p")
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("non-member option must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("refusal must not write: %+v", f.comments[id])
	}

	// A stale question identity refuses without any write.
	err = reply("方案 B", "click-2", "ask-old")
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("stale question identity must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("stale refusal must not write: %+v", f.comments[id])
	}

	// The real click lands: the answer carries the question identity and
	// releases the persisted hold.
	if err := reply("方案 B", "click-3", "ask-p"); err != nil {
		t.Fatalf("persisted option click must succeed: %v", err)
	}
	answers := 0
	for _, c := range f.comments[id] {
		if c.Role == "user" && c.RequestID == "click-3" {
			answers++
			if c.QuestionID != "ask-p" || c.Text != "方案 B" {
				t.Fatalf("answer must bind its question and choice: %+v", c)
			}
		}
	}
	if answers != 1 {
		t.Fatalf("exactly one answer comment expected, got %d", answers)
	}
	it, err := s.Item(ctx, pr.Name, id)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status == "needs_input" {
		t.Fatalf("answered hold must release, status still needs_input: %+v", it)
	}

	// A second click on the answered question with a different choice
	// conflicts; the delivered answer stays the outcome. The hold is
	// re-armed to model the lost-response window: the answer already
	// landed, the ask still waits. The successful reply advanced the same
	// decision ref, so the stale copy's revision would fail update-ref's
	// compare-and-swap; re-read the latest revision and facts, then reset
	// the hold fields this scenario needs.
	fresh, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Hold = "needs_input"
	fresh.Detail = string(p.ResultNeedsInput) + ": 选哪个？"
	fresh.Result = &p.ResultFact{Kind: p.ResultNeedsInput, Detail: "选哪个？", WaitID: "ask-p"}
	fresh.ResultQuestionWait = true
	if err := fresh.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	before := append([]p.Comment(nil), f.comments[id]...)
	err = reply("方案 A", "click-4", "ask-p")
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("answered question must conflict, got %v", err)
	}
	// The thread the conflict leaves behind is exactly the delivered one:
	// the ask and the one bound answer from the successful click. The
	// conflicting second choice must not write, dedupe or alter anything.
	if !reflect.DeepEqual(before, f.comments[id]) {
		t.Fatalf("conflict must not write: before %+v after %+v", before, f.comments[id])
	}
}

// A persisted option reply carries no expected_wait_id: refused locally
// before any write (#1065 review fix). question_id alone never proves the
// caller saw the exact waiting instance.
func TestPersistedHoldOptionReplyRequiresExpectedWaitID(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	teamExited(s)
	if f.comments == nil {
		f.comments = map[string][]p.Comment{}
	}
	f.comments[id] = append(f.comments[id],
		p.Comment{RequestID: "ask-p", Role: "lead", Text: "选哪个？", NeedsInput: true,
			Options: []string{"方案 A", "方案 B"}, RecommendedOption: "方案 B"})
	d := persistedAskDecision("选哪个？")
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: id,
		Text: "方案 B", RequestID: "click-nowait", QuestionID: "ask-p",
		ExpectedStatus: "needs_input", Source: "feishu"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("missing expected_wait_id must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("refusal must not write: %+v", f.comments[id])
	}
}

// An open body proposal's ask is not an ordinary Lead question: an option
// forged against its auto-wait identity is refused even when
// question_id == expected_wait_id == the proposal ask (#1065 review fix).
// The proposal is decided through its own body decision, never a clicked
// option, and nothing is written. The legacy free-text proposal reply
// (expected_wait_id, no question_id) keeps its historical path.
func TestProposalAskForgedOptionReplyZeroWrite(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	// The proposal's Team is running: the claim is started, and the
	// proposal's auto-wait ask never becomes the lease's live question.
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	if f.comments == nil {
		f.comments = map[string][]p.Comment{}
	}
	f.comments[id] = append(f.comments[id],
		p.Comment{RequestID: "prop-ask", Role: "lead", Text: "选哪个？", NeedsInput: true,
			Options: []string{"方案 A", "方案 B"}})
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		t.Fatal(err)
	}
	d.Hold = "needs_input"
	d.Detail = string(p.ResultNeedsInput) + ": 等待选型"
	d.Proposal = &proposal{Title: "t", Body: "b", Base: "x", ID: "p1",
		Question: "prop-ask", Waiting: true}
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	w := "prop-ask"
	err = s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: id,
		Text: "方案 A", RequestID: "click-forged", QuestionID: "prop-ask",
		ExpectedWaitID: &w, ExpectedStatus: "needs_input", Source: "feishu"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("forged proposal option must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("refusal must not write: %+v", f.comments[id])
	}

	// The legacy free-text proposal reply with the same wait identity is
	// unchanged: it still lands as an unbound supplement.
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: id,
		Text: "先按 A 做", RequestID: "free-hold", ExpectedWaitID: &w}); err != nil {
		t.Fatalf("legacy free-text proposal reply must keep working: %v", err)
	}
	last := f.comments[id][len(f.comments[id])-1]
	if last.RequestID != "free-hold" || last.QuestionID != "" {
		t.Fatalf("legacy reply must stay unbound: %+v", last)
	}
}

// A clicked option whose wait identity has been replaced is a locally
// decidable conflict whatever channel it arrives from: the reply-guard
// sentinel maps to ErrReplyConflict for Feishu too, so the card tells the
// user to refresh instead of reporting a generic failure (#1065 review
// fix).
func TestFeishuOptionReplyStaleWaitConflict(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	id := j.Issue.ID
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "q-new", Role: "lead",
		Text: "选哪个？", NeedsInput: true, Options: []string{"方案 A", "方案 B"}}); err != nil {
		t.Fatal(err)
	}
	stale := "q-old"
	err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: id,
		Text: "方案 B", RequestID: "click-stale", QuestionID: "q-new",
		ExpectedWaitID: &stale, Source: "feishu"})
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("feishu stale wait must be ErrReplyConflict, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("refusal must not write: %+v", f.comments[id])
	}
}
