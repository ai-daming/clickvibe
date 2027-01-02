package server

// Issue #1196 implementation wave: end-to-end tests through the real HTTP
// handlers over the real on-disk store. They cover the acceptance journey:
// four keys confirmed into three plans (one shared Pro, two independent
// Max), identical unconfirmed credentials that stay separate, naming and
// correction with durable persistence read back by a reborn Server handler
// on the same directory, the quota data states (fresh, aged, missing,
// not-provided, failed with source), rotation without inheritance,
// simultaneous writes, and an injected real filesystem failure.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// planEnvAt builds a Server on an explicit root (empty root = a fresh
// temp dir) so a reborn handler can mount the same directory.
func planEnvAt(t *testing.T, root string) (*Server, http.Handler, string, *fixture, p.Project) {
	t.Helper()
	demo, fd := boardRepo(t, "demo", "t1", "t2", "t3")
	if root == "" {
		root = t.TempDir()
	}
	s, err := New(root, []p.Project{demo}, map[string]p.Host{"demo": fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, s.Handler(credentialRunnerToken, "admin", "pass", &deskProbe{}), root, fd, demo
}

// hex64 builds a 64-hex-char key string by repeating s.
func hex64(s string) string {
	for len(s) < 64 {
		s += s
	}
	return s[:64]
}

func planGet(t *testing.T, h http.Handler) ModelQuotaPlanView {
	t.Helper()
	w := planReq(t, h, "GET", "", true, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("plan GET: %d %s", w.Code, w.Body.String())
	}
	var view ModelQuotaPlanView
	credentialDecode(t, w, &view)
	return view
}

func planPut(t *testing.T, h http.Handler, cmd ModelQuotaPlanCommand) *httptest.ResponseRecorder {
	t.Helper()
	return planReq(t, h, "PUT", planCommand(t, cmd), true,
		map[string]string{"Content-Type": "application/json"})
}

func planFind(view ModelQuotaPlanView, id string) (ModelQuotaPlan, bool) {
	for _, pl := range view.Plans {
		if pl.ID == id {
			return pl, true
		}
	}
	return ModelQuotaPlan{}, false
}

func planIDOfCredential(t *testing.T, view ModelQuotaPlanView, credentialID string) string {
	t.Helper()
	for _, pl := range view.Plans {
		for _, m := range pl.Members {
			if m.CredentialID == credentialID {
				return pl.ID
			}
		}
	}
	t.Fatalf("credential %s is in no plan of %+v", credentialID, view)
	return ""
}

// seedQuotaNodes posts one report per node with the given candidates and
// observations through the real node channel.
func seedQuotaNodes(t *testing.T, h http.Handler, node string, candidates []p.CredentialCandidate, obs []p.CredentialQuotaObservation) {
	t.Helper()
	w := credentialPost(t, h, credentialRunnerToken, node, quotaReportBody(t, node, candidates, obs))
	if w.Code != http.StatusOK {
		t.Fatalf("seed report %s: %d %s", node, w.Code, w.Body.String())
	}
}

func planMembers(t *testing.T, view ModelQuotaPlanView, planID string) []ModelQuotaPlanMember {
	t.Helper()
	pl, ok := planFind(view, planID)
	if !ok {
		t.Fatalf("plan %s missing: %+v", planID, view)
	}
	return pl.Members
}

// TestModelQuotaPlanE2E1196 walks the acceptance journey over real HTTP:
// four keys, confirmations into three plans, restart-read-back through a
// reborn handler on the same directory, and the untouched #1193 view.
func TestModelQuotaPlanE2E1196(t *testing.T) {
	t.Parallel()
	_, h, root, _, _ := planEnvAt(t, "")
	k1 := credentialID(hex64("1101aa1101aa1101101101101101101101101101101101101101101101101101"))
	k2 := credentialID(hex64("1102bb1102bb1102102102102102102102102102102102102102102102102102"))
	k3 := credentialID(hex64("1103cc1103cc1103103103103103103103103103103103103103103103103103"))
	k4 := credentialID(hex64("1104dd1104dd1104104104104104104104104104104104104104104104104104"))
	recent := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k1, ""), credentialCandidate(1, k2, ""), credentialCandidate(2, k3, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k1, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro",
				p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.2)})),
			quotaObs(k2, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
			quotaObs(k3, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "max")),
		})
	seedQuotaNodes(t, h, "aabbccdd00000002",
		[]p.CredentialCandidate{credentialCandidate(0, k4, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k4, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "max")),
		})

	// Before any confirmation: four unconfirmed groups — the two pro
	// snapshots are numerically identical but stay separate, because
	// similarity is never affiliation evidence.
	view := planGet(t, h)
	if view.Revision != 0 || len(view.Plans) != 4 {
		t.Fatalf("initial view: revision %d plans %d", view.Revision, len(view.Plans))
	}
	for _, pl := range view.Plans {
		if pl.Status != ModelQuotaPlanStatusUnconfirmed || len(pl.Members) != 1 {
			t.Fatalf("initial plan not a single unconfirmed group: %+v", pl)
		}
		if pl.Quota == nil || pl.Quota.DataState != ModelQuotaDataStateOK || pl.Quota.Snapshot == nil {
			t.Fatalf("unconfirmed plan quota not folded to plan level: %+v", pl)
		}
		if pl.Quota.SnapshotSourceCredentialID != pl.Members[0].CredentialID {
			t.Fatalf("plan-level snapshot source not the member itself: %+v", pl.Quota)
		}
	}
	idOfK1 := planIDOfCredential(t, view, k1)
	idOfK2 := planIDOfCredential(t, view, k2)
	if idOfK1 == idOfK2 {
		t.Fatalf("identical unconfirmed credentials merged: %s", idOfK1)
	}
	// The unconfirmed IDs are stable and deterministic.
	if again := planGet(t, h); planIDOfCredential(t, again, k1) != idOfK1 {
		t.Fatal("unconfirmed group ID is not stable")
	}

	// The administrator confirms the two pro keys as one shared plan.
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{k1, k2}, Name: "Pro 共享"})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm shared: %d %s", w.Code, w.Body.String())
	}
	var readBack ModelQuotaPlanView
	credentialDecode(t, w, &readBack)
	if readBack.Revision != 1 || len(readBack.Plans) != 3 {
		t.Fatalf("read-back after confirm: revision %d plans %d", readBack.Revision, len(readBack.Plans))
	}
	shared, ok := planFind(readBack, planIDOfCredential(t, readBack, k1))
	if !ok || shared.Status != ModelQuotaPlanStatusConfirmed || shared.Name != "Pro 共享" || len(shared.Members) != 2 {
		t.Fatalf("shared plan read-back: %+v", shared)
	}
	if shared.ID == idOfK1 || shared.ID == idOfK2 {
		t.Fatal("confirmed plan must keep its own assigned ID, not the group ID")
	}
	if !modelQuotaPlanIDPattern.MatchString(shared.ID) {
		t.Fatalf("plan ID shape: %s", shared.ID)
	}
	// The confirmed plan shows ONE quota: newest snapshot, its source
	// named; the member's own windows stay available for source
	// inspection, but the plan renders the window once.
	if shared.Quota == nil || shared.Quota.DataState != ModelQuotaDataStateOK ||
		shared.Quota.SnapshotSourceCredentialID == "" || shared.Quota.Snapshot == nil {
		t.Fatalf("plan-level quota: %+v", shared.Quota)
	}

	// Confirm the two max keys as independent plans, then rename one.
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: 1, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k3}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm k3: %d %s", w.Code, w.Body.String())
	}
	var v2 ModelQuotaPlanView
	credentialDecode(t, w, &v2)
	k3Plan := planIDOfCredential(t, v2, k3)
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: 2, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k4}, Name: "Max 独立"})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm k4: %d %s", w.Code, w.Body.String())
	}
	var v3 ModelQuotaPlanView
	credentialDecode(t, w, &v3)
	k4Plan := planIDOfCredential(t, v3, k4)
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: 3, Action: ModelQuotaPlanActionRename, PlanID: k3Plan, Name: "Max 备用"})
	if w.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	if k4Plan == k3Plan {
		t.Fatal("independent confirms produced one plan")
	}

	// The read view: exactly three confirmed plans covering four keys.
	view = planGet(t, h)
	if view.Revision != 4 || len(view.Plans) != 3 {
		t.Fatalf("final view: revision %d plans %d", view.Revision, len(view.Plans))
	}
	members := 0
	for _, pl := range view.Plans {
		if pl.Status != ModelQuotaPlanStatusConfirmed {
			t.Fatalf("plan left unconfirmed: %+v", pl)
		}
		members += len(pl.Members)
	}
	if members != 4 {
		t.Fatalf("plans cover %d members, want 4", members)
	}
	if pl, _ := planFind(view, k3Plan); pl.Name != "Max 备用" {
		t.Fatalf("rename not read back: %+v", pl)
	}

	// A reborn Server handler on the same directory reads the same
	// confirmed state — the persistence is durable, not in-memory.
	s2, h2, _, _, _ := planEnvAt(t, root)
	view2 := planGet(t, h2)
	if view2.Revision != view.Revision || len(view2.Plans) != len(view.Plans) {
		t.Fatalf("reborn view: revision %d plans %d", view2.Revision, len(view2.Plans))
	}
	for _, pl := range view.Plans {
		got, ok := planFind(view2, pl.ID)
		if !ok || got.Name != pl.Name || got.Status != pl.Status || len(got.Members) != len(pl.Members) {
			t.Fatalf("reborn plan differs: %+v vs %+v", got, pl)
		}
	}
	_ = s2

	// The #1193 view is untouched: the same four groups with their quota
	// observations are still there.
	cred := adminView1195(t, h)
	if len(cred.Credentials) != 4 {
		t.Fatalf("model-credentials view: %d groups", len(cred.Credentials))
	}
	for _, id := range []string{k1, k2, k3, k4} {
		if _, ok := groupQuota1195(cred, id); !ok {
			t.Fatalf("model-credentials lost group %s", id)
		}
	}
}

