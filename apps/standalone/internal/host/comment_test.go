package host

import (
	"context"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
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
