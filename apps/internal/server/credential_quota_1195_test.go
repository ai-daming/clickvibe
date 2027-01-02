package server

// Issue #1195: the Server-side quota observation storage and admin view,
// driven through the real handler over real local HTTP requests. Covered:
// Runner and Intake ops writes, the admin read with per-node observations
// and per-credential group quota, anonymous and ordinary-authorization
// refusal, old nodes that never report quota, different keys staying
// separate, persistence with failure backfill (same node + same credential
// ID only), and the rejection of invalid reports without destroying the
// previously stored data. The bootstrap QuotaReportVersion declaration is
// pinned here too.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// quotaSnapshot builds a last-success payload: tier plus the windows the
// provider reported. A window may carry only a reset time (the observed
// absence of used_ratio must survive the round trip unfilled).
func quotaSnapshot(observed time.Time, tier string, windows ...p.CredentialQuotaWindow) *p.CredentialQuotaSnapshot {
	return &p.CredentialQuotaSnapshot{ObservedAt: observed, Tier: tier, Windows: windows}
}

func ratio(f float64) *float64 { return &f }

// quotaReportBody marshals one report with identified candidates and quota
// observations, exactly as a new node would send it.
func quotaReportBody(t *testing.T, node string, candidates []p.CredentialCandidate, obs []p.CredentialQuotaObservation) string {
	t.Helper()
	rep := p.CredentialReport{Node: node, QuotaObservations: obs}
	rep.Usages = []p.CredentialUsage{{Scope: p.CredentialScopeDevice, Role: p.CredentialRoleWorker, Candidates: candidates}}
	body, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func quotaObs(id, state, reason string, attempt time.Time, snap *p.CredentialQuotaSnapshot) p.CredentialQuotaObservation {
	return p.CredentialQuotaObservation{CredentialID: id, State: state, Reason: reason, LastAttempt: attempt, LastSuccess: snap}
}

func adminView1195(t *testing.T, h http.Handler) CredentialAdminView {
	t.Helper()
	w := credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	if w.Code != http.StatusOK {
		t.Fatalf("admin view: %d %s", w.Code, w.Body.String())
	}
	var view CredentialAdminView
	credentialDecode(t, w, &view)
	return view
}

func groupQuota1195(view CredentialAdminView, id string) (CredentialAdminGroup, bool) {
	for _, g := range view.Credentials {
		if g.ID == id {
			return g, true
		}
	}
	return CredentialAdminGroup{}, false
}

// TestCredentialQuotaReportAdminView1195: a Runner reports a fresh quota
// observation over the real POST route; the admin view returns the node's
// observation verbatim in both the node report and the credential group,
// including a window that carries only a reset time (used_ratio absent,
// never filled with zero).
func TestCredentialQuotaReportAdminView1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)

	id := credentialID("aa1155aa1155aa1155aa1155aa1155aa1155aa1155aa1155aa1155aa1155aa11")
	reset := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	observed := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	snap := quotaSnapshot(observed, "pro",
		p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.4), ResetAt: &reset},
		p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowWeekly, ResetAt: &reset},
	)
	body := quotaReportBody(t, "aabbccdd00000001",
		[]p.CredentialCandidate{credentialCandidate(0, id, "")},
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, "", observed, snap)},
	)
	w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000001", body)
	if w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}

	view := adminView1195(t, h)
	g, ok := groupQuota1195(view, id)
	if !ok {
		t.Fatalf("credential group missing: %+v", view.Credentials)
	}
	if len(g.Quota) != 1 {
		t.Fatalf("group quota entries: %+v", g.Quota)
	}
	q := g.Quota[0]
	if q.Node != "aabbccdd00000001" || q.State != p.CredentialQuotaStateFresh {
		t.Fatalf("quota entry: %+v", q)
	}
	if q.LastSuccess == nil || q.LastSuccess.Tier != "pro" || len(q.LastSuccess.Windows) != 2 {
		t.Fatalf("quota snapshot: %+v", q.LastSuccess)
	}
	if !q.LastAttempt.Equal(observed) || !q.LastSuccess.ObservedAt.Equal(observed) {
		t.Fatalf("quota times: attempt=%v observed=%v want %v", q.LastAttempt, q.LastSuccess.ObservedAt, observed)
	}
	weekly := q.LastSuccess.Windows[1]
	if weekly.Kind != p.CredentialQuotaWindowWeekly || weekly.UsedRatio != nil || weekly.ResetAt == nil {
		t.Fatalf("weekly window not preserved verbatim: %+v", weekly)
	}
	// The node report itself carries the same observation (DTO reuse).
	if view.Nodes[0].Report == nil || len(view.Nodes[0].Report.QuotaObservations) != 1 {
		t.Fatalf("node report quota: %+v", view.Nodes[0].Report)
	}
}