// TestModelQuotaPlanCorrection1196 covers naming and correction: move in,
// move out back to unconfirmed, move out as a new independent confirmation
// (with its own optional name, never inheriting the old plan's name), and
// a rename that clears the name.
func TestModelQuotaPlanCorrection1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	k1 := credentialID(hex64("2201aa2201aa2201201201201201201201201201201201201201201201201201"))
	k2 := credentialID(hex64("2202bb2202bb2202202202202202202202202202202202202202202202202202"))
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k1, ""), credentialCandidate(1, k2, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k1, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
			quotaObs(k2, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "max")),
		})

	confirm := func(rev uint64, ids ...string) ModelQuotaPlanView {
		t.Helper()
		w := planPut(t, h, ModelQuotaPlanCommand{Revision: rev, Action: ModelQuotaPlanActionConfirm, CredentialIDs: ids, Name: "共享组"})
		if w.Code != http.StatusOK {
			t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
		}
		var v ModelQuotaPlanView
		credentialDecode(t, w, &v)
		return v
	}
	v := confirm(0, k1, k2)
	shared := planIDOfCredential(t, v, k1)

	// Move k2 out, back to unconfirmed: the plan keeps its ID and name
	// with one member left; k2 returns as its own unconfirmed group.
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: v.Revision, Action: ModelQuotaPlanActionMove, CredentialID: k2, Confirm: false})
	if w.Code != http.StatusOK {
		t.Fatalf("move out cancel: %d %s", w.Code, w.Body.String())
	}
	var v2 ModelQuotaPlanView
	credentialDecode(t, w, &v2)
	pl, _ := planFind(v2, shared)
	if len(pl.Members) != 1 || pl.Name != "共享组" {
		t.Fatalf("plan after move-out cancel: %+v", pl)
	}
	if idOfK2 := planIDOfCredential(t, v2, k2); idOfK2 == shared {
		t.Fatal("moved-out credential must not stay in the plan")
	}

	// Move it back in.
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: v2.Revision, Action: ModelQuotaPlanActionMove, CredentialID: k2, PlanID: shared})
	if w.Code != http.StatusOK {
		t.Fatalf("move in: %d %s", w.Code, w.Body.String())
	}
	var v3 ModelQuotaPlanView
	credentialDecode(t, w, &v3)
	if idOfK2 := planIDOfCredential(t, v3, k2); idOfK2 != shared {
		t.Fatal("move-in did not land in the target plan")
	}

	// Move out as an independent confirmation, named: a NEW plan ID, the
	// given name — never the old plan's name.
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: v3.Revision, Action: ModelQuotaPlanActionMove, CredentialID: k2, Confirm: true, Name: "Max 独立"})
	if w.Code != http.StatusOK {
		t.Fatalf("move out confirm: %d %s", w.Code, w.Body.String())
	}
	var v4 ModelQuotaPlanView
	credentialDecode(t, w, &v4)
	k2Plan := planIDOfCredential(t, v4, k2)
	if k2Plan == shared {
		t.Fatal("independent move-out kept the old plan ID")
	}
	pl, _ = planFind(v4, k2Plan)
	if pl.Status != ModelQuotaPlanStatusConfirmed || pl.Name != "Max 独立" {
		t.Fatalf("independent plan: %+v", pl)
	}

	// A move-out confirm without a name stays unnamed; rename clears it.
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: v4.Revision, Action: ModelQuotaPlanActionRename, PlanID: k2Plan, Name: ""})
	if w.Code != http.StatusOK {
		t.Fatalf("clear name: %d %s", w.Code, w.Body.String())
	}
	var v5 ModelQuotaPlanView
	credentialDecode(t, w, &v5)
	if pl, _ = planFind(v5, k2Plan); pl.Name != "" {
		t.Fatalf("name not cleared: %+v", pl)
	}

	// Wrong-state commands are refused, never guessed: confirming an
	// already-confirmed credential from another plan, renaming a missing
	// plan, moving an unknown credential, a move-in naming a plan.
	for _, cmd := range []ModelQuotaPlanCommand{
		{Revision: v5.Revision, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k1, k2}},
		{Revision: v5.Revision, Action: ModelQuotaPlanActionRename, PlanID: "plan-0000000000000000"},
		{Revision: v5.Revision, Action: ModelQuotaPlanActionMove, CredentialID: credentialID(strings.Repeat("99", 32)), PlanID: shared},
		{Revision: v5.Revision, Action: ModelQuotaPlanActionMove, CredentialID: k1, PlanID: k2Plan, Name: "nope"},
	} {
		if w := planPut(t, h, cmd); w.Code != http.StatusBadRequest {
			t.Fatalf("wrong-state command %+v: %d %s", cmd, w.Code, w.Body.String())
		}
	}
}

