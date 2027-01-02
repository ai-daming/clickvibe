package server

// Issue #1196 wave 1: the admin-restricted model-quota-plan contract and
// routing skeleton. This wave delivers ONLY the shared HTTP contract —
// routes, DTOs, vocabulary and the mutation envelope — so the Server and
// the Web console can be built in parallel against one anchor. It
// deliberately excludes the data projection (folding stored credential
// reports into plans), the persistence of admin confirmations and the
// business update implementation; those are later waves.
//
// Routing (under the console gate, JSON, no-store — same conventions as
// /api/model-credentials):
//
//	GET /api/model-quota-plans   the whole plan view (see ModelQuotaPlanView)
//	PUT /api/model-quota-plans   one update command (see ModelQuotaPlanCommand)
//
// The endpoint is deliberately independent of the #1193 read: the old
// /api/model-credentials view keeps its exact shape and semantics, and the
// plan read never routes through it, so neither can disturb the other.
//
// Authentication and mutation contract, identical in spirit to every other
// admin console API:
//
//   - Both reads and writes need the verified admin stamp (p.AdminUser) the
//     console gate sets for an authenticated Basic operator; everyone else
//     — an ordinary site session, an unauthenticated request — answers 401
//     and learns no plan, node or credential fact.
//   - A write from a session caller (not the Basic operator) additionally
//     obeys the same-site mutation contract enforced at the gate: same
//     origin and application/json, else 403 / 415.
//
// Skeleton honesty: GET answers the real contract shape for the empty
// store — revision 0 and no plans — which is a true statement today (no
// confirmation has ever been persisted). PUT validates the command
// completely and then answers 501 Not Implemented; it never answers 200
// and never writes anything, so the skeleton cannot create the illusion of
// a successful confirmation. The read-back-after-write and the 409
// revision-conflict behaviour are part of the contract below and are
// exercised by the later waves that implement the store.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// modelQuotaPlansPath is the plan contract's single route.
const modelQuotaPlansPath = "/api/model-quota-plans"

// modelQuotaPlanCommandMaxBytes bounds one update command. The command is
// a small envelope (an action, a name, credential IDs), so even a maximal
// honest command is far smaller; the bound refuses anything bigger.
const modelQuotaPlanCommandMaxBytes = 64 << 10

// Plan status vocabulary. Exactly one per plan.
const (
	// ModelQuotaPlanStatusConfirmed: an administrator has confirmed this
	// grouping (a shared plan with several credentials, or one credential
	// confirmed as its own independent plan). Confirmed groupings survive
	// restarts and are never silently overwritten by concurrent writers.
	ModelQuotaPlanStatusConfirmed = "confirmed"
	// ModelQuotaPlanStatusUnconfirmed: the credentials share no confirmed
	// relationship; each stands alone until an administrator confirms one.
	// The view must not merge unconfirmed credentials by tier, usage
	// similarity or reset time — absence of evidence is never a guess.
	ModelQuotaPlanStatusUnconfirmed = "unconfirmed"
	// ModelQuotaPlanStatusConflict: reliable reporting sources disagree
	// about this plan's identity facts (for example two nodes report
	// different tiers for credentials confirmed as one plan). The conflict
	// is always visible; a manual confirmation never masks it.
	ModelQuotaPlanStatusConflict = "conflict"
)

