package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const (
	intakePlanBot    = "plan-bot"
	intakePlanChat   = "oc_plan"
	intakePlanRoot   = "om_plan"
	intakePlanTarget = "om_plan_card"
	intakePlanID     = "in_plan"
	intakePlanPrefix = intakeCardKeyPrefix + intakePlanID + ":card:"
	intakePlanAnchor = intakePlanPrefix + "om_through"
	intakePlanRows   = 6000
)

func seedIntakePlanExecutionRows(t *testing.T, db *Store) {
	t.Helper()
	_, err := db.db.ExecContext(t.Context(), `
		WITH RECURSIVE seed(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seed WHERE n<?)
		INSERT INTO outbox(key, bot, chat_id, root_message_id, payload, status, message_id, created_at)
		SELECT 'execution-card:plan-'||n||'/update/1', ?, ?, ?,
			CAST(json_object('reply_to', ?, 'execution_card_patch_message_id', ?,
				'intake_card', json_object('anchor', 'execution-card:plan-'||n, 'phase', 'running', 'finished', 1)) AS BLOB),
			CASE n%3 WHEN 0 THEN 'pending' WHEN 1 THEN 'parked' ELSE 'sent' END, ?, 1 FROM seed`,
		intakePlanRows, intakePlanBot, intakePlanChat, intakePlanRoot, intakePlanRoot, intakePlanTarget, intakePlanTarget)
	if err != nil {
		t.Fatal(err)
	}
}

func intakeQueryPlan(t *testing.T, db *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := db.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestIntakeOutboxSelectivePlans(t *testing.T) {
	db := openTestStore(t)
	seedIntakePlanExecutionRows(t, db)
	const patch = intakePlanAnchor + "/update/1"
	for _, key := range []string{intakePlanAnchor, patch} {
		_, err := db.db.ExecContext(t.Context(), `INSERT INTO outbox
			(key, bot, chat_id, root_message_id, payload, status, message_id, created_at)
			VALUES (?, ?, ?, ?, json_object('reply_to', ?,
				'intake_card', json_object('anchor', ?, 'phase', 'intake')), 'sent', ?, 1)`,
			key, intakePlanBot, intakePlanChat, intakePlanRoot, intakePlanRoot, intakePlanAnchor, intakePlanTarget)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"startup-closure", closeIntakeCardsSQL, []any{intakeCardKeyPrefix, "notice:intake;", intakeCardKeyPrefix}},
		{"patch-evidence", intakeAnchorEvidenceSQL("f.key<>? AND " + intakePatchAmbiguous), []any{intakePlanAnchor, intakePlanBot, intakePlanChat, intakePlanRoot, patch}},
		{"plain-text-evidence", intakeAnchorEvidenceSQL(intakeFinalForAnchor), []any{intakePlanAnchor, intakePlanBot, intakePlanChat, intakePlanRoot}},
		{"older-closure-gate", olderIntakeClosurePendingSQL, []any{intakePlanPrefix, intakePlanPrefix[:len(intakePlanPrefix)-1] + ";", intakePlanRows + 2,
			intakePlanBot, intakePlanChat, intakePlanRoot, OutboxSent, OutboxPending}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := strings.Join(intakeQueryPlan(t, db, tc.query, tc.args...), "\n")
			t.Logf("%d unrelated execution rows with same bot/chat/topic:\n%s", intakePlanRows, plan)
			for _, fragment := range []string{
				"SEARCH a USING INDEX sqlite_autoindex_outbox_1 (key",
				"SEARCH f USING INTEGER PRIMARY KEY (rowid=?)",
				"SEARCH outbox USING COVERING INDEX outbox_intake_card_anchor (<expr>=? AND bot=? AND chat_id=? AND <expr>=?)",
				"SEARCH outbox USING COVERING INDEX outbox_intake_final_anchor (<expr>=? AND bot=? AND chat_id=? AND <expr>=?)",
			} {
				if !strings.Contains(plan, fragment) {
					t.Errorf("plan missing selective lookup %q", fragment)
				}
			}
			for _, fragment := range []string{"SCAN a", "SCAN f", "SCAN outbox", "outbox_pending"} {
				if strings.Contains(plan, fragment) {
					t.Errorf("plan contains broad lookup %q", fragment)
				}
			}
		})
	}
	var hit bool
	err := db.Change(t.Context(), func(tx *Tx) error {
		var err error
		hit, err = intakeAnchorEvidenceExists(tx, Outbox{Bot: intakePlanBot, ChatID: intakePlanChat},
			OutboundPayload{ReplyTo: intakePlanRoot, IntakeCard: &IntakeCard{Anchor: intakePlanAnchor}},
			"f.key<>? AND "+intakePatchAmbiguous, patch)
		return err
	})
	if err != nil || hit {
		t.Fatalf("unrelated PATCH evidence: hit=%v err=%v", hit, err)
	}
	if err := db.CloseIntakeCards(t.Context(), "", "", "closed"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OutboxItem(t.Context(), intakePlanAnchor+intakeRecoveryCloseSuffix); err != nil {
		t.Fatal(err)
	}
}