// TestModelQuotaPlanQuotaStates1196 pins the quota data states and their
// sources at member and plan level: an aged snapshot stays clear even
// when another member attempted later, a failed attempt keeps its fixed
// reason and source, missing/not-provided/unknown stay distinct, and
// retained older successes are marked snapshot_stale.
func TestModelQuotaPlanQuotaStates1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	kA := credentialID(hex64("3301aa3301aa3301301301301301301301301301301301301301301301301301")) // fresh snapshot
	kB := credentialID(hex64("3302bb3302bb3302302302302302302302302302302302302302302302302302")) // failed later, retained old success
	kC := credentialID(hex64("3303cc3303cc3303303303303303303303303303303303303303303303303303")) // aged snapshot
	kD := credentialID(hex64("3304dd3304dd3303403403403403403403403403403403403403403403403404")) // no observation at all
	kE := credentialID(hex64("3305ee3305ee3303503503503503503503503503503503503503503503503505")) // not provided
	kF := credentialID(hex64("3306ff3306ff3303603603603603603603603603603603603603603603603606")) // unknown
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Truncate(time.Second)
	aged := now.Add(-20 * time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{
			credentialCandidate(0, kA, ""), credentialCandidate(1, kB, ""),
			credentialCandidate(2, kC, ""), credentialCandidate(3, kD, ""),
			credentialCandidate(4, kE, ""), credentialCandidate(5, kF, ""),
		},
		[]p.CredentialQuotaObservation{
			quotaObs(kA, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro",
				p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.5)})),
			quotaObs(kB, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, now.Add(-time.Minute).Truncate(time.Second),
				quotaSnapshot(aged.Add(-time.Hour), "lite")),
			quotaObs(kC, p.CredentialQuotaStateFresh, "", aged, quotaSnapshot(aged, "max")),
			quotaObs(kE, p.CredentialQuotaStateNotProvided, "", recent, nil),
			quotaObs(kF, p.CredentialQuotaStateUnknown, "", recent, nil),
		})

	// Unconfirmed singletons first: every state is distinguishable.
	view := planGet(t, h)
	quotaOf := func(id string) *ModelQuotaPlanQuota {
		t.Helper()
		pl, ok := planFind(view, planIDOfCredential(t, view, id))
		if !ok {
			t.Fatalf("no plan for %s", id)
		}
		return pl.Quota
	}
	if q := quotaOf(kA); q == nil || q.DataState != ModelQuotaDataStateOK || q.Snapshot == nil || q.SnapshotStale {
		t.Fatalf("fresh member quota: %+v", q)
	}
	if q := quotaOf(kB); q == nil || q.DataState != ModelQuotaDataStateUnavailable ||
		q.Attempt.State != p.CredentialQuotaStateUnavailable || q.Attempt.Reason != p.CredentialQuotaReasonDenied ||
		q.Attempt.SourceNode != "aabbccdd00000001" || q.Snapshot == nil || !q.SnapshotStale {
		t.Fatalf("failed member quota: %+v", q)
	}
	if q := quotaOf(kC); q == nil || q.DataState != ModelQuotaDataStateOK || q.Snapshot == nil || !q.SnapshotStale {
		t.Fatalf("aged member quota must stay ok with snapshot_stale: %+v", q)
	}
	if q := quotaOf(kD); q != nil {
		t.Fatalf("missing member must omit quota entirely: %+v", q)
	}
	if q := quotaOf(kE); q == nil || q.DataState != ModelQuotaDataStateNotProvided || q.Snapshot != nil {
		t.Fatalf("not-provided member quota: %+v", q)
	}
	if q := quotaOf(kF); q == nil || q.DataState != ModelQuotaDataStateUnknown || q.Snapshot != nil {
		t.Fatalf("unknown member quota: %+v", q)
	}

	// The shared plan of kA+kB: kA holds the newest trusted snapshot, kB
	// attempted later and failed. The plan shows ONE quota — kA's
	// snapshot with its own sampling time and source — and the latest
	// attempt (kB's failure) separately, with its source credential, so
	// the snapshot's age stays clear even though kB attempted later.
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: view.Revision, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{kA, kB}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm shared states: %d %s", w.Code, w.Body.String())
	}
	var v ModelQuotaPlanView
	credentialDecode(t, w, &v)
	pl, _ := planFind(v, planIDOfCredential(t, v, kA))
	q := pl.Quota
	if q == nil || q.DataState != ModelQuotaDataStateOK || q.Conflict {
		t.Fatalf("plan quota state: %+v", q)
	}
	if q.Snapshot == nil || !q.Snapshot.ObservedAt.Equal(recent) {
		t.Fatalf("plan snapshot is not kA's newest trusted one: %+v", q.Snapshot)
	}
	if q.SnapshotSourceCredentialID != kA || q.SnapshotSourceNode != "aabbccdd00000001" {
		t.Fatalf("plan snapshot source: %+v", q)
	}
	if q.Attempt.State != p.CredentialQuotaStateUnavailable || q.Attempt.SourceCredentialID != kB {
		t.Fatalf("plan attempt must be kB's later failure with its source: %+v", q.Attempt)
	}
	if q.SnapshotStale {
		t.Fatal("recent snapshot must not be snapshot_stale")
	}
	// The members keep their own quota states for source inspection.
	var mKQ *ModelQuotaPlanQuota
	for _, m := range pl.Members {
		if m.CredentialID == kB {
			mKQ = m.Quota
		}
	}
	if mKQ == nil || mKQ.DataState != ModelQuotaDataStateUnavailable || mKQ.Snapshot == nil {
		t.Fatalf("member quota after plan fold: %+v", mKQ)
	}
}

