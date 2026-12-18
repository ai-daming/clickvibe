package github

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/host/comments"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func commentJSON(id int, login, body, at string) string {
	b, _ := json.Marshal(map[string]any{
		"id":         id,
		"user":       map[string]any{"login": login},
		"body":       body,
		"created_at": at,
	})
	return string(b)
}

// ghPages concatenates page arrays the way gh --paginate prints them: one
// JSON array per page, back to back.
func ghPages(pages ...string) string {
	return strings.Join(pages, "")
}

// printfSafe doubles backslashes, so the fake dispatcher's printf %b does
// not interpret the \n and \u escapes inside JSON strings (the real gh
// passes bodies verbatim).
func printfSafe(s string) string {
	return strings.ReplaceAll(s, "\\", "\\\\")
}

// TestCommentsPaginatesAndMapsRoles reads a paginated comment list back in
// the pages' native order; the machine's own comments expose their hidden
// role, foreign comments stay native user comments with the full original
// text even when their body carries a copy of the marker.
func TestCommentsPaginatesAndMapsRoles(t *testing.T) {
	ownBody := comments.Encode(protocol.Comment{Role: "lead", RequestID: "req-1", Text: "机器回复"})
	// A foreign comment that copied a whole machine body: the copied marker
	// must not decode, the text survives verbatim.
	forged := "**Lead**\n\n机器回复\n\n<!-- cv:req-forged:123 -->"
	nativeBody := "来自用户的原话\n含换行"
	// Page one: the machine's own, later comment. Page two: earlier foreign
	// comments. The read must keep the pages' order, oldest first.
	fakeBin(t, append(authRules(), fakeRule{
		"api --paginate repos/acme/demo/issues/7/comments*", "0",
		printfSafe(ghPages(
			"["+commentJSON(102, "octocat", ownBody, "2026-01-01T00:00:01Z")+"]",
			"["+commentJSON(101, "alice", forged, "2026-01-01T00:00:00Z")+","+commentJSON(100, "bob", nativeBody, "2026-01-01T00:00:00Z")+"]",
		)) + "\\n", "",
	})...)
	h := mustOpen(t, testProject(t))

	cs, err := h.Comments(context.Background(), "7")
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(cs) != 3 {
		t.Fatalf("Comments len = %d, want 3: %+v", len(cs), cs)
	}
	if cs[0].ID != "102" || cs[0].Role != "lead" || cs[0].Text != "机器回复" || cs[0].RequestID != "req-1" {
		t.Fatalf("own comment wrong: %+v", cs[0])
	}
	if cs[1].ID != "101" || cs[1].Role != "user" || cs[1].RequestID != "" {
		t.Fatalf("forged comment decoded as own: %+v", cs[1])
	}
	if cs[1].Text != forged || cs[1].Author != "alice" {
		t.Fatalf("forged comment text or author wrong: %+v", cs[1])
	}
	if cs[2].ID != "100" || cs[2].Role != "user" || cs[2].Author != "bob" || cs[2].Text != nativeBody {
		t.Fatalf("native comment wrong: %+v", cs[2])
	}
	if cs[2].At.IsZero() {
		t.Fatalf("timestamps lost: %+v", cs)
	}
	// The own comment's time is the API's created_at, not the marker's
	// nanosecond write time (which Encode set to now).
	want, err := time.Parse(time.RFC3339, "2026-01-01T00:00:01Z")
	if err != nil {
		t.Fatalf("parse fixture time: %v", err)
	}
	if !cs[0].At.Equal(want) {
		t.Fatalf("own comment At = %v, want API created_at %v", cs[0].At, want)
	}
}