// Raw inserts let the fixtures recreate historical receipts and payloads
// that the current send path would write in multiple transactions.
func insertIntakePlanRow(t *testing.T, db *Store, key, bot, chat, status, receipt string, payload []byte) {
	t.Helper()
	_, err := db.db.ExecContext(t.Context(), `INSERT INTO outbox
		(key, bot, chat_id, root_message_id, payload, status, message_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1)`, key, bot, chat, intakePlanRoot, payload, status, receipt)
	if err != nil {
		t.Fatal(err)
	}
}

func intakePlanPayload(t *testing.T, p OutboundPayload) []byte {
	t.Helper()
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func intakePlanProgress(t *testing.T, anchor string) []byte {
	t.Helper()
	return intakePlanPayload(t, OutboundPayload{
		ReplyTo: intakePlanRoot, IntakeCard: &IntakeCard{Anchor: anchor, Phase: "intake"},
	})
}

func TestIntakeOutboxClosureWithUnrelatedExecutionHistory(t *testing.T) {
	db := openTestStore(t)
	seedIntakePlanExecutionRows(t, db)
	for _, tc := range []struct {
		name, suffix, bot, chat, reply, status, receipt, marker, phase string
		finished, retry, wantClose                                     bool
	}{
		{name: "business-final", status: OutboxSent, receipt: intakePlanTarget, finished: true},
		{name: "pending-final", status: OutboxPending, finished: true},
		{name: "pending-journal", status: OutboxPending, marker: intakePlanTarget, finished: true},
		{name: "parked-journal", status: OutboxParked, marker: intakePlanTarget, finished: true},
		{name: "legacy-recovery", suffix: "/superseded", status: OutboxSent, phase: "intake:close", finished: true},
		{name: "recovery", suffix: "/recovery-close", status: OutboxSent, phase: "intake:close", finished: true},
		{name: "legacy-business", suffix: "/superseded", status: OutboxSent, finished: true, wantClose: true},
		{name: "other-bot", bot: "other-bot", status: OutboxPending, finished: true, wantClose: true},
		{name: "other-chat", chat: "oc_other", status: OutboxPending, finished: true, wantClose: true},
		{name: "other-reply", reply: "om_other", status: OutboxPending, finished: true, wantClose: true},
		{name: "local-only", status: OutboxSent, marker: intakePlanTarget, finished: true, wantClose: true},
		{name: "other-receipt", status: OutboxSent, receipt: "om_other", finished: true, wantClose: true},
		{name: "other-target", status: OutboxParked, marker: "om_other", finished: true, wantClose: true},
		{name: "unclaimed-parked", status: OutboxParked, finished: true, wantClose: true},
		{name: "unfinished-pending-journal", status: OutboxPending, marker: intakePlanTarget, wantClose: true},
		{name: "unfinished-parked-journal", status: OutboxParked, marker: intakePlanTarget, wantClose: true},
		{name: "reopened", status: OutboxSent, receipt: intakePlanTarget, finished: true, retry: true, wantClose: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "plan-" + tc.name
			anchor := intakeCardKeyPrefix + id + ":card:m"
			insertIntakePlanRow(t, db, anchor, intakePlanBot, intakePlanChat, OutboxSent, intakePlanTarget, intakePlanProgress(t, anchor))
			key := "notify:org/repo:final:" + tc.name
			if tc.suffix != "" {
				key = anchor + tc.suffix
			}
			if tc.retry {
				key = intakeCardKeyPrefix + id + ":analysis-retry:m"
			}
			bot, chat, reply := tc.bot, tc.chat, tc.reply
			if bot == "" {
				bot = intakePlanBot
			}
			if chat == "" {
				chat = intakePlanChat
			}
			if reply == "" {
				reply = intakePlanRoot
			}
			payload := intakePlanPayload(t, OutboundPayload{
				ReplyTo: reply, ExecutionCardPatchMessageID: tc.marker,
				IntakeCard: &IntakeCard{Anchor: anchor, Finished: tc.finished, Phase: tc.phase},
			})
			insertIntakePlanRow(t, db, key, bot, chat, tc.status, tc.receipt, payload)
			if tc.retry {
				insertIntakePlanRow(t, db, anchor+"/update/attempt/2/0", intakePlanBot, intakePlanChat,
					OutboxPending, "", intakePlanProgress(t, anchor))
			}
			for range 2 {
				if err := db.CloseIntakeCards(t.Context(), id, "", "closed"); err != nil {
					t.Fatal(err)
				}
			}
			row, err := db.OutboxItem(t.Context(), anchor+"/recovery-close")
			switch {
			case tc.wantClose:
				if err != nil || row.Status != OutboxPending {
					t.Fatalf("want staged closure, got status=%q err=%v", row.Status, err)
				}
			case key == anchor+"/recovery-close":
				if err != nil || row.Status != OutboxSent || string(row.Payload) != string(payload) {
					t.Fatalf("existing recovery receipt changed: %+v (%v)", row, err)
				}
			case !errors.Is(err, ErrNotFound):
				t.Fatalf("want no new closure, got status=%q err=%v", row.Status, err)
			}
			if !tc.finished {
				claimed, err := db.BeginExecutionCardPatch(t.Context(), anchor+"/recovery-close", intakePlanTarget)
				if claimed || !errors.Is(err, ErrOutboxSuperseded) || claimedMarker(t, db, anchor+"/recovery-close") != "" {
					t.Fatalf("recovery dispatch bypassed ambiguous PATCH: claimed=%v err=%v", claimed, err)
				}
			}
		})
	}
}

