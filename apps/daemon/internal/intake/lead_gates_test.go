package intake

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func hasAction(actions []string, want string) bool {
	for _, a := range actions {
		if a == want {
			return true
		}
	}
	return false
}

func TestLeadGatesMentionsOthersBlocksDiscussionActions(t *testing.T) {
	base := func(mentions bool) record {
		return record{
			Session: Session{
				Origin: &Origin{Requester: "ou_user"},
				Messages: []Message{{
					ID:             "m1",
					Role:           intakeagent.RoleUser,
					Actor:          "ou_user",
					Text:           "please fix this",
					MentionsOthers: mentions,
				}},
				UnanalyzedInputs: 1,
			},
		}
	}

	actions, _ := discussionActions(base(false), false)
	if !hasAction(actions, "direct") || !hasAction(actions, "cancel") {
		t.Fatalf("ordinary discussion should allow direct and cancel, got %v", actions)
	}

	actions, allow := discussionActions(base(true), false)
	if len(actions) != 0 || allow {
		t.Fatalf("mentions_others message must not authorize any action, got actions=%v allowCreateOnly=%v", actions, allow)
	}

	// A later control turn must not escape the mentions_others gate either.
	r := base(true)
	r.DiscussionControlStatus = statusPaused
	r.Messages = append(r.Messages, Message{
		ID:             "m2",
		Role:           intakeagent.RoleUser,
		Actor:          "ou_user",
		Text:           "resume",
		MentionsOthers: true,
	})
	actions, allow = discussionActions(r, false)
	if len(actions) != 0 || allow {
		t.Fatalf("mentions_others control message must not authorize actions, got actions=%v allowCreateOnly=%v", actions, allow)
	}
}

func TestLeadGatesCreateOnlyIndependentOfSpecEnabled(t *testing.T) {
	r := record{
		Session: Session{
			Origin:      &Origin{Requester: "ou_user"},
			SpecEnabled: false,
			Messages: []Message{{
				ID:    "m1",
				Role:  intakeagent.RoleUser,
				Actor: "ou_user",
				Text:  "fix the flaky test",
			}},
			UnanalyzedInputs: 1,
		},
	}
	actions, allow := discussionActions(r, false)
	if !hasAction(actions, "direct") {
		t.Fatalf("expected direct action, got %v", actions)
	}
	if !allow {
		t.Fatalf("create-only must be allowed on direct even when spec is disabled")
	}
}

func TestLeadGatesMentionsOthersSerialization(t *testing.T) {
	msg := Message{ID: "m1", Role: intakeagent.RoleUser, MentionsOthers: true}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"mentions_others":true`) {
		t.Fatalf("message should serialize mentions_others, got %s", raw)
	}
	legacy, err := json.Marshal(Message{ID: "m2", Role: intakeagent.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacy), "mentions_others") {
		t.Fatalf("false mentions_others should be omitted, got %s", legacy)
	}

	in := Input{ID: "i1", Kind: "message", MentionsOthers: true}
	raw, err = json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"mentions_others":true`) {
		t.Fatalf("input should serialize mentions_others, got %s", raw)
	}
	var back Input
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.MentionsOthers {
		t.Fatalf("input mentions_others should round-trip")
	}
}

func TestLeadGatesLeadDraftPersistence(t *testing.T) {
	title := "Lead gate draft"
	r := record{LeadDraft: &intakeagent.Draft{Title: title}}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"lead_draft":{`) {
		t.Fatalf("record should persist lead_draft, got %s", raw)
	}
	var back record
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.LeadDraft == nil || back.LeadDraft.Title != title {
		t.Fatalf("lead_draft did not round-trip: %+v", back.LeadDraft)
	}

	legacyRaw, err := json.Marshal(record{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacyRaw), "lead_draft") {
		t.Fatalf("nil lead_draft should be omitted, got %s", legacyRaw)
	}
	var legacy record
	if err := json.Unmarshal([]byte(`{"id":"old","messages":[]}`), &legacy); err != nil {
		t.Fatalf("legacy record should still decode: %v", err)
	}
	if legacy.LeadDraft != nil {
		t.Fatalf("legacy record should decode with nil lead_draft")
	}
}