// Quota data-state vocabulary for one member's (and one plan's) quota
// display. Exactly one per quota. It distinguishes the states the #1196
// acceptance requires: a displayable snapshot, a missing observation, an
// explicit unknown, an explicit not-provided, a failed latest attempt, and
// a reliable-source conflict.
const (
	// ModelQuotaDataStateOK: a snapshot is displayed (Snapshot is present).
	ModelQuotaDataStateOK = "ok"
	// ModelQuotaDataStateMissing: no node reported any quota observation
	// for this credential (缺项). Distinct from every explicit state.
	ModelQuotaDataStateMissing = "missing"
	// ModelQuotaDataStateUnknown: the latest observation explicitly says
	// unknown — no successful history exists. Never rendered as zero.
	ModelQuotaDataStateUnknown = "unknown"
	// ModelQuotaDataStateUnavailable: the latest attempt failed; Reason
	// carries the fixed redacted cause and a retained older success may
	// still be displayed with its own time.
	ModelQuotaDataStateUnavailable = "unavailable"
	// ModelQuotaDataStateConflict: reliable sources disagree on the
	// plan-identifying snapshot facts. The single displayed snapshot is
	// the newest trusted one and SnapshotSourceNode names its origin; the
	// disagreeing per-node observations stay readable through the
	// unchanged /api/model-credentials view, so nothing is hidden.
	ModelQuotaDataStateConflict = "conflict"
	// ModelQuotaDataStateNotProvided: the latest observation explicitly
	// says the credential is identified but no supported quota source
	// exists for it — an explicit "not provided", distinct from missing
	// (nobody ever reported) and from unknown (no history).
	ModelQuotaDataStateNotProvided = "not-provided"
)

// ModelQuotaPlanView is the whole GET /api/model-quota-plans response.
type ModelQuotaPlanView struct {
	// Revision is the monotonically increasing version of the confirmed
	// state. Every successful update returns the view with the new
	// revision; a command carrying an older revision answers 409 with the
	// current revision in the error body, so two administrators never
	// silently overwrite one another. Revision 0 means nothing confirmed.
	Revision uint64 `json:"revision"`
	// Plans lists every plan — confirmed and unconfirmed — in stable
	// order. An empty store answers "plans": [], never null.
	Plans []ModelQuotaPlan `json:"plans"`
}

// ModelQuotaPlan is one displayed plan: a confirmed grouping (shared or
// independent) or a single unconfirmed credential waiting for judgment.
type ModelQuotaPlan struct {
	// ID is the plan's stable identifier. A confirmed plan keeps its ID
	// across renames and membership moves; an unconfirmed group's ID is
	// its single credential's derived ID until confirmed.
	ID string `json:"id"`
	// Name is the administrator-given display name; absent = unnamed.
	// The name is an operations label only — it never claims a provider
	// account relationship.
	Name string `json:"name,omitempty"`
	// Status is one of the ModelQuotaPlanStatus* values — confirmed or
	// unconfirmed, the administrator's grouping fact only. Data states
	// (including a reliable-source conflict) never change it: they live
	// on Quota, so "confirmed but conflicted" stays readable as such.
	Status string `json:"status"`
	// Members are the plan's credentials, each expandable to its uses.
	Members []ModelQuotaPlanMember `json:"members"`
	// Quota is the plan's single quota display — one plan shows one
	// quota: the newest trusted snapshot across the members, the latest
	// attempt with its source, and the data state. nil when no member
	// has any quota fact at all. nil only for missing; every other state
	// (unknown, not-provided, unavailable, conflict) is a real quota
	// entry without a snapshot.
	Quota *ModelQuotaPlanQuota `json:"quota,omitempty"`
}

// ModelQuotaPlanMember is one credential inside a plan: the redacted ID
// (the same derived ID vocabulary as the #1193 view), where it is used,
// and its latest quota display.
type ModelQuotaPlanMember struct {
	// CredentialID is the derived, redacted credential ID. Credential
	// values never appear anywhere in this view.
	CredentialID string `json:"credential_id"`
	// Uses are the credential's bindings — node, scope, role, project,
	// identity, position, model, CLI, provider and subject — reusing the
	// #1193 use DTO verbatim, so "which device and role consumes this
	// share" is readable without any credential value.
	Uses []CredentialAdminUse `json:"uses"`
	// Quota is the member's quota display from the single latest trusted
	// snapshot; nil when the member has no quota fact at all.
	Quota *ModelQuotaPlanQuota `json:"quota,omitempty"`
}