// TestModelQuotaPlanConflict1196: a reliable conflict is two nodes'
// current observations of the SAME credential disagreeing on tier; it is
// visible, survives confirmation and never blocks editing. An old vs a
// current observation disagreeing is an ordinary upgrade, not a conflict;
// two members with different tiers is not a conflict either.
func TestModelQuotaPlanConflict1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	kC := credentialID(hex64("4401cc4401cc4401401401401401401401401401401401401401401401401401"))
	kD := credentialID(hex64("4402dd4402dd4402402402402402402402402402402402402402402402402402"))
	kE := credentialID(hex64("4403ee4403ee4403403403403403403403403403403403403403403403403403"))
	now := time.Now().UTC()
	recent := now.Add(-time.Minute).Truncate(time.Second)
	aged := now.Add(-30 * time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, kC, ""), credentialCandidate(1, kD, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(kC, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
			quotaObs(kD, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "max")),
		})
	seedQuotaNodes(t, h, "aabbccdd00000002",
		[]p.CredentialCandidate{credentialCandidate(0, kC, ""), credentialCandidate(1, kE, "")},
		[]p.CredentialQuotaObservation{
			// Same credential, current, different tier: a reliable conflict.
			quotaObs(kC, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "max")),
			// Same credential, but aged: an ordinary upgrade, no conflict.
			quotaObs(kE, p.CredentialQuotaStateFresh, "", aged, quotaSnapshot(aged, "lite")),
		})

	view := planGet(t, h)
	qC := func() *ModelQuotaPlanQuota {
		pl, _ := planFind(view, planIDOfCredential(t, view, kC))
		return pl.Quota
	}()
	if qC == nil || qC.DataState != ModelQuotaDataStateConflict || !qC.Conflict {
		t.Fatalf("reliable conflict not visible: %+v", qC)
	}
	// The displayed snapshot stays the newest trusted one; nothing hidden.
	if qC.Snapshot == nil || qC.Snapshot.Tier == "" {
		t.Fatalf("conflict plan lost its snapshot: %+v", qC)
	}
	// node-b's aged lite must NOT demote the same credential into a
	// conflict-by-upgrade, and two members with different tiers (kD max
	// vs the old kE lite) must not conflict either.
	plD, _ := planFind(view, planIDOfCredential(t, view, kD))
	if plD.Quota == nil || plD.Quota.Conflict || plD.Quota.DataState == ModelQuotaDataStateConflict {
		t.Fatalf("cross-member tier difference must not conflict: %+v", plD.Quota)
	}
	plE, _ := planFind(view, planIDOfCredential(t, view, kE))
	if plE.Quota == nil || plE.Quota.Conflict || plE.Quota.DataState == ModelQuotaDataStateConflict {
		t.Fatalf("stale-vs-current disagreement must not conflict: %+v", plE.Quota)
	}

	// Confirmation proceeds despite the conflict and the conflict stays
	// visible afterwards (never masked, never blocking).
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: view.Revision, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{kC, kD}, Name: "冲突中的确认"})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm despite conflict: %d %s", w.Code, w.Body.String())
	}
	var v ModelQuotaPlanView
	credentialDecode(t, w, &v)
	pl, _ := planFind(v, planIDOfCredential(t, v, kC))
	if pl.Status != ModelQuotaPlanStatusConfirmed {
		t.Fatalf("confirmed status lost: %+v", pl)
	}
	if pl.Quota == nil || pl.Quota.DataState != ModelQuotaDataStateConflict || !pl.Quota.Conflict {
		t.Fatalf("confirmation masked the conflict: %+v", pl.Quota)
	}
}

