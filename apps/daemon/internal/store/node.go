package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// nodeOverrideKey is the fixed primary key of the single node-level settings
// row in node_overrides. The table mirrors repo_overrides so the same
// optimistic-concurrency write path can serve both.
const nodeOverrideKey = "local"

// Drain modes (hot-upgrade.md §8.2).
const (
	DrainStage = "stage" // stop at stage/turn boundaries, requeue with resume_state
	DrainTask  = "task"  // wait for active tasks to reach a waiting/terminal state
)

// NodeSettings is the persisted node-level scheduler configuration. Capacity
// 0 means "not overridden"; callers fall back to their configured default.
type NodeSettings struct {
	Capacity  int    // persisted max_concurrent_tasks override; 0 = unset
	Draining  bool   // when true, Claim admits nothing
	DrainMode string // DrainStage or DrainTask when Draining
	ETag      string
}

// nodeDoc is the JSON shape stored in node_overrides.config_json.
type nodeDoc struct {
	MaxConcurrentTasks int    `json:"max_concurrent_tasks"`
	Draining           bool   `json:"draining"`
	DrainMode          string `json:"drain_mode"`
}

func (d nodeDoc) toSettings(etag string) NodeSettings {
	return NodeSettings{
		Capacity:  d.MaxConcurrentTasks,
		Draining:  d.Draining,
		DrainMode: d.DrainMode,
		ETag:      etag,
	}
}

func settingsToDoc(s NodeSettings) nodeDoc {
	return nodeDoc{
		MaxConcurrentTasks: s.Capacity,
		Draining:           s.Draining,
		DrainMode:          s.DrainMode,
	}
}

func readNodeSettings(row rowScanner) (NodeSettings, error) {
	var docJSON, etag string
	err := row.Scan(&docJSON, &etag)
	if err != nil {
		return NodeSettings{}, ifMissing(err)
	}
	var doc nodeDoc
	if err := json.Unmarshal([]byte(docJSON), &doc); err != nil {
		return NodeSettings{}, fmt.Errorf("corrupt node_overrides row: %w", err)
	}
	return doc.toSettings(etag), nil
}

// validateNodeSettings rejects impossible settings before they reach storage.
func validateNodeSettings(s NodeSettings) error {
	if s.Capacity < 0 {
		return fmt.Errorf("%w: max_concurrent_tasks must be positive, got %d", ErrConflict, s.Capacity)
	}
	switch s.DrainMode {
	case "", DrainStage, DrainTask:
	default:
		return fmt.Errorf("%w: unknown drain mode %q", ErrConflict, s.DrainMode)
	}
	if !s.Draining && s.DrainMode != "" {
		return fmt.Errorf("%w: drain mode set while not draining", ErrConflict)
	}
	if s.Draining && s.DrainMode == "" {
		return fmt.Errorf("%w: draining requires mode stage or task", ErrConflict)
	}
	return nil
}

// NodeOverride returns the persisted node settings; when no row exists yet,
// the zero settings (unset capacity, not draining, empty ETag) are returned.
func (s *Store) NodeOverride(ctx context.Context) (NodeSettings, error) {
	settings, err := readNodeSettings(s.db.QueryRowContext(ctx,
		"SELECT config_json,etag FROM node_overrides WHERE node=?", nodeOverrideKey))
	if errors.Is(err, ErrNotFound) {
		return NodeSettings{}, nil
	}
	return settings, err
}

// NodeSettings returns the effective node settings, substituting the given
// default capacity when no persisted override exists. Intended for the API
// node-info/heartbeat read path.
func (s *Store) NodeSettings(ctx context.Context, defaultCapacity int) (NodeSettings, error) {
	settings, err := s.NodeOverride(ctx)
	if err != nil {
		return NodeSettings{}, err
	}
	if settings.Capacity <= 0 {
		settings.Capacity = defaultCapacity
	}
	return settings, nil
}

// NodeOverride returns the persisted node settings inside the caller's
// transaction; when no row exists yet, the zero settings are returned.
func (tx *Tx) NodeOverride() (NodeSettings, error) {
	settings, err := readNodeSettings(tx.QueryRow(
		"SELECT config_json,etag FROM node_overrides WHERE node=?", nodeOverrideKey))
	if errors.Is(err, ErrNotFound) {
		return NodeSettings{}, nil
	}
	return settings, err
}

// PutNodeSettings validates and durably replaces the node settings document.
// expectedTag must match the stored ETag (empty matches an absent row);
// otherwise ErrConflict is returned so the API idempotent-write path can 409.
func (tx *Tx) PutNodeSettings(expectedTag string, settings NodeSettings) error {
	if err := validateNodeSettings(settings); err != nil {
		return err
	}
	var current string
	err := tx.QueryRow("SELECT etag FROM node_overrides WHERE node=?", nodeOverrideKey).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil {
		current = "" // absent row: only an empty expected tag matches
	}
	if expectedTag != current {
		return ErrConflict
	}
	doc, err := json.Marshal(settingsToDoc(settings))
	if err != nil {
		return err
	}
	etag := fmt.Sprintf("node-%d", ns(time.Now().UTC()))
	_, err = tx.Exec(`INSERT INTO node_overrides(node,config_json,etag,updated_at) VALUES (?,?,?,?)
		ON CONFLICT(node) DO UPDATE SET config_json=excluded.config_json,etag=excluded.etag,updated_at=excluded.updated_at`,
		nodeOverrideKey, string(doc), etag, ns(time.Now().UTC()))
	return err
}

// SetNodeCapacity durably updates the persisted max_concurrent_tasks override.
// The capacity must be positive; clearing the override is not supported here
// so a degraded default can never silently widen the limit.
func (tx *Tx) SetNodeCapacity(capacity int) error {
	if capacity <= 0 {
		return fmt.Errorf("%w: max_concurrent_tasks must be positive, got %d", ErrConflict, capacity)
	}
	settings, err := tx.NodeOverride()
	if err != nil {
		return err
	}
	settings.Capacity = capacity
	return tx.PutNodeSettings(settings.ETag, settings)
}

// SetNodeDrain durably enters drain mode. mode must be DrainStage or
// DrainTask. Drain state is persisted and therefore survives restart until
// ClearNodeDrain.
func (tx *Tx) SetNodeDrain(mode string) error {
	settings, err := tx.NodeOverride()
	if err != nil {
		return err
	}
	settings.Draining = true
	settings.DrainMode = mode
	return tx.PutNodeSettings(settings.ETag, settings)
}

// ClearNodeDrain durably leaves drain mode and re-enables admission.
func (tx *Tx) ClearNodeDrain() error {
	settings, err := tx.NodeOverride()
	if err != nil {
		return err
	}
	settings.Draining = false
	settings.DrainMode = ""
	return tx.PutNodeSettings(settings.ETag, settings)
}