// ModelQuotaPlanQuota folds one credential's quota observations into the
// display contract: one latest trusted snapshot, one latest attempt, and
// the state that explains what is shown and what is missing.
type ModelQuotaPlanQuota struct {
	// DataState is one of the ModelQuotaDataState* values and states why
	// the snapshot is (or is not) present.
	DataState string `json:"data_state"`
	// Attempt is the most recent attempt across the credential's
	// reporting nodes, with its state and source, so "latest attempt
	// state" and "where it came from" are always separable facts.
	Attempt ModelQuotaPlanAttempt `json:"attempt"`
	// SnapshotStale marks a displayed snapshot that the Server's own
	// staleness judgment (credentialQuotaStaleAfter against the snapshot's
	// sampling time) considers old. It is independent of the latest
	// attempt: a member whose latest attempt failed while an older success
	// is retained shows unavailable with snapshot_stale, and a member
	// whose latest attempt succeeded shows the snapshot's own age through
	// observed_at plus this flag even when another member attempted later.
	SnapshotStale bool `json:"snapshot_stale,omitempty"`
	// SnapshotSourceCredentialID is the redacted credential ID the
	// displayed snapshot was sampled for. Meaningful on the plan-level
	// quota, where the snapshot may come from any member; on a member's
	// own quota it is the member itself and stays absent.
	SnapshotSourceCredentialID string `json:"snapshot_source_credential_id,omitempty"`
	// Snapshot is the single latest trusted snapshot — the newest
	// time-legal last success across nodes — shown once per member.
	// Different times' readings are never summed. Its window fields are
	// the shared #1195 pointers, so a missing window or a missing ratio
	// stays absent instead of becoming zero.
	Snapshot *p.CredentialQuotaSnapshot `json:"snapshot,omitempty"`
	// SnapshotSourceNode names the node the displayed snapshot was
	// sampled on (the 取样来源). Present whenever Snapshot is.
	SnapshotSourceNode string `json:"snapshot_source_node,omitempty"`
	// Conflict marks a reliable-source disagreement about the
	// plan-identifying facts; it never appears alone — DataState is
	// "conflict" when it is set.
	Conflict bool `json:"conflict,omitempty"`
}

// ModelQuotaPlanAttempt is the latest attempt's redacted conclusion and
// its source, reusing the #1195 state vocabulary verbatim.
type ModelQuotaPlanAttempt struct {
	// State is one of the p.CredentialQuotaState* values (fresh / stale /
	// unavailable / unknown / not-provided), exactly as a node concluded
	// it — the Server never upgrades a node's judgment.
	State string `json:"state"`
	// Reason is the fixed failure reason; present only with State
	// unavailable.
	Reason string `json:"reason,omitempty"`
	// AttemptAt is the attempt time (RFC 3339); absent for a credential
	// nobody has ever attempted.
	AttemptAt string `json:"attempt_at,omitempty"`
	// SourceNode is the node that reported this attempt. Absent when no
	// node has reported anything (DataState missing).
	SourceNode string `json:"source_node,omitempty"`
	// SourceCredentialID is the redacted credential ID the attempt was
	// made for. Meaningful on the plan-level attempt, where the latest
	// attempt may come from any member; absent on a member's own attempt.
	SourceCredentialID string `json:"source_credential_id,omitempty"`
}