// TestModelQuotaPlanRotation1196: after a key rotation the new key is its
// own unconfirmed group — it inherits nothing from the old key's plan —
// while the plan keeps the ceased member distinguishable from a new key.
func TestModelQuotaPlanRotation1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	k1 := credentialID(hex64("5501aa5501aa5501501501501501501501501501501501501501501501501501"))
	kNew := credentialID(hex64("5502bb5502bb5502502502502502502502502502502502502502502502502502"))
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k1, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k1, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
		})
	view := planGet(t, h)
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: view.Revision, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{k1}, Name: "Pro 独享"})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}

	// The node rotates: k1 is gone from its configuration, kNew appears.
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, kNew, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(kNew, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
		})
	view = planGet(t, h)
	pl, ok := planFind(view, planIDOfCredential(t, view, kNew))
	if !ok || pl.Status != ModelQuotaPlanStatusUnconfirmed || pl.Name != "" {
		t.Fatalf("rotated key inherited a confirmation: %+v", pl)
	}
	// The old plan keeps the ceased member: membership is never silently
	// rewritten, and the ceased use is distinguishable from a new key
	// (empty uses, missing quota — not a vanished plan).
	oldPlanID := ""
	for _, p2 := range view.Plans {
		if p2.ID == "plan-0000000000000000" {
			continue
		}
		for _, m := range p2.Members {
			if m.CredentialID == k1 {
				oldPlanID = p2.ID
			}
		}
	}
	if oldPlanID == "" {
		t.Fatal("confirmed plan vanished after rotation")
	}
	pl, _ = planFind(view, oldPlanID)
	if pl.Status != ModelQuotaPlanStatusConfirmed || pl.Name != "Pro 独享" {
		t.Fatalf("plan after rotation: %+v", pl)
	}
	member := pl.Members[0]
	if member.CredentialID != k1 || len(member.Uses) != 0 || member.Quota != nil {
		t.Fatalf("ceased member not distinguishable from a new key: %+v", member)
	}
}

// TestModelQuotaPlanConcurrent1196: two simultaneous writers at the same
// revision — exactly one wins, the loser answers 409 with the current
// revision, and the stored state is never silently overwritten.
func TestModelQuotaPlanConcurrent1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	k1 := credentialID(hex64("6601aa6601aa6601601601601601601601601601601601601601601601601601"))
	k2 := credentialID(hex64("6602bb6602bb6602602602602602602602602602602602602602602602602602"))
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k1, ""), credentialCandidate(1, k2, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k1, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
			quotaObs(k2, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "max")),
		})
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, id := range []string{k1, k2} {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			w := planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{id}})
			codes[i] = w.Code
		}(i, id)
	}
	wg.Wait()
	if !((codes[0] == http.StatusOK && codes[1] == http.StatusConflict) ||
		(codes[0] == http.StatusConflict && codes[1] == http.StatusOK)) {
		t.Fatalf("concurrent writes: %v", codes)
	}
	view := planGet(t, h)
	if view.Revision != 1 || len(view.Plans) != 2 {
		t.Fatalf("after concurrent writes: revision %d plans %d", view.Revision, len(view.Plans))
	}
	confirmedCount := 0
	for _, pl := range view.Plans {
		if pl.Status == ModelQuotaPlanStatusConfirmed {
			confirmedCount++
		} else if pl.Status != ModelQuotaPlanStatusUnconfirmed || len(pl.Members) != 1 {
			t.Fatalf("loser state corrupted: %+v", pl)
		}
	}
	if confirmedCount != 1 {
		t.Fatalf("exactly one confirmation may stand, got %d: %+v", confirmedCount, view.Plans)
	}
}

