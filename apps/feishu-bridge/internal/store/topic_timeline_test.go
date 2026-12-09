package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// topicTimelineSeed delivers one card anchor (om_card) and one visible text
// (om_text) into a bound topic through the real completion path, so the
// timeline rows carry the exact aliases the production delivery records.
func topicTimelineSeed(t *testing.T, ctx context.Context, db *Store) {
	t.Helper()
	if _, err := db.ReserveExternalBinding(ctx, Binding{
		IssueKey: "o/r#1", DaemonNodeID: "node", Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread",
	}, Outbox{Key: "test:root:o/r#1", Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}
	cardPayload := []byte(`{"reply_to":"om_root","intake_card":{"anchor":"execution-card:o/r#1","phase":"running","finished":false,"card_only":true}}`)
	rootPayload := []byte(`{"text":"root"}`)
	for _, item := range []Outbox{
		{Key: "test:root:o/r#1", Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: rootPayload, Root: true},
		{Key: "execution-card:o/r#1", Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: cardPayload},
		{Key: "execution-card:o/r#1/update/3", Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: cardPayload},
		{Key: "hint:ack", Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: []byte(`{"text":"已收到"}`)},
	} {
		if _, err := db.EnqueueOutbox(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CompleteOutbox(ctx, "test:root:o/r#1", "om_root", "ot_thread"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, "execution-card:o/r#1", "om_card"); err != nil {
		t.Fatal(err)
	}
	// The PATCH claim runs while the card still sits at the topic bottom;
	// its receipt must complete without recording a row: patching does not
	// move the anchor's timeline position. The hint lands afterwards and
	// becomes the below-card conversation the probes assert against.
	if claimed, err := db.BeginExecutionCardPatch(ctx, "execution-card:o/r#1/update/3", "om_card"); err != nil || !claimed {
		t.Fatalf("seed patch claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.CompleteOutbox(ctx, "execution-card:o/r#1/update/3", "om_card"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, "hint:ack", "om_text"); err != nil {
		t.Fatal(err)
	}
}

func TestTopicTimelineRecordsDeliveriesNotPatchReceipts(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	topicTimelineSeed(t, ctx, db)

	rows := topicTimelineRows(t, db)
	if len(rows) != 3 {
		t.Fatalf("timeline rows = %d (%v), want card + root + visible text", len(rows), rows)
	}
	card, text := rows["om_card"], rows["om_text"]
	if !card.card || text.card {
		t.Fatalf("card=%v text=%v, want card=1 and text=0", card.card, text.card)
	}
	if card.rootID != "om_root" || card.thread != "ot_thread" || text.rootID != "om_root" {
		t.Fatalf("aliases lost: card=%+v text=%+v", card, text)
	}
	if !(card.id < text.id) {
		t.Fatalf("hint must land below the card: card=%d text=%d", card.id, text.id)
	}
	// Repeated observation of the same message stays one row.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", MessageID: "om_text",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if got := len(topicTimelineRows(t, db)); got != 3 {
		t.Fatalf("replay duplicated a timeline row: %d", got)
	}
}

type timelineRow struct {
	id             int
	rootID, thread string
	card           bool
}

func topicTimelineRows(t *testing.T, db *Store) map[string]timelineRow {
	t.Helper()
	rows, err := db.db.Query("SELECT id, root_id, thread_id, message_id, card FROM topic_messages ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]timelineRow{}
	for rows.Next() {
		var row timelineRow
		var messageID string
		var card int
		if err := rows.Scan(&row.id, &row.rootID, &row.thread, &messageID, &card); err != nil {
			t.Fatal(err)
		}
		row.card = card == 1
		out[messageID] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func openTopicTimelineStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(t.TempDir() + "/bridge.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestTopicVisibleMessageBelowCardScopesAndAliases(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	topicTimelineSeed(t, ctx, db)
	const (
		bot, chat, root, thread, cardMessage = "bot", "oc_chat", "om_root", "ot_thread", "om_card"
	)

	deliveredAnchor := func() Outbox {
		anchor, err := db.OutboxItem(ctx, "execution-card:o/r#1")
		if err != nil {
			t.Fatal(err)
		}
		return anchor
	}

	// The delivered visible text sits below the card through either alias.
	for _, probe := range []struct{ name, root, thread string }{
		{"root alias", root, ""},
		{"thread alias", "", thread},
		{"both aliases", root, thread},
	} {
		below, err := db.TopicVisibleMessageBelowCard(ctx, bot, chat, probe.root, probe.thread, cardMessage, deliveredAnchor())
		if err != nil || !below {
			t.Fatalf("%s: below=%v err=%v", probe.name, below, err)
		}
	}

	// Reactions, checkpoints and patch rows are not messages: nothing else
	// was recorded, so removing the text clears the evidence.
	if _, err := db.db.Exec("DELETE FROM topic_messages WHERE message_id='om_text'"); err != nil { // golangci: db is *Store
		t.Fatal(err)
	}
	anchor := deliveredAnchor()
	below, err := db.TopicVisibleMessageBelowCard(ctx, bot, chat, root, thread, cardMessage, anchor)
	if err != nil || below {
		t.Fatalf("card-row-only topic reported visible conversation: %v %v", below, err)
	}

	// Unknown card message ids (pre-feature anchors) never invent evidence
	// while the fallback baseline stays in the future.
	futureAnchor := anchor
	futureAnchor.CreatedAt = time.Now().Add(time.Hour)
	below, err = db.TopicVisibleMessageBelowCard(ctx, bot, chat, root, thread, "om_unknown", futureAnchor)
	if err != nil || below {
		t.Fatalf("unknown card message invented evidence: %v %v", below, err)
	}

	// Other topics and other chats stay scoped out.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: bot, ChatID: chat, RootID: "om_other_root", MessageID: "om_other_text",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: bot, ChatID: "oc_other", RootID: root, MessageID: "om_other_chat_text",
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, bot, chat, root, thread, cardMessage, anchor)
	if err != nil || below {
		t.Fatalf("foreign topic or chat leaked into the timeline: %v %v", below, err)
	}

	// A card row after the card (a newer card) does not count as conversation.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: bot, ChatID: chat, RootID: root, ThreadID: thread, MessageID: "om_card_2", Card: true,
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, bot, chat, root, thread, cardMessage, anchor)
	if err != nil || below {
		t.Fatalf("card rows must never count as visible conversation: %v %v", below, err)
	}
	// A fresh visible row in the topic is below the card.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: bot, ChatID: chat, RootID: root, ThreadID: thread, MessageID: "om_fresh_text",
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, bot, chat, root, thread, cardMessage, anchor)
	if err != nil || !below {
		t.Fatalf("fresh visible row missed: %v %v", below, err)
	}
	// Re-anchoring the card at a later position (as a moved card would)
	// clears the evidence for the old position without touching the rows.
	if _, err := db.db.Exec("UPDATE topic_messages SET id = (SELECT MAX(id) + 50 FROM topic_messages) WHERE message_id = 'om_card'"); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, bot, chat, root, thread, cardMessage, anchor)
	if err != nil || below {
		t.Fatalf("older visible row counted as below the moved card: %v %v", below, err)
	}
}

func TestTopicVisibleMessageBelowCardQueryPlanIsIndexed(t *testing.T) {
	db := openTopicTimelineStore(t)
	for _, alias := range []string{"root_id", "thread_id"} {
		plan, err := explain(t, db, topicBelowQuery(alias), "bot", "oc_chat", "om_root", "bot", "om_card")
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "SCAN") {
			t.Fatalf("%s probe plan scans tables:\n%s", alias, joined)
		}
		if !strings.Contains(joined, "USING INDEX topic_message_"+strings.TrimSuffix(alias, "_id")) {
			t.Fatalf("%s probe plan misses its alias index:\n%s", alias, joined)
		}
		t.Logf("%s probe plan:\n  %s", alias, strings.Join(plan, "\n  "))
	}
	// The inbound acceptance-race supplement and the unknown-position
	// fallback walk their alias indexes with the same bounded shape.
	for _, tc := range []struct{ name, query string }{
		{"inbound supplement", topicBelowInboundQuery("root_id")},
		{"unknown-position fallback", topicBelowByTimeQuery("root_id")},
	} {
		plan, err := explain(t, db, tc.query, "bot", "oc_chat", "om_root", 0)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "SCAN") || !strings.Contains(joined, "topic_message_") {
			t.Fatalf("%s plan is not index-bound:\n%s", tc.name, joined)
		}
	}
	// The message-id position lookup is an exact unique-index hit.
	plan, err := explain(t, db, "SELECT id FROM topic_messages WHERE bot=? AND message_id=?", "bot", "om_card")
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(plan, "\n"); strings.Contains(joined, "SCAN") || !strings.Contains(joined, "topic_message_id") {
		t.Fatalf("position lookup plan misses the unique index:\n%s", strings.Join(plan, "\n"))
	}
}

