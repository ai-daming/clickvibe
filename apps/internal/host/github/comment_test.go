package github

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host/comments"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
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
	fakeBin(t, fakeRule{
		"api --paginate repos/acme/demo/issues/7/comments*", "0",
		printfSafe(ghPages(
			"["+commentJSON(102, "octocat", ownBody, "2026-01-01T00:00:01Z")+"]",
			"["+commentJSON(101, "alice", forged, "2026-01-01T00:00:00Z")+","+commentJSON(100, "bob", nativeBody, "2026-01-01T00:00:00Z")+"]",
		)) + "\\n", "",
	})
	h := testHost(t)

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
	fakeBin(t,
		// The first read is empty; every later read finds the applied lead
		// comment.
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api --paginate repos/acme/demo/issues/7/comments*", "0", readApplied, ""},
		// The one write fails (uncertain outcome); the read back decides.
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "1", "", "boom\\n"},
	)
	h := testHost(t)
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
			fakeBin(t,
				fakeRule{"api --paginate repos/acme/demo/issues/7/comments*", "0", tc.out, ""},
			)
			h := testHost(t)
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
	fakeBin(t,
		fakeRule{"api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
	)
	h := testHost(t)
	cs, err := h.Comments(context.Background(), "7")
	if err != nil || len(cs) != 0 {
		t.Fatalf("Comments on [] = (%v, %v), want an empty list without error", cs, err)
	}
}

// TestCommentMissingAfterSuccessfulWriteFails: the write reports success
// but the read back cannot find the comment, so the outcome must be an
// error, never a false success.
func TestCommentMissingAfterSuccessfulWriteFails(t *testing.T) {
	fakeBin(t,
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "0", "", ""},
		fakeRule{"@2:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
	)
	h := testHost(t)
	if err := h.Comment(context.Background(), "7", protocol.Comment{Role: "lead", RequestID: "req-1", Text: "回答一"}); err == nil {
		t.Fatal("Comment succeeded although the read back found nothing, want error")
	}
}

// TestCommentReadBackTimeoutReportsAndWritesOnce: the read back times out,
// so the comment write must report the failure with the read-back context
// and must not retry the POST.
func TestCommentReadBackTimeoutReportsAndWritesOnce(t *testing.T) {
	fakeBin(t,
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "0", "", ""},
		fakeRule{"@2:api --paginate repos/acme/demo/issues/7/comments*", "28", "", "gh: timeout\\n"},
	)
	h := testHost(t)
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

// Own comments carrying question options or a question ID decode their
// metadata from the extended hidden marker; a foreign comment copying the
// marker stays native, and an old-format marker decodes with no question
// metadata and the API's created_at time.
func TestCommentsDecodesQuestionMetadata(t *testing.T) {
	question := protocol.Comment{
		Role: "lead", RequestID: "req-q1", Text: "请选择图标颜色",
		Options: []string{"方案 A：保留现有接口", "方案 B：新增接口 --> 需评估"},
	}
	reply := protocol.Comment{
		Role: "user", RequestID: "req-a1", Text: "方案 A：保留现有接口", QuestionID: "req-q1",
	}
	const legacy = "**Lead**\n\n旧记录问题\n\n<!-- cv:req-old:1700000000000000000 -->"
	questionBody := comments.Encode(question)
	replyBody := comments.Encode(reply)
	fakeBin(t, fakeRule{
		"api --paginate repos/acme/demo/issues/7/comments*", "0",
		printfSafe("["+
			commentJSON(104, "octocat", questionBody, "2026-01-01T00:00:03Z")+","+
			commentJSON(103, "octocat", replyBody, "2026-01-01T00:00:02Z")+","+
			commentJSON(102, "alice", questionBody, "2026-01-01T00:00:01Z")+","+
			commentJSON(101, "octocat", legacy, "2026-01-01T00:00:00Z")+
			"]") + "\\n", "",
	})
	h := testHost(t)
	cs, err := h.Comments(context.Background(), "7")
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(cs) != 4 {
		t.Fatalf("Comments len = %d, want 4: %+v", len(cs), cs)
	}
	if cs[0].ID != "104" || cs[0].Role != "lead" || cs[0].Text != question.Text ||
		!slices.Equal(cs[0].Options, question.Options) || cs[0].QuestionID != "" {
		t.Fatalf("own question comment wrong: %+v", cs[0])
	}
	if cs[1].ID != "103" || cs[1].Role != "user" || cs[1].Text != reply.Text ||
		cs[1].QuestionID != reply.QuestionID || cs[1].Options != nil {
		t.Fatalf("own reply comment wrong: %+v", cs[1])
	}
	if cs[2].ID != "102" || cs[2].Role != "user" || cs[2].Author != "alice" ||
		cs[2].RequestID != "" || cs[2].Options != nil || cs[2].QuestionID != "" ||
		cs[2].Text != questionBody {
		t.Fatalf("foreign comment decoded machine metadata: %+v", cs[2])
	}
	if cs[3].ID != "101" || cs[3].Role != "lead" || cs[3].Text != "旧记录问题" ||
		cs[3].RequestID != "req-old" || cs[3].Options != nil || cs[3].QuestionID != "" {
		t.Fatalf("legacy marker comment wrong: %+v", cs[3])
	}
	wantAt, err := time.Parse(time.RFC3339, "2026-01-01T00:00:03Z")
	if err != nil {
		t.Fatal(err)
	}
	if !cs[0].At.Equal(wantAt) {
		t.Fatalf("question comment time = %v, want created_at %v", cs[0].At, wantAt)
	}
}

