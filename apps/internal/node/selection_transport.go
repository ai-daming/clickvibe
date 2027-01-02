package node

// Issue #1194 bounded compatibility follow-up: the credential-selection
// private original must never block ordinary archive work on a mixed-version
// Server, and its bytes must never reach an old peer through the ordinary
// ingress. The negotiated gate rides the established credential bootstrap
// (SelectionArchiveVersion) — no flag, env var or product switch — and the
// transport stays fail-safe: only a definite old-peer rejection (the private
// ingress kind answered 400 before any byte was staged) or an explicit
// bootstrap answer downgrades the peer's capability; every transient failure
// keeps both the entry durably pending and the current capability unchanged.
//
// Retention and recovery follow the existing semantics: a skipped private
// entry stays durably pending (it is never retired and never downgraded to
// the ordinary ingress), so a Server upgrade — the next successful bootstrap
// advertising the selection version — lets the minute retry pass deliver the
// retained evidence under the private kind. A downgrade (a new peer rolled
// back) is covered by the same adaptive rejection path.
//
// This file is transport-only: log reads, usage projection and the producer's
// private marking are untouched.

import (
	"log/slog"
	"sync"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// selectionPeer is the negotiated credential-selection transport capability
// of the connected Server. A fresh Client defaults to capable: an up-to-date
// peer must receive the private selection by default, and an old peer is
// corrected by its own definite 400 on the private ingress kind within the
// same drain pass — ordinary work never waits on it.
type selectionPeer struct {
	mu sync.RWMutex
	// legacy records a not-capable peer: either its bootstrap answered
	// without the selection archive version, or it definitively refused the
	// private ingress kind with a pre-write 400 (old Server or rollback).
	legacy bool
	// skipNoted marks that the explicit absence of the retained private
	// evidence has already been logged for the current not-capable state,
	// so minute retries stay one bounded signal instead of log spam.
	skipNoted bool
}

func (sp *selectionPeer) capableNow() bool {
	if sp == nil {
		return true
	}
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return !sp.legacy
}

// noteSelectionPeer records the bootstrap's negotiated answer. A bootstrap
// failure never reaches this method, so a transient operations-channel
// outage cannot downgrade the peer.
func (c *Client) noteSelectionPeer(version int) {
	legacy := version < p.CredentialSelectionArchiveVersion
	c.selection.mu.Lock()
	defer c.selection.mu.Unlock()
	if !legacy && c.selection.legacy {
		// Peer upgraded: the retained entries become sendable again and a
		// fresh state may need its absence logged again.
		c.selection.skipNoted = false
	}
	c.selection.legacy = legacy
}

// downgradeSelectionPeer records the typed fact that the peer rejected the
// private ingress kind with 400 — a definite pre-write refusal that only an
// old (or rolled-back) Server produces for this well-formed request.
func (c *Client) downgradeSelectionPeer() {
	c.selection.mu.Lock()
	defer c.selection.mu.Unlock()
	c.selection.legacy = true
	c.selection.skipNoted = false
}

// selectionPeerCapable reports whether the private ingress kind may be used
// on the wire right now.
func (c *Client) selectionPeerCapable() bool {
	return c.selection.capableNow()
}

// noteSelectionSkip logs the explicit absence once per not-capable state:
// the private selection evidence is retained locally and the peer's ordinary
// archive proceeds without it.
func (c *Client) noteSelectionSkip() {
	c.selection.mu.Lock()
	defer c.selection.mu.Unlock()
	if !c.selection.legacy || c.selection.skipNoted {
		return
	}
	c.selection.skipNoted = true
	slog.Warn("private selection original retained locally: peer does not accept the private ingress; ordinary archive continues")
}
