package intakeapi

// Issue #1194 mixed-version follow-up: the archive body bound is enforced
// at the caller, so the archive endpoint's uniform decode-failure 400 is
// reserved for the definitive old-peer strict-decode rejection of the
// selection field. A record that would draw that 400 for being oversized
// never leaves the caller, keeping the spooled evidence and the negotiated
// capability untouched.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func Test1194OversizeArchiveRecordFailsLocally(t *testing.T) {
	t.Parallel()
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	// One record just above the shared archive body bound: the endpoint
	// would answer it with the same uniform decode-failure 400 the old
	// peer answers a well-formed record carrying the selection — so the
	// caller must refuse it locally instead.
	big := strings.Repeat("x", ArchiveBodyLimit)
	rec := protocol.IntakeRecord{
		Scope: protocol.IntakeScope{Project: "p", Conversation: "c"},
		Key:   "call:big",
		Kind:  "call",
		Message: &protocol.IntakeMessage{
			Direction: "in",
			Text:      big,
		},
	}
	c := NewArchiveClient(srv.URL, "token", "archive-token")
	err := c.Archive(context.Background(), rec)
	if err == nil {
		t.Fatal("an oversized record must fail locally")
	}
	if !errors.Is(err, errFailed) {
		t.Fatalf("local failure = %v, want the fixed request failure", err)
	}
	if hit {
		t.Fatal("the oversized record reached the archive endpoint")
	}
	// Just below the bound still travels: the guard is the bound, not a
	// blanket refusal.
	rec.Key = "call:ok"
	rec.Message = &protocol.IntakeMessage{Direction: "in", Text: strings.Repeat("x", ArchiveBodyLimit/2)}
	if err := c.Archive(context.Background(), rec); err != nil {
		t.Fatalf("an in-bound record must still archive: %v", err)
	}
	if !hit {
		t.Fatal("the in-bound record never reached the endpoint")
	}
}