func TestIntakeOutboxDispatchEvidenceWithUnrelatedExecutionHistory(t *testing.T) {
	db := openTestStore(t)
	seedIntakePlanExecutionRows(t, db)
	for _, tc := range []struct {
		name                      string
		mixed, malformed, blocked bool
	}{
		{name: "plain-text", blocked: true},
		{name: "mixed-card-and-plain-anchor", mixed: true, blocked: true},
		{name: "malformed-payload", malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			anchor := intakeCardKeyPrefix + "dispatch-" + tc.name + ":card:m"
			insertIntakePlanRow(t, db, anchor, intakePlanBot, intakePlanChat, OutboxPending, "", intakePlanProgress(t, anchor))
			p := OutboundPayload{ReplyTo: intakePlanRoot, Text: "legacy final"}
			if tc.mixed {
				p.IntakeCard = &IntakeCard{Anchor: "notice:intake:another:card:m", Finished: true}
			}
			payload, err := stampPayloadMarkerValue(intakePlanPayload(t, p), "intake_final_anchor", anchor)
			if err != nil {
				t.Fatal(err)
			}
			if tc.malformed {
				payload = payload[:len(payload)-1]
			}
			insertIntakePlanRow(t, db, "notify:org/repo:dispatch:"+tc.name, intakePlanBot, intakePlanChat, OutboxSent, "", payload)
			eligible, err := db.BeginOutbox(t.Context(), anchor)
			if err != nil || eligible == tc.blocked {
				t.Fatalf("anchor dispatch eligibility=%v err=%v, blocked=%v", eligible, err, tc.blocked)
			}
			row, err := db.OutboxItem(t.Context(), anchor)
			if err != nil {
				t.Fatal(err)
			}
			if tc.blocked && (row.Status != OutboxSent || row.MessageID != "" || !row.FirstAttemptAt.IsZero()) {
				t.Fatalf("plain text evidence did not resolve locally: %+v", row)
			}
		})
	}
}

