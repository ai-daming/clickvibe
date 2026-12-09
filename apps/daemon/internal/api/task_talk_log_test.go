package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const talkLogFirstMessage = "line one\nline two\nline three"

func TestTaskTalkLog(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	now := time.Unix(1700000000, 0)
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		lead := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead"}
		worker := store.Actor{ID: "worker-a", TaskID: task.ID, Role: "worker"}
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		ids := make([]int64, 0, 1050)
		for i := 0; i < 1050; i++ {
			text := "message " + strings.Repeat("x", i%7)
			if i == 0 {
				text = talkLogFirstMessage
			}
			if i == 1049 {
				text = "credential test-token"
			}
			payload, err := json.Marshal(map[string]string{"message": text})
			if err != nil {
				return err
			}
			created, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: lead.ID, FromActorID: worker.ID, Kind: "talk", Payload: payload})
			if err != nil {
				return err
			}
			ids = append(ids, created.ID)
		}
		if err := tx.MarkActorMessagesDelivered(task.ID, lead.ID, ids); err != nil {
			return err
		}
		private, err := json.Marshal(map[string]string{"message": "private-message"})
		if err != nil {
			return err
		}
		_, err = tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: lead.ID, FromActorID: worker.ID, Kind: "human_reply", Payload: private})
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE tasks SET state=? WHERE id=?", store.Merged, task.ID)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	h := New(Options{Store: db, Token: "test-token", Now: func() time.Time { return now }})
	path := "/api/v1/tasks/" + task.ID + "/talk-log"
	if resp := authHTTP(h, http.MethodGet, path, "", nil); resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.Code)
	}
	cookie := authSessionCookie(t, authHTTP(h, http.MethodPost, "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	resp := authHTTP(h, http.MethodGet, path, "", cookie)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Code)
	}
	if cd := resp.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("Content-Disposition = %q, want attachment", cd)
	}
	if cc := resp.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	lines := strings.Split(strings.TrimSuffix(resp.Body.String(), "\n"), "\n")
	if len(lines) != 1050 {
		t.Fatalf("lines = %d, want 1050", len(lines))
	}
	var lastID int64
	for i, line := range lines {
		var row struct {
			ID          int64  `json:"id"`
			FromActorID string `json:"from_actor_id"`
			ToActorID   string `json:"to_actor_id"`
			Text        string `json:"text"`
			Status      string `json:"status"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
		if row.ID <= lastID {
			t.Fatalf("row %d id %d not ascending", i, row.ID)
		}
		lastID = row.ID
		if row.FromActorID != "worker-a" || row.ToActorID != store.LeadActorID(task.ID) {
			t.Fatalf("row %d actors = %s->%s", i, row.FromActorID, row.ToActorID)
		}
		if row.Status != "delivered" {
			t.Fatalf("row %d status = %q, want delivered", i, row.Status)
		}
		if i == 0 && row.Text != talkLogFirstMessage {
			t.Fatalf("first text = %q", row.Text)
		}
	}
	if strings.Contains(resp.Body.String(), "private-message") {
		t.Fatal("talk-log leaked non-talk message")
	}
	if strings.Contains(resp.Body.String(), "test-token") {
		t.Fatal("talk-log leaked credential")
	}
	msgs, err := db.ListActorMessages(t.Context(), task.ID, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, m := range msgs {
		if strings.Contains(string(m.Payload), "test-token") {
			found = true
		}
	}
	if !found {
		t.Fatal("raw credential not preserved in store")
	}
}

func TestTaskTalkLogEmptyOrMissing(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Token: "test-token", Now: func() time.Time { return now }})
	cookie := authSessionCookie(t, authHTTP(h, http.MethodPost, "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	path := "/api/v1/tasks/" + task.ID + "/talk-log"
	resp := authHTTP(h, http.MethodGet, path, "", cookie)
	if resp.Code != http.StatusOK {
		t.Fatalf("empty status = %d, want 200", resp.Code)
	}
	body, _ := io.ReadAll(resp.Body)
	if len(strings.TrimSpace(string(body))) != 0 {
		t.Fatalf("empty body = %q", body)
	}
	missing := authHTTP(h, http.MethodGet, "/api/v1/tasks/missing/talk-log", "", cookie)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing task status = %d, want 404", missing.Code)
	}
}