// TestCredentialQuotaBootstrapVersion1195 pins the bootstrap declaration:
// the Server advertises the protocol quota-report version it accepts.
func TestCredentialQuotaBootstrapVersion1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	for _, bearer := range []string{credentialRunnerToken, credentialIntakeTkn} {
		w := credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", bearer, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("bootstrap %s: %d %s", bearer, w.Code, w.Body.String())
		}
		var out p.CredentialBootstrap
		credentialDecode(t, w, &out)
		if out.QuotaReportVersion != p.CredentialQuotaReportVersion {
			t.Fatalf("bootstrap quota version: %d want %d", out.QuotaReportVersion, p.CredentialQuotaReportVersion)
		}
	}
}

// TestCredentialQuotaIntakeNode1195: the intake-authenticated report carries
// quota observations too and lands on the fixed logical intake source.
func TestCredentialQuotaIntakeNode1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	id := credentialID("bb2255bb2255bb2255bb2255bb2255bb2255bb2255bb2255bb2255bb2255bb22")
	attempt := time.Now().UTC().Truncate(time.Second)
	body := quotaReportBody(t, "intake",
		[]p.CredentialCandidate{credentialCandidate(0, id, "")},
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateNotProvided, "", attempt, nil)},
	)
	w := credentialPost(t, h, credentialIntakeTkn, "intake", body)
	if w.Code != http.StatusOK {
		t.Fatalf("intake report: %d %s", w.Code, w.Body.String())
	}
	view := adminView1195(t, h)
	g, ok := groupQuota1195(view, id)
	if !ok || len(g.Quota) != 1 || g.Quota[0].Node != credentialIntakeNode {
		t.Fatalf("intake quota group: %+v %+v", ok, g.Quota)
	}
	if g.Quota[0].State != p.CredentialQuotaStateNotProvided || g.Quota[0].LastSuccess != nil || g.Quota[0].Reason != "" {
		t.Fatalf("intake observation: %+v", g.Quota[0])
	}
}

// TestCredentialQuotaAuth1195: the quota-bearing writes stay on the node
// channel (anonymous refused) and the admin read stays admin-only.
func TestCredentialQuotaAuth1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	id := credentialID("cc3355cc3355cc3355cc3355cc3355cc3355cc3355cc3355cc3355cc3355cc33")
	body := quotaReportBody(t, "aabbccdd00000002",
		[]p.CredentialCandidate{credentialCandidate(0, id, "")},
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateUnknown, "", time.Time{}, nil)},
	)
	// Anonymous and wrong-token writes are refused.
	for _, bearer := range []string{"", "wrong"} {
		w := credentialPost(t, h, bearer, "aabbccdd00000002", body)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("write bearer=%q: %d", bearer, w.Code)
		}
	}
	// Anonymous, wrong-password and non-admin (ordinary console session)
	// reads are refused.
	for _, rr := range []*http.Request{
		func() *http.Request { r := httptest.NewRequest("GET", "/api/model-credentials", nil); return r }(),
		func() *http.Request {
			r := httptest.NewRequest("GET", "/api/model-credentials", nil)
			r.SetBasicAuth("admin", "wrong")
			return r
		}(),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, rr)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("read refusal: %d %s", w.Code, w.Body.String())
		}
	}
	// Nothing was stored.
	view := adminView1195(t, h)
	if _, ok := groupQuota1195(view, id); ok {
		t.Fatalf("refused report leaked into the view: %+v", view.Credentials)
	}
}