// TestModelQuotaPlanFilesystemFailure1196 injects real filesystem
// failures, separated by where they bite. A parent path planted with a
// regular file is not genuine absence: the write fails AND the read now
// fails closed instead of collapsing into an empty store. A write failure
// with a genuinely absent state (the Server's temp root blocked, so the
// committing write cannot stage) answers 500 with nothing reported as
// success and leaves the read honest: revision 0, one unconfirmed group.
func TestModelQuotaPlanFilesystemFailure1196(t *testing.T) {
	t.Parallel()
	_, h, root, _, _ := planEnvAt(t, "")
	k1 := credentialID(hex64("7701aa7701aa7701701701701701701701701701701701701701701701701701"))
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k1, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k1, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
		})
	// Block the store directory path with a regular file.
	blocked := filepath.Join(root, "model-quota-plans")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k1}})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("filesystem failure: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), k1) {
		t.Fatalf("500 leaks the credential ID: %s", w.Body.String())
	}
	// The planted path is not absence: the read refuses too, fail closed.
	w = planReq(t, h, "GET", "", true, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("planted parent path read: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "不可读取") {
		t.Fatalf("planted parent path message: %s", w.Body.String())
	}
	// The planted bytes are untouched.
	if b, err := os.ReadFile(blocked); err != nil || string(b) != "not a directory" {
		t.Fatalf("planted path modified: %v %q", err, b)
	}

	// A write failure with a genuinely absent state: the Server's temp
	// root is replaced by a regular file, so the committing write cannot
	// stage. The PUT answers 500, nothing is reported as success, and the
	// read stays the honest empty store — the store directory itself was
	// created, but no state document exists.
	_, h2, root2, _, _ := planEnvAt(t, "")
	k2 := credentialID(hex64("7702bb7702bb7702702702702702702702702702702702702702702702702702"))
	seedQuotaNodes(t, h2, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k2, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k2, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
		})
	tmpRoot := filepath.Join(root2, "tmp")
	if err := os.RemoveAll(tmpRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpRoot, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	w = planPut(t, h2, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k2}})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("staging failure: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), k2) {
		t.Fatalf("staging 500 leaks the credential ID: %s", w.Body.String())
	}
	view := planGet(t, h2)
	if view.Revision != 0 || len(view.Plans) != 1 || view.Plans[0].Status != ModelQuotaPlanStatusUnconfirmed {
		t.Fatalf("read-back after failed write: %+v", view)
	}
}

// TestModelQuotaPlanDamagedState1196: a damaged durable document refuses
// reads and writes instead of pretending the confirmations are gone.
func TestModelQuotaPlanDamagedState1196(t *testing.T) {
	t.Parallel()
	_, h, root, _, _ := planEnvAt(t, "")
	if err := os.MkdirAll(filepath.Join(root, "model-quota-plans"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "model-quota-plans", "state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := planReq(t, h, "GET", "", true, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("damaged state GET: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "损坏") {
		t.Fatalf("damaged state message: %s", w.Body.String())
	}
	k1 := credentialID(hex64("8801aa8801aa8801801801801801801801801801801801801801801801801801"))
	w = planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k1}})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("damaged state PUT: %d %s", w.Code, w.Body.String())
	}
}

// TestModelQuotaPlanUnknownCredential1196: a confirm naming a credential
// no node ever identified is refused — a plan grouping an unknown ID would
// be a fabrication.
func TestModelQuotaPlanUnknownCredential1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	unknown := credentialID(strings.Repeat("ab", 32))
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{unknown}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown credential: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), unknown) {
		t.Fatalf("400 echoes the credential ID: %s", w.Body.String())
	}
	view := planGet(t, h)
	if view.Revision != 0 || len(view.Plans) != 0 {
		t.Fatalf("refused command wrote state: %+v", view)
	}
}