// ModelQuotaPlanCommand is the single PUT envelope. One action per
// request, carrying the caller's seen revision for optimistic
// concurrency.
type ModelQuotaPlanCommand struct {
	// Revision is the view revision the command was composed against. A
	// mismatch with the stored revision answers 409 (with the current
	// revision in the error body) and changes nothing — the client then
	// re-reads and re-decides; a failed write is never reported as
	// success.
	Revision uint64 `json:"revision"`
	// Action is one of the ModelQuotaPlanAction* values.
	Action string `json:"action"`
	// Name is the plan name for a confirm (optional — unnamed is valid),
	// a rename (also valid when clearing the name), or a move-out with
	// Confirm true (the new independent plan's optional name).
	Name string `json:"name,omitempty"`
	// PlanID is the rename target, the move target for a move-in, or
	// empty for a move-out (Confirm decides the result).
	PlanID string `json:"plan_id,omitempty"`
	// CredentialIDs lists the credentials a confirm applies to: exactly
	// one confirms it as an independent plan, several confirm them as one
	// shared plan.
	CredentialIDs []string `json:"credential_ids,omitempty"`
	// CredentialID is the subject of a move.
	CredentialID string `json:"credential_id,omitempty"`
	// Confirm decides a move-out's result: true confirms the credential
	// as its own new (independent) plan; false cancels its confirmation
	// and returns it to the unconfirmed state. It is ignored for move-in.
	Confirm bool `json:"confirm,omitempty"`
}

// Update actions. Exactly one per command; the smallest set that covers
// confirm (single or shared), rename, and move in/out with either a
// cancelled or an independent confirmation. No standalone product-object
// management (create/delete plan) exists: plans are groupings of
// credentials, and every state change is expressed through these actions.
const (
	// ModelQuotaPlanActionConfirm: confirm one credential as an
	// independent plan or several credentials as one shared plan.
	ModelQuotaPlanActionConfirm = "confirm"
	// ModelQuotaPlanActionRename: rename (or clear the name of) a
	// confirmed plan.
	ModelQuotaPlanActionRename = "rename"
	// ModelQuotaPlanActionMove: move one credential into a confirmed plan
	// (PlanID set) or out of its plan (PlanID empty; Confirm decides
	// between an independent confirmation and returning to unconfirmed).
	ModelQuotaPlanActionMove = "move"
)

// modelQuotaPlanNameMax bounds the administrator's display name; it is a
// label, not a field for provider facts.
const modelQuotaPlanNameMax = 200

// modelQuotaPlanMaxConfirm bounds one shared confirmation.
const modelQuotaPlanMaxConfirm = 64

// modelQuotaPlanIDPattern is the stored plan-ID shape ("plan-" plus 16
// lowercase hex). It is the command-side well-formedness check for
// PlanID; assignment is the store wave's business.
var modelQuotaPlanIDPattern = regexp.MustCompile(`^plan-[0-9a-f]{16}$`)

// Validate enforces the command contract: a known action, the fields each
// action needs and no others it cannot use, well-formed redacted
// credential IDs, and a bounded name. Errors name the field, never a
// credential value.
// The command revision is NOT validated here: its presence is a decoding
// fact (an omitted or null revision is rejected during decoding, before
// Validate runs) and revision 0 is a valid value — it is the empty store's
// revision and the first PUT legitimately carries it. The store wave
// compares the decoded revision against the stored one (409 on mismatch).
func (c ModelQuotaPlanCommand) Validate() error {
	switch c.Action {
	case ModelQuotaPlanActionConfirm:
		if len(c.CredentialIDs) == 0 {
			return fmt.Errorf("confirm command needs credential_ids")
		}
		if len(c.CredentialIDs) > modelQuotaPlanMaxConfirm {
			return fmt.Errorf("confirm command lists too many credential_ids")
		}
		for _, id := range c.CredentialIDs {
			if !credentialIDPattern.MatchString(id) {
				return fmt.Errorf("confirm command credential_ids entry is not a valid credential ID")
			}
		}
		if c.CredentialID != "" || c.PlanID != "" {
			return fmt.Errorf("confirm command carries credential_id or plan_id")
		}
		if len(c.Name) > modelQuotaPlanNameMax {
			return fmt.Errorf("confirm command name is too long")
		}
	case ModelQuotaPlanActionRename:
		if c.PlanID == "" {
			return fmt.Errorf("rename command needs plan_id")
		}
		if !modelQuotaPlanIDPattern.MatchString(c.PlanID) {
			return fmt.Errorf("rename command plan_id is not a valid plan ID")
		}
		if len(c.CredentialIDs) > 0 || c.CredentialID != "" {
			return fmt.Errorf("rename command carries credential fields")
		}
		if len(c.Name) > modelQuotaPlanNameMax {
			return fmt.Errorf("rename command name is too long")
		}
	case ModelQuotaPlanActionMove:
		if c.CredentialID == "" {
			return fmt.Errorf("move command needs credential_id")
		}
		if !credentialIDPattern.MatchString(c.CredentialID) {
			return fmt.Errorf("move command credential_id is not a valid credential ID")
		}
		if len(c.CredentialIDs) > 0 {
			return fmt.Errorf("move command carries credential_ids")
		}
		if c.PlanID != "" && !modelQuotaPlanIDPattern.MatchString(c.PlanID) {
			return fmt.Errorf("move command plan_id is not a valid plan ID")
		}
		// A name is meaningful only for a move-out that confirms the
		// credential as a new independent plan; a move-in renames nothing
		// and a cancelled confirmation names nothing.
		if c.PlanID != "" || !c.Confirm {
			if c.Name != "" {
				return fmt.Errorf("move command carries a name without confirming a new independent plan")
			}
		}
		if len(c.Name) > modelQuotaPlanNameMax {
			return fmt.Errorf("move command name is too long")
		}
	default:
		return fmt.Errorf("command action is not valid")
	}
	return nil
}