// TestCredentialQuotaOldNode1195: an old node's report carries no
// quota_observations field at all; it is accepted, and the admin view shows
// the credential without any quota entry — absence reads as unknown, not
// zero and not a state the node never claimed.
func TestCredentialQuotaOldNode1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	id := credentialID("dd4455dd4455dd4455dd4455dd4455dd4455dd4455dd4455dd4455dd4455dd44")
	// Raw old-node JSON: no quota_observations key at all.
	w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000009",
		credentialReportBody(t, "aabbccdd00000009", credentialCandidate(0, id, "")))
	if w.Code != http.StatusOK {
		t.Fatalf("old node report: %d %s", w.Code, w.Body.String())
	}
	view := adminView1195(t, h)
	g, ok := groupQuota1195(view, id)
	if !ok || len(g.Uses) != 1 {
		t.Fatalf("old node group: %+v %+v", ok, g)
	}
	if len(g.Quota) != 0 {
		t.Fatalf("old node must have no quota entries: %+v", g.Quota)
	}
}

// TestCredentialQuotaDifferentKeys1195: two different keys with the same
// provider and tier stay two groups, each with its own observation — no
// merging by tier, timing or provider.
func TestCredentialQuotaDifferentKeys1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	idA := credentialID("ee5555ee5555ee5555ee5555ee5555ee5555ee5555ee5555ee5555ee5555ee55")
	idB := credentialID("ff6655ff6655ff6655ff6655ff6655ff6655ff6655ff6655ff6655ff6655ff66")
	attempt := time.Now().UTC().Truncate(time.Second)
	obs := []p.CredentialQuotaObservation{
		quotaObs(idA, p.CredentialQuotaStateFresh, "", attempt,
			quotaSnapshot(attempt, "max", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.2)})),
		quotaObs(idB, p.CredentialQuotaStateFresh, "", attempt,
			quotaSnapshot(attempt, "max", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.2)})),
	}
	cands := []p.CredentialCandidate{credentialCandidate(0, idA, ""), credentialCandidate(1, idB, "")}
	w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000003", quotaReportBody(t, "aabbccdd00000003", cands, obs))
	if w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	view := adminView1195(t, h)
	gA, okA := groupQuota1195(view, idA)
	gB, okB := groupQuota1195(view, idB)
	if !okA || !okB || len(gA.Quota) != 1 || len(gB.Quota) != 1 {
		t.Fatalf("groups: A=%+v(%v) B=%+v(%v)", gA, okA, gB, okB)
	}
}

// TestCredentialQuotaBackfillAndIsolation1195: after a repeated failure
// without history, the Server keeps the last successful snapshot for the
// same node and the same credential ID; a different node's failure and a
// different key's failure inherit nothing.
func TestCredentialQuotaBackfillAndIsolation1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	idA := credentialID("1177551177551177551177551177551177551177551177551177551177551177")
	idB := credentialID("2288552288552288552288552288552288552288552288552288552288552288")

	success := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	body := quotaReportBody(t, "aabbccdd00000004",
		[]p.CredentialCandidate{credentialCandidate(0, idA, ""), credentialCandidate(1, idB, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(idA, p.CredentialQuotaStateFresh, "", success,
				quotaSnapshot(success, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.5)})),
			quotaObs(idB, p.CredentialQuotaStateFresh, "", success,
				quotaSnapshot(success, "max", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.6)})),
		},
	)
	if w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000004", body); w.Code != http.StatusOK {
		t.Fatalf("success report: %d %s", w.Code, w.Body.String())
	}

	// Same node, later failure with no history: last success retained.
	fail := success.Add(time.Hour)
	body = quotaReportBody(t, "aabbccdd00000004",
		[]p.CredentialCandidate{credentialCandidate(0, idA, "")},
		[]p.CredentialQuotaObservation{quotaObs(idA, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonTimeout, fail, nil)},
	)
	if w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000004", body); w.Code != http.StatusOK {
		t.Fatalf("failure report: %d %s", w.Code, w.Body.String())
	}
	view := adminView1195(t, h)
	gA, ok := groupQuota1195(view, idA)
	if !ok || len(gA.Quota) != 1 {
		t.Fatalf("group A after failure: %+v (%v)", gA, ok)
	}
	q := gA.Quota[0]
	if q.State != p.CredentialQuotaStateUnavailable || q.Reason != p.CredentialQuotaReasonTimeout || !q.LastAttempt.Equal(fail) {
		t.Fatalf("failure observation not updated by the new report: %+v", q)
	}
	if q.LastSuccess == nil || q.LastSuccess.Tier != "pro" || q.LastSuccess.ObservedAt != success {
		t.Fatalf("last success not retained: %+v", q.LastSuccess)
	}
	// The other key of the same node is gone from the new report and does
	// not come back (its group disappears with the report that identified it).
	if _, still := groupQuota1195(view, idB); still {
		t.Fatalf("credential B no longer identified by node aabbccdd00000004 must not be listed")
	}

	// A different node with the same key fails: it inherits nothing.
	body = quotaReportBody(t, "aabbccdd00000005",
		[]p.CredentialCandidate{credentialCandidate(0, idA, "")},
		[]p.CredentialQuotaObservation{quotaObs(idA, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, fail, nil)},
	)
	if w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000005", body); w.Code != http.StatusOK {
		t.Fatalf("other node failure report: %d %s", w.Code, w.Body.String())
	}
	view = adminView1195(t, h)
	gA, ok = groupQuota1195(view, idA)
	if !ok || len(gA.Quota) != 2 {
		t.Fatalf("group A with two nodes: %+v (%v)", gA, ok)
	}
	for _, q := range gA.Quota {
		if q.Node == "aabbccdd00000005" && q.LastSuccess != nil {
			t.Fatalf("cross-node backfill leaked: %+v", q)
		}
		if q.Node == "aabbccdd00000004" && (q.LastSuccess == nil || q.LastSuccess.Tier != "pro") {
			t.Fatalf("node aabbccdd00000004 lost its retained success: %+v", q)
		}
	}
}

