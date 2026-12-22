package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func intakeEnvFor(t *testing.T) *Server {
	t.Helper()
	repo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	root := t.TempDir()
	s, err := New(root, []p.Project{repo}, map[string]p.Host{"demo": fd}, false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func intakeScope(conv string) p.IntakeScope {
	return p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: conv, User: "u1", Project: "demo"}
}

func intakeAttachmentFiles(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(intakeAttachmentsDir(root))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		names = append(names, e.Name())
	}
	return names
}

type failingIntakeReader struct{ done bool }

func (r *failingIntakeReader) Read(b []byte) (int, error) {
	if r.done {
		return 0, errors.New("read interrupted")
	}
	r.done = true
	return copy(b, "partial"), nil
}

func TestIntakeArchiveRoundTrip(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")

	records := []p.IntakeRecord{
		{Scope: scope, Key: "m0", Kind: p.IntakeKindMessage, Time: "2026-01-01T00:00:00Z", Seq: 0,
			Missing: "native session evicted before capture"},
		{Scope: scope, Key: "m1", Kind: p.IntakeKindMessage, Time: "2026-01-01T00:00:01Z", Seq: 1,
			Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "帮我做一个归档功能",
				Attachments: []string{"att1"}, Raw: "session-7"}},
		{Scope: scope, Key: "d1", Kind: p.IntakeKindDraft, Time: "2026-01-01T00:00:02Z", Seq: 2,
			Draft: &p.IntakeDraft{Version: 1, RequestID: "req-1", Title: "归档", Body: "完整正文",
				Duplicates: []p.IntakeDuplicate{{ID: "637", Title: "原生会话"}}}},
		{Scope: scope, Key: "call1", Kind: p.IntakeKindCall, Time: "2026-01-01T00:01:00Z", Seq: 3,
			Call: &p.IntakeCall{Kind: "discussion", Session: "sess-1", Launch: 2, Attempt: 1, CLI: "codex", Model: "m",
				NativeSession: "native-uuid", Native: []p.JournalEntry{{Rel: "native/session.jsonl", Digest: strings.Repeat("a", 64), Size: 12}},
				Input: "原始提示", Output: "原始输出", Decision: "proceed", Outcome: "ok",
				Tools:    []p.IntakeToolCall{{Name: "cv_read", Input: "README.md", Output: "text"}},
				Material: []p.IntakeMaterial{{Ref: "spec.md", Version: 2, Digest: "abc"}},
				Usage:    p.IntakeUsage{Requests: 1, InputTokens: 10, OutputTokens: 5}, DraftVersion: 1, Issue: "641"}},
		{Scope: scope, Key: "dec1", Kind: p.IntakeKindDecision, Time: "2026-01-01T00:02:00Z", Seq: 4,
			Decision: &p.IntakeDecision{Action: "confirm", Actor: "u1", DraftVersion: 1, Issue: "641", RequestID: "req-1", Outcome: "created"}},
	}
	for _, rec := range records {
		if err := s.ArchiveIntake(ctx, rec); err != nil {
			t.Fatalf("archive %s: %v", rec.Key, err)
		}
	}
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(records) {
		t.Fatalf("got %d records, want %d", len(rows), len(records))
	}
	for i, want := range records {
		if !rows[i].SameContent(want) {
			t.Fatalf("row %d did not survive the round trip:\n got %+v\nwant %+v", i, rows[i], want)
		}
	}
	if rows[0].Missing == "" || rows[3].Call.Native[0].Digest != strings.Repeat("a", 64) ||
		rows[3].Call.Usage.OutputTokens != 5 || rows[4].Decision.Issue != "641" {
		t.Fatal("record bodies did not survive the round trip")
	}
	// Kind narrowing keeps the four concepts separate.
	calls, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindCall})
	if err != nil || len(calls) != 1 || calls[0].Key != "call1" {
		t.Fatalf("kind filter: %v %v", calls, err)
	}
	decisions, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindDecision})
	if err != nil || len(decisions) != 1 || decisions[0].Decision.Issue != "641" {
		t.Fatalf("decision filter: %v %v", decisions, err)
	}
}

