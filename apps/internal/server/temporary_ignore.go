package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// temporaryIgnoreIntent is folded into a request's payload digest so the
// same request ID can never be replayed with a different temporary-ignore
// intent: the digest binds the exact original payload AND the temporary
// intent to one request across retries and restarts. The backend request
// marker mapping is untouched — the remote marker stays the plain
// project+request hash exactly like an ordinary create.
func temporaryIgnoreIntent(title, body string) string {
	return hash(title, body, "temporary-ignore")
}

// hasTemporaryIgnore reports whether the issue currently carries the
// temporary exclusion label, case-insensitively like claim admission.
func hasTemporaryIgnore(i p.Issue) bool {
	return slices.ContainsFunc(i.Labels, func(v string) bool {
		return strings.EqualFold(v, p.TemporaryIgnoreLabel)
	})
}

// temporaryIgnoreSupported reports whether the backend can attach the
// temporary exclusion label in the same write as the create, through the
// proof-carrying capability, the plain same-write capability, or both.
// A backend with neither stops before any mutation: a create-then-label
// sequence would leave a window in which a Runner could claim the issue.
func temporaryIgnoreSupported(h p.Host) bool {
	_, plain := p.TemporaryIgnore(h)
	_, proof := p.TemporaryIgnoreProof(h)
	return plain || proof
}

