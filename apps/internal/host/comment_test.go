package host

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestLocalCommentRoundTrip exercises the local (GitSocial) comment write
// and read paths: two comments in the same second keep question-before-reply
// order through the hidden nanosecond times, markdown and newlines survive,
// a repeated request ID is idempotent or refused, and reopening with a fresh
// cache directory still reads the same history from the repository.
func TestLocalCommentRoundTrip(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	issue, err := h.Create(ctx, "title", "body", "req-create")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ask := protocol.Comment{Role: "user", Author: "Yin", RequestID: "req-ask", Text: "先提问"}
	if err := h.Comment(ctx, issue.ID, ask); err != nil {
		t.Fatalf("Comment ask: %v", err)
	}
	reply := protocol.Comment{Role: "lead", RequestID: "req-reply", Text: "后回复\r\n\r\n**强调** 与\r\n换行"}
	if err := h.Comment(ctx, issue.ID, reply); err != nil {
		t.Fatalf("Comment reply: %v", err)
	}

	// A repeated write of the same request ID with the same content is
	// accepted as an already-applied effect, without a second write.
	if err := h.Comment(ctx, issue.ID, ask); err != nil {
		t.Fatalf("repeated Comment ask: %v", err)
	}
	// The same request ID with conflicting content is rejected.
	if err := h.Comment(ctx, issue.ID, protocol.Comment{Role: "user", Author: "Yin", RequestID: "req-ask", Text: "冲突内容"}); err == nil {
		t.Fatal("conflicting repeat of request ID succeeded, want rejection")
	}

	cs, err := h.Comments(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(cs) != 2 {
		t.Fatalf("Comments len = %d, want 2: %+v", len(cs), cs)
	}
	if cs[0].Text != "先提问" || cs[1].Text != "后回复\n\n**强调** 与\n换行" {
		t.Fatalf("comment text or order broken: %+v", cs)
	}
	if cs[0].Role != "user" || cs[1].Role != "lead" {
		t.Fatalf("comment roles wrong: %+v", cs)
	}
	if cs[0].Author != "" {
		t.Fatalf("machine comment author = %q, want empty (no identity leak)", cs[0].Author)
	}
	if cs[0].RequestID != "req-ask" {
		t.Fatalf("machine comment request ID = %q, want req-ask", cs[0].RequestID)
	}
	if cs[1].Author != "" {
		t.Fatalf("machine comment author = %q, want empty", cs[1].Author)
	}
	if cs[1].RequestID != "req-reply" {
		t.Fatalf("machine comment request ID = %q, want req-reply", cs[1].RequestID)
	}
	if cs[1].At.Before(cs[0].At) || cs[1].At.Equal(cs[0].At) {
		t.Fatalf("same-second write times not ordered by nanoseconds: %+v", cs)
	}
	if time.Since(cs[1].At) > time.Minute {
		t.Fatalf("machine comment time %v is not the write time", cs[1].At)
	}

	// Reopening with a fresh cache directory (no old cache) still reads the
	// same history back from the repository.
	h2 := openHost(t, p, t.TempDir())
	again, err := h2.Comments(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Comments after reopen: %v", err)
	}
	if len(again) != 2 || again[0].Text != "先提问" || again[1].Text != "后回复\n\n**强调** 与\n换行" {
		t.Fatalf("read back after reopen wrong: %+v", again)
	}
	if again[1].Role != "lead" || again[1].RequestID != "req-reply" {
		t.Fatalf("read back lost machine metadata: %+v", again[1])
	}
}

// Question options and the reply's question identity survive the real
// GitSocial write/read path, including multiline bodies, marker-like
// option text, repeated requests, conflicts on either field and a fresh
// cache directory. A pre-existing legacy marker record stays readable and
// its request ID still deduplicates.
func TestLocalCommentQuestionMetadataRoundTrip(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	issue, err := h.Create(ctx, "title", "body", "req-create")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	question := protocol.Comment{
		Role:      "lead",
		RequestID: "req-q1",
		Text:      "请选择图标颜色\n\n保留原话",
		Options:   []string{"方案 A：保留现有接口", "方案 B：新增接口 --> 需评估"},
	}
	reply := protocol.Comment{
		Role:       "user",
		Author:     "Yin",
		RequestID:  "req-a1",
		Text:       "方案 B：新增接口 --> 需评估",
		QuestionID: "req-q1",
	}
	for _, c := range []protocol.Comment{question, reply} {
		if err := h.Comment(ctx, issue.ID, c); err != nil {
			t.Fatalf("Comment %s: %v", c.RequestID, err)
		}
	}
	// Identical retries are already applied and do not add comments.
	for _, c := range []protocol.Comment{question, reply} {
		if err := h.Comment(ctx, issue.ID, c); err != nil {
			t.Fatalf("repeated Comment %s: %v", c.RequestID, err)
		}
	}
	// Changing either new field under the same request ID is a conflict.
	changedOptions := question
	changedOptions.Options = []string{"方案 A：保留现有接口", "方案 C：第三种"}
	if err := h.Comment(ctx, issue.ID, changedOptions); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("changed options err = %v, want different-content rejection", err)
	}
	changedQuestion := reply
	changedQuestion.QuestionID = "req-q2"
	if err := h.Comment(ctx, issue.ID, changedQuestion); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("changed question err = %v, want different-content rejection", err)
	}

	// Write an old-format record directly to the GitSocial store: it has no
	// extended payload and must decode as a normal Lead comment with no
	// options or question ID.
	const legacyBody = "**Lead**\n\n旧记录问题\n\n<!-- cv:req-old:1700000000000000000 -->"
	cacheMu.Lock()
	lh := h.(*localHost)
	if err := lh.prepareLocked(); err != nil {
		cacheMu.Unlock()
		t.Fatalf("prepare local host: %v", err)
	}
	res := gspm.CommentOnItem(lh.workspace(), issue.ID, legacyBody)
	cacheMu.Unlock()
	if !res.Success {
		t.Fatalf("write legacy comment: %s: %s", res.Error.Code, res.Error.Message)
	}

	check := func(h protocol.Host, label string) {
		t.Helper()
		cs, err := h.Comments(ctx, issue.ID)
		if err != nil {
			t.Fatalf("%s Comments: %v", label, err)
		}
		if len(cs) != 3 {
			t.Fatalf("%s Comments len = %d, want 3: %+v", label, len(cs), cs)
		}
		byRequest := map[string]protocol.Comment{}
		for _, c := range cs {
			byRequest[c.RequestID] = c
			if c.RequestID != "req-old" && c.Author != "" {
				t.Fatalf("%s machine comment leaks author: %+v", label, c)
			}
		}
		gotQ := byRequest["req-q1"]
		if gotQ.Role != "lead" || gotQ.Text != question.Text || !slices.Equal(gotQ.Options, question.Options) || gotQ.QuestionID != "" {
			t.Fatalf("%s question comment wrong: %+v", label, gotQ)
		}
		gotA := byRequest["req-a1"]
		if gotA.Role != "user" || gotA.Text != reply.Text || gotA.QuestionID != reply.QuestionID || gotA.Options != nil {
			t.Fatalf("%s reply comment wrong: %+v", label, gotA)
		}
		gotOld := byRequest["req-old"]
		if gotOld.Role != "lead" || gotOld.Text != "旧记录问题" || gotOld.Options != nil || gotOld.QuestionID != "" {
			t.Fatalf("%s legacy comment wrong: %+v", label, gotOld)
		}
		if want := time.Unix(0, 1700000000000000000); !gotOld.At.Equal(want) {
			t.Fatalf("%s legacy comment time = %v, want %v", label, gotOld.At, want)
		}
	}
	check(h, "first read")

	// Reopening with a fresh cache still returns the same metadata drawn
	// from the repository commits, and a legacy retry adds nothing.
	h2 := openHost(t, p, t.TempDir())
	check(h2, "reopened read")
	if err := h2.Comment(ctx, issue.ID, protocol.Comment{Role: "lead", RequestID: "req-old", Text: "旧记录问题"}); err != nil {
		t.Fatalf("legacy retry: %v", err)
	}
	if err := h2.Comment(ctx, issue.ID, protocol.Comment{Role: "lead", RequestID: "req-old", Text: "旧记录问题", Options: []string{"A"}}); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("legacy record with new options err = %v, want conflict", err)
	}
	check(h2, "after legacy retry")
}
