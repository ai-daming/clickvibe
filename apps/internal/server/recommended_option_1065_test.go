package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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
			if c.QuestionID != "ask-p" {
				t.Fatalf("answer must bind its question: %+v", c)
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
	// landed, the ask still waits.
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	err = reply("方案 A", "click-4", "ask-p")
	if !errors.Is(err, p.ErrReplyConflict) {
		t.Fatalf("answered question must conflict, got %v", err)
	}
	if len(f.comments[id]) != 1 {
		t.Fatalf("conflict must not write: %+v", f.comments[id])
	}
}
