package intake

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Deciding what a message means is the agent's job. Verify both the
// absence of eager authorization and the subsequent worker transition.
func confirmRecordedReply(t *testing.T, s *Service, id string) {
	t.Helper()
	row, r := loadIntakeRecord(t, s.DB, id)
	if r.Pending != pendingDiscussion || r.ApprovedID != "" {
		t.Fatal("text bypassed the agent")
	}
	m := r.Messages[len(r.Messages)-1]
	allowed, _ := discussionActions(r, row.Owner == "")
	if !slices.Contains(allowed, "confirm") {
		t.Fatalf("no confirm action: %v", allowed)
	}
	a := &recoveryAgent{results: []intakeagent.Result{{Action: "confirm", Intent: intakeagent.IntentComplete, Draft: summaryDraft(), DecisionMessageID: m.ID, DecisionSenderOpenID: m.Actor}}}
	if err := s.executeIntake(t.Context(), WorkerOptions{Agent: a, GitHub: &recoveryGitHub{}}, row, r); err != nil {
		t.Fatal(err)
	}
}

// offerConfirmation moves a freshly started Feishu session into
// awaiting_confirmation with a displayed scope offer, mirroring the persisted
// state that runDiscussion leaves behind after the agent restates scope.
func offerConfirmation(t *testing.T, s *Service, session Session, offerAt int64) int64 {
	t.Helper()
	row, _ := loadIntakeRecord(t, s.DB, session.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.UnanalyzedInputs = 0
		r.Status, r.DeliveryID, r.OfferAt = statusAwaitingConfirmation, "offer-1", offerAt
		r.Pending, r.Error, r.Attempts = "", "", 0
		r.Revision++
		r.Messages = append(r.Messages, Message{ID: "offer-1", Role: "assistant",
			Text: "范围如下……请核对以上范围，确认后回复「确认建单」。", SentAt: offerAt})
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return session.Revision + 1
}

// deliverConfirmation records the Feishu delivery receipt for the displayed
// offer. A non-empty feishuID is the platform message ID reported by the
// bridge on the delivered callback; a legacy bridge reports none.
func deliverConfirmation(t *testing.T, s *Service, session Session, deliveredAt int64, feishuID string) {
	t.Helper()
	in := Input{ID: "delivery/receipt-" + feishuID, Kind: "delivered", Actor: session.Origin.Requester,
		DeliveryID: "offer-1", DeliveredMessageID: feishuID, SentAt: deliveredAt}
	if _, err := s.Add(t.Context(), "", session.ID, in); err != nil {
		t.Fatal(err)
	}
}

// preservedAwaitingOffer asserts a rejected confirmation left the displayed
// scope and its delivery evidence untouched instead of silently downgrading
// the session to a new discussion round or upgrading the stale authorization.
func preservedAwaitingOffer(t *testing.T, db *store.Store, session Session, revision, deliveredAt int64, feishuID string) {
	t.Helper()
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation || r.Pending != "" || r.ApprovedID != "" || r.ApprovedRevision != 0 ||
		r.Revision != revision || r.DeliveredAt != deliveredAt || r.DeliveredMessageID != feishuID ||
		r.DeliveryID != "offer-1" || len(r.Messages) != 2 {
		t.Fatalf("pending scope not preserved after rejected confirmation: status=%s pending=%q approved=%q rev=%d delivered_at=%d anchor=%q messages=%d",
			r.Status, r.Pending, r.ApprovedID, r.Revision, r.DeliveredAt, r.DeliveredMessageID, len(r.Messages))
	}
}

// TestIntakeLegacyDeliveryReceiptUpgradeReplay reproduces the bridge-upgrade
// replay: the legacy bridge first records the delivered receipt without a
// platform anchor; the upgraded bridge re-reports the same deterministic event
// ID with an identical payload plus delivered_message_id before it forwards
// the user's quoted reply. The upgrade replay must adopt the anchor so the
// current prompt stays confirmable, while the receipt itself authorizes
// nothing.
func TestIntakeLegacyDeliveryReceiptUpgradeReplay(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	offerAt := nowMilli() - time.Second.Milliseconds()
	revision := offerConfirmation(t, s, session, offerAt)
	deliveredAt := offerAt + 100
	// Old-format receipt: same deterministic event ID the bridge derives from
	// the session and delivery, no platform anchor recorded.
	legacy := Input{ID: "stable-delivery-key", Kind: "delivered", Actor: session.Origin.Requester,
		DeliveryID: "offer-1", SentAt: deliveredAt}
	if _, err := s.Add(t.Context(), "", session.ID, legacy); err != nil {
		t.Fatalf("old bridge delivery: %v", err)
	}
	_, before := loadIntakeRecord(t, db, session.ID)
	if before.DeliveredMessageID != "" || before.DeliveredAt != deliveredAt || len(before.Messages) != 2 {
		t.Fatalf("legacy receipt misrecorded: anchor=%q delivered_at=%d messages=%d",
			before.DeliveredMessageID, before.DeliveredAt, len(before.Messages))
	}
	// Upgraded bridge re-reports the same receipt, same event ID, anchor added.
	upgrade := legacy
	upgrade.DeliveredMessageID = "om_current"
	if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
		t.Fatalf("same delivery from upgraded bridge blocks forwarding the user reply: %v", err)
	}
	_, enriched := loadIntakeRecord(t, db, session.ID)
	if enriched.DeliveredMessageID != "om_current" || enriched.DeliveredAt != deliveredAt ||
		enriched.Status != statusAwaitingConfirmation || enriched.ApprovedID != "" ||
		enriched.ApprovedRevision != 0 || enriched.Revision != revision || len(enriched.Messages) != 2 {
		t.Fatalf("upgrade replay mutated the session or lost the anchor: anchor=%q approved=%q rev=%d messages=%d",
			enriched.DeliveredMessageID, enriched.ApprovedID, enriched.Revision, len(enriched.Messages))
	}
	// The forwarded reply quotes the delivered prompt and must authorize.
	confirm := Input{ID: "requester-confirmation", Kind: "message", Actor: session.Origin.Requester,
		Text: "可以，就这么建", ParentMessageID: "om_current", SentAt: deliveredAt + 100}
	if _, err := s.Add(t.Context(), "", session.ID, confirm); err != nil {
		t.Fatalf("confirmation quoting the delivered prompt: %v", err)
	}
	confirmRecordedReply(t, s, session.ID)
	revision++
	_, after := loadIntakeRecord(t, db, session.ID)
	if after.Pending != pendingSummary || after.ApprovedID != confirm.ID ||
		after.ApprovedRevision != revision || after.Status != statusProcessing {
		t.Fatalf("confirmation failed to authorize the current offer: status=%s pending=%s approved=%s rev=%d",
			after.Status, after.Pending, after.ApprovedID, after.ApprovedRevision)
	}
}