func TestIntakeArchiveIdempotentRetries(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")

	msg := p.IntakeRecord{Scope: scope, Key: "m1", Kind: p.IntakeKindMessage, Time: "t", Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "原文", Attachments: []string{}}}
	if err := s.ArchiveIntake(ctx, msg); err != nil {
		t.Fatal(err)
	}
	// Same key, same fact: a no-op, never a duplicate. The empty slice is
	// omitted on disk and still compares equal after a retry.
	if err := s.ArchiveIntake(ctx, msg); err != nil {
		t.Fatalf("identical retry rejected: %v", err)
	}
	// Same key, different fact: conflict, original stays authoritative.
	changed := msg
	changed.Message = &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "改口"}
	err := s.ArchiveIntake(ctx, changed)
	if !errors.Is(err, p.ErrIntakeKeyConflict) {
		t.Fatalf("got %v, want ErrIntakeKeyConflict", err)
	}
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope})
	if err != nil || len(rows) != 1 || rows[0].Message.Text != "原文" {
		t.Fatalf("after conflict: %v %v", rows, err)
	}
	// Retries and idempotency survive a Server restart.
	repo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	s2, err := New(s.root, []p.Project{repo}, map[string]p.Host{"demo": fd}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.ArchiveIntake(ctx, msg); err != nil {
		t.Fatalf("retry after restart rejected: %v", err)
	}
	rows, err = s2.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope})
	if err != nil || len(rows) != 1 {
		t.Fatalf("restart records: %v %v", rows, err)
	}
	// The same key in another conversation is a separate fact.
	scope2 := intakeScope("conv2")
	other := msg
	other.Scope = scope2
	other.Message = &p.IntakeMessage{Direction: "out", Sender: "bot", Text: "别的会话"}
	if err := s.ArchiveIntake(ctx, other); err != nil {
		t.Fatal(err)
	}
	rows, err = s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope2})
	if err != nil || len(rows) != 1 || rows[0].Message.Text != "别的会话" {
		t.Fatalf("second conversation: %v %v", rows, err)
	}
}

func TestIntakeAttachmentBytesAndIdempotency(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")
	payload := []byte("PNG 原件字节")

	att, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "shot.png", ContentType: "image/png"}, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	wantDigest := hex.EncodeToString(sum[:])
	if att.Digest != wantDigest || att.Size != int64(len(payload)) || att.Name != "shot.png" || att.ContentType != "image/png" {
		t.Fatalf("attachment receipt: %+v", att)
	}
	// Same key, bytes and metadata: idempotent no-op, one record and one
	// stored byte object.
	again, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "shot.png", ContentType: "image/png"}, bytes.NewReader(payload))
	if err != nil || again != att {
		t.Fatalf("idempotent re-upload: %+v %v", again, err)
	}
	// Different bytes under the same key conflict and leave no orphan
	// bytes behind.
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "shot.png", ContentType: "image/png"}, strings.NewReader("different")); !errors.Is(err, p.ErrIntakeKeyConflict) {
		t.Fatalf("same key different bytes: %v", err)
	}
	// Different metadata under the same key also conflicts.
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "other.png"}, bytes.NewReader(payload)); !errors.Is(err, p.ErrIntakeKeyConflict) {
		t.Fatalf("same key different metadata: %v", err)
	}
	// Same bytes under another key share the stored bytes but remain a
	// separate fact.
	other, err := s.ArchiveIntakeAttachment(ctx, scope, "att1-copy", p.IntakeAttachmentMeta{Name: "copy.png"}, bytes.NewReader(payload))
	if err != nil || other.Digest != wantDigest {
		t.Fatalf("same bytes another key: %+v %v", other, err)
	}
	attachments, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindAttachment})
	if err != nil || len(attachments) != 2 {
		t.Fatalf("attachment records: %v %v", attachments, err)
	}
	if files := intakeAttachmentFiles(t, s.root); len(files) != 1 || files[0] != wantDigest {
		t.Fatalf("stored byte objects: %v", files)
	}
	b, err := s.IntakeAttachment(ctx, scope, wantDigest)
	if err != nil || string(b) != string(payload) {
		t.Fatalf("read back: %q %v", b, err)
	}
	// Persisted records and bytes survive a Server restart, and the
	// idempotent retry still lands on the same record.
	repo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	s2, err := New(s.root, []p.Project{repo}, map[string]p.Host{"demo": fd}, false)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s2.IntakeAttachment(ctx, scope, wantDigest); err != nil || string(b) != string(payload) {
		t.Fatalf("read back after restart: %q %v", b, err)
	}
	if again, err := s2.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "shot.png", ContentType: "image/png"}, bytes.NewReader(payload)); err != nil || again != att {
		t.Fatalf("retry after restart: %+v %v", again, err)
	}
	// A message references the attachment record key of this conversation.
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{Scope: scope, Key: "m1", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "看图", Attachments: []string{"att1"}}}); err != nil {
		t.Fatal(err)
	}
	// Unknown digest and malformed digest are distinguishable.
	if _, err := s.IntakeAttachment(ctx, scope, strings.Repeat("f", 64)); !errors.Is(err, p.ErrIntakeForbidden) {
		t.Fatalf("unknown digest: %v", err)
	}
	if _, err := s.IntakeAttachment(ctx, scope, "not-a-digest"); !errors.Is(err, p.ErrIntakeScope) {
		t.Fatalf("bad digest: %v", err)
	}
	// Missing bytes are reported as missing, and an idempotent resend of
	// the original restores them.
	stored := filepath.Join(intakeAttachmentsDir(s.root), wantDigest)
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IntakeAttachment(ctx, scope, wantDigest); !errors.Is(err, p.ErrIntakeAttachmentMissing) {
		t.Fatalf("missing bytes: %v", err)
	}
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "shot.png", ContentType: "image/png"}, bytes.NewReader(payload)); err != nil {
		t.Fatalf("restore missing bytes on retry: %v", err)
	}
	if b, err := s.IntakeAttachment(ctx, scope, wantDigest); err != nil || string(b) != string(payload) {
		t.Fatalf("read back restored: %q %v", b, err)
	}
	// Corrupted bytes fail closed instead of being served silently.
	if err := os.WriteFile(stored, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IntakeAttachment(ctx, scope, wantDigest); err == nil {
		t.Fatal("corrupted attachment was served")
	}
	if err := os.Remove(stored); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "shot.png", ContentType: "image/png"}, bytes.NewReader(payload)); err != nil {
		t.Fatalf("restore after removing corrupted bytes: %v", err)
	}
	// A failing read leaves neither bytes nor a record.
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "att-fail", p.IntakeAttachmentMeta{}, &failingIntakeReader{}); err == nil {
		t.Fatal("failing reader accepted")
	}
	attachments, err = s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindAttachment})
	if err != nil || len(attachments) != 2 {
		t.Fatalf("failed archive left a record: %v %v", attachments, err)
	}
	if files := intakeAttachmentFiles(t, s.root); len(files) != 1 {
		t.Fatalf("failed archive left bytes: %v", files)
	}
}