func explain(t *testing.T, db *Store, query string, args ...any) ([]string, error) {
	t.Helper()
	rows, err := db.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, b, c, detail string
		if err := rows.Scan(&a, &b, &c, &detail); err != nil {
			return nil, err
		}
		out = append(out, detail)
	}
	return out, rows.Err()
}

func TestRecordTopicMessageValidation(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	if err := db.RecordTopicMessage(ctx, TopicMessage{Bot: "", ChatID: "c", MessageID: "m"}); err == nil {
		t.Fatal("missing bot accepted")
	}
	if err := db.RecordTopicMessage(ctx, TopicMessage{Bot: "b", ChatID: "", MessageID: "m"}); err == nil {
		t.Fatal("missing chat accepted")
	}
	if err := db.RecordTopicMessage(ctx, TopicMessage{Bot: "b", ChatID: "c", MessageID: ""}); err == nil {
		t.Fatal("missing message id accepted")
	}
}

// TestTopicBelowFallbackUsesDispatchBaseline covers the created-at fallback
// (issue #417 follow-up): anchors delivered before this table existed — or
// completed after an admission — have no recorded position, so their first
// dispatch attempt becomes the safe baseline and any visible message
// observed after it is below the card. Undelivered anchors invent nothing.
func TestTopicBelowFallbackUsesDispatchBaseline(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	legacy := Outbox{
		Key: "execution-card:o/r#1", Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1",
		Payload: []byte(`{"reply_to":"om_root","intake_card":{"anchor":"execution-card:o/r#1","phase":"running","finished":false,"card_only":true}}`),
	}
	if _, err := db.EnqueueOutbox(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.BeginOutbox(ctx, legacy.Key); err != nil || !eligible {
		t.Fatalf("begin legacy anchor: %v %v", eligible, err)
	}
	// A message observed before the dispatch attempt: recorded first so the
	// observation order matches its earlier instant.
	pre := anchor0(t, db, legacy.Key)
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root",
		MessageID: "om_pre_existing", CreatedAt: pre.FirstAttemptAt.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, legacy.Key, "om_legacy_card"); err != nil {
		t.Fatal(err)
	}
	anchor, err := db.OutboxItem(ctx, legacy.Key)
	if err != nil {
		t.Fatal(err)
	}
	if anchor.FirstAttemptAt.IsZero() {
		t.Fatal("baseline missing: BeginOutbox must stamp the dispatch attempt")
	}

	// The pre-existing message stays above the card by position.
	below, err := db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_legacy_card", anchor)
	if err != nil || below {
		t.Fatalf("pre-dispatch message counted as below: %v %v", below, err)
	}

	// Simulate a legacy anchor whose Feishu message predates this table:
	// the position is unknown, so the first dispatch attempt becomes the
	// baseline. The pre-existing message stays above it; a message observed
	// after the attempt is defensibly below.
	if _, err := db.db.Exec("DELETE FROM topic_messages WHERE message_id='om_legacy_card'"); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_legacy_card", anchor)
	if err != nil || below {
		t.Fatalf("legacy fallback counted a pre-attempt message as below: %v %v", below, err)
	}
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_post_upgrade", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_legacy_card", anchor)
	if err != nil || !below {
		t.Fatalf("post-upgrade conversation missed for a legacy anchor: %v %v", below, err)
	}

	// An anchor without a receipt was never posted: nothing is below it.
	undelivered := anchor
	undelivered.MessageID = ""
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "", undelivered)
	if err != nil || below {
		t.Fatalf("undelivered anchor invented evidence: %v %v", below, err)
	}
}