// TestIntakeLegacyDeliveryUpgradeFixedQuoteAndIdempotentRepeats drives the
// fixed-phrase authorization through the upgraded receipt and pins the
// idempotency of repeated replays: the stored digest stays the legacy one, so
// redelivery of either receipt shape after the upgrade stays an inert replay,
// and an exact replay of the authorization never applies twice.
func TestIntakeLegacyDeliveryUpgradeFixedQuoteAndIdempotentRepeats(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	offerAt := nowMilli() - time.Second.Milliseconds()
	revision := offerConfirmation(t, s, session, offerAt)
	deliveredAt := offerAt + 100
	legacy := Input{ID: "stable-delivery-key", Kind: "delivered", Actor: session.Origin.Requester,
		DeliveryID: "offer-1", SentAt: deliveredAt}
	if _, err := s.Add(t.Context(), "", session.ID, legacy); err != nil {
		t.Fatalf("old bridge delivery: %v", err)
	}
	upgrade := legacy
	upgrade.DeliveredMessageID = "om_current"
	if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
		t.Fatalf("upgrade replay: %v", err)
	}
	// Repeats of both receipt shapes must stay idempotent and must not
	// produce transcript entries or authorization evidence.
	if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
		t.Fatalf("repeat of the upgrade replay: %v", err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, legacy); err != nil {
		t.Fatalf("legacy redelivery after the upgrade replay: %v", err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.DeliveredMessageID != "om_current" || r.DeliveredAt != deliveredAt || len(r.Messages) != 2 ||
		r.Status != statusAwaitingConfirmation || r.ApprovedID != "" || r.Revision != revision {
		t.Fatalf("receipt repeats mutated the session: anchor=%q messages=%d approved=%q rev=%d",
			r.DeliveredMessageID, len(r.Messages), r.ApprovedID, r.Revision)
	}
	// The fixed confirmation phrase quoting the delivered prompt authorizes.
	fixed := Input{ID: "fixed-quote", Kind: "confirm", Revision: revision, Actor: session.Origin.Requester,
		Text: "确认建单", ParentMessageID: "om_current", SentAt: deliveredAt + 100}
	if _, err := s.Add(t.Context(), "", session.ID, fixed); err != nil {
		t.Fatalf("fixed confirmation quoting the delivered prompt: %v", err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != fixed.ID || r.ApprovedRevision != revision || r.Pending != pendingSummary ||
		r.Status != statusProcessing || len(r.Messages) != 3 {
		t.Fatalf("fixed quote not authorized: approved=%s rev=%d pending=%s status=%s messages=%d",
			r.ApprovedID, r.ApprovedRevision, r.Pending, r.Status, len(r.Messages))
	}
	// Exact replay of the authorization stays idempotent.
	if _, err := s.Add(t.Context(), "", session.ID, fixed); err != nil {
		t.Fatalf("exact confirmation replay: %v", err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != fixed.ID || r.ApprovedRevision != revision || len(r.Messages) != 3 {
		t.Fatalf("confirmation replay mutated the session: approved=%s messages=%d",
			r.ApprovedID, len(r.Messages))
	}
}

// TestIntakeLegacyDeliveryUpgradeConflictMatrix pins the narrow bounds of the
// compatibility rule: it is bound to the delivered receipt kind only, never
// downgrades an anchor-bearing receipt to its legacy shape, never lets a
// repeated receipt replace recorded anchor evidence, and never lets a stale
// receipt attach to another offer, survive cancellation with effect, or
// re-authorize the displayed scope. The ordinary same-ID conflict stays exact
// for every other payload change.
func TestIntakeLegacyDeliveryUpgradeConflictMatrix(t *testing.T) {
	t.Run("same id with changed payload conflicts", func(t *testing.T) {
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		offerAt := nowMilli() - time.Second.Milliseconds()
		revision := offerConfirmation(t, s, session, offerAt)
		deliverConfirmation(t, s, session, offerAt+50, "")
		altered := Input{ID: "delivery/receipt-", Kind: "delivered", Actor: session.Origin.Requester,
			DeliveryID: "offer-1", DeliveredMessageID: "om_current", SentAt: offerAt + 999}
		if _, err := s.Add(t.Context(), "", session.ID, altered); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("genuine payload change under the recorded event id = %v", err)
		}
		preservedAwaitingOffer(t, db, session, revision, offerAt+50, "")
	})
	t.Run("anchor-bearing receipt does not downgrade to legacy", func(t *testing.T) {
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		offerAt := nowMilli() - time.Second.Milliseconds()
		revision := offerConfirmation(t, s, session, offerAt)
		deliverConfirmation(t, s, session, offerAt+50, "om_current")
		legacy := Input{ID: "delivery/receipt-om_current", Kind: "delivered", Actor: session.Origin.Requester,
			DeliveryID: "offer-1", SentAt: offerAt + 50}
		if _, err := s.Add(t.Context(), "", session.ID, legacy); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("legacy redelivery of an anchor-bearing receipt = %v", err)
		}
		preservedAwaitingOffer(t, db, session, revision, offerAt+50, "om_current")
	})
	t.Run("repeat with another anchor cannot replace recorded evidence", func(t *testing.T) {
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		offerAt := nowMilli() - time.Second.Milliseconds()
		revision := offerConfirmation(t, s, session, offerAt)
		legacy := Input{ID: "stable-delivery-key", Kind: "delivered", Actor: session.Origin.Requester,
			DeliveryID: "offer-1", SentAt: offerAt + 100}
		if _, err := s.Add(t.Context(), "", session.ID, legacy); err != nil {
			t.Fatal(err)
		}
		upgrade := legacy
		upgrade.DeliveredMessageID = "om_current"
		if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
			t.Fatal(err)
		}
		forged := legacy
		forged.DeliveredMessageID = "om_superseded"
		if _, err := s.Add(t.Context(), "", session.ID, forged); err != nil {
			t.Fatalf("repeat of a recorded receipt with another anchor: %v", err)
		}
		_, r := loadIntakeRecord(t, db, session.ID)
		if r.DeliveredMessageID != "om_current" || r.Status != statusAwaitingConfirmation ||
			r.ApprovedID != "" || r.Revision != revision {
			t.Fatalf("recorded anchor evidence was replaced: anchor=%q status=%s approved=%q",
				r.DeliveredMessageID, r.Status, r.ApprovedID)
		}
	})
	t.Run("stale receipt cannot attach to a newer offer", func(t *testing.T) {
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		offerAt := nowMilli() - time.Second.Milliseconds()
		firstRevision := offerConfirmation(t, s, session, offerAt)
		legacy := Input{ID: "stable-delivery-key", Kind: "delivered", Actor: session.Origin.Requester,
			DeliveryID: "offer-1", SentAt: offerAt + 100}
		if _, err := s.Add(t.Context(), "", session.ID, legacy); err != nil {
			t.Fatal(err)
		}
		upgrade := legacy
		upgrade.DeliveredMessageID = "om_current"
		if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
			t.Fatal(err)
		}
		// The first offer is consumed by an ordinary discussion reply; a new
		// offer is displayed afterwards.
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "scope-change", Kind: "message",
			Actor: session.Origin.Requester, Text: "可以，标题改成「修复登录」", SentAt: offerAt + 200}); err != nil {
			t.Fatal(err)
		}
		// A new offer is displayed and its own delivery receipt records the
		// new anchor.
		secondRevision := firstRevision + 1
		row, _ := loadIntakeRecord(t, db, session.ID)
		if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
			r.UnanalyzedInputs = 0
			r.Status, r.DeliveryID, r.OfferAt = statusAwaitingConfirmation, "offer-2", offerAt+300
			r.Pending, r.Error, r.Attempts = "", "", 0
			r.Revision++
			secondRevision = r.Revision
			r.Messages = append(r.Messages, Message{ID: "offer-2", Role: "assistant",
				Text: "范围如下……请核对以上范围，确认后回复「确认建单」。", SentAt: offerAt + 300})
			row.NextAt = 0
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "delivery/receipt-om_new", Kind: "delivered",
			Actor: session.Origin.Requester, DeliveryID: "offer-2", DeliveredMessageID: "om_new",
			SentAt: offerAt + 350}); err != nil {
			t.Fatal(err)
		}
		// The upgraded bridge replays the stale offer-1 receipt; it must stay
		// an inert replay that neither errors the callback nor replaces the
		// active anchor of the newer offer.
		if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
			t.Fatalf("stale receipt replay must not error the callback: %v", err)
		}
		_, r := loadIntakeRecord(t, db, session.ID)
		if r.DeliveredMessageID != "om_new" || r.DeliveryID != "offer-2" || r.Status != statusAwaitingConfirmation ||
			r.Revision != secondRevision || r.ApprovedID != "" || len(r.Messages) != 4 {
			t.Fatalf("stale receipt attached to or mutated the newer offer: anchor=%q delivery=%q approved=%q rev=%d messages=%d",
				r.DeliveredMessageID, r.DeliveryID, r.ApprovedID, r.Revision, len(r.Messages))
		}
		// The stale anchor cannot authorize the current offer either.
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "stale-quote", Kind: "confirm", Revision: secondRevision,
			Actor: session.Origin.Requester, Text: "确认建单", ParentMessageID: "om_current",
			SentAt: offerAt + 400}); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale quote authorized the newer offer = %v", err)
		}
		_, r = loadIntakeRecord(t, db, session.ID)
		if r.Status != statusAwaitingConfirmation || r.ApprovedID != "" || r.Revision != secondRevision ||
			r.Pending != "" || r.DeliveredMessageID != "om_new" || len(r.Messages) != 4 {
			t.Fatalf("rejected stale quote mutated the newer offer: status=%s approved=%q rev=%d anchor=%q messages=%d",
				r.Status, r.ApprovedID, r.Revision, r.DeliveredMessageID, len(r.Messages))
		}
	})
	t.Run("stale receipt after cancellation is inert", func(t *testing.T) {
		db, _ := openIntakeStore(t)
		s := New(db, testResolve)
		session := seedFeishu(t, s, "acme/app", "chat/root", nil)
		offerAt := nowMilli() - time.Second.Milliseconds()
		revision := offerConfirmation(t, s, session, offerAt)
		legacy := Input{ID: "stable-delivery-key", Kind: "delivered", Actor: session.Origin.Requester,
			DeliveryID: "offer-1", SentAt: offerAt + 100}
		if _, err := s.Add(t.Context(), "", session.ID, legacy); err != nil {
			t.Fatal(err)
		}
		upgrade := legacy
		upgrade.DeliveredMessageID = "om_current"
		if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "user-cancel", Kind: "cancel", Revision: revision,
			Actor: session.Origin.Requester, Text: "取消", SentAt: offerAt + 200}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(t.Context(), "", session.ID, upgrade); err != nil {
			t.Fatalf("stale receipt replay after cancellation: %v", err)
		}
		_, r := loadIntakeRecord(t, db, session.ID)
		if r.Status != statusCancelled || r.DeliveredMessageID != "" || r.ApprovedID != "" ||
			r.Revision != revision || len(r.Messages) != 2 {
			t.Fatalf("stale receipt resurrected the cancelled offer: status=%s anchor=%q approved=%q messages=%d",
				r.Status, r.DeliveredMessageID, r.ApprovedID, len(r.Messages))
		}
	})
}

