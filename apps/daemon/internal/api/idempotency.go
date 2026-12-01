package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var errIdempotencyMismatch = errors.New("idempotency key mismatch")

type writeResult struct {
	status int
	body   []byte
}

type writeOperation func(context.Context, *store.Tx) (writeResult, error)

func jsonResult(status int, v any) (writeResult, error) {
	body, err := json.Marshal(v)
	return writeResult{status: status, body: body}, err
}

// Durable effects and replay records share the same transaction. A scan wakes
// the periodic poller after commit and never inserts tasks or changes priority.
func (s *server) writeIdempotent(w http.ResponseWriter, r *http.Request, body []byte, apply writeOperation, afterCommit func()) {
	key := r.Header.Get("Idempotency-Key")
	route := r.URL.EscapedPath()
	fingerprint := hashPayload(append([]byte(r.Header.Get("If-Match")+"\x00"), body...))
	var result writeResult
	var replayed bool

	err := s.store.Change(r.Context(), func(tx *store.Tx) error {
		if key != "" {
			var method, previousRoute, previousHash string
			err := tx.QueryRow(`SELECT method,route,payload_hash,response_code,response_body
				FROM idempotency_keys WHERE key=?`, key).
				Scan(&method, &previousRoute, &previousHash, &result.status, &result.body)
			switch {
			case err == nil:
				if method != r.Method || previousRoute != route || previousHash != fingerprint {
					return errIdempotencyMismatch
				}
				replayed = true
				return nil
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		var err error
		result, err = apply(r.Context(), tx)
		if err != nil || key == "" {
			return err
		}
		_, err = tx.Exec(`INSERT INTO idempotency_keys
			(key,method,route,payload_hash,status,response_code,response_body,created_at)
			VALUES (?,?,?,?,?,?,?,?)`, key, r.Method, route, fingerprint, "applied",
			result.status, result.body, time.Now().UTC().UnixNano())
		return err
	})
	if err != nil {
		s.mapError(w, err)
		return
	}
	if !replayed && afterCommit != nil {
		afterCommit()
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	// A PUT's ETag must be reproduced on replay as well as on the first write.
	if r.Method == http.MethodPut {
		var body struct {
			ETag string `json:"etag"`
		}
		if json.Unmarshal(result.body, &body) == nil && body.ETag != "" {
			w.Header().Set("ETag", body.ETag)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(result.status)
	_, _ = w.Write(result.body)
}
