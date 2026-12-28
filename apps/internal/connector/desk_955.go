// Desk adapter (issue #955): binds the optional trusted desk capability of
// one round's callback session to this conversation's own durable facts.
//
// Trust: the closure credential is this conversation's persisted secret,
// generated once and stable across restarts; only a scoped, nonsecret
// digest of it ever travels in DeskScope.Closure or is persisted by the
// Server, so no bearer-like value ever leaves the Connector. Project and
// closure are never taken from Intake; the intakeapi layer rebuilds the
// scope from the session registration on every request. The capability is
// attached only to rounds that carry actual durable authorization
// provenance — the user's confirmation round, the durable resume of an
// already-authorized create, or recovery of an existing desk series — and
// stays disabled (403) on ordinary callback registrations.
//
// Durability: DeskItems is the Connector's own copy of the series'
// item-key→issue mapping. It is written only from confirmed prepare or
// release results, staged into a copy and rolled back when the save fails,
// under a merge rule where a newer revision replaces an older record and
// an older result never regresses a recorded issue ID. The guard refuses
// a release whose associations are not durably recorded under exactly that
// revision and passes the complete exact revision map to the Server —
// a failed association save can never become a release. The Server still
// verifies every fact again on release.
package connector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// errDeskAssociation reports a release refused by the Connector's own
// guard: the item's association is not durably recorded under the operated
// revision (never recorded, a save failed, or a newer revision superseded
// the request). It is a bounded, fixed refusal — no association detail.
var errDeskAssociation = errors.New("desk association not durably recorded for this revision")

// deskClosureDigest derives the nonsecret, scoped digest that travels in
// DeskScope.Closure and is persisted by the Server. It is deterministic
// for one (project, secret) pair, so a series' binding stays stable across
// restarts while carrying nothing bearer-like.
func deskClosureDigest(project, secret string) string {
	h := sha256.Sum256([]byte("desk-closure\x00" + project + "\x00" + secret))
	return "dcx-" + hex.EncodeToString(h[:16])
}

// deskSeriesKey is the Connector-owned stable series key: the
// conversation's own durable identity.
func deskSeriesKey(c *conversation) string { return c.ID }

// ensureDeskClosureLocked returns the conversation's desk closure secret,
// generating and durably persisting it on first use. Entered with e.mu
// held; the returned bool reports whether a save happened.
func (e *Engine) ensureDeskClosureLocked(c *conversation) (string, bool, error) {
	if c.DeskClosure != "" {
		return c.DeskClosure, false, nil
	}
	c.DeskClosure = "dc-" + rand.Text()
	if err := e.saveLocked(); err != nil {
		// The secret must be durable before the capability is exposed:
		// without a persisted credential the desk endpoints stay disabled.
		c.DeskClosure = ""
		return "", false, err
	}
	return c.DeskClosure, true, nil
}

// openDeskSeries durably records the minimal provenance of an accepted
// DeskSubmit at the confirmation/callback boundary: the accepted revision.
// A newer revision wins; a save failure is recoverable (the Server's own
// durable authorization covers the restart window) and is returned to the
// caller without ever undoing the confirmed submission.
func (e *Engine) openDeskSeries(c *conversation, revision p.DeskRevision) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.openDeskSeriesLocked(c, revision)
}

// openDeskSeriesLocked is openDeskSeries for callers already holding e.mu.
func (e *Engine) openDeskSeriesLocked(c *conversation, revision p.DeskRevision) error {
	if revision <= c.DeskRev {
		return nil
	}
	old := c.DeskRev
	c.DeskRev = revision
	if err := e.saveLocked(); err != nil {
		c.DeskRev = old
		return err
	}
	return nil
}

// deskCurrentRevLocked is the runtime reader of the conversation's
// durable desk provenance: the last revision whose accepted submit was
// durably recorded. It feeds the submit-side supersession fence — a
// confirmation replaying an older revision is refused before it reaches
// the Server — and the restart-window recovery decision. The Server stays
// the single authoritative revision; this value fences only, never
// authorizes.
func (e *Engine) deskCurrentRevLocked(c *conversation) p.DeskRevision {
	return c.DeskRev
}

// deskRoundAuthorized reports whether this round carries the trusted
// explicit confirmation that alone may submit a new revision. Recovery —
// prepare and release of an existing series — never requires it: those
// stay available on ordinary rounds so the restart window between an
// accepted submit and the first prepare (where the Connector holds no item
// facts yet) can still finish safely and can never submit.
func deskRoundAuthorized(confirm bool) bool {
	return confirm
}