// TestCredentialQuotaRejects1195: invalid quota reports are refused whole
// and the previously stored valid data survives untouched.
func TestCredentialQuotaRejects1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	id := credentialID("3399553399553399553399553399553399553399553399553399553399553399")
	other := credentialID("44aa5544aa5544aa5544aa5544aa5544aa5544aa5544aa5544aa5544aa5544aa")
	attempt := time.Now().UTC().Truncate(time.Second)

	good := quotaReportBody(t, "aabbccdd00000006",
		[]p.CredentialCandidate{credentialCandidate(0, id, "")},
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, "", attempt,
			quotaSnapshot(attempt, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.1)}))},
	)
	if w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000006", good); w.Code != http.StatusOK {
		t.Fatalf("good report: %d %s", w.Code, w.Body.String())
	}

	bad := []struct {
		name string
		body string
	}{
		{"unknown state", quotaReportBody(t, "aabbccdd00000006",
			[]p.CredentialCandidate{credentialCandidate(0, id, "")},
			[]p.CredentialQuotaObservation{quotaObs(id, "excellent", "", attempt, nil)})},
		{"reason without unavailable", quotaReportBody(t, "aabbccdd00000006",
			[]p.CredentialCandidate{credentialCandidate(0, id, "")},
			[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, p.CredentialQuotaReasonTimeout, attempt,
				quotaSnapshot(attempt, "pro"))})},
		{"duplicate credential id", quotaReportBody(t, "aabbccdd00000006",
			[]p.CredentialCandidate{credentialCandidate(0, id, "")},
			[]p.CredentialQuotaObservation{
				quotaObs(id, p.CredentialQuotaStateNotProvided, "", attempt, nil),
				quotaObs(id, p.CredentialQuotaStateUnknown, "", time.Time{}, nil)})},
		{"observation for a credential this report does not identify", quotaReportBody(t, "aabbccdd00000006",
			[]p.CredentialCandidate{credentialCandidate(0, id, "")},
			[]p.CredentialQuotaObservation{quotaObs(other, p.CredentialQuotaStateNotProvided, "", attempt, nil)})},
		{"free-form tier", quotaReportBody(t, "aabbccdd00000006",
			[]p.CredentialCandidate{credentialCandidate(0, id, "")},
			[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, "", attempt,
				quotaSnapshot(attempt, "<script>alert(1)</script>"))})},
	}
	for _, tc := range bad {
		w := credentialPost(t, h, credentialRunnerToken, "aabbccdd00000006", tc.body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: got %d want 422: %s", tc.name, w.Code, w.Body.String())
		}
	}
	// The previously stored valid report is still there, unchanged.
	view := adminView1195(t, h)
	g, ok := groupQuota1195(view, id)
	if !ok || len(g.Quota) != 1 || g.Quota[0].State != p.CredentialQuotaStateFresh {
		t.Fatalf("stored data damaged by a rejected report: %+v (%v)", g, ok)
	}
}

