package server

// Issue #1196: the durable store of administrator-confirmed plan groupings
// and the optimistic-concurrency update that applies one PUT command.
//
// The store keeps ONLY confirmed facts: each stored plan is a stable plan
// ID, the administrator's optional display name, and its member credential
// IDs (redacted derived IDs — the same vocabulary as the #1193 view).
// Everything else in the GET view — unconfirmed singletons, uses, quota
// observations — is projected at read time from the node reports, so a
// report change never needs a write and rotation cannot inherit anything:
// a rotated key derives a new credential ID and appears as its own new
// unconfirmed group, while the plan keeps the old member with whatever
// (stale) facts that member still has.
//
// Durability: the whole confirmed state is one JSON document under the
// Server root (model-quota-plans/state.json), written through the shared
// atomicWrite (temp + fsync + rename). A failed write leaves the previous
// state untouched, and a restarted Server reads the same document back —
// two Server handlers built on the same root see the same confirmed plans.
//
// Concurrency: reads and the read-modify-write of an update serialize on
// modelQuotaPlanMu. The revision comparison and the write happen under
// that one lock, so two administrators (or two handlers) never silently
// overwrite one another: the loser answers 409 with the current revision.
// The node reports used for membership validation are loaded before the
// lock is taken — credentialMu is leaf-only and never nests — so a
// membership check may consult a just-changed report; the stored plan
// keeps the confirmed membership regardless, which is the honest outcome.
//
// What the store never does: it never merges credentials on its own (no
// tier, usage-similarity or reset-time inference), never deletes a plan
// that still has members, and never rewrites history beyond the command's
// own membership change. A manual confirmation also never masks a reliable
// source conflict — the conflict is projected at read time, not stored.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
)

// modelQuotaPlanMu serializes the confirmed-plan store. Lock order:
// modelQuotaPlanMu is leaf-only — it never nests under any other lock,
// and it must be taken only after any credentialMu read is finished.
var modelQuotaPlanMu sync.Mutex

// modelQuotaPlanStatePath is the single durable document of confirmed
// plan state, relative to the Server root.
func modelQuotaPlanStatePath(root string) string {
	return root + "/model-quota-plans/state.json"
}

// modelQuotaPlanStored is one confirmed plan in the durable document.
type modelQuotaPlanStored struct {
	// ID is stable across renames and membership moves.
	ID string `json:"id"`
	// Name is the administrator's display name; absent = unnamed.
	Name string `json:"name,omitempty"`
	// CredentialIDs are the confirmed members, in confirmation order.
	CredentialIDs []string `json:"credential_ids"`
}

// modelQuotaPlanStoreState is the whole durable document.
type modelQuotaPlanStoreState struct {
	// Revision increases by exactly one per accepted command. 0 means
	// nothing has ever been confirmed.
	Revision uint64 `json:"revision"`
	// Plans are the confirmed plans. Never null on the wire.
	Plans []modelQuotaPlanStored `json:"plans"`
}

// readModelQuotaPlanState reads the durable document. A missing file is
// the honest empty store (revision 0); a damaged document is an error —
// both reads and writes refuse rather than pretend the confirmations are
// gone (a silent empty view could invite a write that overwrites real
// state the file still holds).
func (s *Server) readModelQuotaPlanState() (modelQuotaPlanStoreState, error) {
	data, ok := readFactFile(modelQuotaPlanStatePath(s.root))
	if !ok {
		return modelQuotaPlanStoreState{Plans: []modelQuotaPlanStored{}}, nil
	}
	var st modelQuotaPlanStoreState
	if err := jsonUnmarshalStrict(data, &st); err != nil {
		return modelQuotaPlanStoreState{}, fmt.Errorf("套餐确认状态损坏: %v", err)
	}
	if st.Plans == nil {
		st.Plans = []modelQuotaPlanStored{}
	}
	for _, pl := range st.Plans {
		if !modelQuotaPlanIDPattern.MatchString(pl.ID) {
			return modelQuotaPlanStoreState{}, fmt.Errorf("套餐确认状态损坏: plan ID 不合法")
		}
	}
	return st, nil
}

