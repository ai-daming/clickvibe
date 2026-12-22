package protocol

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestIntakeScopeValid(t *testing.T) {
	t.Parallel()
	good := IntakeScope{Channel: IntakeChannelWeb, Conversation: "c1"}
	if err := good.Valid(); err != nil {
		t.Fatalf("web scope: %v", err)
	}
	feishu := IntakeScope{Channel: IntakeChannelFeishu, Conversation: "c1", User: "u", Chat: "chat1", Bot: "cli_1", Root: "om_1"}
	if err := feishu.Valid(); err != nil {
		t.Fatalf("feishu scope: %v", err)
	}
	for name, bad := range map[string]IntakeScope{
		"unknown channel": {Channel: "sms", Conversation: "c1"},
		"no conversation": {Channel: IntakeChannelWeb},
	} {
		if err := bad.Valid(); !errors.Is(err, ErrIntakeScope) {
			t.Fatalf("%s: got %v, want ErrIntakeScope", name, err)
		}
	}
}

func TestIntakeRecordValidate(t *testing.T) {
	t.Parallel()
	scope := IntakeScope{Channel: IntakeChannelWeb, Conversation: "c1"}
	good := IntakeRecord{
		Scope: scope, Key: "m1", Kind: IntakeKindMessage, Time: "t1", Seq: 1,
		Message: &IntakeMessage{Direction: "in", Sender: "u", Text: "你好"},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid message: %v", err)
	}
	// A gap marker is a valid fact even when its payload is gone.
	gap := IntakeRecord{Scope: scope, Key: "m0", Kind: IntakeKindMessage, Seq: 0, Missing: "evicted before capture"}
	if err := gap.Validate(); err != nil {
		t.Fatalf("gap marker: %v", err)
	}
	// A surviving payload may still carry an explicit missing marker.
	partial := good
	partial.Key = "m2"
	partial.Missing = "native session no longer exists"
	if err := partial.Validate(); err != nil {
		t.Fatalf("partial fact: %v", err)
	}
	if err := (IntakeRecord{Scope: IntakeScope{Channel: "sms", Conversation: "c1"}, Key: "k", Kind: IntakeKindMessage,
		Message: &IntakeMessage{Direction: "in"}}).Validate(); !errors.Is(err, ErrIntakeScope) {
		t.Fatalf("bad scope: got %v, want ErrIntakeScope", err)
	}
	bad := map[string]IntakeRecord{
		"empty key": {Scope: scope, Kind: IntakeKindMessage, Message: &IntakeMessage{Direction: "in"}},
		"negative seq": {Scope: scope, Key: "k", Kind: IntakeKindMessage, Seq: -1,
			Message: &IntakeMessage{Direction: "in"}},
		"unknown kind":    {Scope: scope, Key: "k", Kind: "other"},
		"missing payload": {Scope: scope, Key: "k", Kind: IntakeKindMessage},
		"wrong direction": {Scope: scope, Key: "k", Kind: IntakeKindMessage,
			Message: &IntakeMessage{Direction: "sideways"}},
		"two payloads": {Scope: scope, Key: "k", Kind: IntakeKindMessage,
			Message: &IntakeMessage{Direction: "in"}, Draft: &IntakeDraft{Version: 1}},
		"wrong payload kind": {Scope: scope, Key: "k", Kind: IntakeKindMessage,
			Call: &IntakeCall{Kind: "discussion"}},
		"draft version zero": {Scope: scope, Key: "k", Kind: IntakeKindDraft, Draft: &IntakeDraft{}},
		"call without kind":  {Scope: scope, Key: "k", Kind: IntakeKindCall, Call: &IntakeCall{}},
		"negative usage": {Scope: scope, Key: "k", Kind: IntakeKindCall,
			Call: &IntakeCall{Kind: "discussion", Usage: IntakeUsage{InputTokens: -1}}},
		"decision without action": {Scope: scope, Key: "k", Kind: IntakeKindDecision, Decision: &IntakeDecision{}},
		"bad attachment digest": {Scope: scope, Key: "k", Kind: IntakeKindAttachment,
			Attachment: &IntakeAttachment{Digest: "not-a-digest"}},
	}
	for name, rec := range bad {
		if err := rec.Validate(); !errors.Is(err, ErrIntakeRecord) {
			t.Fatalf("%s: got %v, want ErrIntakeRecord", name, err)
		}
	}
}

func TestIntakeArchiveFilterValidate(t *testing.T) {
	t.Parallel()
	scope := IntakeScope{Channel: IntakeChannelWeb, Conversation: "c1"}
	if err := (IntakeArchiveFilter{Scope: scope}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (IntakeArchiveFilter{Scope: scope, Kind: IntakeKindCall, Limit: 1}).Validate(); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]IntakeArchiveFilter{
		"bad scope": {Scope: IntakeScope{Conversation: "c1"}},
		"bad kind":  {Scope: scope, Kind: "nope"},
		"bad limit": {Scope: scope, Limit: -1},
		"no scope":  {},
	} {
		if err := f.Validate(); !errors.Is(err, ErrIntakeScope) {
			t.Fatalf("%s: got %v, want ErrIntakeScope", name, err)
		}
	}
}

func TestSameIntakeContent(t *testing.T) {
	t.Parallel()
	base := IntakeRecord{
		Scope: IntakeScope{Channel: IntakeChannelWeb, Conversation: "c1"},
		Key:   "m1", Kind: IntakeKindMessage, Time: "t1", Seq: 1,
		Message: &IntakeMessage{Direction: "in", Sender: "u", Text: "你好"},
	}
	if !base.SameContent(base) {
		t.Fatal("identical retry judged as conflict")
	}
	// Changing one nested field must differ; copying the payload pointer
	// would hide the change behind shared storage.
	changed := base
	changed.Message = &IntakeMessage{Direction: "in", Sender: "u", Text: "改口"}
	if base.SameContent(changed) {
		t.Fatal("differing content judged as same")
	}
	otherScope := base
	otherScope.Scope.Project = "demo"
	if base.SameContent(otherScope) {
		t.Fatal("scope change judged as same")
	}
	// Empty and omitted optional slices are the same fact across a JSON
	// round trip, so retries after restart stay idempotent.
	empty := base
	empty.Message = &IntakeMessage{Direction: "in", Sender: "u", Text: "你好", Attachments: []string{}}
	var round IntakeRecord
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &round); err != nil {
		t.Fatal(err)
	}
	if !empty.SameContent(round) {
		t.Fatal("empty optional slice must equal the omitted field after a JSON round trip")
	}
	// Nil and empty payload pointers are different facts.
	noPayload := IntakeRecord{Scope: base.Scope, Key: "m1", Kind: IntakeKindMessage, Time: "t1", Seq: 1}
	if base.SameContent(noPayload) {
		t.Fatal("payload and missing-payload records judged as same")
	}
}