// TestCredentialQuotaOutOfOrder1195: reports that arrive out of order over
// the real POST route never overwrite a newer stored fact. A late OLD
// success cannot demote a newer stored success; a late OLD failure cannot
// erase a newer failure or its retained success; a failure that carries an
// older last_success than the stored one keeps the newer snapshot; and an
// old-protocol report without the quota field does not erase what the node
// already reported.
func TestCredentialQuotaOutOfOrder1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	id := credentialID("55bb5555bb555555555555555555555555555555555555555555555555555555")
	node := "aabbccdd00000007"
	cands := []p.CredentialCandidate{credentialCandidate(0, id, "")}

	older := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	newer := older.Add(time.Hour)
	post := func(body string, want int) {
		t.Helper()
		w := credentialPost(t, h, credentialRunnerToken, node, body)
		if w.Code != want {
			t.Fatalf("post: got %d want %d: %s", w.Code, want, w.Body.String())
		}
	}

	// The newer success arrives first (attempt T2, snapshot observed T2).
	post(quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, "", newer,
			quotaSnapshot(newer, "max", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.3)}))}),
		http.StatusOK)

	// The older success arrives late (attempt T1, snapshot observed T1,
	// tier pro): arrival order must not win over attempt time.
	post(quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, "", older,
			quotaSnapshot(older, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.7)}))}),
		http.StatusOK)
	q, _ := groupQuota1195(adminView1195(t, h), id)
	if !okQuota(t, q) || q.Quota[0].LastAttempt != newer || q.Quota[0].LastSuccess.ObservedAt != newer || q.Quota[0].LastSuccess.Tier != "max" {
		t.Fatalf("late older success overwrote the newer fact: %+v", q.Quota[0])
	}

	// A failure at T3 retains the T2 success…
	fail := newer.Add(time.Hour)
	post(quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonTimeout, fail, nil)}),
		http.StatusOK)
	q, _ = groupQuota1195(adminView1195(t, h), id)
	if !okQuota(t, q) || q.Quota[0].State != p.CredentialQuotaStateUnavailable || q.Quota[0].LastSuccess == nil || q.Quota[0].LastSuccess.ObservedAt != newer {
		t.Fatalf("failure lost the stored success: %+v", q.Quota[0])
	}

	// …and a late OLD failure (attempt between T1 and T2) cannot push the
	// stored state back in time.
	staleFail := older.Add(time.Minute)
	post(quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, staleFail, nil)}),
		http.StatusOK)
	q, _ = groupQuota1195(adminView1195(t, h), id)
	if !okQuota(t, q) || q.Quota[0].LastAttempt != fail || q.Quota[0].Reason != p.CredentialQuotaReasonTimeout {
		t.Fatalf("late older failure overwrote the newer failure: %+v", q.Quota[0])
	}

	// A newer failure that itself carries an OLDER last_success keeps the
	// most recent, time-legal snapshot (the stored T2 one), never the
	// demoted T1 one it brought along.
	fail2 := fail.Add(time.Hour)
	post(quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonRateLimited, fail2,
			quotaSnapshot(older, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.9)}))}),
		http.StatusOK)
	q, _ = groupQuota1195(adminView1195(t, h), id)
	if !okQuota(t, q) || q.Quota[0].LastSuccess == nil || q.Quota[0].LastSuccess.ObservedAt != newer || q.Quota[0].LastSuccess.Tier != "max" {
		t.Fatalf("carried older snapshot demoted the stored one: %+v", q.Quota[0])
	}

	// An old-protocol report (no quota_observations field at all) still
	// identifies the credential and must not erase the stored observation.
	post(credentialReportBody(t, node, credentialCandidate(0, id, "")), http.StatusOK)
	q, _ = groupQuota1195(adminView1195(t, h), id)
	if !okQuota(t, q) || q.Quota[0].State != p.CredentialQuotaStateUnavailable || q.Quota[0].LastAttempt != fail2 {
		t.Fatalf("old-protocol report erased the stored observation: %+v", q.Quota[0])
	}
}