func TestIntakeNaturalLanguageConfirmsDeliveredScope(t *testing.T) {
	for _, text := range []string{
		"可以，就这么建",
		"可以，就这么建吧",
		"可以就这么建",
		"可以，就按这个范围建单",
		"好的，按以上范围创建 issue",
		"同意，按这个范围建单",
		"行，那就按刚才说的建",
		"没问题，就这么建，谢谢",
		"可以，确认建单",
	} {
		t.Run(text, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := seedFeishu(t, s, "acme/app", "chat/root", nil)
			offerAt := nowMilli() - 100
			revision := offerConfirmation(t, s, session, offerAt)
			deliverConfirmation(t, s, session, offerAt+50, "om_current")
			confirm := Input{ID: "nl-confirm", Kind: "message", Actor: session.Origin.Requester,
				Text: text, SentAt: offerAt + 60}
			if _, err := s.Add(t.Context(), "", session.ID, confirm); err != nil {
				t.Fatalf("natural-language confirmation %q: %v", text, err)
			}
			confirmRecordedReply(t, s, session.ID)
			revision++
			_, r := loadIntakeRecord(t, db, session.ID)
			if r.ApprovedID != confirm.ID || r.ApprovedRevision != revision || r.Pending != pendingSummary ||
				r.Status != statusProcessing {
				t.Fatalf("approval not recorded for %q: approved=%s pending=%s status=%s", text, r.ApprovedID, r.Pending, r.Status)
			}
			last := r.Messages[len(r.Messages)-1]
			if last.ID != confirm.ID || last.Text != text || last.Actor != session.Origin.Requester {
				t.Fatalf("natural-language approval text rewritten: %+v", last)
			}
			if r.DeliveryID != "" {
				t.Fatalf("consumed offer not cleared: delivery=%q", r.DeliveryID)
			}
		})
	}
}

