package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestIntakeArchiveOwnerProjectionHidesCredentialSelection1194: the
// owner-facing archive read (Web read-back) never widens visibility — the
// conversation owner is not necessarily an admin, so the admin-only
// credential-selection record (#1194) is stripped at the connector's single
// presentation boundary, while the stored record keeps it for the Server's
// internal admin /api/usage access. Ordinary call metadata and pagination
// stay intact.
func TestIntakeArchiveOwnerProjectionHidesCredentialSelection1194(t *testing.T) {
	dir := t.TempDir()
	desk := newArchiveMockDesk()
	cfg := archiveTestConfig(t, dir, nil)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	st := state{
		Convs: map[string]*conversation{
			"kc1": {
				ID: "kc1", Kind: "web", User: "web:basic:alice", Project: "demo",
				Confirms: map[int]confirmRecord{}, UpdatedAt: now, ArchiveReconciled: true,
			},
		},
		Feishu:   map[string]string{},
		Creates:  map[string]createRecord{},
		Events:   map[string]eventRecord{},
		NextConv: 2,
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "kc1", User: "web:basic:alice", Project: "demo"}
	sel := protocol.CredentialSelection{
		Source:            protocol.CredentialSourceIntake,
		ID:                "call-1",
		Launch:            protocol.CredentialLaunch{Session: "sess-1", Launch: 1, Attempt: 1},
		Kind:              protocol.CredentialSelectionInitial,
		CandidatePosition: 0,
		Credential:        protocol.CredentialRef{State: protocol.CredentialStateIdentified, Subject: protocol.CredentialSubjectAPIKey, ID: "cred-1"},
		CLI:               "pi",
		Provider:          "prov-a",
		Model:             "model-a",
		Outcome:           protocol.CredentialOutcomeConfirmed,
		Project:           "demo",
		RecordChannel:     protocol.IntakeChannelWeb,
		RecordConversation: "kc1",
		RecordKey:         "call-1",
	}
	if err := sel.Validate(); err != nil {
		t.Fatalf("fixture selection invalid: %v", err)
	}
	rec := protocol.IntakeRecord{
		Scope: scope, Key: "call-1", Kind: protocol.IntakeKindCall, Time: "2026-06-01T00:00:00Z", Seq: 1,
		Call: &protocol.IntakeCall{
			Kind: "discussion", Session: "sess-1", Launch: 1, Attempt: 1,
			CLI: "pi", Model: "model-a", Input: "hello", Outcome: "ok",
			Usage:               protocol.IntakeUsage{Requests: 1, InputTokens: 10, OutputTokens: 5},
			CredentialSelection: &sel,
		},
	}
	if err := rec.Validate(); err != nil {
		t.Fatalf("fixture record invalid: %v", err)
	}
	if err := desk.ArchiveIntake(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	h := newArchiveHandler(t, desk, cfg)

	// Owner read over the real HTTP endpoint: 200, ordinary call metadata
	// present, credential_selection absent from the serialized JSON.
	resp := httpGetArchive(t, h, "alice", "/api/conversations/kc1/archive?kind=call")
	if resp.Code != http.StatusOK {
		t.Fatalf("owner archive read: %d %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "credential_selection") {
		t.Fatalf("owner read leaks credential_selection: %s", resp.Body.String())
	}
	var body struct {
		Records []protocol.IntakeRecord `json:"records"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Records) != 1 {
		t.Fatalf("expected the call record, got %d", len(body.Records))
	}
	call := body.Records[0].Call
	if call == nil {
		t.Fatal("call record lost")
	}
	if call.CredentialSelection != nil {
		t.Fatalf("owner read returns CredentialSelection: %+v", call.CredentialSelection)
	}
	if call.CLI != "pi" || call.Model != "model-a" || call.Outcome != "ok" ||
		call.Usage.Requests != 1 || call.Session != "sess-1" || call.Launch != 1 || call.Attempt != 1 {
		t.Fatalf("ordinary call metadata damaged: %+v", call)
	}
	if body.Records[0].Key != "call-1" {
		t.Fatalf("pagination key damaged: %q", body.Records[0].Key)
	}

	// Internal stored selection stays available for the Server's internal
	// admin access (the connector projection never rewrites the archive).
	stored, err := desk.IntakeRecords(context.Background(), protocol.IntakeArchiveFilter{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Call == nil || stored[0].Call.CredentialSelection == nil {
		t.Fatalf("stored selection lost: %+v", stored)
	}
	if stored[0].Call.CredentialSelection.ID != "call-1" ||
		stored[0].Call.CredentialSelection.Kind != protocol.CredentialSelectionInitial ||
		stored[0].Call.CredentialSelection.Outcome != protocol.CredentialOutcomeConfirmed {
		t.Fatalf("stored selection damaged: %+v", stored[0].Call.CredentialSelection)
	}

	// Non-owner still gets 403 on the same endpoint.
	if resp := httpGetArchive(t, h, "bob", "/api/conversations/kc1/archive"); resp.Code != http.StatusForbidden {
		t.Fatalf("non-owner read: %d", resp.Code)
	}
}

// TestIntakeArchiveOwnerProjectionKeepsStoreSlice1194: the projection must
// not replace any slot in a store-owned result slice. Stores may return a
// slice aliasing their internal state, so mutating records[i].Call in place
// would rewrite the store; the projection copies the slice once instead.
func TestIntakeArchiveOwnerProjectionKeepsStoreSlice1194(t *testing.T) {
	sel := &protocol.CredentialSelection{ID: "call-1", Kind: protocol.CredentialSelectionInitial}
	owned := []protocol.IntakeRecord{
		{Key: "call-1", Kind: protocol.IntakeKindCall, Call: &protocol.IntakeCall{Kind: "discussion", CLI: "pi", CredentialSelection: sel}},
		{Key: "call-2", Kind: protocol.IntakeKindCall, Call: &protocol.IntakeCall{Kind: "discussion", CLI: "pi"}},
	}
	store := []protocol.IntakeRecord{
		{Key: "call-1", Kind: protocol.IntakeKindCall, Call: owned[0].Call},
		{Key: "call-2", Kind: protocol.IntakeKindCall, Call: owned[1].Call},
	}
	got := projectOwnerIntakeRecords(store)
	if len(got) != len(store) {
		t.Fatalf("projection changed record count: %d", len(got))
	}
	if got[0].Call == nil || got[0].Call.CredentialSelection != nil {
		t.Fatalf("projected record keeps credential selection: %+v", got[0].Call)
	}
	if got[1].Call != store[1].Call {
		t.Fatal("clean record's Call pointer was replaced")
	}
	if store[0].Call.CredentialSelection == nil {
		t.Fatal("store-owned slice slot was replaced: stored selection lost")
	}
	if owned[0].Call.CredentialSelection == nil {
		t.Fatal("shared *IntakeCall value was mutated")
	}
	if got[0].Call == store[0].Call {
		t.Fatal("projected record aliases the stored *IntakeCall")
	}
	// All-clean input must be returned without any copy or replacement.
	clean := []protocol.IntakeRecord{{Key: "call-2", Call: owned[1].Call}}
	if out := projectOwnerIntakeRecords(clean); &out[0] != &clean[0] {
		t.Fatal("clean input was copied or its slots replaced")
	}
}