// TestTopicBelowWhenCompletionFollowsAdmission covers the acceptance race
// (issue #417 follow-up): an inbound admitted between the card's remote
// acceptance and its local completion gets a lower timeline id than the
// card even though it was observed after the dispatch attempt — the
// created-at baseline still places it below the card.
func TestTopicBelowWhenCompletionFollowsAdmission(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	legacy := Outbox{Key: "execution-card:o/r#1", Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1",
		Payload: []byte(`{"reply_to":"om_root","intake_card":{"anchor":"execution-card:o/r#1","phase":"running","finished":false,"card_only":true}}`)}
	if _, err := db.EnqueueOutbox(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.BeginOutbox(ctx, legacy.Key); err != nil || !eligible {
		t.Fatalf("begin: %v %v", eligible, err)
	}
	// The inbound is admitted while the POST is in flight.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_race_reply", Source: "inbound", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, legacy.Key, "om_race_card"); err != nil {
		t.Fatal(err)
	}
	// Checks read the anchor row fresh, after the receipt landed.
	anchor, err := db.OutboxItem(ctx, legacy.Key)
	if err != nil {
		t.Fatal(err)
	}
	below, err := db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_race_card", anchor)
	if err != nil || !below {
		t.Fatalf("admission during dispatch not accounted: %v %v", below, err)
	}
}

