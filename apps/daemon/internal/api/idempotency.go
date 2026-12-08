package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

var (
	errIdempotencyMismatch = errors.New("idempotency key mismatch")
	// errIdempotencyPending reports a committed reservation whose remote
	// effect has not been finalized yet; replays must never retry it.
	errIdempotencyPending = errors.New("idempotency key is pending an outcome")
	// errReservationLost reports that the pending row a caller reserved is no
	// longer pending when finalization runs.
	errReservationLost = errors.New("idempotency reservation is no longer pending")
)

// Journal row status values shared by every idempotent route.
const (
	journalStatusApplied = "applied"
	journalStatusPending = "pending"
)

// finalizeJournalBudget bounds finalization independently of the request so
// a disconnected client cannot strand a pending reservation.
const finalizeJournalBudget = 2 * time.Second

type writeResult struct {
	status int
	body   []byte
}

type writeOperation func(context.Context, *store.Tx) (writeResult, error)

func jsonResult(status int, v any) (writeResult, error) {
	body, err := json.Marshal(v)
	return writeResult{status: status, body: body}, err
}

// requestIdentity binds one idempotency key to the HTTP method, the escaped
// request path, and a fingerprint over the If-Match header plus a NUL plus
// the raw request body. Every idempotent route shares this identity so one
// key can never collide across routes or payload variants.
type requestIdentity struct {
	key         string
	method      string
	route       string
	fingerprint string
}

// requestIdentityFor derives the shared journal identity from a raw request.
// Review takeover fingerprints are additionally scoped by the verified admin
// ID so one admin can never replay another admin's journal row; every other
// route keeps the shared fingerprint unchanged.
func requestIdentityFor(r *http.Request, body []byte) requestIdentity {
	fingerprint := hashPayload(append([]byte(r.Header.Get("If-Match")+"\x00"), body...))
	if r.PathValue("action") == "review_takeover" {
		if adminID, ok := webauth.VerifiedAdmin(r.Context()); ok {
			fingerprint = hashPayload(append([]byte(fingerprint+"\x00"), []byte(strconv.FormatInt(adminID, 10))...))
		}
	}
	return requestIdentity{
		key:         r.Header.Get("Idempotency-Key"),
		method:      r.Method,
		route:       r.URL.EscapedPath(),
		fingerprint: fingerprint,
	}
}

// lookup classifies the journal row for the identity inside tx. An exact
// applied match returns the cached writeResult with found=true. A different
// method, route or fingerprint yields errIdempotencyMismatch; an exact match
// that is still pending yields errIdempotencyPending. A missing row yields
// found=false without error.
func (id requestIdentity) lookup(tx *store.Tx) (writeResult, bool, error) {
	var journalStatus, method, route, hash string
	var result writeResult
	err := tx.QueryRow(`SELECT method,route,payload_hash,status,response_code,response_body
		FROM idempotency_keys WHERE key=?`, id.key).
		Scan(&method, &route, &hash, &journalStatus, &result.status, &result.body)
	if errors.Is(err, sql.ErrNoRows) {
		return writeResult{}, false, nil
	}
	if err != nil {
		return writeResult{}, false, err
	}
	if method != id.method || route != id.route || hash != id.fingerprint {
		return writeResult{}, false, errIdempotencyMismatch
	}
	if journalStatus == journalStatusPending {
		return writeResult{}, false, errIdempotencyPending
	}
	return result, true, nil
}

// insertJournalRow records one journal row for the identity in tx.
func insertJournalRow(tx *store.Tx, id requestIdentity, status string, result writeResult) error {
	_, err := tx.Exec(`INSERT INTO idempotency_keys
		(key,method,route,payload_hash,status,response_code,response_body,created_at)
		VALUES (?,?,?,?,?,?,?,?)`, id.key, id.method, id.route, id.fingerprint, status,
		result.status, result.body, time.Now().UTC().UnixNano())
	return err
}

// lookupJournalCommitted reads the journal outside any caller transaction so
// exact replays can short-circuit before validation, resolution or effects.
func (s *server) lookupJournalCommitted(ctx context.Context, id requestIdentity) (writeResult, bool, error) {
	var result writeResult
	found := false
	err := s.store.Change(ctx, func(tx *store.Tx) error {
		var err error
		result, found, err = id.lookup(tx)
		return err
	})
	if err != nil {
		return writeResult{}, false, err
	}
	return result, found, nil
}

// reserveJournal replays a completed row or commits a new reservation. A nil
// error with found=false means this caller owns the pending row.
func (s *server) reserveJournal(ctx context.Context, id requestIdentity) (writeResult, bool, error) {
	var result writeResult
	var found bool
	err := s.store.Change(ctx, func(tx *store.Tx) error {
		var err error
		result, found, err = id.lookup(tx)
		if err != nil || found {
			return err
		}
		return insertJournalRow(tx, id, journalStatusPending, writeResult{body: []byte{}})
	})
	if err != nil {
		return writeResult{}, false, err
	}
	return result, found, nil
}

// finalizeJournal overwrites the caller's pending reservation with the
// applied response fields. It runs under its own short budget detached from
// request cancellation so a disconnected client cannot strand the pending
// row. Exactly one row must change; anything else surfaces
// errReservationLost.
func (s *server) finalizeJournal(ctx context.Context, id requestIdentity, result writeResult) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeJournalBudget)
	defer cancel()
	return s.store.Change(ctx, func(tx *store.Tx) error {
		updated, err := tx.ExecContext(ctx, `UPDATE idempotency_keys
			SET status=?, response_code=?, response_body=?
			WHERE key=? AND status=? AND method=? AND route=? AND payload_hash=?`,
			journalStatusApplied, result.status, result.body, id.key, journalStatusPending,
			id.method, id.route, id.fingerprint)
		if err != nil {
			return err
		}
		if n, err := updated.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return errReservationLost
		}
		return nil
	})
}

// writeIdempotentResult renders one journal-backed result, marking exact
// replays with the shared Idempotent-Replay header.
func writeIdempotentResult(w http.ResponseWriter, method string, result writeResult, replayed bool) {
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	// A PUT's ETag must be reproduced on replay as well as on the first write.
	if method == http.MethodPut {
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

// Durable effects and replay records share the same transaction. A scan wakes
// the periodic poller after commit and never inserts tasks or changes priority.
func (s *server) writeIdempotent(w http.ResponseWriter, r *http.Request, body []byte, apply writeOperation, afterCommit func()) {
	id := requestIdentityFor(r, body)
	var result writeResult
	var replayed bool

	err := s.store.Change(r.Context(), func(tx *store.Tx) error {
		if id.key != "" {
			cached, found, err := id.lookup(tx)
			if err != nil {
				return err
			}
			if found {
				result, replayed = cached, true
				return nil
			}
		}
		var err error
		result, err = apply(r.Context(), tx)
		if err != nil || id.key == "" {
			return err
		}
		return insertJournalRow(tx, id, journalStatusApplied, result)
	})
	if err != nil {
		s.mapError(w, err)
		return
	}
	if !replayed && afterCommit != nil {
		afterCommit()
	}
	writeIdempotentResult(w, r.Method, result, replayed)
}