// TestModelQuotaPlanVisitorBoundary1196: an ordinary visitor — a site
// session without the admin stamp, and any unauthenticated caller — learns
// no plan, credential or quota fact from either method.
func TestModelQuotaPlanVisitorBoundary1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	k1 := credentialID(hex64("9901aa9901aa9901901901901901901901901901901901901901901901901901"))
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	seedQuotaNodes(t, h, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, k1, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(k1, p.CredentialQuotaStateFresh, "", recent, quotaSnapshot(recent, "pro")),
		})
	view := planGet(t, h)
	w := planReq(t, h, "PUT", planCommand(t, ModelQuotaPlanCommand{Revision: view.Revision, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{k1}}), false,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated PUT: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"plans"`) || strings.Contains(w.Body.String(), k1) {
		t.Fatalf("401 body leaks plan facts: %s", w.Body.String())
	}
	// A session-class PUT without a site session is refused before any
	// admin fact is consulted.
	w = planReq(t, h, "PUT", fmt.Sprintf(`{"revision":%d,"action":"confirm","credential_ids":["%s"]}`, view.Revision, k1), false,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("session-less PUT: %d %s", w.Code, w.Body.String())
	}
	// Nothing was written.
	if again := planGet(t, h); again.Revision != view.Revision || len(again.Plans) != len(view.Plans) {
		t.Fatalf("visitor wrote state: %+v", again)
	}
}

// TestModelQuotaPlanCrossNodeSnapshot1196 proves over real HTTP that a
// member's snapshot and its latest attempt are independent facts, each
// with its own source: Runner A succeeds at t2, Runner B attempts later
// and fails — the GET shows A's t2 snapshot plus B's t3 failure, never B's
// older retained value (or nothing) in place of A's newer success. An
// explicit unavailable with no retained success leaves A's snapshot
// intact too. Same-second attempts on different members keep their
// sub-second precision through the plan fold: the plan-level latest
// attempt is decided by the real times, not by the credential-ID
// tie-break over truncated strings. The old /api/usage read still works
// on the same server.
func TestModelQuotaPlanCrossNodeSnapshot1196(t *testing.T) {
	t.Parallel()
	_, h, _, _, _ := planEnvAt(t, "")
	nodeA, nodeB := "aabbccdd00000001", "aabbccdd00000002"
	kRetained := credentialID(hex64("aa01aa01aa01aa01aa0101aa01aa01aa01aa01aa01aa01aa01aa01aa01aa0101"))
	kNoRetain := credentialID(hex64("aa02aa02aa02aa02aa0202aa02aa02aa02aa02aa02aa02aa02aa02aa02aa0202"))
	k3 := credentialID(hex64("aa03aa03aa03aa03aa0303aa03aa03aa03aa03aa03aa03aa03aa03aa03aa0303"))
	k4 := credentialID(hex64("aa04aa04aa04aa04aa0404aa04aa04aa04aa04aa04aa04aa04aa04aa04aa0404"))
	base := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	t1 := base.Add(-time.Hour)              // B's retained older success
	t2 := base.Add(250 * time.Millisecond)  // A's success, sub-second
	t3 := base.Add(1750 * time.Millisecond) // B's later failure

	seedQuotaNodes(t, h, nodeA,
		[]p.CredentialCandidate{
			credentialCandidate(0, kRetained, ""), credentialCandidate(1, kNoRetain, ""),
			credentialCandidate(2, k3, ""), credentialCandidate(3, k4, ""),
		},
		[]p.CredentialQuotaObservation{
			quotaObs(kRetained, p.CredentialQuotaStateFresh, "", t2, quotaSnapshot(t2, "pro")),
			quotaObs(kNoRetain, p.CredentialQuotaStateFresh, "", t2, quotaSnapshot(t2, "max")),
			// The k3/k4 members' own attempts sit at base+1.25s — the same
			// second as B's later failure at base+1.75s, so only the
			// sub-second precision decides the plan-level latest attempt.
			quotaObs(k3, p.CredentialQuotaStateFresh, "", base.Add(1250*time.Millisecond), quotaSnapshot(base.Add(250*time.Millisecond), "pro")),
			quotaObs(k4, p.CredentialQuotaStateFresh, "", base.Add(1250*time.Millisecond), quotaSnapshot(base.Add(250*time.Millisecond), "pro")),
		})
	seedQuotaNodes(t, h, nodeB,
		[]p.CredentialCandidate{
			credentialCandidate(0, kRetained, ""), credentialCandidate(1, kNoRetain, ""),
		},
		[]p.CredentialQuotaObservation{
			quotaObs(kRetained, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, t3, quotaSnapshot(t1, "pro")),
			quotaObs(kNoRetain, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, t3, nil),
		})

	// Unconfirmed members: A's newer success stays displayed with its own
	// source, B's later failure is the attempt, in both variants.
	view := planGet(t, h)
	quotaOf := func(id string) *ModelQuotaPlanQuota {
		pl, ok := planFind(view, planIDOfCredential(t, view, id))
		if !ok {
			t.Fatalf("no plan for %s", id)
		}
		return pl.Quota
	}
	for _, id := range []string{kRetained, kNoRetain} {
		q := quotaOf(id)
		if q == nil || q.DataState != ModelQuotaDataStateOK {
			t.Fatalf("%s: trusted data must read ok: %+v", id, q)
		}
		if q.Snapshot == nil || !q.Snapshot.ObservedAt.Equal(t2) || q.SnapshotSourceNode != nodeA {
			t.Fatalf("%s: snapshot must be A's t2 success, not B's retained t1: %+v", id, q)
		}
		if q.SnapshotStale {
			t.Fatalf("%s: recent snapshot must not be stale: %+v", id, q)
		}
		if q.Attempt.State != p.CredentialQuotaStateUnavailable || q.Attempt.Reason != p.CredentialQuotaReasonDenied ||
			q.Attempt.SourceNode != nodeB || q.Attempt.AttemptAt != t3.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("%s: attempt must be B's t3 failure with sub-second time: %+v", id, q.Attempt)
		}
	}

	// The plan fold keeps the same independence across members. The
	// later attempt (t3) sits on whichever of k3/k4 derives the larger
	// credential ID — with truncated seconds the old comparison would
	// have tied at the same second and let the smaller ID win.
	later, earlier := k3, k4
	if earlier > later {
		earlier, later = later, earlier
	}
	seedQuotaNodes(t, h, nodeB,
		[]p.CredentialCandidate{credentialCandidate(0, later, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(later, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, t3, nil),
		})
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: view.Revision, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{k3, k4}})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm shared: %d %s", w.Code, w.Body.String())
	}
	var v ModelQuotaPlanView
	credentialDecode(t, w, &v)
	pl, _ := planFind(v, planIDOfCredential(t, v, k3))
	q := pl.Quota
	if q == nil || q.DataState != ModelQuotaDataStateOK || q.Conflict {
		t.Fatalf("plan quota state: %+v", q)
	}
	if q.Attempt.SourceCredentialID != later || q.Attempt.State != p.CredentialQuotaStateUnavailable ||
		q.Attempt.AttemptAt != t3.UTC().Format(time.RFC3339Nano) || q.Attempt.SourceNode != nodeB {
		t.Fatalf("plan attempt must be the later failure on %s with sub-second precision: %+v", later, q.Attempt)
	}
	if q.Snapshot == nil || !q.Snapshot.ObservedAt.Equal(base.Add(250*time.Millisecond)) ||
		q.SnapshotSourceCredentialID != earlier || q.SnapshotSourceNode != nodeA {
		t.Fatalf("plan snapshot: %+v", q)
	}
	// The member quotas inside the plan keep their own sources.
	for _, m := range pl.Members {
		if m.CredentialID == later && (m.Quota == nil || m.Quota.SnapshotSourceNode != nodeA ||
			m.Quota.Attempt.SourceNode != nodeB || m.Quota.DataState != ModelQuotaDataStateOK) {
			t.Fatalf("later member quota lost its independent facts: %+v", m.Quota)
		}
	}

	// The old aggregate read still answers on the same server.
	u := httptest.NewRequest("GET", "/api/usage", nil)
	u.SetBasicAuth("admin", "pass")
	uw := httptest.NewRecorder()
	h.ServeHTTP(uw, u)
	if uw.Code != http.StatusOK {
		t.Fatalf("/api/usage read: %d %s", uw.Code, uw.Body.String())
	}
	var usage map[string]any
	if err := json.Unmarshal(uw.Body.Bytes(), &usage); err != nil {
		t.Fatalf("/api/usage body: %v", err)
	}
}

// TestModelQuotaPlanStateIntegrity1196 exercises stored states that must
// fail closed over the real HTTP handlers: a planted directory or symlink
// on the state path, an oversized document and a valid-JSON document that
// violates the grouping invariants. Every variant refuses GET and PUT,
// and the stored bytes are preserved byte for byte. Removing the state
// restores the honest empty read.
func TestModelQuotaPlanStateIntegrity1196(t *testing.T) {
	t.Parallel()
	_, h, root, _, _ := planEnvAt(t, "")
	dir := filepath.Join(root, "model-quota-plans")
	statePath := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	refuse := func(label string) {
		t.Helper()
		w := planReq(t, h, "GET", "", true, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("%s: GET must fail closed: %d %s", label, w.Code, w.Body.String())
		}
		w = planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm,
			CredentialIDs: []string{credentialID(hex64("cc01aa01aa01aa01aa01aa01aa01aa01aa01aa01aa01aa01aa01aa01aa01aa01"))}})
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("%s: PUT must refuse: %d %s", label, w.Code, w.Body.String())
		}
	}
	preserved := func(label string, before []byte) {
		t.Helper()
		after, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("%s: state bytes not preserved: %v", label, err)
		}
	}

	// The state path planted as a directory: unreadable, fail closed.
	if err := os.MkdirAll(statePath, 0o755); err != nil {
		t.Fatal(err)
	}
	refuse("planted directory")
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}

	// A symlinked state document: refused even though the target itself
	// is a perfectly valid state document — the path is not trusted, and
	// the target's bytes stay untouched.
	target := filepath.Join(root, "elsewhere.json")
	validState := []byte(`{"revision":1,"plans":[{"id":"plan-0f0e0d0c0b0a0908","name":"Pro","credential_ids":["` +
		credentialID(hex64(strings.Repeat("11", 32))) + `"]}]}`)
	if err := os.WriteFile(target, validState, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, statePath); err != nil {
		t.Fatal(err)
	}
	refuse("symlinked state")
	if b, err := os.ReadFile(target); err != nil || !bytes.Equal(b, validState) {
		t.Fatalf("symlink target modified: %v", err)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}

	// An oversized document: beyond the read bound, refused on both
	// methods, bytes preserved.
	oversized := bytes.Repeat([]byte("a"), storageMaxFactBytes+1)
	if err := os.WriteFile(statePath, oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	refuse("oversized state")
	preserved("oversized state", oversized)

	// Valid JSON documents that violate the grouping invariants.
	kid := credentialID(hex64(strings.Repeat("22", 32)))
	kid2 := credentialID(hex64(strings.Repeat("33", 32)))
	variants := map[string][]byte{
		"duplicate plan IDs": []byte(`{"revision":2,"plans":[` +
			`{"id":"plan-0f0e0d0c0b0a0908","credential_ids":["` + kid + `"]},` +
			`{"id":"plan-0f0e0d0c0b0a0908","credential_ids":["` + kid2 + `"]}]}`),
		"empty confirmed plan":    []byte(`{"revision":2,"plans":[{"id":"plan-0f0e0d0c0b0a0908","credential_ids":[]}]}`),
		"malformed credential ID": []byte(`{"revision":2,"plans":[{"id":"plan-0f0e0d0c0b0a0908","credential_ids":["not-a-credential"]}]}`),
		"duplicate members": []byte(`{"revision":2,"plans":[` +
			`{"id":"plan-0f0e0d0c0b0a0908","credential_ids":["` + kid + `"]},` +
			`{"id":"plan-1716151413121110","credential_ids":["` + kid + `"]}]}`),
	}
	for label, doc := range variants {
		if err := os.WriteFile(statePath, doc, 0o600); err != nil {
			t.Fatal(err)
		}
		refuse(label)
		preserved(label, doc)
	}

	// With the state genuinely absent again, the read is honest: revision
	// 0, no confirmed plans.
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	view := planGet(t, h)
	if view.Revision != 0 || len(view.Plans) != 0 {
		t.Fatalf("state absent again: %+v", view)
	}
}
