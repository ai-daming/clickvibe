package connector

// Issue #957 integrated acceptance over the real wire and the real Desk:
// a #946-shaped dependent scope (beta depends on alpha) reaches the
// conversation through the production Web HTTP talk entry (a scripted
// model supplies the typed scope disposition — the model boundary is the
// only fixture), the user clicks the real POST /api/conversations/start
// entry, and the authorized scope executes through the production Desk
// chain (Server DeskSubmit → DeskPrepare → DeskRelease) against the REAL
// Local backend (host.Open on a plain Git repository) — real GitSocial
// issues, real labels, real Depends-on bodies, real claim admission.
//
// TestScope957WebStartRealLocalHostEndToEnd drives one full success:
// issue bodies and dependency edges are read back from the repository,
// the durable receipt is projected through GET /api/conversations/{id},
// and the claim transition follows the dependency (alpha claimable, beta
// held while alpha's claim is outstanding).
//
// TestScope957WebStartInterruptedRealLocalHostRecovers drives the
// interrupted/unknown result: the dependent item's first release fails at
// the real backend, so the start stays Running with both created items
// still ignored and the token retained; the retry click reconciles by
// facts — the revision is never resubmitted, no issue is duplicated, and
// the run completes with both items released.
//
// Not in scope here (covered by focused tests elsewhere): Feishu adapter
// rendering, GitHub transport, and model-behaviour variation.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// webDesk957 is one integrated world: the real local repository backend,
// the real Server over it, and the production Connector HTTP handler on
// top.
// protocolDesk957 is the desk the Connector engine consumes: the real
// Server, or the injector wrapping it.
type protocolDesk957 interface {
	p.Desk
	DeskSubmit(context.Context, p.DeskSubmitRequest) (p.DeskSubmitResult, error)
	DeskPrepare(context.Context, p.DeskScope, p.DeskRevision) (p.DeskPrepareResult, error)
	DeskRelease(context.Context, p.DeskReleaseRequest) (p.DeskReleaseResult, error)
}

type webDesk957 struct {
	t       *testing.T
	host    p.Host
	server  *server.Server
	archive string
	api     *httptest.Server
	eng     *Engine // the Connector engine behind api, for durable-fact reads
}

func newWebDesk957(t *testing.T, h any, fn discussFunc) *webDesk957 {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	jointGit(t, root, "init", "-b", "main", repo)
	jointGit(t, repo, "config", "user.email", "desk@clickvibe.test")
	jointGit(t, repo, "config", "user.name", "Desk Acceptance")
	jointGit(t, repo, "commit", "--allow-empty", "-m", "init")
	pr := p.Project{Name: "demo", Kind: "local", Path: repo, Base: "main", RequiredLabel: "ready"}
	real, err := host.Open(pr, filepath.Join(root, "hostdata"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := real.(p.TemporaryIgnoreHost); !ok {
		t.Fatal("the real local backend does not offer the temporary-ignore capability")
	}
	archive := t.TempDir()
	srv, err := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: real}, true)
	if err != nil {
		t.Fatal(err)
	}
	var s protocolDesk957 = srv
	if flaky, ok := h.(*flakyPrepare957); ok {
		// The Connector's desk ops go through the fault injector: the
		// injected outage sits exactly on the production prepare callback.
		flaky.Server = srv
		s = flaky
	}
	cfg := Config{
		DataDir:  t.TempDir(),
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.discussFn = fn
	handler, err := New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	eng := handler.eng
	return &webDesk957{t: t, host: real, server: srv, archive: archive, api: api, eng: eng}
}

// webTalk957 drives one production talk round over the real HTTP API and
// returns the decoded turn.
func webTalk957(w *webDesk957, convID, text string) Turn {
	w.t.Helper()
	body, _ := json.Marshal(map[string]string{"conversation_id": convID, "project": "demo", "text": text})
	req, _ := http.NewRequest("POST", w.api.URL+"/api/conversations/talk", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("alice", "pw")
	res, err := w.api.Client().Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		w.t.Fatalf("talk HTTP %d", res.StatusCode)
	}
	var turn Turn
	if err := json.NewDecoder(res.Body).Decode(&turn); err != nil {
		w.t.Fatal(err)
	}
	return turn
}

// webStart957 clicks the real「开始开发」entry over the real HTTP API.
func webStart957(w *webDesk957, convID, round string) (int, Turn) {
	w.t.Helper()
	body, _ := json.Marshal(map[string]string{"conversation_id": convID, "round": round})
	req, _ := http.NewRequest("POST", w.api.URL+"/api/conversations/start", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("alice", "pw")
	res, err := w.api.Client().Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	var turn Turn
	dec := json.NewDecoder(res.Body)
	if err := dec.Decode(&turn); err != nil && res.StatusCode == 200 {
		w.t.Fatal(err)
	}
	return res.StatusCode, turn
}

// webConv957 reads the projected durable receipt the way the Web console
// does: GET /api/conversations/{id}.
func webConv957(w *webDesk957, convID string) ConvView {
	w.t.Helper()
	req, _ := http.NewRequest("GET", w.api.URL+"/api/conversations/"+convID, nil)
	req.SetBasicAuth("alice", "pw")
	res, err := w.api.Client().Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		w.t.Fatalf("conversation HTTP %d", res.StatusCode)
	}
	var v ConvView
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		w.t.Fatal(err)
	}
	return v
}

