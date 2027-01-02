package intakeapi

// Issue #1194 bounded compatibility follow-up: the intake archive POST is
// strict-decoded — this decode path is unchanged pre-#1194 code (the same
// decodeStrict call the fa193342 Server's serveArchive archive branch ran) —
// so an IntakeCall carrying the additive credential_selection field makes an
// old Server reject the WHOLE call record with 400 before it is stored. The
// real HTTP round trip below proves that incompatibility affects the normal
// call archive, not only the selection itself.

import (
	"errors"
	"net/http"
	"net/http/httptest"

	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// oldArchiveDecodeHandler reproduces the pre-#1194 serveArchive "archive"
// branch's decoding and acceptance, with the store stubbed to accept. The
// decode target is the pre-#1194 record shape — IntakeRecord/IntakeCall
// exactly as the fa193342 Server defined them, with no credential_selection
// anywhere — because an old Server's strict decoder knows no such field.
type oldIntakeCall struct {
	Kind          string             `json:"kind"`
	Session       string             `json:"session,omitempty"`
	Launch        int                `json:"launch,omitempty"`
	Attempt       int                `json:"attempt,omitempty"`
	CLI           string             `json:"cli,omitempty"`
	Model         string             `json:"model,omitempty"`
	NativeSession string             `json:"native_session,omitempty"`
	Native        []p.JournalEntry   `json:"native,omitempty"`
	Input         string             `json:"input"`
	Output        string             `json:"output,omitempty"`
	Tools         []p.IntakeToolCall `json:"tools,omitempty"`
	Material      []p.IntakeMaterial `json:"material,omitempty"`
	Decision      string             `json:"decision,omitempty"`
	Outcome       string             `json:"outcome,omitempty"`
	Cause         string             `json:"cause,omitempty"`
	Usage         p.IntakeUsage      `json:"usage"`
	Facts         []usage.Fact       `json:"facts,omitempty"`
	DraftVersion  int                `json:"draft_version,omitempty"`
	Issue         string             `json:"issue,omitempty"`
}

type oldIntakeRecord struct {
	Scope      p.IntakeScope       `json:"scope"`
	Key        string              `json:"key"`
	Kind       string              `json:"kind"`
	Time       string              `json:"time,omitempty"`
	Seq        int64               `json:"seq"`
	Missing    string              `json:"missing,omitempty"`
	Message    *p.IntakeMessage    `json:"message,omitempty"`
	Draft      *p.IntakeDraft      `json:"draft,omitempty"`
	Call       *oldIntakeCall      `json:"call,omitempty"`
	Decision   *p.IntakeDecision   `json:"decision,omitempty"`
	Attachment *p.IntakeAttachment `json:"attachment,omitempty"`
}

func oldArchiveDecodeHandler(w http.ResponseWriter, req *http.Request) {
	var rec oldIntakeRecord
	if err := decodeStrict(w, req, 128<<20, &rec); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// An old Server with the record accepted stores it: the normal call
	// archive publishes.
	w.WriteHeader(http.StatusOK)
}

func Test1194OldServerRejectsWholeCallArchiveWithSelection(t *testing.T) {
	t.Parallel()
	scope := p.IntakeScope{Channel: p.IntakeChannelWeb, Conversation: "conv-old", User: "u", Project: "demo"}
	base := p.IntakeRecord{
		Scope: scope, Key: "msg-old:call:01:discussion", Kind: p.IntakeKindCall, Seq: 1,
		Call: &p.IntakeCall{Kind: "discussion", CLI: "pi", Input: "普通调用输入", Outcome: "ok"},
	}
	withSel := base
	call := *base.Call
	call.CredentialSelection = &p.CredentialSelection{ID: base.Key, Source: p.CredentialSourceIntake}
	withSel.Call = &call

	srv := httptest.NewServer(http.HandlerFunc(oldArchiveDecodeHandler))
	defer srv.Close()
	cli := NewArchiveClient(srv.URL, "intake-token", "archive-token-1")

	if err := cli.Archive(t.Context(), base); err != nil {
		t.Fatalf("the ordinary call archive must publish unchanged: %v", err)
	}
	err := cli.Archive(t.Context(), withSel)
	var f *Failure
	if !errors.As(err, &f) || f.Reason != "upstream HTTP 400" {
		t.Fatalf("expected the old Server's strict-decode 400, got %v", err)
	}
}