// CreateWithTemporaryIgnore creates an issue that carries the temporary
// exclusion label, the project's required label and the request marker in
// the same repository write, so the issue is never claimable from the
// moment it exists. It reuses the ordinary create request lock and
// receipt: the digest binds the payload and the temporary intent, a
// replay with a different payload or a different intent is rejected, and
// a replay that finds the label gone reports the actual risk together
// with the known issue ID instead of claiming protection. Ordinary
// Create, historical receipts and hosts without the capability are
// untouched.
func (s *Server) CreateWithTemporaryIgnore(ctx context.Context, name, title, body, id string) (p.Issue, error) {
	// Capability first: an unsupported backend stops before any local
	// binding or remote write, never falling back to create-then-label.
	h := s.hosts[name]
	if h == nil {
		return p.Issue{}, errors.New("project not found")
	}
	// Capability first: an unsupported backend stops before any local
	// binding or remote write, never falling back to create-then-label.
	// The proof-carrying capability stands on its own: a host that offers
	// only it is fully supported here.
	if !temporaryIgnoreSupported(h) {
		return p.Issue{}, fmt.Errorf("backend does not support attaching a label in the same write as creation; %s cannot be carried from creation and the operation was stopped before any change", p.TemporaryIgnoreLabel)
	}
	if strings.TrimSpace(title) == "" || id == "" {
		return p.Issue{}, errors.New("title and request ID required")
	}
	unlock, err := s.lockRequest(ctx, name, id)
	if err != nil {
		return p.Issue{}, err
	}
	defer unlock()
	path := filepath.Join(s.root, "requests", hash(name, id))
	sum := temporaryIgnoreIntent(title, body)
	requestID := hash(name, id)
	kind := s.projects[name].Kind
	var prev requestReceipt
	fresh := true
	if data, e := os.ReadFile(path); e == nil {
		if e = json.Unmarshal(data, &prev); e != nil {
			return p.Issue{}, e
		}
		fresh = false
	} else if !os.IsNotExist(e) {
		return p.Issue{}, e
	}
	if !fresh {
		if prev.Digest != sum {
			// Covers both a changed payload and a changed temporary
			// intent: a request bound with this label can never be
			// replayed as an ordinary create of the same payload, and
			// the reverse.
			return p.Issue{}, errors.New("request ID was used for different issue")
		}
		if prev.Issue.ID != "" {
			// A completed create replays only after a fresh read of the
			// repository facts: a label that an external edit removed is
			// reported as the actual risk, with the known issue ID
			// preserved — never as protected.
			return s.temporaryIgnoreReplay(ctx, name, requestID, prev.Issue)
		}
		// Digest-only state: an earlier temporary create is unconfirmed.
		// Verify the facts first; a recovery never writes.
		rec, found, e := host.RecoverCreate(ctx, h, requestID)
		if e != nil {
			return p.Issue{}, e
		}
		if found {
			return s.temporaryIgnoreAdopt(ctx, name, requestID, path, prev, rec)
		}
		if !host.CreateMissFinal(kind) {
			return p.Issue{}, errors.New("cannot confirm the earlier create for this request; not creating again to avoid a duplicate, retry later")
		}
		// A miss is a fact here: the earlier create never landed, so
		// this call owns the one create.
	} else {
		// Bind payload and intent before the remote mutation. A failure
		// here is a definite preflight failure: nothing was written.
		if e := s.atomicWrite(path, requestReceipt{Digest: sum, TemporaryIgnore: true}); e != nil {
			return p.Issue{}, e
		}
		// The receipt on disk now carries this digest; the local prev must
		// carry it too, or an ambiguous-create recovery in this same call
		// would persist a receipt without the digest and break every later
		// replay of the request.
		prev.Digest, prev.TemporaryIgnore = sum, true
	}
	issue, proof, e := s.temporaryIgnoreCreate(ctx, h, title, body, requestID)
	if e != nil {
		if p.Preflight(e) {
			// Nothing was written remotely: unbind so a retry can run
			// the whole create again, exactly like the ordinary path.
			if rm := os.Remove(path); rm != nil && !os.IsNotExist(rm) {
				return p.Issue{}, errors.Join(e, rm)
			}
			return p.Issue{}, e
		}
		// The write may have landed despite the error; verify before any
		// further write and adopt the real result instead of the error.
		rec, found, re := host.RecoverCreate(ctx, h, requestID)
		if re == nil && found {
			prev.TemporaryIgnore = true
			return s.temporaryIgnoreAdopt(ctx, name, requestID, path, prev, rec)
		}
		if issue.ID != "" {
			// The host returned the known issue together with the failure —
			// a readback that lacked the label, or a lost confirmation read.
			// Keep the identity and report the risk even when the marker
			// search cannot confirm it: the request must never re-create
			// over a known issue.
			prev.Digest, prev.Issue, prev.TemporaryIgnore = sum, issue, true
			if w := s.atomicWrite(path, prev); w != nil {
				// The known issue and the original failure both travel: a
				// receipt failure must not discard either into a zero record.
				return issue, errors.Join(e, w)
			}
			return issue, e
		}
		if !host.CreateMissFinal(kind) {
			return p.Issue{}, fmt.Errorf("%w (create result could not be confirmed; a later retry verifies before any further write)", e)
		}
		return p.Issue{}, e
	}
	// The known result is persisted even when the readback shows the
	// protection missing: the issue ID stays bound to this request and a
	// later replay reports the actual risk instead of re-creating. A
	// receipt write that fails must not discard the known result. The
	// proof credential from the original create response is bound in the
	// same write; a failed or ambiguous create never carries one.
	prev.Digest, prev.Issue, prev.TemporaryIgnore, prev.IgnoreProof = sum, issue, true, proof
	if e := s.atomicWrite(path, prev); e != nil {
		return issue, e
	}
	if !hasTemporaryIgnore(issue) {
		return issue, fmt.Errorf("readback does not show %s; the issue is not protected from claiming — report the actual risk, do not proceed as if it were", p.TemporaryIgnoreLabel)
	}
	return issue, nil
}

// temporaryIgnoreCreate issues the protected create through the strongest
// capability the backend offers: the proof-carrying create when the host
// provides it, the plain same-write create otherwise. The caller has
// already confirmed at least one of the two capabilities
// (temporaryIgnoreSupported). The returned proof is the bounded opaque
// credential minted from the original create response; it is never
// reconstructed or substituted here.
func (s *Server) temporaryIgnoreCreate(ctx context.Context, h p.Host, title, body, requestID string) (p.Issue, string, error) {
	if ph, ok := p.TemporaryIgnoreProof(h); ok {
		return ph.CreateWithTemporaryIgnoreProof(ctx, title, body, requestID)
	}
	ti, _ := p.TemporaryIgnore(h)
	issue, err := ti.CreateWithTemporaryIgnore(ctx, title, body, requestID)
	return issue, "", err
}