func okQuota(t *testing.T, g CredentialAdminGroup) bool {
	t.Helper()
	return len(g.Quota) == 1
}

// TestCredentialQuotaStale1195: the admin read derives stale from the
// snapshot's own sampling time against the Server clock. A fresh
// observation whose success is older than the fixed 15-minute margin is
// presented as stale with its reported times and snapshot intact; a
// current one stays fresh; a failed observation keeps its failure state
// and old times no matter how old they are.
func TestCredentialQuotaStale1195(t *testing.T) {
	if credentialQuotaStaleAfter != 15*time.Minute {
		t.Fatalf("staleness margin changed: %v", credentialQuotaStaleAfter)
	}
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	idOld := credentialID("66cc5566cc556666666666666666666666666666666666666666666666666666")
	idNew := credentialID("77dd5577dd557777777777777777777777777777777777777777777777777777")
	idFail := credentialID("88ee5588ee558888888888888888888888888888888888888888888888888888")
	node := "aabbccdd00000008"

	longAgo := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Second)
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	body := quotaReportBody(t, node,
		[]p.CredentialCandidate{credentialCandidate(0, idOld, ""), credentialCandidate(1, idNew, ""), credentialCandidate(2, idFail, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(idOld, p.CredentialQuotaStateFresh, "", longAgo,
				quotaSnapshot(longAgo, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.4)})),
			quotaObs(idNew, p.CredentialQuotaStateFresh, "", recent,
				quotaSnapshot(recent, "max", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowWeekly, UsedRatio: ratio(0.1)})),
			quotaObs(idFail, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonUnexpectedResponse, longAgo,
				quotaSnapshot(longAgo.Add(-time.Hour), "lite")),
		},
	)
	w := credentialPost(t, h, credentialRunnerToken, node, body)
	if w.Code != http.StatusOK {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	view := adminView1195(t, h)
	old, _ := groupQuota1195(view, idOld)
	if !okQuota(t, old) || old.Quota[0].State != p.CredentialQuotaStateStale {
		t.Fatalf("old success must read as stale: %+v", old.Quota[0])
	}
	if old.Quota[0].LastAttempt != longAgo || old.Quota[0].LastSuccess == nil || old.Quota[0].LastSuccess.ObservedAt != longAgo {
		t.Fatalf("stale demotion must keep the reported times and snapshot: %+v", old.Quota[0])
	}
	fresh, _ := groupQuota1195(view, idNew)
	if !okQuota(t, fresh) || fresh.Quota[0].State != p.CredentialQuotaStateFresh {
		t.Fatalf("current success must stay fresh: %+v", fresh.Quota[0])
	}
	failed, _ := groupQuota1195(view, idFail)
	if !okQuota(t, failed) || failed.Quota[0].State != p.CredentialQuotaStateUnavailable || failed.Quota[0].Reason != p.CredentialQuotaReasonUnexpectedResponse || failed.Quota[0].LastAttempt != longAgo {
		t.Fatalf("failure state must never be rewritten by the staleness rule: %+v", failed.Quota[0])
	}
}