func TestIntakeVisibilityFollowsConversation(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: "conv1", User: "u1", Project: "demo"}

	payload := []byte("私密正文")
	att, err := s.ArchiveIntakeAttachment(ctx, scope, "att1", p.IntakeAttachmentMeta{Name: "private.txt"}, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{Scope: scope, Key: "m1", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "私密原文", Attachments: []string{"att1"}}}); err != nil {
		t.Fatal(err)
	}
	// Binding the history to an Issue is provenance only; the read API
	// stays scope-only and has no Issue filter.
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{Scope: scope, Key: "call1", Kind: p.IntakeKindCall, Seq: 2,
		Call: &p.IntakeCall{Kind: "duplicates", Input: "i", Output: "o", Usage: p.IntakeUsage{Requests: 1}, Issue: "641"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope})
	if err != nil || len(rows) != 3 || rows[2].Key != "call1" || rows[2].Call.Issue != "641" {
		t.Fatalf("own records: %v %v", rows, err)
	}
	if b, err := s.IntakeAttachment(ctx, scope, att.Digest); err != nil || string(b) != string(payload) {
		t.Fatalf("own attachment: %q %v", b, err)
	}

	// Every differing identity component is a different conversation:
	// another conversation, user, project or channel can read neither the
	// records nor the bytes.
	for name, foreign := range map[string]p.IntakeScope{
		"other conversation": {Channel: p.IntakeChannelWeb, Conversation: "conv2", User: "u1", Project: "demo"},
		"other user":         {Channel: p.IntakeChannelWeb, Conversation: "conv1", User: "u2", Project: "demo"},
		"other project":      {Channel: p.IntakeChannelWeb, Conversation: "conv1", User: "u1", Project: "other"},
		"other channel":      {Channel: p.IntakeChannelFeishu, Conversation: "conv1", User: "u1", Project: "demo"},
	} {
		if rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: foreign}); err != nil || len(rows) != 0 {
			t.Fatalf("%s saw records: %v %v", name, rows, err)
		}
		if _, err := s.IntakeAttachment(ctx, foreign, att.Digest); !errors.Is(err, p.ErrIntakeForbidden) {
			t.Fatalf("%s read attachment: %v", name, err)
		}
		// A foreign scope cannot mint its own attachment reference to the
		// digested bytes and thereby widen access.
		err := s.ArchiveIntake(ctx, p.IntakeRecord{Scope: foreign, Key: "grant", Kind: p.IntakeKindAttachment,
			Attachment: &p.IntakeAttachment{Digest: att.Digest, Size: int64(len(payload))}})
		if !errors.Is(err, p.ErrIntakeRecord) {
			t.Fatalf("%s direct attachment record: %v", name, err)
		}
		if _, err := s.IntakeAttachment(ctx, foreign, att.Digest); !errors.Is(err, p.ErrIntakeForbidden) {
			t.Fatalf("%s read attachment after rejected grant: %v", name, err)
		}
	}
	// Feishu topic identity adds chat, bot and root to the same rule.
	fs := p.IntakeScope{Channel: p.IntakeChannelFeishu, Conversation: "conv-fs", User: "ou_1", Project: "demo",
		Chat: "oc_1", Bot: "cli_1", Root: "om_root"}
	fsAtt, err := s.ArchiveIntakeAttachment(ctx, fs, "a1", p.IntakeAttachmentMeta{}, strings.NewReader("飞书私密"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{Scope: fs, Key: "m1", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "ou_1", Text: "飞书原文"}}); err != nil {
		t.Fatal(err)
	}
	for name, foreign := range map[string]p.IntakeScope{
		"other chat": {Channel: fs.Channel, Conversation: fs.Conversation, User: fs.User, Project: fs.Project, Chat: "oc_2", Bot: fs.Bot, Root: fs.Root},
		"other bot":  {Channel: fs.Channel, Conversation: fs.Conversation, User: fs.User, Project: fs.Project, Chat: fs.Chat, Bot: "cli_2", Root: fs.Root},
		"other root": {Channel: fs.Channel, Conversation: fs.Conversation, User: fs.User, Project: fs.Project, Chat: fs.Chat, Bot: fs.Bot, Root: "om_other"},
	} {
		if rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: foreign}); err != nil || len(rows) != 0 {
			t.Fatalf("%s saw records: %v %v", name, rows, err)
		}
		if _, err := s.IntakeAttachment(ctx, foreign, fsAtt.Digest); !errors.Is(err, p.ErrIntakeForbidden) {
			t.Fatalf("%s read attachment: %v", name, err)
		}
	}
	// Unknown scope values are rejected everywhere.
	if _, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: p.IntakeScope{Conversation: "x"}}); !errors.Is(err, p.ErrIntakeScope) {
		t.Fatalf("invalid scope filter: %v", err)
	}
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{Scope: scope, Key: "x", Kind: "unknown"}); !errors.Is(err, p.ErrIntakeRecord) {
		t.Fatalf("invalid kind: %v", err)
	}
}