// temporaryIgnoreAdopt records a recovered issue under an unconfirmed
// temporary create receipt and replays the fresh-facts protection check.
// A receipt write that fails still returns the recovered issue: the
// backend result is known and must not be discarded with the error.
func (s *Server) temporaryIgnoreAdopt(ctx context.Context, name, requestID, path string, prev requestReceipt, rec p.Issue) (p.Issue, error) {
	prev.Issue = rec
	if e := s.atomicWrite(path, prev); e != nil {
		return rec, e
	}
	return s.temporaryIgnoreReplay(ctx, name, requestID, rec)
}

// temporaryIgnoreReplay reads the issue as the backend holds it now and
// reports the actual protection state: the known issue ID is preserved
// whether or not the protection is confirmed, a failed read is reported
// as unverified rather than protected, and the same facts a protected
// create must have (ignore label, this request's marker, the project's
// required label) are checked. A missing ignore label is reported first;
// a marker that resolves elsewhere or a missing required label never
// lets a replay present the issue as protected.
func (s *Server) temporaryIgnoreReplay(ctx context.Context, name, requestID string, issue p.Issue) (p.Issue, error) {
	current, err := s.hosts[name].Get(ctx, issue.ID)
	if err != nil {
		return issue, fmt.Errorf("issue ID preserved, but its current protection state could not be read; do not treat it as protected: %w", err)
	}
	// The original protected-create facts are judged against the fresh
	// read itself, using each backend's own marker convention: a marker
	// search that cannot run or confirm says nothing about what the read
	// shows, and a missing ignore label is reported first.
	if !hasTemporaryIgnore(current) {
		return current, fmt.Errorf("readback does not show %s; the issue is not protected from claiming — report the actual risk, do not proceed as if it were", p.TemporaryIgnoreLabel)
	}
	if v, ok := s.hosts[name].(p.RequestMarkerVerifier); ok && !v.IssueHasRequestMarker(current, requestID) {
		return current, fmt.Errorf("issue ID preserved and %s is present, but the fresh read does not carry this request's marker; do not treat it as protected", p.TemporaryIgnoreLabel)
	}
	if pr := s.projects[name]; pr.RequiredLabel != "" && !hasRequiredLabel(pr, current) {
		return current, fmt.Errorf("issue ID preserved and %s is present, but the fresh read lacks the required label %s; the issue no longer meets the project's own admission and must not proceed as protected", p.TemporaryIgnoreLabel, pr.RequiredLabel)
	}
	return current, nil
}