// writeModelQuotaPlanState atomically replaces the durable document.
func (s *Server) writeModelQuotaPlanState(st modelQuotaPlanStoreState) error {
	dir := s.root + "/model-quota-plans"
	if err := ensureManagedDirUnder(s.root, dir); err != nil {
		return err
	}
	return s.atomicWrite(modelQuotaPlanStatePath(s.root), st)
}

// newModelQuotaPlanID assigns a fresh plan ID ("plan-" plus 16 lowercase
// hex). Assignment is random — a plan's identity is its creation, not its
// membership — and the durable document keeps it stable from then on.
func newModelQuotaPlanID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "plan-" + hex.EncodeToString(b[:]), nil
}

// modelQuotaPlanGroupID derives the stable identifier of an unconfirmed
// singleton group from its credential ID. It is deterministic so the same
// credential always presents the same unconfirmed plan ID across reads and
// restarts; a distinct derivation namespace (the "group:" prefix) keeps it
// from colliding with an assigned plan ID.
func modelQuotaPlanGroupID(credentialID string) string {
	sum := sha256.Sum256([]byte("group:" + credentialID))
	return "plan-" + hex.EncodeToString(sum[:8])
}

// findPlanByID returns the index of the plan with the given ID.
func findPlanByID(plans []modelQuotaPlanStored, id string) int {
	for i := range plans {
		if plans[i].ID == id {
			return i
		}
	}
	return -1
}

// findPlanByCredential returns the index of the confirmed plan whose
// members include the credential ID.
func findPlanByCredential(plans []modelQuotaPlanStored, credentialID string) int {
	for i := range plans {
		for _, id := range plans[i].CredentialIDs {
			if id == credentialID {
				return i
			}
		}
	}
	return -1
}

// removePlanCredential drops the credential from the plan; a plan left
// without members ceases to exist (a grouping of nothing is not a plan).
// Returns the updated plan slice and whether the plan was removed.
func removePlanCredential(plans []modelQuotaPlanStored, planIdx int, credentialID string) []modelQuotaPlanStored {
	pl := &plans[planIdx]
	kept := pl.CredentialIDs[:0]
	for _, id := range pl.CredentialIDs {
		if id != credentialID {
			kept = append(kept, id)
		}
	}
	pl.CredentialIDs = kept
	if len(pl.CredentialIDs) == 0 {
		return append(plans[:planIdx], plans[planIdx+1:]...)
	}
	return plans
}