func TestIntakeAmbiguousAndConditionalRepliesStayDiscussion(t *testing.T) {
	for _, text := range []string{
		"收到",
		"我看看",
		"可以，但再加一项",
		"可以，不过先等等",
		"可以，标题改成「修复登录」",
	} {
		t.Run(text, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := seedFeishu(t, s, "acme/app", "chat/root", nil)
			offerAt := nowMilli() - 100
			revision := offerConfirmation(t, s, session, offerAt)
			deliverConfirmation(t, s, session, offerAt+50, "om_current")
			in := Input{ID: "reply", Kind: "message", Actor: session.Origin.Requester,
				Text: text, SentAt: offerAt + 60}
			if _, err := s.Add(t.Context(), "", session.ID, in); err != nil {
				t.Fatalf("ambiguous reply must stay ordinary discussion: %v", err)
			}
			_, r := loadIntakeRecord(t, db, session.ID)
			if r.ApprovedID != "" || r.Pending != pendingDiscussion || r.Status != statusProcessing || r.Revision <= revision {
				t.Fatalf("ambiguous reply authorized creation or left no discussion: approved=%q pending=%s status=%s",
					r.ApprovedID, r.Pending, r.Status)
			}
			if r.DeliveredAt != 0 || r.DeliveredMessageID != "" {
				t.Fatalf("cleared offer evidence survived discussion: delivered_at=%d anchor=%q", r.DeliveredAt, r.DeliveredMessageID)
			}
		})
	}
}