func TestIntakeOutboxClosureInsertFailureRollsBackSweep(t *testing.T) {
	db := openTestStore(t)
	first := intakePlanPrefix + "first"
	second := intakePlanPrefix + "second"
	for _, anchor := range []string{first, second} {
		insertIntakePlanRow(t, db, anchor, intakePlanBot, intakePlanChat, OutboxSent, intakePlanTarget, intakePlanProgress(t, anchor))
	}
	if _, err := db.db.Exec(`CREATE TRIGGER fail_second_closure BEFORE INSERT ON outbox
		WHEN NEW.key LIKE '%:card:second/recovery-close'
		BEGIN SELECT RAISE(ABORT, 'password=private
		injected database failure'); END`); err != nil {
		t.Fatal(err)
	}
	err := db.CloseIntakeCards(t.Context(), intakePlanID, "", "closed")
	if cause := RootReactionPersistenceCause(err); cause != "constraint violation" {
		t.Fatalf("closure failure cause = %q", cause)
	}
	for _, anchor := range []string{first, second} {
		if _, err := db.OutboxItem(t.Context(), anchor+"/recovery-close"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed sweep persisted %s or read failed: %v", anchor, err)
		}
	}
	if _, err := db.db.Exec("DROP TRIGGER fail_second_closure"); err != nil {
		t.Fatal(err)
	}
	if err := db.CloseIntakeCards(t.Context(), intakePlanID, "", "closed"); err != nil {
		t.Fatal(err)
	}
	for _, anchor := range []string{first, second} {
		if _, err := db.OutboxItem(t.Context(), anchor+"/recovery-close"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIntakeOutboxOlderClosureGateWithMixedPayload(t *testing.T) {
	db := openTestStore(t)
	seedIntakePlanExecutionRows(t, db)
	older := intakePlanPrefix + "older"
	newer := intakePlanPrefix + "newer"
	finalKey := "notify:org/repo:older-final"
	insertIntakePlanRow(t, db, older, intakePlanBot, intakePlanChat, OutboxSent, intakePlanTarget, intakePlanProgress(t, older))
	insertIntakePlanRow(t, db, newer, intakePlanBot, intakePlanChat, OutboxPending, "", intakePlanProgress(t, newer))
	payload, err := stampPayloadMarkerValue(intakePlanPayload(t, OutboundPayload{
		ReplyTo:    intakePlanRoot,
		IntakeCard: &IntakeCard{Anchor: "notice:intake:another:card:m", Finished: true},
	}), "intake_final_anchor", older)
	if err != nil {
		t.Fatal(err)
	}
	insertIntakePlanRow(t, db, finalKey, intakePlanBot, intakePlanChat, OutboxPending, "", payload)
	if eligible, err := db.BeginOutbox(t.Context(), newer); err != nil || eligible {
		t.Fatalf("while older closure is pending: eligible=%v err=%v", eligible, err)
	}
	if err := db.CompleteOutbox(t.Context(), finalKey, intakePlanTarget); err != nil {
		t.Fatal(err)
	}
	if eligible, err := db.BeginOutbox(t.Context(), newer); err != nil || !eligible {
		t.Fatalf("after older closure is sent: eligible=%v err=%v", eligible, err)
	}
}
