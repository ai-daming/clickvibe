package intake

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func offerConfirmationPrompt(t *testing.T, s *Service, db *store.Store, id string) (store.IntakeRow, record) {
	t.Helper()
	row, err := db.ReadIntake(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		offer(r, statusAwaitingConfirmation, "范围如下，请核对后确认建单。")
		r.UnanalyzedInputs = 0
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return loadIntakeRecord(t, db, id)
}

func analyzeDiscussion(t *testing.T, s *Service, db *store.Store, id string, unchanged bool) (store.IntakeRow, bool) {
	t.Helper()
	row, err := db.ReadIntake(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	restored := false
	row, err = s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.Status, r.Pending, row.NextAt = statusCollecting, "", 0
		appendAssistant(r, "已收到补充，范围保持不变。")
		restored = resolveDiscussionScope(r, row, unchanged)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return row, restored
}

func TestIntakeRecordPartDecisions(t *testing.T) {
	db, _ := openIntakeStore(t)
	service := New(db, testResolve)
	started := seedFeishu(t, service, "acme/app", "chat/parts", nil)
	add := func(in Input) (Session, error) { return service.Add(t.Context(), "", started.ID, in) }
	if _, err := add(Input{ID: "v2", Kind: "message", Actor: "requester", Text: "第二版"}); err != nil {
		t.Fatal(err)
	}
	choice := Input{ID: "select", Kind: "message", Actor: "requester", Text: "布局一、名字二", Decisions: []DecisionInput{{Subject: "layout", Version: 1, SourceID: "original"}, {Subject: "name", Version: 2, SourceID: "v2"}}}
	foreign := choice
	foreign.Actor = "other"
	if _, err := add(foreign); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("foreign decision: %v", err)
	}
	if _, err := add(choice); err != nil {
		t.Fatal(err)
	}
	view, err := add(choice)
	if err != nil || len(view.Decisions) != 2 || view.ScopeRevision != 0 || view.Decisions[0].SourceID != "original" || view.Decisions[1].SourceID != "v2" {
		t.Fatalf("choices: %+v %v", view.Decisions, err)
	}
	if _, err := add(Input{ID: "undo", Kind: "message", Actor: "requester", Text: "撤回名字", Decisions: []DecisionInput{{Revokes: view.Decisions[1].ID}}}); err != nil {
		t.Fatal(err)
	}
	view, err = service.Get(t.Context(), "", started.ID)
	if err != nil || len(view.Decisions) != 3 || view.Decisions[0].RevokedBy != "" || view.Decisions[1].RevokedBy != view.Decisions[2].ID || view.Decisions[2].Basis != "undo" {
		t.Fatalf("revocation: %+v %v", view.Decisions, err)
	}
}

func TestIntakeRecordSeparatesSameNameAcrossChannels(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	newSession := func(connector, conversation string) Session {
		t.Helper()
		session, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
			Connector: connector, Conversation: conversation, Requester: "同铭",
		}, Input: Input{ID: "original", Kind: "message", Text: "修复登录超时"}})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	first := newSession("feishu:botA", "chat/root")
	second := newSession("feishu:botB", "chat/root2")
	if first.ID == second.ID {
		t.Fatal("two channels sharing requester name must not merge sessions")
	}
	if _, err := s.Add(t.Context(), "", first.ID, Input{ID: "follow", Kind: "message", Text: "补充：移动端也要", Actor: "同铭", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	for session, want := range map[string]int{first.ID: 2, second.ID: 1} {
		got, err := s.Get(t.Context(), "", session)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Messages) != want {
			t.Fatalf("session %s holds %d messages, want %d", session, len(got.Messages), want)
		}
	}
	replayed, err := s.Add(t.Context(), "", first.ID, Input{ID: "original", Kind: "message", Text: "修复登录超时", Actor: "同铭"})
	if err != nil {
		t.Fatal(err)
	}
	if len(replayed.Messages) != 2 {
		t.Fatalf("redelivery re-accounted the original input: %d messages", len(replayed.Messages))
	}
	if _, err := s.Add(t.Context(), "", first.ID, Input{ID: "original", Kind: "message", Text: "修复登录超时，并加审计日志", Actor: "同铭"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("same id with changed payload = %v", err)
	}
	if _, err := s.Get(t.Context(), "web-owner", first.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign owner read = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after := New(reopened, testResolve)
	restored, err := after.Get(t.Context(), "", first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Messages[0].ID != "original" || restored.Messages[1].ID != "follow" {
		t.Fatalf("restart lost accounting order: %v", restored.Messages)
	}
}

func TestIntakeMessageSequenceAndRelations(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	if _, err := s.Add(t.Context(), "", session.ID, Input{
		ID: "follow", Kind: "message", Text: "其他保持不变", Actor: "requester",
		SentAt: nowMilli(), ParentMessageID: "assistant:2", ReplacesMessageID: "original",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mutate(t.Context(), mustRow(t, db, session.ID), func(_ *store.IntakeRow, r *record) error {
		appendAssistant(r, "已按补充范围更新。")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		id       string
		parent   string
		replaces string
	}{
		{"original", "", ""},
		{"follow", "assistant:2", "original"},
		{"assistant:3", "", ""},
	} {
		m := view.Messages[i]
		if m.ID != want.id || m.Sequence != int64(i+1) || m.ParentMessageID != want.parent || m.ReplacesMessageID != want.replaces {
			t.Fatalf("message %d = %+v, want id %s sequence %d parent %q replaces %q", i, m, want.id, i+1, want.parent, want.replaces)
		}
	}
	stripRecordContract(t, db, session.ID)
	row, r := loadIntakeRecord(t, db, session.ID)
	if len(r.Messages) != 3 || r.Messages[2].Sequence != 3 {
		t.Fatalf("legacy record lost derived order: %+v", r.Messages)
	}
	if r.ScopeRevision != 0 || r.SpecRevision != 0 || r.UnanalyzedInputs != 0 {
		t.Fatalf("legacy record invented versions: scope %d spec %d unanalyzed %d", r.ScopeRevision, r.SpecRevision, r.UnanalyzedInputs)
	}
	view, err = s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.SpecInputCurrent(0) {
		t.Fatal("unknown legacy spec version must not count as current")
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "original", Kind: "message", Text: "给任务列表加项目筛选", Actor: "requester"}); err != nil {
		t.Fatalf("legacy digest redelivery = %v", err)
	}
	_ = row
}

func mustRow(t *testing.T, db *store.Store, id string) store.IntakeRow {
	t.Helper()
	row, err := db.ReadIntake(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func stripRecordContract(t *testing.T, db *store.Store, id string) {
	t.Helper()
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		row, err := tx.Intake(id)
		if err != nil {
			return err
		}
		var body map[string]any
		if err := json.Unmarshal(row.Data, &body); err != nil {
			return err
		}
		for _, key := range []string{"scope_revision", "spec_revision", "unanalyzed_inputs", "decisions", "materials", "proposal"} {
			delete(body, key)
		}
		messages, _ := body["messages"].([]any)
		for _, m := range messages {
			entry, _ := m.(map[string]any)
			delete(entry, "sequence")
			delete(entry, "parent_message_id")
			delete(entry, "replaces_message_id")
		}
		row.Data, err = json.Marshal(body)
		if err != nil {
			return err
		}
		return tx.SaveIntake(row)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIntakeSpecInputCurrentBlocksUnanalyzedAndMaterials(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "note.txt", ContentType: "text/plain", DataBase64: "bm90ZQ=="}})
	view, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.SpecRevision != 1 || view.PendingMaterials != 1 || view.SpecInputCurrent(1) {
		t.Fatalf("fresh input must be unanalyzed with pending material: %+v", view)
	}
	if _, restored := analyzeDiscussion(t, s, db, session.ID, false); restored {
		t.Fatal("unchanged=false must not restore a proposal")
	}
	view, _ = s.Get(t.Context(), "", session.ID)
	if view.UnanalyzedInputs != 0 || view.PendingMaterials != 1 || view.SpecInputCurrent(1) {
		t.Fatalf("unverified material must block the old result: %+v", view)
	}
	if _, r := loadIntakeRecord(t, db, session.ID); r.Materials[0].MessageID != "original" || r.Materials[0].Fragment != 0 || r.Materials[0].Version != 1 {
		t.Fatalf("material version reference wrong: %+v", r.Materials)
	}
	if _, err := s.mutate(t.Context(), mustRow(t, db, session.ID), func(_ *store.IntakeRow, r *record) error {
		if r.verifyMaterials(1) != 1 {
			t.Fatal("expected one verified material version")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, _ = s.Get(t.Context(), "", session.ID)
	if !view.SpecInputCurrent(1) {
		t.Fatalf("verified material must unblock the spec input: %+v", view)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "follow", Kind: "message", Text: "再加导出", Actor: "requester", SentAt: nowMilli(),
		Attachments: []Attachment{{Name: "shot.png", ContentType: "image/png", DataBase64: "c2hvdA=="}}}); err != nil {
		t.Fatal(err)
	}
	view, _ = s.Get(t.Context(), "", session.ID)
	if view.SpecRevision != 2 || view.SpecInputCurrent(1) || view.SpecInputCurrent(2) {
		t.Fatalf("new input must move the spec version and block old results: %+v", view)
	}
	if _, restored := analyzeDiscussion(t, s, db, session.ID, false); restored {
		t.Fatal("unchanged=false must not restore a proposal")
	}
	if _, err := s.mutate(t.Context(), mustRow(t, db, session.ID), func(_ *store.IntakeRow, r *record) error {
		r.verifyMaterials(2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, _ = s.Get(t.Context(), "", session.ID)
	if !view.SpecInputCurrent(2) {
		t.Fatalf("per-version verification must unblock the new spec input: %+v", view)
	}
}

func TestIntakeDiscussionSnapshotRestoreAndDiscard(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	_, r := offerConfirmationPrompt(t, s, db, session.ID)
	offerID := r.DeliveryID
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "seen", Kind: "delivered", Actor: "requester", DeliveryID: offerID, SentAt: nowMilli(), DeliveredMessageID: "om_anchor"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q1", Kind: "message", Text: "左边卡片能窄一点吗", Actor: "requester", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Proposal.DeliveryID != offerID || r.Proposal.DeliveredMessageID != "om_anchor" || r.Proposal.Status != statusAwaitingConfirmation {
		t.Fatalf("first follow-up lost the proposal snapshot: %+v", r.Proposal)
	}
	if r.Status != statusProcessing || r.Pending != pendingDiscussion || r.ApprovedID != "" || r.DeliveryID != "" {
		t.Fatalf("unprocessed follow-up must clear active offer and authorization: %+v", r)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q2", Kind: "message", Text: "字号也调大", Actor: "requester", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Proposal.DeliveryID != offerID || r.Proposal.DeliveredMessageID != "om_anchor" {
		t.Fatalf("consecutive follow-up lost the original proposal snapshot: %+v", r.Proposal)
	}
	_, restored := analyzeDiscussion(t, s, db, session.ID, true)
	if !restored {
		t.Fatal("unchanged analysis must restore the original proposal")
	}
	view, _ := s.Get(t.Context(), "", session.ID)
	if view.Status != statusAwaitingConfirmation || view.UnanalyzedInputs != 0 || !view.SpecInputCurrent(view.SpecRevision) {
		t.Fatalf("restored state wrong: %+v", view)
	}
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.DeliveryID != offerID || r.DeliveredAt == 0 || r.OfferAt == 0 || r.DeliveredMessageID != "om_anchor" {
		t.Fatalf("restored offer lost its delivery anchors: %+v", r)
	}
	if row.NextAt != 0 {
		t.Fatalf("restored offer must not queue work, NextAt=%d", row.NextAt)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q3", Kind: "message", Text: "另外配色也换", Actor: "requester", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	if _, restored := analyzeDiscussion(t, s, db, session.ID, false); restored {
		t.Fatal("scope change must discard the snapshot")
	}
	if _, r := loadIntakeRecord(t, db, session.ID); !r.Proposal.empty() || r.Status != statusCollecting {
		t.Fatalf("discarded snapshot must not linger: %+v", r.Proposal)
	}
	_ = row
}

func TestIntakeApprovalRestoreAndRevocation(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	_, r := offerConfirmationPrompt(t, s, db, session.ID)
	approvedAt := r.Revision
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "seen", Kind: "delivered", Actor: "requester", DeliveryID: r.DeliveryID, SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "approval", Kind: "confirm", Text: "确认建单", Actor: "requester", Revision: approvedAt, SentAt: nowMilli() + 1}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ScopeRevision == 0 || r.ApprovedID != "approval" || r.ApprovedRevision != approvedAt {
		t.Fatalf("confirmation must bump the scope revision and bind the approval: %+v", r)
	}
	if _, ok := r.activeAuthorization(); !ok {
		t.Fatal("confirmation must record an authorization decision")
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q1", Kind: "message", Text: "标题再短一点", Actor: "requester", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	if _, r := loadIntakeRecord(t, db, session.ID); r.ApprovedID != "" || r.Proposal.ApprovedID != "approval" {
		t.Fatalf("follow-up must park the approval in the snapshot: %+v", r.Proposal)
	}
	if _, restored := analyzeDiscussion(t, s, db, session.ID, true); !restored {
		t.Fatal("unchanged analysis must restore the valid approval")
	}
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != "approval" || r.ApprovedRevision != r.Revision || !r.validApproval() {
		t.Fatalf("restored approval must be re-bound to the current revision: %+v", r)
	}
	if row.NextAt <= 0 {
		t.Fatalf("restored approved work must be scheduled again, NextAt=%d", row.NextAt)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "stop", Kind: "cancel", Actor: "requester", Revision: r.Revision, SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if _, ok := r.activeAuthorization(); ok {
		t.Fatal("cancel must revoke the recorded authorization")
	}
	if _, ok := r.decisionEvidence("", 0); ok {
		t.Fatal("revoked authorization must not serve as evidence")
	}
}

func TestIntakeRestoreGuards(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	_, r := offerConfirmationPrompt(t, s, db, session.ID)
	delivered := nowMilli()
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "seen", Kind: "delivered", Actor: "requester", DeliveryID: r.DeliveryID, SentAt: delivered, DeliveredMessageID: "om_anchor"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q1", Kind: "message", Text: "补充一点", Actor: "requester", SentAt: delivered + 1}); err != nil {
		t.Fatal(err)
	}
	_, parked := loadIntakeRecord(t, db, session.ID)
	snap := parked.Proposal
	if snap.empty() || snap.DeliveryID == "" || snap.DeliveredMessageID != "om_anchor" || snap.ApprovedID != "" {
		t.Fatalf("parked offer snapshot incomplete: %+v", snap)
	}
	finalize := func(bend func(*record), rePark proposalSnapshot, unchanged bool) bool {
		t.Helper()
		row := mustRow(t, db, session.ID)
		restored := false
		if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
			*r = parked
			r.Status, r.Pending, row.NextAt = statusCollecting, "", 0
			if bend != nil {
				bend(r)
			}
			if !rePark.empty() {
				r.Proposal = rePark
			}
			restored = resolveDiscussionScope(r, row, unchanged)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return restored
	}
	for name, bend := range map[string]func(*record){
		"midflight":    func(r *record) { r.Status, r.Pending = statusProcessing, pendingDiscussion },
		"writing":      func(r *record) { r.Writing = true },
		"terminal":     func(r *record) { r.Status = statusCancelled },
		"fresh offer":  func(r *record) { r.DeliveryID, r.OfferAt = "assistant:9", nowMilli() },
		"branch moved": func(r *record) { r.Branch = "main" },
		"scope moved":  func(r *record) { r.ScopeRevision++ },
		"pending materia": func(r *record) {
			r.Materials = append(r.Materials, MaterialEntry{MessageID: "q1", Fragment: 0, Version: r.SpecRevision})
		},
	} {
		if finalize(bend, snap, true) {
			t.Fatalf("%s must not restore", name)
		}
	}
	stale := snap
	stale.ApprovedID = "ghost"
	if finalize(nil, stale, true) {
		t.Fatal("unknown authorization id must not restore")
	}
	expired := snap
	expired.ApprovedRevision = expired.Revision - 1
	if finalize(nil, expired, true) {
		t.Fatal("approval not bound to the snapshot revision must not restore")
	}
	if finalize(nil, snap, false) {
		t.Fatal("unchanged=false must not restore")
	}
	if !finalize(nil, snap, true) {
		t.Fatal("clean unchanged finalize must restore")
	}
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation || r.DeliveryID != snap.DeliveryID || r.DeliveredAt != snap.DeliveredAt || row.NextAt != 0 {
		t.Fatalf("restored offer must keep its receipt and stay unqueued: %+v row=%+v", r, row)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "late", Kind: "confirm", Text: "确认建单", Actor: "requester", Revision: r.Revision - 1, SentAt: delivered + 1}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expired submission against the restored offer = %v", err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "ok", Kind: "confirm", Text: "确认建单", Actor: "requester", Revision: r.Revision, SentAt: delivered + 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "pause1", Kind: "pause", Actor: "requester", Revision: r.Revision, SentAt: delivered + 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q2", Kind: "message", Text: "再补充一点", Actor: "requester", SentAt: delivered + 2}); err != nil {
		t.Fatal(err)
	}
	_, parked = loadIntakeRecord(t, db, session.ID)
	snap = parked.Proposal
	if snap.empty() || snap.Status != statusPaused || snap.ApprovedID != "ok" || snap.Pending != pendingSummary {
		t.Fatalf("paused authorization snapshot wrong: %+v", snap)
	}
	if !finalize(nil, snap, true) {
		t.Fatal("unchanged finalize must restore the paused authorization")
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusPaused || r.Pending != pendingSummary || r.ApprovedID != "ok" || r.ApprovedRevision != r.Revision || row.NextAt != 0 {
		t.Fatalf("restored paused authorization must stay paused awaiting resume: %+v row=%+v", r, row)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "go", Kind: "resume", Actor: "requester", Revision: r.Revision, SentAt: delivered + 2}); err != nil {
		t.Fatal(err)
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusProcessing || row.NextAt <= 0 {
		t.Fatalf("resume must requeue the restored authorization: %+v row=%+v", r, row)
	}
}

func TestIntakeDecisionEvidenceIndependentVersions(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	if _, err := s.mutate(t.Context(), mustRow(t, db, session.ID), func(_ *store.IntakeRow, r *record) error {
		r.recordDecision(decisionDecision, "layout", 1, "original", "requester")
		r.recordDecision(decisionDecision, "layout", 2, "original", "requester")
		r.recordDecision(decisionDecision, "name", 2, "follow", "requester")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	layout, ok := r.decisionEvidence("layout", 1)
	if !ok || layout.Basis != "original" {
		t.Fatalf("layout v1 evidence missing: %+v", layout)
	}
	if _, ok := r.decisionEvidence("layout", 2); !ok {
		t.Fatal("layout v2 evidence missing")
	}
	name, _ := r.decisionEvidence("name", 2)
	if name.Basis != "follow" {
		t.Fatalf("name v2 evidence wrong: %+v", name)
	}
	if _, ok := r.decisionEvidence("name", 1); ok {
		t.Fatal("name v1 was never decided")
	}
	if _, err := s.mutate(t.Context(), mustRow(t, db, session.ID), func(_ *store.IntakeRow, r *record) error {
		if !r.revokeDecision(name.ID, "follow2", "requester") {
			t.Fatal("proposer must revoke their own decision")
		}
		if r.revokeDecision(layout.ID, "again", "intruder") {
			t.Fatal("a foreign actor must not revoke a decision")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if _, ok := r.decisionEvidence("name", 2); ok {
		t.Fatal("revoked name decision still served")
	}
	if _, ok := r.decisionEvidence("layout", 1); !ok {
		t.Fatal("layout decision must survive the independent name revocation")
	}
	view, _ := s.Get(t.Context(), "", session.ID)
	if len(view.Decisions) != len(r.Decisions) || view.Materials != nil {
		t.Fatalf("read model lost decisions or invented materials: %d vs %d", len(view.Decisions), len(r.Decisions))
	}
}

func TestIntakeConcurrentInputAndAnalysisNoSilentOverwrite(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	base := mustRow(t, db, session.ID)
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "live", Kind: "message", Text: "并发补充", Actor: "requester", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.mutate(t.Context(), base, func(_ *store.IntakeRow, r *record) error {
		appendAssistant(r, "旧分析结果")
		return nil
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale analysis must lose the CAS against the concurrent input, got %v", err)
	}
	view, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	hasFollowUp, hasStale := false, false
	for _, m := range view.Messages {
		if m.ID == "live" {
			hasFollowUp = true
		}
		if m.Text == "旧分析结果" {
			hasStale = true
		}
	}
	if !hasFollowUp {
		t.Fatal("the concurrent follow-up input must be the surviving state")
	}
	if hasStale {
		t.Fatal("the stale analysis must never land")
	}
	if hasFollowUp && view.SpecInputCurrent(view.SpecRevision) {
		t.Fatal("the losing analysis must not leave the spec current")
	}
}

func TestIntakeConfirmScopeAuthorizationBinding(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	_, r := offerConfirmationPrompt(t, s, db, session.ID)
	delivered := nowMilli()
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "seen", Kind: "delivered", Actor: "requester", DeliveryID: r.DeliveryID, SentAt: delivered, DeliveredMessageID: "om_anchor"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "approval", Kind: "confirm", Text: "确认建单", Actor: "requester", Revision: r.Revision, SentAt: delivered + 1}); err != nil {
		t.Fatal(err)
	}
	scopeRev := r.ScopeRevision + 1
	specRev := r.SpecRevision + 1
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ScopeRevision != scopeRev || r.SpecRevision != specRev {
		t.Fatalf("confirm must advance both scope and spec versions: scope %d spec %d", r.ScopeRevision, r.SpecRevision)
	}
	auth, ok := r.decisionEvidence("scope", r.ScopeRevision)
	if !ok || auth.Basis != "approval" || auth.Actor != "requester" || auth.Branch != "dev" || auth.DeliveryID != r.Messages[1].ID {
		t.Fatalf("confirm authorization must bind scope version, basis, branch and delivery id: %+v", auth)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q1", Kind: "message", Text: "换个说法", Actor: "requester", SentAt: delivered + 1}); err != nil {
		t.Fatal(err)
	}
	if _, r := loadIntakeRecord(t, db, session.ID); r.ScopeRevision != scopeRev {
		t.Fatalf("ordinary follow-up must not move the scope revision: %d", r.ScopeRevision)
	}
	if _, err := s.mutate(t.Context(), mustRow(t, db, session.ID), func(_ *store.IntakeRow, r *record) error {
		r.Status = statusAwaitingDuplicate
		r.DuplicateNumber, r.BindingConflict = 42, true
		offer(r, statusAwaitingDuplicate, "这个 Issue 已绑定到其他飞书话题。")
		r.DeliveredAt, r.DeliveredMessageID = delivered+1, "om_dup"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "q2", Kind: "message", Text: "为什么冲突", Actor: "requester", SentAt: delivered + 2}); err != nil {
		t.Fatal(err)
	}
	_, parked := loadIntakeRecord(t, db, session.ID)
	snap := parked.Proposal
	if snap.DuplicateNumber != 42 || !snap.BindingConflict || snap.DeliveredMessageID != "om_dup" {
		t.Fatalf("duplicate snapshot must keep number, conflict and anchor: %+v", snap)
	}
	row := mustRow(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.Status, r.Pending, row.NextAt = statusCollecting, "", 0
		if !resolveDiscussionScope(r, row, true) {
			t.Fatal("unchanged finalize must restore the duplicate prompt")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	row, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingDuplicate || r.DuplicateNumber != 42 || !r.BindingConflict || r.DeliveredMessageID != "om_dup" || row.NextAt != 0 {
		t.Fatalf("restored duplicate prompt lost its state: %+v row=%+v", r, row)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "re", Kind: "reuse", Actor: "requester", Revision: r.Revision, SentAt: delivered + 2}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reuse must stay rejected under binding conflict, got %v", err)
	}
	before := r.ScopeRevision
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "new", Kind: "new", Actor: "requester", Revision: r.Revision, SentAt: delivered + 2}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ScopeRevision != before || r.Pending != pendingSummary {
		t.Fatalf("duplicate choice must not move the scope revision: %+v", r)
	}
}

func TestIntakeDirectCreateScopeAuthorization(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
		Connector: "feishu:bot", Conversation: "chat/direct", Requester: "requester",
	}, Input: Input{ID: "direct", Kind: "message", Text: "请新建 Issue：新增项目下拉筛选"}})
	if err != nil {
		t.Fatal(err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Pending != pendingDiscussion || r.ScopeRevision != 0 || r.validApproval() {
		t.Fatalf("direct text alone must not authorize creation: %+v", r)
	}
	driveDirectDiscussion(t, s, session.ID)
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ScopeRevision != 1 || r.SpecRevision != 1 || r.UnanalyzedInputs != 0 || !r.SpecInputCurrent(1) {
		t.Fatalf("direct create must be authorized and analyzed at once: %+v", r)
	}
	auth, ok := r.decisionEvidence("scope", 1)
	if !ok || auth.Basis != "direct" || auth.Branch != "dev" || auth.DeliveryID != "" {
		t.Fatalf("direct create must bind the authorization to the original message: %+v", auth)
	}
	if !r.validApproval() {
		t.Fatal("direct create authorization must be dispatchable")
	}
	withFile, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
		Connector: "feishu:bot", Conversation: "chat/direct2", Requester: "requester",
	}, Input: Input{ID: "direct2", Kind: "message", Text: "请新建 Issue：新增项目下拉筛选", Attachments: []Attachment{{Name: "broken.png", ContentType: "image/png", DataBase64: "iVBORw0KGgo="}}}})
	if err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, db, withFile.ID)
	if r.Pending != pendingDiscussion || r.validApproval() {
		t.Fatalf("direct text with material alone must not authorize creation: %+v", r)
	}
	driveDirectDiscussion(t, s, withFile.ID)
	_, r = loadIntakeRecord(t, db, withFile.ID)
	if r.UnanalyzedInputs != 0 || r.PendingMaterials != 1 || r.SpecInputCurrent(1) {
		t.Fatalf("pending material must stay independent of the analysis state: %+v", r)
	}
	if r.Pending != pendingSummary || r.ScopeRevision != 1 || !r.validApproval() {
		t.Fatalf("direct create with pending material must still be authorized: %+v", r)
	}
	auth, ok = r.decisionEvidence("scope", 1)
	if !ok || auth.Basis != "direct2" || auth.Branch != "dev" || auth.DeliveryID != "" {
		t.Fatalf("direct create with pending material must bind its own authorization: %+v", auth)
	}
}

func TestIntakeLegacyRecordRoundTrip(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	legacy := map[string]any{
		"id": "in_legacy", "repo": "acme/app", "status": "processing", "delivery_id": "",
		"issue_key": "", "issue_url": "", "error": "",
		"origin":   map[string]any{"connector": "feishu:bot", "conversation": "chat/legacy", "requester": "requester"},
		"revision": 1, "actions": []any{},
		"messages": []any{
			map[string]any{"id": "original", "role": "user", "text": "请新建 Issue：新增项目下拉筛选", "actor": "requester", "sent_at": 1,
				"attachments": []any{map[string]any{"name": "note.txt", "content_type": "text/plain", "data_base64": "bm90ZQ=="}}},
			map[string]any{"id": "assistant:2", "role": "assistant", "text": "已确认，开始建单。", "sent_at": 2},
		},
		"seen": map[string]any{"original": "digest"}, "delivered_at": 0,
		"approved_id": "original", "approved_revision": 1,
		"branch": "dev", "explicit_branch": false, "attempts": 0, "writing": false,
		"bound": false, "binding_conflict": false,
		"create_marker": "<!-- clickvibe-intake-create:00000000000000000000000000000000 -->", "create_title": "T", "create_body": "B",
		"create_repo": "acme/app", "create_branch": "dev", "create_dispatched_at": 5,
		"create_approved_id": "original", "create_approved_revision": 1,
		"pending": "summary", "offer_at": 0, "preflight": false, "preflight_at": 0,
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	row := store.IntakeRow{ID: "in_legacy", Connector: "feishu:bot", Conversation: "chat/legacy", Repo: "acme/app", Status: "processing", NextAt: 7, Data: data}
	if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.InsertIntake(row) }); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		stored, err := db.ReadIntake(t.Context(), "in_legacy")
		if err != nil {
			t.Fatal(err)
		}
		r, err := unpack(stored)
		if err != nil {
			t.Fatal(err)
		}
		if err := pack(&stored, r); err != nil {
			t.Fatal(err)
		}
		if err := db.Change(t.Context(), func(tx *store.Tx) error { return tx.SaveIntake(stored) }); err != nil {
			t.Fatal(err)
		}
	}
	stored, r := loadIntakeRecord(t, db, "in_legacy")
	if r.ApprovedID != "original" || r.ApprovedRevision != 1 || !r.validApproval() {
		t.Fatalf("legacy authorization lost: %+v", r)
	}
	if !hasCreateJournal(r) || !createJournalMatchesApproval(r) || r.CreateDispatchedAt != 5 {
		t.Fatalf("legacy in-flight create journal lost: %+v", r)
	}
	if len(r.Messages[0].Attachments) != 1 || r.Messages[0].Attachments[0].DataBase64 == "" {
		t.Fatalf("legacy embedded attachments lost: %+v", r.Messages[0])
	}
	if r.Messages[0].Sequence != 1 || r.Messages[1].Sequence != 2 {
		t.Fatalf("legacy messages must gain derived order: %+v", r.Messages)
	}
	if r.ScopeRevision != 0 || r.SpecRevision != 0 || r.UnanalyzedInputs != 0 || !r.Proposal.empty() {
		t.Fatalf("legacy record must not invent new state: %+v", r)
	}
	if bytes.Contains(stored.Data, []byte(`"data_base64":"bm90ZQ=="`)) != true {
		t.Fatal("stored bytes must keep the attachment payload")
	}
	_ = s
}