func TestIntakeArchivePagination(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")
	for i := 0; i < 5; i++ {
		rec := p.IntakeRecord{Scope: scope, Key: string(rune('a' + i)), Kind: p.IntakeKindMessage, Time: "t", Seq: int64(i),
			Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: strings.Repeat("x", i+1)}}
		if err := s.ArchiveIntake(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Limit: 2})
	if err != nil || len(page) != 2 || page[0].Key != "a" || page[1].Key != "b" {
		t.Fatalf("page 1: %v %v", page, err)
	}
	rest, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Limit: 99, After: page[len(page)-1].Key})
	if err != nil || len(rest) != 3 || rest[0].Key != "c" {
		t.Fatalf("page 2: %v %v", rest, err)
	}
	// Equal Seq orders deterministically by key.
	tie := p.IntakeRecord{Scope: scope, Key: "aa", Kind: p.IntakeKindMessage, Time: "t", Seq: 0,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "tie"}}
	if err := s.ArchiveIntake(ctx, tie); err != nil {
		t.Fatal(err)
	}
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Limit: 2})
	if err != nil || len(rows) != 2 || rows[0].Key != "a" || rows[1].Key != "aa" {
		t.Fatalf("tie order: %v %v", rows, err)
	}
	// Unknown cursors, unknown kinds and negative limits are rejected.
	for name, f := range map[string]p.IntakeArchiveFilter{
		"unknown cursor": {Scope: scope, After: "zzz"},
		"unknown kind":   {Scope: scope, Kind: "unknown"},
		"negative limit": {Scope: scope, Limit: -1},
		"kind mismatch":  {Scope: scope, Kind: p.IntakeKindDraft, After: "a"},
	} {
		if _, err := s.IntakeRecords(ctx, f); !errors.Is(err, p.ErrIntakeScope) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Limit is clamped to the maximum page size rather than failing.
	if _, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Limit: intakeArchiveMaxLimit + 100}); err != nil {
		t.Fatalf("large limit: %v", err)
	}
}