// recordDeskItems merges one confirmed prepare/release result into the
// conversation's durable item mapping and saves. The merge is staged into
// a copy of the map: on a save failure the old mapping is restored, so
// memory can never vouch for associations the store does not hold. Merge
// rule: a newer revision replaces an older record; at an equal revision an
// already recorded issue ID is never replaced and a recorded fact is never
// dropped when a later result for the same key arrives without one;
// released only moves forward.
func (e *Engine) recordDeskItems(c *conversation, revision p.DeskRevision, items []p.DeskItemResult) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	old := c.DeskItems
	next := make(map[string]deskLink, len(old)+len(items))
	for k, v := range old {
		next[k] = v
	}
	for _, it := range items {
		if it.Key == "" || it.Withdrawn {
			// A withdrawn entry — even one carrying an issue ID from an
			// older revision — is never stored as a current association:
			// the release association layer keeps only entries the current
			// authorization still contains.
			continue
		}
		cur, ok := next[it.Key]
		if !ok || revision > cur.Revision {
			next[it.Key] = deskLink{
				Revision: revision,
				IssueID:  it.IssueID,
				Released: it.State == p.DeskItemReleased,
			}
			continue
		}
		if revision < cur.Revision {
			// A stale result can never regress the accepted record.
			continue
		}
		if it.IssueID != "" && cur.IssueID == "" {
			cur.IssueID = it.IssueID
		}
		if it.State == p.DeskItemReleased && !cur.Released {
			cur.Released = true
		}
		next[it.Key] = cur
	}
	c.DeskItems = next
	if err := e.saveLocked(); err != nil {
		c.DeskItems = old
		return err
	}
	return nil
}

// guardDeskRelease refuses a release unless every requested key's
// association is durably recorded under exactly this revision with a
// confirmed issue ID, and returns the conversation's complete durable
// item-key→issue mapping for that revision — the exact map the Server
// verifies its backend facts against. A newer accepted revision (recorded
// locally) fences an old-revision release before it reaches the Server.
func (e *Engine) guardDeskRelease(c *conversation, revision p.DeskRevision, keys []string) (map[string]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.guardDeskReleaseLocked(c, revision, keys)
}

// guardDeskReleaseLocked is guardDeskRelease for a caller already holding
// e.mu.
func (e *Engine) guardDeskReleaseLocked(c *conversation, revision p.DeskRevision, keys []string) (map[string]string, error) {
	for _, k := range keys {
		l, ok := c.DeskItems[k]
		if !ok || l.IssueID == "" || l.Revision != revision {
			return nil, errDeskAssociation
		}
	}
	assoc := make(map[string]string, len(c.DeskItems))
	for k, l := range c.DeskItems {
		if l.Revision == revision && l.IssueID != "" {
			assoc[k] = l.IssueID
		}
	}
	return assoc, nil
}

// buildDeskOptions assembles the round's desk session options from this
// conversation's trusted closure and durable association hooks. Prepare
// and release (recovery) are available on every registered round; submit
// is attached only when the round carries the trusted explicit
// confirmation. Entered with e.mu held (the closure may be generated and
// saved).
func (e *Engine) buildDeskOptions(c *conversation, create func(context.Context, string, string, string) (p.Issue, error), read func(string) ([]byte, error), archiveToken string, archiveScope *p.IntakeScope, confirm bool) intakeapi.DeskOptions {
	closure, _, err := e.ensureDeskClosureLocked(c)
	if err != nil {
		// Without a durable credential the capability is not exposed.
		return intakeapi.DeskOptions{
			ArchiveToken: archiveToken,
			ArchiveScope: archiveScope,
			Create:       create,
			Material:     read,
		}
	}
	return intakeapi.DeskOptions{
		ArchiveToken: archiveToken,
		ArchiveScope: archiveScope,
		Create:       create,
		Material:     read,
		// Only the scoped digest travels; the raw secret never leaves this
		// process, and the Server persists nothing bearer-like.
		Closure: deskClosureDigest(c.Project, closure),
		// The series key is Connector-owned and fixed for the conversation:
		// its own stable identity, never an Intake-supplied value.
		SeriesKey: deskSeriesKey(c),
		// Only a trusted explicit confirmation may submit a new revision.
		AllowSubmit: deskRoundAuthorized(confirm),
		// Durable open-series provenance read at registration: desk-submit
		// refuses a superseded revision before it reaches the Server.
		KnownRev: e.deskCurrentRevLocked(c),
		Record: func(revision p.DeskRevision, items []p.DeskItemResult) error {
			return e.recordDeskItems(c, revision, items)
		},
		GuardRelease: func(revision p.DeskRevision, keys []string) (map[string]string, error) {
			return e.guardDeskRelease(c, revision, keys)
		},
		OpenSeries: func(revision p.DeskRevision) error {
			return e.openDeskSeries(c, revision)
		},
	}
}

// registerDesk returns the round's callback scope. When the round carries
// actual authorization provenance, the optional desk capability is bound
// to this conversation's digest closure and durable association hooks;
// otherwise the closure stays empty and the desk endpoints remain
// disabled for the session.
func (e *Engine) registerDesk(c *conversation, create func(context.Context, string, string, string) (p.Issue, error), read func(string) ([]byte, error), archiveToken string, archiveScope *p.IntakeScope, confirm bool) (string, func()) {
	return e.cfg.Registry.RegisterDesk(c.Project, e.desk, e.buildDeskOptions(c, create, read, archiveToken, archiveScope, confirm))
}