// postBodies extracts the body fields of gh calls logged by fakeBin. Test
// comment text and markers contain no tabs, so tab-separated argv recovers
// each body across its embedded newlines.
func postBodies(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("FAKE_LOG"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var bodies []string
	for _, field := range strings.Split(string(data), "\t") {
		field = strings.TrimPrefix(field, "\n")
		if strings.HasPrefix(field, "body=") {
			bodies = append(bodies, strings.TrimPrefix(field, "body="))
		}
	}
	return bodies
}

// The GitHub write path puts QuestionID and Options in the posted body,
// and the read back is compared on those fields: a differing read back is
// an error even when the POST reported success.
func TestCommentWritesQuestionMetadataAndVerifiesReadBack(t *testing.T) {
	c := protocol.Comment{
		Role: "lead", RequestID: "req-q1", Text: "请选择图标颜色",
		Options: []string{"方案 A：保留现有接口", "方案 B：新增接口 --> 需评估"},
	}
	fakeBin(t,
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "0", "", ""},
		fakeRule{"@2:api --paginate repos/acme/demo/issues/7/comments*", "0",
			printfSafe("["+commentJSON(101, "octocat", comments.Encode(c), "2026-01-01T00:00:00Z")+"]") + "\\n", ""},
	)
	h := testHost(t)
	if err := h.Comment(context.Background(), "7", c); err != nil {
		t.Fatalf("Comment: %v", err)
	}
	if posts := strings.Count(strings.Join(logLines(t), "\n"), "--method POST"); posts != 1 {
		t.Fatalf("POST attempts = %d, want 1", posts)
	}
	bodies := postBodies(t)
	if len(bodies) != 1 {
		t.Fatalf("captured bodies = %d, want 1", len(bodies))
	}
	posted := comments.Decode(protocol.Comment{Text: bodies[0]}, true)
	if posted.Role != c.Role || posted.RequestID != c.RequestID || posted.Text != c.Text ||
		!slices.Equal(posted.Options, c.Options) || posted.QuestionID != "" {
		t.Fatalf("posted body lost question metadata or text: %+v", posted)
	}

	// Read back reports the same request ID, role and text but different
	// Options: the outcome must be an explicit read-back conflict.
	changed := c
	changed.Options = []string{"方案 A：保留现有接口", "方案 C：第三种"}
	fakeBin(t,
		fakeRule{"@1:api --paginate repos/acme/demo/issues/7/comments*", "0", "[]\\n", ""},
		fakeRule{"api repos/acme/demo/issues/7/comments --method POST*", "0", "", ""},
		fakeRule{"@2:api --paginate repos/acme/demo/issues/7/comments*", "0",
			printfSafe("["+commentJSON(101, "octocat", comments.Encode(changed), "2026-01-01T00:00:00Z")+"]") + "\\n", ""},
	)
	h = testHost(t)
	err := h.Comment(context.Background(), "7", c)
	if err == nil || !strings.Contains(err.Error(), "read back with different content") {
		t.Fatalf("Comment err = %v, want read-back conflict", err)
	}
}

// Deduplication on GitHub reads the stored question metadata: identical
// content succeeds without another POST, while a changed option list or
// question ID is refused against the existing record.
func TestCommentQuestionMetadataDedup(t *testing.T) {
	existing := protocol.Comment{
		Role: "user", RequestID: "req-1", Text: "方案 A",
		Options: []string{"A", "B"}, QuestionID: "req-q1",
	}
	cases := []struct {
		name    string
		c       protocol.Comment
		wantErr string
	}{
		{
			name: "identical metadata",
			c:    existing,
		},
		{
			name:    "different options",
			c:       protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "C"}, QuestionID: "req-q1"},
			wantErr: "different content",
		},
		{
			name:    "different question",
			c:       protocol.Comment{Role: "user", RequestID: "req-1", Text: "方案 A", Options: []string{"A", "B"}, QuestionID: "req-q2"},
			wantErr: "different content",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeBin(t, fakeRule{
				"api --paginate repos/acme/demo/issues/7/comments*", "0",
				printfSafe("["+commentJSON(101, "octocat", comments.Encode(existing), "2026-01-01T00:00:00Z")+"]") + "\\n", "",
			})
			h := testHost(t)
			err := h.Comment(context.Background(), "7", tc.c)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Comment: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Comment err = %v, want %q", err, tc.wantErr)
			}
			for _, l := range logLines(t) {
				if strings.Contains(l, "--method POST") {
					t.Fatalf("dedup/conflict must not POST: %s", l)
				}
			}
		})
	}

	// A legacy stored record has no metadata: a plain retry is applied, a
	// retry adding options or a question ID conflicts.
	legacy := protocol.Comment{Role: "user", RequestID: "req-old", Text: "旧答复"}
	fakeBin(t, fakeRule{
		"api --paginate repos/acme/demo/issues/7/comments*", "0",
		printfSafe("["+commentJSON(101, "octocat", comments.Encode(legacy), "2026-01-01T00:00:00Z")+"]") + "\\n", "",
	})
	h := testHost(t)
	if err := h.Comment(context.Background(), "7", legacy); err != nil {
		t.Fatalf("legacy retry: %v", err)
	}
	withOptions := legacy
	withOptions.Options = []string{"A", "B"}
	if err := h.Comment(context.Background(), "7", withOptions); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("legacy record with options err = %v, want conflict", err)
	}
	withQuestion := legacy
	withQuestion.QuestionID = "req-q1"
	if err := h.Comment(context.Background(), "7", withQuestion); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("legacy record with question err = %v, want conflict", err)
	}
	if posts := strings.Count(strings.Join(logLines(t), "\n"), "--method POST"); posts != 0 {
		t.Fatalf("POST attempts = %d, want none", posts)
	}
}