func TestIntakeConfirmationGatesRejectWithoutAuthorization(t *testing.T) {
	const natural = "可以，就这么建"
	cases := []struct {
		name      string
		id        string
		text      string
		delivered bool
		stamp     func(offerAt int64) int64
		actor     string
	}{
		{"natural language before delivery", "gate-undelivered-nl", natural, false, func(offerAt int64) int64 { return offerAt + 60 }, "requester"},
		{"fixed phrase before delivery", "gate-undelivered-fixed", "确认建单", false, func(offerAt int64) int64 { return offerAt + 60 }, "requester"},
		{"natural language with stale sent time", "gate-stale-nl", natural, true, func(offerAt int64) int64 { return offerAt + 40 }, "requester"},
		{"fixed phrase with stale sent time", "gate-stale-fixed", "确认建单", true, func(offerAt int64) int64 { return offerAt + 40 }, "requester"},
		{"natural language from another speaker", "gate-foreign-nl", natural, true, func(offerAt int64) int64 { return offerAt + 60 }, "other"},
		{"fixed phrase from another speaker", "gate-foreign-fixed", "确认建单", true, func(offerAt int64) int64 { return offerAt + 60 }, "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := seedFeishu(t, s, "acme/app", "chat/root", nil)
			offerAt := nowMilli() - 100
			revision := offerConfirmation(t, s, session, offerAt)
			deliveredAt := offerAt + 50
			anchor := ""
			if tc.delivered {
				deliverConfirmation(t, s, session, deliveredAt, "om_current")
				anchor = "om_current"
			}
			in := Input{ID: tc.id, Kind: "confirm", Revision: revision, Actor: tc.actor,
				Text: tc.text, SentAt: tc.stamp(offerAt)}
			if _, err := s.Add(t.Context(), "", session.ID, in); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("rejected confirmation gate %q = %v", tc.name, err)
			}
			if tc.delivered {
				preservedAwaitingOffer(t, db, session, revision, deliveredAt, anchor)
			} else {
				preservedAwaitingOffer(t, db, session, revision, 0, "")
			}
		})
	}
}