// RemoveTemporaryIgnore removes the temporary exclusion label from the
// issue the given request created. It never deletes an ordinary or
// manually added ignore: the request receipt must record the temporary
// intent, the issue must match the original verified result, and the
// backend must confirm the issue still carries this request's marker
// before any write. The removal intent is persisted before the mutation;
// an ambiguous removal is reconciled read-only — including after a
// restart — and a retry runs only when the earlier attempt definitely
// wrote nothing and ownership still verifies.
func (s *Server) RemoveTemporaryIgnore(ctx context.Context, name, issueID, id string) (p.Issue, error) {
	h := s.hosts[name]
	if h == nil || issueID == "" || id == "" {
		return p.Issue{}, errors.New("project, issue and request ID required")
	}
	ph, hasProof := p.TemporaryIgnoreProof(h)
	// Capability: the proof-carrying capability stands alone, and a host
	// with only the plain same-write capability keeps the original path.
	// A backend with neither stops before any change.
	if !temporaryIgnoreSupported(h) {
		return p.Issue{}, fmt.Errorf("backend does not support attaching a label in the same write as creation; %s cannot be removed because it could never have been carried from creation and the operation was stopped before any change", p.TemporaryIgnoreLabel)
	}
	unlock, err := s.lockRequest(ctx, name, id)
	if err != nil {
		return p.Issue{}, err
	}
	defer unlock()
	path := filepath.Join(s.root, "requests", hash(name, id))
	requestID := hash(name, id)
	var prev requestReceipt
	if data, e := os.ReadFile(path); e == nil {
		if e = json.Unmarshal(data, &prev); e != nil {
			return p.Issue{}, e
		}
	} else if os.IsNotExist(e) {
		// No record of this request ever creating anything: nothing here
		// proves the label belongs to this request, so never touch it.
		return p.Issue{}, errors.New("no create record for this request; the label ownership cannot be verified, the label was left unchanged")
	} else {
		return p.Issue{}, e
	}
	// Digest-only receipt: the create never completed its receipt. Bind
	// the real result from repository facts first — a removal never
	// runs against an unverified issue.
	if prev.Issue.ID == "" {
		rec, found, e := host.RecoverCreate(ctx, h, requestID)
		if e != nil {
			return p.Issue{}, fmt.Errorf("the earlier create could not be confirmed; the label was left unchanged: %w", e)
		}
		if !found {
			return p.Issue{}, errors.New("the earlier create for this request cannot be confirmed from the backend; the label was left unchanged")
		}
		prev.Issue = rec
		if e := s.atomicWrite(path, prev); e != nil {
			// The recovered identity is known even though the receipt write
			// failed; it must not be discarded.
			return rec, e
		}
	}
	if prev.Issue.ID != issueID {
		return prev.Issue, errors.New("this request created a different issue; the label was left unchanged")
	}
	if !prev.TemporaryIgnore {
		// The request created the issue ordinarily: any ignore label on
		// it was set by someone else — a manual decision this server has
		// no authority to undo. The known original issue travels with
		// the error.
		return prev.Issue, errors.New("this request did not create the issue with the temporary ignore label; the label was left unchanged")
	}
	current, e := h.Get(ctx, issueID)
	if e != nil {
		// The issue identity is already bound to this request; it must
		// travel with the error instead of being lost on a failed read.
		return prev.Issue, fmt.Errorf("the issue's current labels could not be read; the label was left unchanged: %w", e)
	}
	if !hasTemporaryIgnore(current) {
		// Facts already establish absence. Record the confirmed state so
		// later calls report it instead of removing again; this also
		// resolves a pending ambiguous removal whose label is now gone.
		if !prev.IgnoreRemoved || prev.RemovePending {
			prev.RemovePending, prev.IgnoreRemoved = false, true
			if e := s.atomicWrite(path, prev); e != nil {
				// The fresh read proved the absence; it must not be
				// discarded with the receipt failure.
				return current, e
			}
		}
		return current, nil
	}
	if prev.IgnoreRemoved {
		// This request's removal was already confirmed, and the label is
		// back: an external or manual re-add. Never remove it again.
		return current, fmt.Errorf("%s is present again after this request's confirmed removal — an external or manual change; it was left in place and the issue remains protected from claiming", p.TemporaryIgnoreLabel)
	}
	if prev.RemovePending {
		// A previous removal attempt is ambiguous: it may have landed or
		// never happened, and a re-add cannot be told from either. The
		// reconciliation above already covered confirmed absence; with
		// the label present, only a read-only report — never a repeat of
		// the uncertain deletion.
		return current, fmt.Errorf("an earlier removal could not be confirmed and %s is present; the label was left unchanged and the issue remains protected from claiming — verify the backend before proceeding", p.TemporaryIgnoreLabel)
	}
	// Ownership: the issue must still carry this request's marker before
	// any write. A marker that resolves elsewhere fails closed.
	owned, found, e := host.RecoverCreate(ctx, h, requestID)
	if e != nil {
		return current, fmt.Errorf("the request marker could not be verified; the label was left unchanged: %w", e)
	}
	if !found || owned.ID != issueID {
		return current, errors.New("the issue does not carry this request's marker; the label ownership cannot be verified, the label was left unchanged")
	}
	var removed p.Issue
	mutate := func() error {
		// Persist the removal intent before the mutation, so a crash
		// between the write and its receipt reconciles read-only on
		// recovery. A refusal below never reaches this.
		prev.RemovePending = true
		return s.atomicWrite(path, prev)
	}
	switch {
	case hasProof && prev.IgnoreProof != "":
		// The credential recorded with the original create response goes
		// back to the same host for verification. It is never logged or
		// echoed: only the bounded phase and cause of a failure travel.
		if e := mutate(); e != nil {
			// The fresh pre-call read is known evidence; a failed intent
			// persistence must not discard it (and no removal has run).
			return current, e
		}
		removed, e = ph.RemoveTemporaryIgnoreWithProof(ctx, issueID, requestID, prev.IgnoreProof)
	case hasProof:
		// A proof-capable host without a stored credential: a historical
		// receipt, or one adopted from a marker search — neither carries
		// the credential, and it is never reconstructed. The present
		// label stays; an absent label was already confirmed read-only
		// above without needing the credential.
		return current, errors.New("no create-response credential is recorded for this request; the label ownership cannot be verified, the label was left unchanged")
	default:
		if e := mutate(); e != nil {
			// The fresh pre-call read is known evidence; a failed intent
			// persistence must not discard it (and no removal has run).
			return current, e
		}
		ti, _ := p.TemporaryIgnore(h)
		removed, e = ti.RemoveTemporaryIgnore(ctx, issueID, requestID)
	}
	if e != nil {
		// The host's error result may still carry its latest verified
		// read of the issue; when it matches the identity it is better
		// evidence than the stale pre-call snapshot (for example a
		// no-write preflight failure that observed an external label
		// change). It never counts as proof of success: the error and
		// its bounded phase/cause always travel with it.
		evid := current
		if removed.ID == issueID {
			evid = removed
		}
		if p.Preflight(e) {
			// A definite preflight failure: no write happened, so the
			// pending marker is unbound and a later call may retry. The
			// issue itself is unchanged and known, so it travels with
			// the error.
			prev.RemovePending = false
			if rm := s.atomicWrite(path, prev); rm != nil {
				return evid, errors.Join(e, rm)
			}
			return evid, e
		}
		// Ambiguous outcome: reconcile read-only against the repository
		// facts instead of writing again.
		now, re := h.Get(ctx, issueID)
		detail := "the removal result could not be confirmed and the label state could not be read"
		if re == nil && hasTemporaryIgnore(now) {
			prev.Issue = now
			if rm := s.atomicWrite(path, prev); rm != nil {
				return now, errors.Join(e, rm)
			}
			detail = fmt.Sprintf("the removal failed and %s is still present; the issue remains protected, retry only after verifying the backend", p.TemporaryIgnoreLabel)
			return now, fmt.Errorf("%s (%w)", detail, e)
		}
		if re == nil && !hasTemporaryIgnore(now) {
			prev.RemovePending, prev.IgnoreRemoved, prev.Issue = false, true, now
			if rm := s.atomicWrite(path, prev); rm != nil {
				// The confirmed removal must not be lost to a receipt write
				// failure: the freshest verified result travels with it.
				return now, rm
			}
			return now, nil
		}
		// The reconciliation read failed too: the latest known evidence
		// (the host's error result when it carries the identity, else
		// the pre-call read) travels with the bounded cause.
		return evid, fmt.Errorf("%s (%w)", detail, e)
	}
	// Fresh readback decides: only a confirmed absence counts as removed.
	now, re := h.Get(ctx, issueID)
	if re != nil {
		// The host reported the removal as written, but the latest state
		// could not be read. Report exactly that, keep the removal
		// pending, and never present the stale pre-call labels as
		// current: until a fresh read confirms the absence the issue
		// must not be treated as unprotected.
		latestevid := removed
		if latestevid.ID == "" {
			latestevid = prev.Issue
		}
		return latestevid, fmt.Errorf("the removal was reported as written but the latest state could not be read; the %s removal stays pending and the issue must not be treated as unprotected until a fresh read confirms it: %w", p.TemporaryIgnoreLabel, re)
	}
	current = now
	if !hasTemporaryIgnore(current) {
		prev.RemovePending, prev.IgnoreRemoved, prev.Issue = false, true, current
		if rm := s.atomicWrite(path, prev); rm != nil {
			// The confirmed removal must not be lost to a receipt write
			// failure: the freshest verified result travels with it.
			return current, rm
		}
		return current, nil
	}
	prev.Issue = current
	if rm := s.atomicWrite(path, prev); rm != nil {
		return current, rm
	}
	return current, fmt.Errorf("readback still shows %s; the removal did not take effect and the issue remains protected — report the actual state, do not proceed as if it were removed", p.TemporaryIgnoreLabel)
}