// webOpenIssues957 lists the real backend issues (insertion order).
func webOpenIssues957(w *webDesk957) []p.Issue {
	w.t.Helper()
	issues, err := w.host.List(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return issues
}

// deskStateCurrent957 reads the Server's durable series state the way an
// operator would: from the archive root on disk.
func deskStateCurrent957(w *webDesk957) p.DeskRevision {
	w.t.Helper()
	matches, err := filepath.Glob(filepath.Join(w.archive, "desk", "*", "state.json"))
	if err != nil || len(matches) != 1 {
		w.t.Fatalf("expected exactly one durable series state, got %v err=%v", matches, err)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		w.t.Fatal(err)
	}
	var st struct {
		Current p.DeskRevision `json:"current"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		w.t.Fatal(err)
	}
	return st.Current
}

// dependentScope957 is the #946-shaped proposal: two items, beta depends
// on alpha, each with its Intake-materialized idempotency key.
func dependentScope957() dialog.ProposalScope {
	return dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		{LocalID: "alpha", RequestID: "req-alpha-957", Title: "甲", Body: "甲正文"},
		{LocalID: "beta", RequestID: "req-beta-957", Title: "乙", Body: "乙正文", DependsOn: []string{"alpha"}},
	}}
}

// scopeScript957 is the scripted model boundary: one round that carries
// the typed scope disposition exactly as a capable Intake round would.
func scopeScript957(scope dialog.ProposalScope) discussFunc {
	return func(context.Context, dialog.Request) (dialog.Response, error) {
		return dialog.Response{Ready: true, Question: "范围已经清楚了。",
			Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &scope, Authorized: true}}, nil
	}
}

func groupOf(v ConvView) (StartGroup, bool) {
	if len(v.StartGroups) == 0 {
		return StartGroup{}, false
	}
	return v.StartGroups[len(v.StartGroups)-1], true
}

func itemOf(g StartGroup, localID string) (ScopeItemOutcome, bool) {
	for _, it := range g.Items {
		if it.LocalID == localID {
			return it, true
		}
	}
	return ScopeItemOutcome{}, false
}

// TestScope957WebStartRealLocalHostEndToEnd: one real success journey —
// talk → click start → real issues with the dependency edge, ignore
// removed, durable receipt projected, claim admission serving alpha first
// and holding beta.
func TestScope957WebStartRealLocalHostEndToEnd(t *testing.T) {
	w := newWebDesk957(t, nil, scopeScript957(dependentScope957()))
	ctx := context.Background()

	turn := webTalk957(w, "", "做一个两步修复")
	if turn.ConversationID == "" || turn.StartGroupID == "" {
		t.Fatalf("talk round missing the executed start: %+v", turn)
	}
	// The natural-language authorized round executes the scope itself and
	// completes: the entry is consumed in the same round it ran (#957).
	if turn.DevRound != "" {
		t.Fatalf("completed natural start must consume the entry, got %q", turn.DevRound)
	}
	if !strings.Contains(turn.Reply, "新建 2") || !strings.Contains(turn.Reply, "已放行 2") {
		t.Fatalf("talk reply lacks the executed facts: %q", turn.Reply)
	}
	convID := turn.ConversationID

	// A stale click on the consumed entry must not re-execute the
	// completed scope: no second group, no duplicate issues.
	if status, stale := webStart957(w, convID, "stale-token"); status == 200 || stale.Item != nil {
		t.Fatalf("stale click must be refused: HTTP %d turn=%+v", status, stale)
	}

	// The projected durable receipt names the real numbers and the edge.
	v := webConv957(w, convID)
	g, ok := groupOf(v)
	if !ok || g.Phase != RoundDone {
		t.Fatalf("projected receipt: %+v ok=%v", g, ok)
	}
	if len(v.StartGroups) != 1 {
		t.Fatalf("stale click must not append a second group: %d groups", len(v.StartGroups))
	}
	alpha, okA := itemOf(g, "alpha")
	beta, okB := itemOf(g, "beta")
	if !okA || !okB || alpha.IssueID == "" || beta.IssueID == "" {
		t.Fatalf("receipt items: %+v / %+v (okA=%v okB=%v)", alpha, beta, okA, okB)
	}
	if len(beta.DependsOn) != 1 || beta.DependsOn[0] != "alpha" {
		t.Fatalf("receipt lost the dependency edge: %+v", beta)
	}
	// The consumed entry is gone; the durable scope receipt stays readable.
	if v.DevRound != "" {
		t.Fatalf("executed start must consume the entry, got %q", v.DevRound)
	}

	// Real backend facts, read from the repository: exactly two issues,
	// both released (no ignore label) and required-labelled, and beta's
	// real body names alpha's real number.
	issues := webOpenIssues957(w)
	if len(issues) != 2 {
		t.Fatalf("backend issue count %d, want 2", len(issues))
	}
	for _, id := range []string{alpha.IssueID, beta.IssueID} {
		cur, err := w.host.Get(ctx, id)
		if err != nil {
			t.Fatalf("readback %s: %v", id, err)
		}
		if slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) {
			t.Fatalf("released issue %s still carries the ignore label: %+v", id, cur)
		}
		if !slices.Contains(cur.Labels, "ready") {
			t.Fatalf("created issue %s lacks the required label: %+v", id, cur)
		}
	}
	if cur, err := w.host.Get(ctx, beta.IssueID); err != nil || !strings.Contains(cur.Body, "#"+alpha.IssueID) {
		t.Fatalf("beta must reference #%s in its real body: %q err=%v", alpha.IssueID, cur.Body, err)
	}

	// Claim transition: alpha is claimable; beta is held while alpha's
	// claim is outstanding — the dependency gates admission, not just the
	// label.
	ja, err := w.server.Claim(ctx)
	if err != nil || ja.Issue.ID != alpha.IssueID {
		t.Fatalf("first claim must serve alpha (%s): got %+v err=%v", alpha.IssueID, ja, err)
	}
	if jb, err := w.server.Claim(ctx); err != nil || jb.Claim != "" {
		t.Fatalf("beta must wait for alpha's unfinished claim: got %+v err=%v", jb, err)
	}
}

// flakyPrepare957 wraps the real Server as the Connector's desk: the
// FIRST DeskPrepare call is lost before it runs — the submit's outcome is
// known (the revision is durably accepted) while the prepare's is unknown,
// which is the interrupted/unknown start the retry must reconcile.
type flakyPrepare957 struct {
	*server.Server
	mu    sync.Mutex
	armed bool
}

func (w *flakyPrepare957) DeskPrepare(ctx context.Context, scope p.DeskScope, revision p.DeskRevision) (p.DeskPrepareResult, error) {
	w.mu.Lock()
	arm := !w.armed
	w.armed = true
	w.mu.Unlock()
	if arm {
		return p.DeskPrepareResult{}, fmt.Errorf("injected prepare callback loss")
	}
	return w.Server.DeskPrepare(ctx, scope, revision)
}

// TestScope957WebStartInterruptedRealLocalHostRecovers: the first
// prepare callback is lost after the revision was durably accepted — the
// interrupted/unknown start (the authorized talk round executes the scope
// directly, #957). The round stays partial: the reply names the
// unconfirmed phase, nothing real was created, nothing is claimable, and
// the durable revision stays 1; the retry click reconciles by facts —
// same revision, no resubmit, both items created and released exactly
// once.
func TestScope957WebStartInterruptedRealLocalHostRecovers(t *testing.T) {
	w := newWebDesk957(t, &flakyPrepare957{}, scopeScript957(dependentScope957()))
	ctx := context.Background()

	// The authorized round runs the start itself; its prepare is lost.
	turn1 := webTalk957(w, "", "做一个两步修复，直接开工")
	if turn1.ConversationID == "" || turn1.DevRound == "" {
		t.Fatalf("authorized round must retain the entry for the resume: %+v", turn1)
	}
	if turn1.StartGroupID == "" || !strings.Contains(turn1.Reply, "核对未确认") {
		t.Fatalf("interrupted round must report the unknown phase: %+v", turn1)
	}
	convID, round := turn1.ConversationID, turn1.DevRound

	// External facts after the interruption: the lost prepare created
	// nothing real, nothing is claimable, and the durable revision stays 1.
	if issues := webOpenIssues957(w); len(issues) != 0 {
		t.Fatalf("backend issue count after the lost prepare: %d, want 0 (%+v)", len(issues), issues)
	}
	if j, err := w.server.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("nothing may be claimable while the start is interrupted: got %+v err=%v", j, err)
	}
	if rev := deskStateCurrent957(w); rev != 1 {
		t.Fatalf("durable revision after interruption: %d, want 1", rev)
	}

	// The projected view still carries the token and a Running receipt.
	v := webConv957(w, convID)
	if v.DevRound != round {
		t.Fatalf("interrupted round must retain the entry: %q", v.DevRound)
	}
	g, ok := groupOf(v)
	if !ok || g.Phase != RoundRunning || g.ID != turn1.StartGroupID {
		t.Fatalf("interrupted receipt: %+v ok=%v", g, ok)
	}

	// The retry click reconciles by facts and completes the run. Same
	// token, same revision: no resubmit, no duplicate.
	status, turn2 := webStart957(w, convID, round)
	if status != 200 || !strings.Contains(turn2.Reply, "已放行 2") {
		t.Fatalf("resume must complete the run: HTTP %d reply=%q", status, turn2.Reply)
	}

	// Backend facts: exactly two issues, both released and
	// required-labelled, beta's real body naming alpha's real number.
	issues := webOpenIssues957(w)
	if len(issues) != 2 {
		t.Fatalf("recovery created %d real issues, want 2 (%+v)", len(issues), issues)
	}
	// Identity comes from the durable group receipt (LocalID→IssueID),
	// never from backend list order, which may swap.
	v = webConv957(w, convID)
	g, ok = groupOf(v)
	if !ok || g.Phase != RoundDone {
		t.Fatalf("recovered receipt: %+v ok=%v", g, ok)
	}
	alphaO, okA := itemOf(g, "alpha")
	betaO, okB := itemOf(g, "beta")
	if !okA || !okB || alphaO.IssueID == "" || betaO.IssueID == "" {
		t.Fatalf("recovered receipt items: %+v / %+v (okA=%v okB=%v)", alphaO, betaO, okA, okB)
	}
	alphaID, betaID := alphaO.IssueID, betaO.IssueID
	for _, id := range []string{alphaID, betaID} {
		cur, err := w.host.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) {
			t.Fatalf("recovered issue %s still ignored: %+v", id, cur)
		}
		if !slices.Contains(cur.Labels, "ready") {
			t.Fatalf("recovered issue %s lacks the required label: %+v", id, cur)
		}
	}
	if cur, err := w.host.Get(ctx, betaID); err != nil || !strings.Contains(cur.Body, "#"+alphaID) {
		t.Fatalf("recovered beta must reference #%s: %q err=%v", alphaID, cur.Body, err)
	}
	// Same revision: the resume reconciled, it never resubmitted.
	if rev := deskStateCurrent957(w); rev != 1 {
		t.Fatalf("resume must not submit a new revision: durable revision %d", rev)
	}
	// The projected receipt is complete and the entry is consumed.
	v = webConv957(w, convID)
	g, ok = groupOf(v)
	if !ok || g.Phase != RoundDone || g.CountCreated() != 2 || g.CountReleased() != 2 {
		t.Fatalf("recovered receipt: %+v ok=%v", g, ok)
	}
	if v.DevRound != "" {
		t.Fatalf("completed start must consume the entry: %q", v.DevRound)
	}

	// The claim transition completes in dependency order: alpha is
	// claimable; beta waits while alpha's claim is outstanding.
	ja, err := w.server.Claim(ctx)
	if err != nil || ja.Issue.ID != alphaID {
		t.Fatalf("first claim must serve alpha (%s): got %+v err=%v", alphaID, ja, err)
	}
	if jb, err := w.server.Claim(ctx); err != nil || jb.Claim != "" {
		t.Fatalf("beta must wait for alpha's unfinished claim: got %+v err=%v", jb, err)
	}
}