func TestIntakeQuoteOfNoncurrentPromptCannotAuthorize(t *testing.T) {
	for _, text := range []string{"确认建单", "可以，就这么建"} {
		t.Run(text, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := seedFeishu(t, s, "acme/app", "chat/root", nil)
			offerAt := nowMilli() - 100
			revision := offerConfirmation(t, s, session, offerAt)
			deliveredAt := offerAt + 50
			deliverConfirmation(t, s, session, deliveredAt, "om_current")
			// An explicit reply anchored to any other message (an older
			// prompt, an unrelated message, or an unverifiable anchor when
			// the current prompt has no recorded platform ID) cannot
			// authorize the displayed scope.
			for _, parent := range []string{"om_superseded", "om_unrelated"} {
				in := Input{ID: "quote-" + parent, Kind: "confirm", Revision: revision, Actor: session.Origin.Requester,
					Text: text, ParentMessageID: parent, SentAt: deliveredAt + 10}
				if _, err := s.Add(t.Context(), "", session.ID, in); !errors.Is(err, store.ErrConflict) {
					t.Fatalf("quote of noncurrent prompt %q authorized: %v", parent, err)
				}
				preservedAwaitingOffer(t, db, session, revision, deliveredAt, "om_current")
			}
		})
	}
	// Legacy delivered receipt without a platform message ID: ordinary
	// same-thread replies keep working, but an explicit anchor is unverifiable
	// and must not authorize.
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	offerAt := nowMilli() - 100
	offerConfirmation(t, s, session, offerAt)
	deliverConfirmation(t, s, session, offerAt+50, "")
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "legacy-fixed", Kind: "message",
		Actor: session.Origin.Requester, Text: "确认建单", SentAt: offerAt + 60}); err != nil {
		t.Fatalf("legacy fixed confirmation without parent: %v", err)
	}
	confirmRecordedReply(t, s, session.ID)

	_, r := loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != "legacy-fixed" || r.Pending != pendingSummary {
		t.Fatalf("legacy fixed confirmation broke: %+v", r)
	}
}

func TestIntakeQuoteOfCurrentPromptAuthorizes(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"fixed phrase quotes current prompt", "确认建单"},
		{"natural language quotes current prompt", "可以，就这么建"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			session := seedFeishu(t, s, "acme/app", "chat/root", nil)
			offerAt := nowMilli() - 100
			revision := offerConfirmation(t, s, session, offerAt)
			deliverConfirmation(t, s, session, offerAt+50, "om_current")
			_, delivered := loadIntakeRecord(t, db, session.ID)
			if delivered.DeliveredMessageID != "om_current" {
				t.Fatalf("delivered receipt did not record the prompt anchor: %q", delivered.DeliveredMessageID)
			}
			in := Input{ID: "quote-current", Kind: "message", Actor: session.Origin.Requester,
				Text: tc.text, ParentMessageID: "om_current", SentAt: offerAt + 60}
			if _, err := s.Add(t.Context(), "", session.ID, in); err != nil {
				t.Fatalf("explicit reply to the current prompt: %v", err)
			}
			confirmRecordedReply(t, s, session.ID)
			revision++
			_, r := loadIntakeRecord(t, db, session.ID)
			if r.ApprovedID != in.ID || r.ApprovedRevision != revision || r.Pending != pendingSummary {
				t.Fatalf("current-prompt quote not authorized: %+v", r)
			}
		})
	}
}

func TestIntakeConfirmationIdempotencyAndRepeats(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	offerAt := nowMilli() - 100
	offerConfirmation(t, s, session, offerAt)
	deliverConfirmation(t, s, session, offerAt+50, "om_current")
	confirm := Input{ID: "nl-confirm", Kind: "message", Actor: session.Origin.Requester,
		Text: "可以，就这么建", SentAt: offerAt + 60}
	first, err := s.Add(t.Context(), "", session.ID, confirm)
	if err != nil {
		t.Fatal(err)
	}
	confirmRecordedReply(t, s, session.ID)
	// Exact replay returns the recorded state without applying again.
	replay, err := s.Add(t.Context(), "", session.ID, confirm)
	if err != nil || replay.Revision != first.Revision || replay.IssueKey != first.IssueKey {
		t.Fatalf("exact replay diverged: %v", err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != confirm.ID || len(r.Messages) != 3 {
		t.Fatalf("replay mutated the session: approved=%s messages=%d", r.ApprovedID, len(r.Messages))
	}
	// A second, distinct confirmation attempt while the decision is no longer
	// waiting cannot re-authorize.
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "fixed-again", Kind: "confirm", Revision: r.Revision,
		Actor: session.Origin.Requester, Text: "确认建单", ParentMessageID: "om_current",
		SentAt: offerAt + 70}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("repeat confirmation while processing = %v", err)
	}
	preserved := r
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != preserved.ApprovedID || r.Revision != preserved.Revision {
		t.Fatalf("rejected repeat mutated the session: %+v", r)
	}
}

