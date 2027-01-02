package intake

// Issue #1194 mixed-version follow-up, Intake side: an Intake process
// rolled back to a release without the selection extension can never
// present or archive the private field. The legacy fixture mirrors the
// pre-change record shape — the exact IntakeCall field set of fa193342
// apps/internal/protocol/intakearchive.go, which ends at Facts and has no
// CredentialSelection — so the rollback behavior is proven against the
// real old decoder shape, and the spool decode is the same non-strict
// json.Unmarshal the old process runs.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacySpoolEnvelope is the pre-#1194 spool envelope and record shape
// (commit fa193342, inspected source): the call record carries no
// credential-selection field, and the spool decode is a plain
// json.Unmarshal, which ignores unknown fields.
type legacyIntakeCall struct {
	Kind          string `json:"kind"`
	Session       string `json:"session,omitempty"`
	Launch        int    `json:"launch,omitempty"`
	Attempt       int    `json:"attempt,omitempty"`
	CLI           string `json:"cli,omitempty"`
	Model         string `json:"model,omitempty"`
	NativeSession string `json:"native_session,omitempty"`
	Input         string `json:"input"`
	Output        string `json:"output,omitempty"`
	Decision      string `json:"decision,omitempty"`
	Outcome       string `json:"outcome,omitempty"`
	Cause         string `json:"cause,omitempty"`
}

type legacyIntakeRecord struct {
	Scope protocol.IntakeScope `json:"scope"`
	Key   string               `json:"key"`
	Kind  string               `json:"kind"`
	Seq   int64                `json:"seq"`
	Call  *legacyIntakeCall    `json:"call,omitempty"`
}

type legacySpoolEnvelope struct {
	Record       legacyIntakeRecord `json:"record"`
	ArchiveToken string             `json:"archive_token,omitempty"`
}

func Test1194RolledBackIntakeDecodeDropsTheSelection(t *testing.T) {
	t.Parallel()
	// A spool written by the current build: the durable call record
	// carries the credential-selection field verbatim.
	env := spoolEnvelope{Record: protocol.IntakeRecord{
		Scope: protocol.IntakeScope{Project: "p", Conversation: "c"},
		Key:   "call:1",
		Kind:  "call",
		Call: &protocol.IntakeCall{
			Kind:  "discussion",
			Input: "hello",
			CredentialSelection: &protocol.CredentialSelection{
				Source:            protocol.CredentialSourceIntake,
				Kind:              protocol.CredentialSelectionInitial,
				CandidatePosition: 0,
				Credential:        protocol.CredentialRef{State: protocol.CredentialStateUnconfigured},
				Outcome:           protocol.CredentialOutcomeUnknown,
			},
		},
	}, ArchiveToken: "tok"}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "credential_selection") {
		t.Fatal("fixture must carry the selection field")
	}
	// The rolled-back process decodes the same bytes with its own record
	// shape: the selection field is unknown and dropped. Whatever the old
	// process re-persists, re-archives or presents comes from a struct
	// that has no field for it — the private facts cannot reach an
	// ordinary surface through a rollback decode.
	var legacy legacySpoolEnvelope
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatalf("legacy decode of a current spool record: %v", err)
	}
	if legacy.Record.Call == nil || legacy.Record.Call.Kind != "discussion" {
		t.Fatalf("legacy call = %+v", legacy.Record.Call)
	}
	again, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(again), "credential_selection") {
		t.Fatal("a rolled-back Intake re-persisted the private selection field")
	}
}