// The projection and the persistence live in credential_plan_view.go and
// credential_plan_store.go; this file stays the wire contract.

// serveModelQuotaPlans answers both methods of modelQuotaPlansPath behind
// the console gate. Every response is no-store: a cached plan view could
// survive the very confirmation, move or rotation the next read must
// reflect.
func (s *Server) serveModelQuotaPlans(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, admin := p.AdminUser(r.Context()); !admin {
		writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：套餐额度读取需要已通过认证的管理员凭据")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		view, err := s.ModelQuotaPlans()
		if err != nil {
			writeSnippetErr(w, http.StatusInternalServerError, "套餐额度读取失败："+err.Error())
			return
		}
		writeSnippetJSON(w, http.StatusOK, view)
	case http.MethodPut:
		s.updateModelQuotaPlans(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT")
		writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// updateModelQuotaPlans accepts one PUT command. The revision deserves
// its own decoding step: an omitted or null revision is a malformed
// command and is rejected here, while revision 0 is a real value — the
// empty store's revision, which the first PUT legitimately carries. The
// implemented contract: 200 returns the read-back view (the new revision
// and plans, the client's 读回), 409 answers a revision conflict with the
// current revision in the error body, and 4xx/5xx failures leave the
// stored state untouched — a failed write is never reported as success.
func (s *Server) updateModelQuotaPlans(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, modelQuotaPlanCommandMaxBytes))
	dec.DisallowUnknownFields()
	var raw struct {
		Revision *uint64 `json:"revision"`
		ModelQuotaPlanCommand
	}
	if err := dec.Decode(&raw); err != nil || dec.Decode(new(any)) != io.EOF {
		writeSnippetErr(w, http.StatusBadRequest, "套餐更新命令格式无效")
		return
	}
	if raw.Revision == nil {
		writeSnippetErr(w, http.StatusBadRequest, "套餐更新命令被拒绝：command revision is required")
		return
	}
	cmd := raw.ModelQuotaPlanCommand
	cmd.Revision = *raw.Revision
	if err := cmd.Validate(); err != nil {
		writeSnippetErr(w, http.StatusBadRequest, "套餐更新命令被拒绝："+err.Error())
		return
	}
	view, status, msg, revision := s.applyModelQuotaPlanCommand(cmd)
	switch status {
	case http.StatusOK:
		writeSnippetJSON(w, http.StatusOK, view)
	case http.StatusConflict:
		writeSnippetJSON(w, http.StatusConflict, map[string]any{"error": msg, "revision": revision})
	default:
		writeSnippetErr(w, status, msg)
	}
}