// sortedStoredPlans returns the confirmed plans in stable ID order.
func sortedStoredPlans(plans []modelQuotaPlanStored) []modelQuotaPlanStored {
	out := append([]modelQuotaPlanStored(nil), plans...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// applyModelQuotaPlanCommand applies one validated command to the durable
// state and returns the read-back view. The returned status is one of
// 200 (success; view is the read-back), 400 (the command does not fit the
// current state) and 409 (revision mismatch; revision is the current one).
// A 500 escaping as error leaves the durable state untouched.
func (s *Server) applyModelQuotaPlanCommand(cmd ModelQuotaPlanCommand) (view ModelQuotaPlanView, status int, msg string, revision uint64) {
	// Membership validation needs the current report facts; load them
	// before taking the plan lock (credentialMu is leaf-only).
	known, err := s.knownCredentialIDs()
	if err != nil {
		return ModelQuotaPlanView{}, 500, "套餐额度读取失败：" + err.Error(), 0
	}
	modelQuotaPlanMu.Lock()
	defer modelQuotaPlanMu.Unlock()
	st, err := s.readModelQuotaPlanState()
	if err != nil {
		return ModelQuotaPlanView{}, 500, "套餐确认状态读取失败：" + err.Error(), 0
	}
	if cmd.Revision != st.Revision {
		return ModelQuotaPlanView{}, 409, "套餐确认状态已被他人更新：请重新读取最新状态后再提交", st.Revision
	}
	plans := st.Plans
	switch cmd.Action {
	case ModelQuotaPlanActionConfirm:
		plans, status, msg, err = s.applyPlanConfirm(plans, cmd, known)
	case ModelQuotaPlanActionRename:
		plans, status, msg, err = s.applyPlanRename(plans, cmd)
	case ModelQuotaPlanActionMove:
		plans, status, msg, err = s.applyPlanMove(plans, cmd, known)
	}
	if status != http.StatusOK || err != nil {
		if err != nil {
			return ModelQuotaPlanView{}, 500, "套餐更新失败：" + err.Error(), 0
		}
		return ModelQuotaPlanView{}, status, msg, st.Revision
	}
	st.Plans = plans
	st.Revision++
	if err := s.writeModelQuotaPlanState(st); err != nil {
		return ModelQuotaPlanView{}, 500, "套餐更新保存失败：" + err.Error(), st.Revision - 1
	}
	view, err = s.buildModelQuotaPlanView(st)
	if err != nil {
		return ModelQuotaPlanView{}, 500, "套餐额度读取失败：" + err.Error(), st.Revision
	}
	return view, http.StatusOK, "", st.Revision
}

// applyPlanConfirm confirms the listed credentials — all currently
// unconfirmed — as one plan (several IDs) or an independent plan (one ID).
// A confirm naming credentials that are already confirmed is refused:
// extending or merging confirmed plans is a move, and guessing the intent
// would risk exactly the silent overwrite the revision contract forbids.
// Re-confirming the exact same membership keeps the plan (and applies the
// name, if one is given) so a retried command is not an error.
func (s *Server) applyPlanConfirm(plans []modelQuotaPlanStored, cmd ModelQuotaPlanCommand, known map[string]bool) ([]modelQuotaPlanStored, int, string, error) {
	if err := ensureCredentialsKnown(cmd.CredentialIDs, known); err != nil {
		return plans, http.StatusBadRequest, "套餐更新命令被拒绝：" + err.Error(), nil
	}
	if err := ensureNoDuplicateCredentials(cmd.CredentialIDs); err != nil {
		return plans, http.StatusBadRequest, "套餐更新命令被拒绝：" + err.Error(), nil
	}
	var same *modelQuotaPlanStored
	for i := range plans {
		in := 0
		for _, id := range cmd.CredentialIDs {
			if findPlanByCredential(plans[i:i+1], id) == 0 {
				in++
			}
		}
		if in == len(cmd.CredentialIDs) {
			same = &plans[i]
		} else if in > 0 {
			return plans, http.StatusBadRequest,
				"套餐更新命令被拒绝：credential_ids 中已有凭据属于其他已确认计划，请使用 move 调整归属", nil
		}
	}
	if same != nil {
		same.Name = cmd.Name
		return plans, http.StatusOK, "", nil
	}
	id, err := newModelQuotaPlanID()
	if err != nil {
		return plans, http.StatusInternalServerError, "套餐更新失败：" + err.Error(), nil
	}
	plans = append(plans, modelQuotaPlanStored{ID: id, Name: cmd.Name, CredentialIDs: append([]string(nil), cmd.CredentialIDs...)})
	return plans, http.StatusOK, "", nil
}

// applyPlanRename renames (or clears the name of) a confirmed plan.
func (s *Server) applyPlanRename(plans []modelQuotaPlanStored, cmd ModelQuotaPlanCommand) ([]modelQuotaPlanStored, int, string, error) {
	idx := findPlanByID(plans, cmd.PlanID)
	if idx < 0 {
		return plans, http.StatusBadRequest, "套餐更新命令被拒绝：plan_id 不存在", nil
	}
	plans[idx].Name = cmd.Name
	return plans, http.StatusOK, "", nil
}

// applyPlanMove moves one credential. Into a confirmed plan (PlanID set),
// out as a new independent confirmation (PlanID empty, Confirm true,
// optional Name), or out back to unconfirmed (PlanID empty, Confirm false).
func (s *Server) applyPlanMove(plans []modelQuotaPlanStored, cmd ModelQuotaPlanCommand, known map[string]bool) ([]modelQuotaPlanStored, int, string, error) {
	// A move-out that confirms a new independent plan names THAT plan
	// with cmd.Name only; it never inherits the old plan's name — a
	// ceased membership is not a new key's assignment.
	from := findPlanByCredential(plans, cmd.CredentialID)
	if cmd.PlanID != "" {
		target := findPlanByID(plans, cmd.PlanID)
		if target < 0 {
			return plans, http.StatusBadRequest, "套餐更新命令被拒绝：plan_id 不存在", nil
		}
		if from == target {
			return plans, http.StatusOK, "", nil // already a member
		}
		if from < 0 && !known[cmd.CredentialID] {
			return plans, http.StatusBadRequest, "套餐更新命令被拒绝：credential_id 不是已知凭据", nil
		}
		if from >= 0 {
			plans = removePlanCredential(plans, from, cmd.CredentialID)
			if target = findPlanByID(plans, cmd.PlanID); target < 0 {
				return plans, http.StatusInternalServerError, "套餐更新失败：目标计划意外消失", nil
			}
		}
		plans[target].CredentialIDs = append(plans[target].CredentialIDs, cmd.CredentialID)
		return plans, http.StatusOK, "", nil
	}
	if from < 0 {
		if cmd.Confirm {
			return plans, http.StatusBadRequest,
				"套餐更新命令被拒绝：credential_id 不在任何已确认计划中，独立确认请使用 confirm", nil
		}
		return plans, http.StatusBadRequest,
			"套餐更新命令被拒绝：credential_id 不在任何已确认计划中，本已是未确认状态", nil
	}
	plans = removePlanCredential(plans, from, cmd.CredentialID)
	if cmd.Confirm {
		id, err := newModelQuotaPlanID()
		if err != nil {
			return plans, http.StatusInternalServerError, "套餐更新失败：" + err.Error(), nil
		}
		plans = append(plans, modelQuotaPlanStored{ID: id, Name: cmd.Name, CredentialIDs: []string{cmd.CredentialID}})
	}
	return plans, http.StatusOK, "", nil
}

// ensureCredentialsKnown refuses a command that references a credential
// no node has ever reported as identified: a plan grouping an unknown ID
// would be a fabrication, not an operations fact.
func ensureCredentialsKnown(ids []string, known map[string]bool) error {
	for _, id := range ids {
		if !known[id] {
			return fmt.Errorf("credential_id 不是已知凭据")
		}
	}
	return nil
}

// ensureNoDuplicateCredentials refuses a confirm listing the same
// credential twice — the membership order is the confirmation's own fact
// and duplicates carry no meaning.
func ensureNoDuplicateCredentials(ids []string) error {
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return fmt.Errorf("credential_ids 列表中有重复凭据")
		}
		seen[id] = true
	}
	return nil
}

// knownCredentialIDs collects every credential ID the stored reports
// currently identify. It never invents an identity from tiers, numbers or
// timing: only an identified derived ID counts.
func (s *Server) knownCredentialIDs() (map[string]bool, error) {
	records, err := s.loadCredentialReports()
	if err != nil {
		return nil, err
	}
	uses, _ := credentialUseGroups(records)
	known := make(map[string]bool, len(uses))
	for id := range uses {
		known[id] = true
	}
	return known, nil
}

// jsonUnmarshalStrict decodes a durable document, refusing unknown fields
// so a document from a foreign writer cannot silently drop facts.
func jsonUnmarshalStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
