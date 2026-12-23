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

// TestIntakeArchiveKeyFilterOwnerOnly646: the owner-authorized archive
// endpoint supports exact record-key narrowing inside the same verified
// conversation scope; an unknown key is an empty list, kind intersects,
// and every non-owner still receives 403 without learning whether a key
// exists.
func TestIntakeArchiveKeyFilterOwnerOnly646(t *testing.T) {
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
	for _, rec := range []protocol.IntakeRecord{
		{Scope: scope, Key: "msg-1", Kind: protocol.IntakeKindMessage, Time: "2026-06-01T00:00:00Z", Seq: 1,
			Message: &protocol.IntakeMessage{Direction: "in", Sender: "u1", Text: "hello"}},
		{Scope: scope, Key: "decision-1", Kind: protocol.IntakeKindDecision, Time: "2026-06-01T00:00:01Z", Seq: 2,
			Decision: &protocol.IntakeDecision{Action: "confirm", Issue: "issue-1", Outcome: "created"}},
	} {
		if err := desk.ArchiveIntake(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	h := newArchiveHandler(t, desk, cfg)

	rec := httpGetArchive(t, h, "alice", "/api/conversations/kc1/archive?key=decision-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner key lookup: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Records []protocol.IntakeRecord `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Records) != 1 || body.Records[0].Key != "decision-1" {
		t.Fatalf("key lookup shape/content wrong: %+v", body.Records)
	}
	// Unknown key and kind mismatch are empty 200 lists, never 404/403.
	for _, target := range []string{
		"/api/conversations/kc1/archive?key=missing",
		"/api/conversations/kc1/archive?key=decision-1&kind=message",
	} {
		rec := httpGetArchive(t, h, "alice", target)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"records":[]`) {
			t.Fatalf("%s: %d %s", target, rec.Code, rec.Body.String())
		}
	}
	// Non-owner and foreign conversation stay 403 for the same key.
	for _, target := range []string{
		"/api/conversations/kc1/archive?key=decision-1",
		"/api/conversations/other/archive?key=decision-1",
	} {
		rec := httpGetArchive(t, h, "bob", target)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("non-owner %s: %d %s", target, rec.Code, rec.Body.String())
		}
	}
}