func TestIntakeWebConfirmationKeepsStructuredAction(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	started, err := s.Start(t.Context(), "web:1", "web-confirm", Create{Repo: "acme/app",
		Input: Input{ID: "web-original", Kind: "message", Text: "给任务列表加项目筛选"}})
	if err != nil {
		t.Fatal(err)
	}
	row, _ := loadIntakeRecord(t, db, started.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.UnanalyzedInputs = 0
		r.Status, r.DeliveryID, r.OfferAt = statusAwaitingConfirmation, "assistant:2", nowMilli()-100
		r.Revision++
		r.Messages = append(r.Messages, Message{ID: "assistant:2", Role: "assistant",
			Text: "请核对以上范围，确认后回复「确认建单」。", SentAt: nowMilli() - 100})
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The web console keeps using the structured confirm action, which needs
	// no channel delivery evidence.
	if _, err := s.Add(t.Context(), "web:1", started.ID, Input{ID: "web-confirm", Kind: "confirm",
		Revision: started.Revision + 1}); err != nil {
		t.Fatalf("structured web confirmation: %v", err)
	}
	_, r := loadIntakeRecord(t, db, started.ID)
	if r.ApprovedID != "web-confirm" || r.Pending != pendingSummary || r.validApproval() != true {
		t.Fatalf("structured web confirmation broken: %+v valid=%t", r, r.validApproval())
	}
	// Web text must wait for the model, just like channel messages.
	db2, _ := openIntakeStore(t)
	s2 := New(db2, testResolve)
	started2, err := s2.Start(t.Context(), "web:2", "web-typed", Create{Repo: "acme/app",
		Input: Input{ID: "web-original-2", Kind: "message", Text: "给任务列表加项目筛选"}})
	if err != nil {
		t.Fatal(err)
	}
	row, _ = loadIntakeRecord(t, db2, started2.ID)
	if _, err := s2.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.UnanalyzedInputs = 0
		r.Status, r.DeliveryID, r.OfferAt = statusAwaitingConfirmation, "assistant:2", nowMilli()-100
		r.Revision++
		r.Messages = append(r.Messages, Message{ID: "assistant:2", Role: "assistant",
			Text: "请核对以上范围，确认后回复「确认建单」。", SentAt: nowMilli() - 100})
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Add(t.Context(), "web:2", started2.ID, Input{ID: "web-typed-confirm", Kind: "message",
		Text: "可以，就这么建"}); err != nil {
		t.Fatalf("typed web text must stay discussion: %v", err)
	}
	_, r = loadIntakeRecord(t, db2, started2.ID)
	if r.ApprovedID != "" || r.Pending != pendingDiscussion {
		t.Fatalf("typed web text authorized creation: approved=%q pending=%s", r.ApprovedID, r.Pending)
	}
	confirmRecordedReply(t, s2, started2.ID)
	_, r = loadIntakeRecord(t, db2, started2.ID)
	if r.ApprovedID != "web-typed-confirm" || !r.validApproval() {
		t.Fatal("web chat confirmation was not applied")
	}
}

// Neither legacy examples nor follow-ups can select a command by spelling.
func TestAllConfirmationPhrasingsReachAgentIntact(t *testing.T) {
	accept := []string{
		// Required acceptance phrasing and its immediate family.
		"可以，就这么建",
		"可以，就这么建",
		"可以，就这么建吧",
		"可以就这么建",
		"可以！就这么建",
		"可以，就这么建，谢谢",
		"嗯，可以，就这么建",
		"好的，就这么建",
		"同意，按这个范围建单",
		"行，那就这么建",
		"没问题，就这么建",
		// Scope-anchored directives, with or without an affirmative head.
		"好的，就按这个范围建单",
		"按这个范围建",
		"就这么建",
		"就按刚才说的建",
		"行，那就按刚才说的建",
		"按你说的建",
		"好的，麻烦按这个范围建",
		"可以，建这个",
		"就建这个吧",
		// Bare imperatives only count next to an affirmative head.
		"好的，直接建",
		"可以，帮我建一下",
		"可以，确认建单",
		"好的，确认",
		// Bounded English parallels.
		"ok, create it",
		"Yes, create it as proposed",
		"sure, please create the issue",
	}
	reject := []string{
		// Acknowledgements and bare affirmations are ambiguous.
		"收到",
		"我看看",
		"嗯",
		"好",
		"可以",
		"确认",
		"建吧",
		"收到，谢谢",
		"好的，我看看",
		// Conditions, scope changes and deferrals stay in discussion.
		"可以，但再加一项",
		"可以，不过先等等",
		"可以，先等等",
		"可以，标题改成「修复登录」",
		"可以，换个分支再建",
		"可以，等其他负责人确认后建",
		"可以，就这么建，另外加一条说明",
		// Interrogatives are not approvals.
		"可以，你说怎么建",
		"可以，就这么建？",
		"可以，就这么建吗",
		// Indirect or non-creation phrasing.
		"好的，就这样",
		"就这么定",
		// A scope reference with generic 执行/办 is ambiguous between
		// authorizing the Issue and doing the work.
		"按以上执行",
		"可以，按这个办",
		"同意，就这么办",
		"就这么办",
		// Decorated or padded replies are ordinary discussion.
		"可以，就这么建666",
		strings.Repeat("可以，", 30) + "就这么建",
	}
	for _, text := range append(accept, reject...) {
		r := record{Session: Session{Origin: &Origin{Connector: "feishu:bot", Requester: "owner"}, Status: statusAwaitingConfirmation, DeliveryID: "proposal", Revision: 2}, OfferAt: 1, DeliveredAt: 2}
		row := store.IntakeRow{}
		if err := applyInput(&r, &row, Input{ID: "msg", Actor: "owner", Text: text, Kind: "message", SentAt: 3}, true); err != nil {
			t.Fatal(text, err)
		}
		if r.Pending != pendingDiscussion || r.ApprovedID != "" || len(r.Messages) != 1 || r.Messages[0].Text != text || r.Proposal.DeliveryID != "proposal" {
			t.Fatalf("message routed or lost before agent: %q", text)
		}
	}
}

// TestIntakeConfirmationWireFieldsDecodeAndDigestStable verifies the wire
// contract with the bridge through the same strict decoding the daemon HTTP
// API uses (DisallowUnknownFields), and keeps legacy payload digests stable.
func TestIntakeConfirmationWireFieldsDecodeAndDigestStable(t *testing.T) {
	decode := func(payload []byte) (Input, error) {
		var in Input
		dec := json.NewDecoder(bytes.NewReader(payload))
		dec.DisallowUnknownFields()
		return in, dec.Decode(&in)
	}
	delivered, err := decode([]byte(`{"id":"receipt","kind":"delivered","actor":"requester","delivery_id":"offer-1","delivered_message_id":"om_current","sent_at":123}`))
	if err != nil || delivered.DeliveredMessageID != "om_current" || delivered.DeliveryID != "offer-1" {
		t.Fatalf("delivered callback anchor did not decode: %+v %v", delivered, err)
	}
	quoted, err := decode([]byte(`{"id":"m2","kind":"message","actor":"requester","text":"可以，就这么建","parent_message_id":"om_current","sent_at":456}`))
	if err != nil || quoted.ParentMessageID != "om_current" {
		t.Fatalf("reply anchor did not decode: %+v %v", quoted, err)
	}
	legacy := Input{ID: "m1", Kind: "message", Actor: "requester", Text: "确认建单", SentAt: 42}
	if _, err := decode([]byte(`{"id":"m1","kind":"message","actor":"requester","text":"确认建单","sent_at":42}`)); err != nil {
		t.Fatalf("legacy payload rejected: %v", err)
	}
	encoded, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "parent_message_id") || strings.Contains(string(encoded), "delivered_message_id") {
		t.Fatalf("empty anchors are not omitted; legacy digests would change: %s", encoded)
	}
	if digest(legacy) != digest(Input{ID: "m1", Kind: "message", Actor: "requester", Text: "确认建单", SentAt: 42}) {
		t.Fatal("digest of a legacy-shaped payload is not stable")
	}
}