func anchor0(t *testing.T, db *Store, key string) Outbox {
	t.Helper()
	row, err := db.OutboxItem(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// TestTopicTimelineClassifiesIntakeCardCreatesAsVisible pins the recorder
// scope (issue #417 follow-up): only execution-card anchor creations hold a
// timeline position; ordinary Intake card creates, attention text and
// non-message receipts (reactions) classify as visible or stay absent.
func TestTopicTimelineClassifiesIntakeCardCreatesAsVisible(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	if _, err := db.ReserveExternalBinding(ctx, Binding{
		IssueKey: "o/r#1", DaemonNodeID: "node", Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread",
	}, Outbox{Key: "test:root:o/r#1", Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}
	intakeAnchor := "notice:intake:x:card:m"
	rows := []Outbox{
		{Key: intakeAnchor, Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_root", ThreadID: "ot_thread",
			IssueKey: "o/r#1", Payload: []byte(`{"reply_to":"om_root","intake_card":{"anchor":"` + intakeAnchor + `","phase":"intake"}}`)},
		{Key: intakeAnchor + "/update/2", Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_root", ThreadID: "ot_thread",
			IssueKey: "o/r#1", Payload: []byte(`{"reply_to":"om_root","intake_card":{"anchor":"` + intakeAnchor + `","phase":"intake"}}`)},
		{Key: "react:ok", Bot: "bot", ChatID: "oc_chat", Payload: []byte(`{"reaction":"OK"}`)},
	}
	for _, item := range rows {
		if _, err := db.EnqueueOutbox(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CompleteOutbox(ctx, intakeAnchor, "om_intake_card"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, intakeAnchor+"/update/2", "om_intake_card"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, "react:ok", ""); err != nil {
		t.Fatal(err)
	}
	var got []struct {
		messageID string
		card      int
	}
	queryRows, err := db.db.Query("SELECT message_id, card FROM topic_messages ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer queryRows.Close()
	for queryRows.Next() {
		var mid string
		var card int
		if err := queryRows.Scan(&mid, &card); err != nil {
			t.Fatal(err)
		}
		got = append(got, struct {
			messageID string
			card      int
		}{mid, card})
	}
	if err := queryRows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].messageID != "om_intake_card" || got[0].card != 0 {
		t.Fatalf("intake create / patch receipt / reaction classification = %+v, want one visible intake create", got)
	}
}

// createReceiptAnchor is the F2 ordering fixture (issue #417 review): an
// anchor whose create completes through CompleteOutboxCreate so its
// timeline row carries the Feishu server creation timestamp the response
// provided.
func createReceiptAnchor(t *testing.T, ctx context.Context, db *Store, key, messageID string, sentAtMS int64) Outbox {
	t.Helper()
	payload := []byte(`{"reply_to":"om_root","intake_card":{"anchor":"` + key + `","phase":"running","finished":false,"card_only":true}}`)
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: key, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.BeginOutbox(ctx, key); err != nil || !eligible {
		t.Fatalf("begin anchor: %v %v", eligible, err)
	}
	if err := db.CompleteOutboxCreate(ctx, key, messageID, "ot_thread", sentAtMS); err != nil {
		t.Fatal(err)
	}
	anchor, err := db.OutboxItem(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return anchor
}

// TestTopicBelowServerCreationFactsDecideOrdering pins the authoritative
// ordering supplement: with the card's server creation time and the inbound
// message's own, the comparison is definitive in both directions and in
// both observation orders. A message the server created between a failed
// attempt and the successful retry that delivered the card stays ABOVE it
// (a lower timeline id no longer forces a bottom card), a message created
// after the card is below even when its admission landed before the
// completion, and a delayed callback that arrives after the completion can
// no longer freeze the card for a message the server created before it.
func TestTopicBelowServerCreationFactsDecideOrdering(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	base := time.Now().Add(-time.Hour)
	belowCutoff := base.Add(time.Minute)
	beforeCard := base.Add(2 * time.Minute)
	afterCard := base.Add(4 * time.Minute)
	// Admission-only legacy row, recorded before the card row (a lower id),
	// created before the card: above by server facts.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_before_card", Source: "inbound",
		CreatedAt: beforeCard, RemoteCreatedAt: beforeCard,
	}); err != nil {
		t.Fatal(err)
	}
	anchor := createReceiptAnchor(t, ctx, db, "execution-card:o/r#1", "om_server_card", beforeCard.Add(time.Minute).UnixMilli())

	// Phase 1 — only above-card messages present: the authoritative early
	// row (lower id) and a delayed callback recorded AFTER the card's
	// completion (higher id) for a message the server also created BEFORE
	// the card. Observation order alone would freeze the card for the
	// delayed row; the server comparison keeps both above.
	below, err := db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_server_card", anchor)
	if err != nil || below {
		t.Fatalf("authoritative early message counted as below: %v %v", below, err)
	}
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_delayed_early", Source: "inbound",
		CreatedAt: time.Now(), RemoteCreatedAt: belowCutoff,
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_server_card", anchor)
	if err != nil || below {
		t.Fatalf("delayed callback for a message the server created before the card still froze the card: %v %v", below, err)
	}

	// Phase 2 — genuinely-below messages in both observation orders: an
	// early-admitted row (lower id) and a delayed callback (higher id), both
	// created after the card by server facts. Both must count as below.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_after_card", Source: "inbound",
		CreatedAt: belowCutoff, RemoteCreatedAt: afterCard,
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_server_card", anchor)
	if err != nil || !below {
		t.Fatalf("message created after the card not accounted below: %v %v", below, err)
	}
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_delayed_late", Source: "inbound",
		CreatedAt: time.Now(), RemoteCreatedAt: afterCard,
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_server_card", anchor)
	if err != nil || !below {
		t.Fatalf("delayed callback for a message created after the card lost the below evidence: %v %v", below, err)
	}

	// Phase 3 — removing the genuinely-below messages clears the evidence:
	// the earlier server creation keeps the remaining messages above the
	// card even though a failed attempt preceded their admission.
	if _, err := db.db.Exec("DELETE FROM topic_messages WHERE message_id IN ('om_after_card','om_delayed_late')"); err != nil { // golangci: db is *Store
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_server_card", anchor)
	if err != nil || below {
		t.Fatalf("message created before the retry's card counted as below: %v %v", below, err)
	}
}

// TestTopicBelowMissingServerFactsStayConservative pins the compatibility
// boundary: rows without their own server fact and receipts without a
// create_time keep the conservative dispatch baseline — an admission at or
// after the first attempt counts as below even though the ordering is
// genuinely unprovable. The topic_messages.created_at column keeps its
// local observation semantics; remote_created_at stays 0 for both sides.
func TestTopicBelowMissingServerFactsStayConservative(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	legacy := Outbox{Key: "execution-card:o/r#1", Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1",
		Payload: []byte(`{"reply_to":"om_root","intake_card":{"anchor":"execution-card:o/r#1","phase":"running","finished":false,"card_only":true}}`)}
	if _, err := db.EnqueueOutbox(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.BeginOutbox(ctx, legacy.Key); err != nil || !eligible {
		t.Fatalf("begin: %v %v", eligible, err)
	}
	// Admitted while the failed first POST was in flight, with no usable
	// CreateTime on either side.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_no_fact", Source: "inbound", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, legacy.Key, "om_plain_card"); err != nil {
		t.Fatal(err)
	}
	anchor, err := db.OutboxItem(ctx, legacy.Key)
	if err != nil {
		t.Fatal(err)
	}
	below, err := db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_plain_card", anchor)
	if err != nil || !below {
		t.Fatalf("conservative baseline changed for factless rows: %v %v", below, err)
	}
	// A message with a server fact above a factless card keeps the same
	// conservative direction: the server time is comparable to nothing, so
	// the dispatch baseline decides.
	if err := db.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_fact_no_card_fact", Source: "inbound",
		CreatedAt: time.Now().Add(-time.Hour), RemoteCreatedAt: time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	below, err = db.TopicVisibleMessageBelowCard(ctx, "bot", "oc_chat", "om_root", "ot_thread", "om_plain_card", anchor)
	if err != nil || !below {
		t.Fatalf("server fact without a card fact must keep the baseline: %v %v", below, err)
	}
}

// TestTopicBelowQueryPlansStayIndexBound pins the probe plans of the
// authoritative supplements: both walk the same covering alias indexes as
// the originals, with no table scan and no per-row extraction.
func TestTopicBelowQueryPlansStayIndexBound(t *testing.T) {
	db := openTopicTimelineStore(t)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"server-fact supplement", topicBelowInboundServerQuery("root_id"), []any{"bot", "oc_chat", "om_root", 0}},
		{"admission-only supplement", topicBelowInboundAdmissionQuery("thread_id"), []any{"bot", "oc_chat", "om_root", 0}},
		{"legacy all-inbound supplement", topicBelowInboundQuery("root_id"), []any{"bot", "oc_chat", "om_root", 0}},
		{"unknown-position fallback", topicBelowByTimeQuery("thread_id"), []any{"bot", "oc_chat", "om_root", 0}},
		{"observation order beside server facts", topicBelowObservedQuery("root_id"), []any{"bot", "oc_chat", "om_root", "bot", "om_card"}},
	} {
		plan, err := explain(t, db, tc.query, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "SCAN") || !strings.Contains(joined, "topic_message_") {
			t.Fatalf("%s plan is not index-bound:\n%s", tc.name, joined)
		}
		t.Logf("%s plan:\n  %s", tc.name, strings.Join(plan, "\n  "))
	}
	// The position lookup now also reads the server creation fact and stays
	// an exact unique-index hit.
	plan, err := explain(t, db, "SELECT id, remote_created_at FROM topic_messages WHERE bot=? AND message_id=?", "bot", "om_card")
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(plan, "\n"); strings.Contains(joined, "SCAN") || !strings.Contains(joined, "topic_message_id") {
		t.Fatalf("position lookup plan misses the unique index:\n%s", joined)
	}
}

// TestTopicTimelineColumnMigrationIsAdditive pins the upgrade path of the
// remote_created_at column (issue #417 review): a database written by a
// binary before the column existed reopens with the column present, legacy
// rows keep 0 (local observation semantics, no backfill), and new rows can
// carry the server fact beside untouched rows.
func TestTopicTimelineColumnMigrationIsAdditive(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/legacy.sqlite"
	{
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		// Reproduce a pre-column database: recreate the table with the old
		// shape and one legacy row, stamped at the current version.
		if _, err := db.db.Exec("DROP TABLE topic_messages"); err != nil { // golangci: db is *Store
			t.Fatal(err)
		}
		if _, err := db.db.Exec(`CREATE TABLE topic_messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	root_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL,
	card INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec("INSERT INTO topic_messages (bot,chat_id,root_id,thread_id,message_id,card,source,created_at)" +
			" VALUES ('bot','oc_chat','om_root','ot_thread','om_legacy_row',0,'inbound',12345)"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen with the additive column: %v", err)
	}
	defer reopened.Close()
	var remote int64
	if err := reopened.db.QueryRow("SELECT remote_created_at FROM topic_messages WHERE message_id='om_legacy_row'").Scan(&remote); err != nil || remote != 0 {
		t.Fatalf("legacy row remote_created_at = %d (%v), want the untouched default 0", remote, err)
	}
	if err := reopened.RecordTopicMessage(ctx, TopicMessage{
		Bot: "bot", ChatID: "oc_chat", RootID: "om_root", ThreadID: "ot_thread",
		MessageID: "om_new_row", Source: "inbound",
		CreatedAt: time.UnixMilli(6789), RemoteCreatedAt: time.UnixMilli(4321),
	}); err != nil {
		t.Fatal(err)
	}
	var localAt, remoteAt int64
	if err := reopened.db.QueryRow("SELECT created_at, remote_created_at FROM topic_messages WHERE message_id='om_new_row'").Scan(&localAt, &remoteAt); err != nil {
		t.Fatal(err)
	}
	if localAt != 6789 || remoteAt != 4321 {
		t.Fatalf("new row facts = (local %d, remote %d), want (6789, 4321)", localAt, remoteAt)
	}
}