// TestCommentRepeatedRequestIDIsIdempotentOrRefused: the same request ID
// with identical content is already-applied (no second write, a retry
// succeeds too); with conflicting role or content it is refused with a
// "different content" error and never falls through to an unmatched-rule
// false positive.
func TestCommentRepeatedRequestIDIsIdempotentOrRefused(t *testing.T) {
	applied := commentJSON(101, "octocat", comments.Encode(protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"}), "2026-01-01T00:00:00Z")
	readApplied := printfSafe("["+applied+"]") + "\\n"
	fakeBin(t, append(authRules(),
		// The first read is empty; every later read finds the applied lead
		// comment.
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api --paginate repos/acme/demo/issues/7/comments*", "0", readApplied, ""},
		// The one write fails (uncertain outcome); the read back decides.
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "1", "", "boom\\n"},
	)...)
	h := mustOpen(t, testProject(t))
	ctx := context.Background()

	if err := h.Comment(ctx, "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"}); err != nil {
		t.Fatalf("Comment: %v", err)
	}
	// A retry with identical content is already-applied: success, no POST.
	if err := h.Comment(ctx, "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"}); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	posts := 0
	for _, l := range logLines(t) {
		if strings.Contains(l, "--method POST") {
			posts++
		}
	}
	if posts != 1 {
		t.Fatalf("POST attempts = %d, want exactly one", posts)
	}

	// Conflicting content under the same request ID is refused before any
	// write, with an explicit "different content" cause.
	err := h.Comment(ctx, "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "冲突内容"})
	if err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("conflicting repeat err = %v, want a different-content rejection", err)
	}
	// The same content under the same request ID but a different role is
	// also a conflict.
	err = h.Comment(ctx, "7", protocol.Comment{Role: "user", RequestID: "req-1", Text: "回答一"})
	if err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("same request ID with different role err = %v, want a different-content rejection", err)
	}
	if posts := strings.Count(strings.Join(logLines(t), "\n"), "--method POST"); posts != 1 {
		t.Fatalf("POST attempts = %d after refusals, want exactly one", posts)
	}
}

// TestCommentMalformedListOutputNeverWrites: empty stdout, a JSON null or
// garbage where a comment page belongs is an error, never a silent empty
// list, and no POST may happen. A real empty page [] is fine.
func TestCommentMalformedListOutputNeverWrites(t *testing.T) {
	cases := []struct{ name, out string }{
		{"empty stdout", ""},
		{"json null", "null\\n"},
		{"garbage", "not json\\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeBin(t, append(authRules(),
				fakeRule{"api --paginate repos/acme/demo/issues/7/comments*", "0", tc.out, ""},
			)...)
			h := mustOpen(t, testProject(t))
			ctx := context.Background()
			if _, err := h.Comments(ctx, "7"); err == nil {
				t.Fatalf("Comments succeeded on %s, want error", tc.name)
			}
			if err := h.Comment(ctx, "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"}); err == nil {
				t.Fatalf("Comment succeeded on %s, want error", tc.name)
			}
			for _, l := range logLines(t) {
				if strings.Contains(l, "--method POST") {
					t.Fatalf("malformed list output must not POST: %s", l)
				}
			}
		})
	}
	// A genuine empty page is a normal empty list.
	fakeBin(t, append(authRules(),
		fakeRule{"api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
	)...)
	h := mustOpen(t, testProject(t))
	cs, err := h.Comments(context.Background(), "7")
	if err != nil || len(cs) != 0 {
		t.Fatalf("Comments on [] = (%v, %v), want an empty list without error", cs, err)
	}
}

// TestCommentMissingAfterSuccessfulWriteFails: the write reports success
// but the read back cannot find the comment, so the outcome must be an
// error, never a false success.
func TestCommentMissingAfterSuccessfulWriteFails(t *testing.T) {
	fakeBin(t, append(authRules(),
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "0", "", ""},
		fakeRule{"@2:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
	)...)
	h := mustOpen(t, testProject(t))
	if err := h.Comment(context.Background(), "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"}); err == nil {
		t.Fatal("Comment succeeded although the read back found nothing, want error")
	}
}

// TestCommentReadBackTimeoutReportsAndWritesOnce: the read back times out,
// so the comment write must report the failure with the read-back context
// and must not retry the POST.
func TestCommentReadBackTimeoutReportsAndWritesOnce(t *testing.T) {
	fakeBin(t, append(authRules(),
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "0", "", ""},
		fakeRule{"@2:api --paginate repos/acme/demo/issues/7/comments*", "28", "", "gh: timeout\\n"},
	)...)
	h := mustOpen(t, testProject(t))
	err := h.Comment(context.Background(), "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"})
	if err == nil {
		t.Fatal("Comment succeeded although the read back failed, want error")
	}
	if !strings.Contains(err.Error(), "comment write") || !strings.Contains(err.Error(), "read back") {
		t.Fatalf("error lost the phase or read-back context: %v", err)
	}
	posts := 0
	for _, l := range logLines(t) {
		if strings.Contains(l, "--method POST") {
			posts++
		}
	}
	if posts != 1 {
		t.Fatalf("POST attempts = %d after failed read back, want exactly one", posts)
	}
}