func TestOtherConnectorsDoNotBypassAgent(t *testing.T) {
	start := func(t *testing.T, s *Service, connector string) Session {
		t.Helper()
		session, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
			Connector: connector, Conversation: "chat/root", Requester: "requester",
		}, Input: Input{ID: "original-" + connector, Kind: "message", Text: "给任务列表加项目筛选"}})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := start(t, s, "other:bot")
	offerAt := nowMilli() - 100
	offerConfirmation(t, s, session, offerAt)
	deliverConfirmation(t, s, session, offerAt+50, "om_current")
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "nl-other", Kind: "message",
		Actor: session.Origin.Requester, Text: "可以，就这么建", SentAt: offerAt + 60}); err != nil {
		t.Fatalf("non-Feishu natural-language reply must stay discussion: %v", err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != "" || r.Pending != pendingDiscussion || r.Status != statusProcessing {
		t.Fatalf("non-Feishu natural-language reply authorized creation: approved=%q pending=%s status=%s",
			r.ApprovedID, r.Pending, r.Status)
	}
	// A former fixed phrase takes the same route.
	db2, _ := openIntakeStore(t)
	s2 := New(db2, testResolve)
	session2 := start(t, s2, "other:bot")
	offerAt2 := nowMilli() - 100
	offerConfirmation(t, s2, session2, offerAt2)
	deliverConfirmation(t, s2, session2, offerAt2+50, "om_current")
	if _, err := s2.Add(t.Context(), "", session2.ID, Input{ID: "fixed-other", Kind: "message",
		Actor: session2.Origin.Requester, Text: "确认建单", SentAt: offerAt2 + 60}); err != nil {
		t.Fatalf("fixed confirmation on another connector: %v", err)
	}
	_, r = loadIntakeRecord(t, db2, session2.ID)
	if r.ApprovedID != "" || r.Pending != pendingDiscussion || r.Status != statusProcessing {
		t.Fatalf("fixed phrase bypassed the agent on another connector: %+v", r)
	}
}