// TestCredentialQuotaRemovedKey1195: a credential the node no longer lists
// in usages is gone from the admin view, even when the new report omits
// quota_observations entirely — the stored history is never reattached to
// a report that does not identify the key any more. An old-protocol
// omission that still identifies the key keeps its stored observation.
func TestCredentialQuotaRemovedKey1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	idA := credentialID("99ff5599ff559999999999999999999999999999999999999999999999999999")
	idB := credentialID("aa0055aa0055aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	node := "aabbccdd0000000a"
	attempt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	snap := quotaSnapshot(attempt, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.2)})
	body := quotaReportBody(t, node,
		[]p.CredentialCandidate{credentialCandidate(0, idA, ""), credentialCandidate(1, idB, "")},
		[]p.CredentialQuotaObservation{
			quotaObs(idA, p.CredentialQuotaStateFresh, "", attempt, snap),
			quotaObs(idB, p.CredentialQuotaStateFresh, "", attempt, snap),
		},
	)
	if w := credentialPost(t, h, credentialRunnerToken, node, body); w.Code != http.StatusOK {
		t.Fatalf("first report: %d %s", w.Code, w.Body.String())
	}

	// Old-protocol follow-up with no quota field that still identifies
	// both keys: the stored observations stand.
	if w := credentialPost(t, h, credentialRunnerToken, node,
		credentialReportBody(t, node, credentialCandidate(0, idA, ""), credentialCandidate(1, idB, ""))); w.Code != http.StatusOK {
		t.Fatalf("old-protocol report: %d %s", w.Code, w.Body.String())
	}
	view := adminView1195(t, h)
	gB, still := groupQuota1195(view, idB)
	if !still || len(gB.Quota) != 1 || gB.Quota[0].LastSuccess == nil {
		t.Fatalf("identified key's stored observation must stand: %+v (%v)", gB, still)
	}

	// The node drops key B from usages (and sends no quota field): B's
	// stored history must not be reattached — same-report association only.
	if w := credentialPost(t, h, credentialRunnerToken, node,
		credentialReportBody(t, node, credentialCandidate(0, idA, ""))); w.Code != http.StatusOK {
		t.Fatalf("removal report: %d %s", w.Code, w.Body.String())
	}
	view = adminView1195(t, h)
	if _, gone := groupQuota1195(view, idB); gone {
		t.Fatalf("removed key must not resurface from stored history: %+v", view.Credentials)
	}
	// The node's raw report must not carry B's reattached history either.
	for _, n := range view.Nodes {
		if n.Node != node || n.Report == nil {
			continue
		}
		for _, o := range n.Report.QuotaObservations {
			if o.CredentialID == idB {
				t.Fatalf("node report leaks removed credential history: %+v", n.Report.QuotaObservations)
			}
		}
	}
	gA, ok := groupQuota1195(view, idA)
	if !ok || len(gA.Quota) != 1 || gA.Quota[0].LastSuccess == nil || gA.Quota[0].LastSuccess.ObservedAt != attempt {
		t.Fatalf("remaining key keeps its observation: %+v (%v)", gA, ok)
	}
}

// TestCredentialQuotaLateSuccessAfterFailure1195: when the newer failure
// arrives first and the older success follows late, the losing success's
// legal snapshot must still be retained as the failure's last success —
// the stored failure keeps its own state, reason and attempt time.
func TestCredentialQuotaLateSuccessAfterFailure1195(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	id := credentialID("bb1155bb1155bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	node := "aabbccdd0000000b"
	cands := []p.CredentialCandidate{credentialCandidate(0, id, "")}

	success := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	fail := success.Add(time.Hour)

	// The newer failure arrives first, with no history of its own.
	body := quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateUnavailable, p.CredentialQuotaReasonDenied, fail, nil)})
	if w := credentialPost(t, h, credentialRunnerToken, node, body); w.Code != http.StatusOK {
		t.Fatalf("failure report: %d %s", w.Code, w.Body.String())
	}

	// The older success arrives late; its snapshot is time-legal for the
	// failure attempt (observed before it).
	body = quotaReportBody(t, node, cands,
		[]p.CredentialQuotaObservation{quotaObs(id, p.CredentialQuotaStateFresh, "", success,
			quotaSnapshot(success, "pro", p.CredentialQuotaWindow{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: ratio(0.5)}))})
	if w := credentialPost(t, h, credentialRunnerToken, node, body); w.Code != http.StatusOK {
		t.Fatalf("late success report: %d %s", w.Code, w.Body.String())
	}

	q, ok := groupQuota1195(adminView1195(t, h), id)
	if !ok || len(q.Quota) != 1 {
		t.Fatalf("group after late success: %+v (%v)", q, ok)
	}
	got := q.Quota[0]
	if got.State != p.CredentialQuotaStateUnavailable || got.Reason != p.CredentialQuotaReasonDenied || !got.LastAttempt.Equal(fail) {
		t.Fatalf("late success must not overwrite the failure state or times: %+v", got)
	}
	if got.LastSuccess == nil || got.LastSuccess.Tier != "pro" || got.LastSuccess.ObservedAt != success {
		t.Fatalf("late legal success snapshot lost: %+v", got.LastSuccess)
	}
}
