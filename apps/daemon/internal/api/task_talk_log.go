package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// talkLogRecord is the only exported shape of a talk message. The raw payload,
// request IDs and internal turn output never leave the daemon.
type talkLogRecord struct {
	ID          int64     `json:"id"`
	FromActorID string    `json:"from_actor_id"`
	ToActorID   string    `json:"to_actor_id"`
	Text        string    `json:"text"`
	CreatedAt   time.Time `json:"created_at"`
	DeliveredAt time.Time `json:"delivered_at"`
	Status      string    `json:"status"`
}

// handleTaskTalkLog exports the permanent talk log of a task as NDJSON. Errors
// before the first write use the normal JSON error mapping; the upper message
// ID is captured at start so an active export stays finite.
func (s *server) handleTaskTalkLog(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := r.PathValue("id")
	if _, err := s.store.Task(ctx, taskID); err != nil {
		s.mapError(w, err)
		return
	}
	maxID, err := s.store.MaxActorTalkMessageID(ctx, taskID)
	if err != nil {
		s.mapError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="talk-log.ndjson"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	encoder := json.NewEncoder(w)
	var afterID int64
	for afterID < maxID {
		messages, err := s.store.ActorTalkMessages(ctx, taskID, afterID, maxID)
		if err != nil {
			// The stream already started; closing it cleanly would present an
			// incomplete audit as complete, so abort the connection instead.
			panic(http.ErrAbortHandler)
		}
		if len(messages) == 0 {
			return
		}
		for _, message := range messages {
			record, err := s.projectTalkLog(message)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			if err := encoder.Encode(record); err != nil {
				return
			}
		}
		afterID = messages[len(messages)-1].ID
	}
}

// projectTalkLog builds the public record of one stored talk message. It parses
// the payload message, redacts credentials including the exact control token,
// and returns only the record's exported fields. It never truncates, so
// markdown and multiline text survive while the stored row stays untouched.
func (s *server) projectTalkLog(message store.ActorMessage) (talkLogRecord, error) {
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(message.Payload, &body); err != nil {
		return talkLogRecord{}, err
	}
	text := github.RedactDiagnostic(body.Message)
	if s.opts.Token != "" {
		text = strings.ReplaceAll(text, s.opts.Token, "[REDACTED]")
	}
	return talkLogRecord{
		ID:          message.ID,
		FromActorID: message.FromActorID,
		ToActorID:   message.ToActorID,
		Text:        text,
		CreatedAt:   message.CreatedAt,
		DeliveredAt: message.DeliveredAt,
		Status:      message.Status,
	}, nil
}