func TestIntakeArchiveRejectsMalformedArchive(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")
	dir := s.intakeArchiveDir(scope)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A valid record misfiled into another conversation's directory is
	// refused, never served under the wrong scope.
	misfiled := p.IntakeRecord{Scope: intakeScope("conv2"), Key: "m1", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u", Text: "other conversation"}}
	b, err := json.Marshal(misfiled)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hash("m1")+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope}); err == nil {
		t.Fatal("misfiled record served under wrong scope")
	}
	if err := os.Remove(filepath.Join(dir, hash("m1")+".json")); err != nil {
		t.Fatal(err)
	}
	// Corrupt JSON fails the whole read, never a partial result.
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope}); err == nil {
		t.Fatal("corrupt archive served")
	}
	// A corrupt existing record is never overwritten by a retry.
	if err := os.WriteFile(filepath.Join(dir, hash("m2")+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = s.ArchiveIntake(ctx, p.IntakeRecord{Scope: scope, Key: "m2", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u", Text: "new"}})
	if err == nil {
		t.Fatal("retry overwrote corrupt record")
	}
}

func TestIntakeArchiveConcurrentIdempotency(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")
	rec := p.IntakeRecord{Scope: scope, Key: "m1", Kind: p.IntakeKindMessage, Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "same"}}
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.ArchiveIntake(ctx, rec)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent identical archive: %v", err)
		}
	}
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope})
	if err != nil || len(rows) != 1 {
		t.Fatalf("after concurrent identical archive: %v %v", rows, err)
	}
	// Concurrent conflicting writes for one key leave exactly one winner
	// and report the rest as conflicts.
	start := make(chan struct{})
	errs = make(chan error, n)
	for i := 0; i < n; i++ {
		cand := rec
		cand.Key = "m2"
		cand.Message = &p.IntakeMessage{Direction: "in", Sender: "u1", Text: strings.Repeat("x", i+1)}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- s.ArchiveIntake(ctx, cand)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	ok, conflicts := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, p.ErrIntakeKeyConflict):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if ok != 1 || conflicts != n-1 {
		t.Fatalf("concurrent conflicts: ok=%d conflicts=%d", ok, conflicts)
	}
	rows, err = s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindMessage})
	if err != nil || len(rows) != 2 {
		t.Fatalf("after conflicting archive: %v %v", rows, err)
	}
}

func TestIntakeAttachmentRejectsBadInputAndLeavesNoResidue(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")
	if _, err := s.ArchiveIntakeAttachment(ctx, p.IntakeScope{Channel: "sms", Conversation: "c"}, "k", p.IntakeAttachmentMeta{}, strings.NewReader("x")); !errors.Is(err, p.ErrIntakeScope) {
		t.Fatalf("invalid scope: %v", err)
	}
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "", p.IntakeAttachmentMeta{}, strings.NewReader("x")); !errors.Is(err, p.ErrIntakeRecord) {
		t.Fatalf("empty key: %v", err)
	}
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "k", p.IntakeAttachmentMeta{}, nil); !errors.Is(err, p.ErrIntakeRecord) {
		t.Fatalf("nil reader: %v", err)
	}
	if _, err := s.ArchiveIntakeAttachment(ctx, scope, "k", p.IntakeAttachmentMeta{}, io.LimitReader(strings.NewReader("ok"), 0)); err != nil {
		// An empty stream is still a valid byte sequence with a real digest.
		t.Fatalf("empty attachment: %v", err)
	}
	// No temporary residue is left in the Server temp area after either
	// success or failure.
	if ents, err := os.ReadDir(filepath.Join(s.root, "tmp")); err != nil || len(ents) != 0 {
		t.Fatalf("temp residue: %v %v", ents, err)
	}
}
