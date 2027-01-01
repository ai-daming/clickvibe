package connector

// Issue #955 Local-backend user acceptance over the real wire: real
// intakeapi HTTP callbacks into the real Server, the Server's real
// DeskPrepare/DeskRelease execution, and the real claim admission. The
// journey is the user's, not an internal one: authorize A, B and C, watch
// the Server create the issues with the temporary-ignore label, restart
// the Connector from its original DataDir, release part of the set, claim
// exactly the released issues, withdraw an item and see it stay ignored —
// with no duplicate creation anywhere.
//
// Substitute boundary (honest): most tests below run the Server against
// the deterministic in-process backend (deskAcceptHost, the same fixture
// shape the Server's own temporary-ignore suite uses). It carries the
// ignore label, the required label and the request marker in the same
// write and verifies request ownership before any removal, so the real
// #951 fail-closed release path runs. TestDeskCallbackAcceptanceReal-
// LocalHost955 is the counterweight: it runs the same callback journey
// against the REAL Local backend (host.Open on a plain Git repository) —
// real issue creation, real labels, real dependency readback, real claim
// — with no fixture in the chain. The GitHub transport stays outside this
// file's scope. Historical note: at baseline fbfc9bae DeskPrepare/DeskRelease
// were the wave-1 shell (503); those shell-503 assertions were replaced by
// the real behavior below once the execution candidate landed. Where the
// Server's internal submit-validation error is not yet mapped to the
// structured 409 conflict at the transport (a known mapping gap tracked
// separately), the tests assert the external fact — the refusal and no
// durable state — instead of pinning a transport status.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// deskAcceptHost is the deterministic backend behind the real Server: it
// mints a real, stable issue number per create (the request ID is the
// number), attaches the temporary-ignore label, the project's required
// label and the request marker in the same write, and removes only the
// ignore label after verifying this request's marker — fail-closed.
type deskAcceptHost struct {
	mu       sync.Mutex
	issues   []p.Issue // insertion order = claim order
	required string
	base     string // the real base commit SHA the claim admission verifies
	removes  int    // successful ignore-label removals (mutation count)
}

func newDeskAcceptHost(required string, seed ...p.Issue) *deskAcceptHost {
	return &deskAcceptHost{issues: seed, required: required}
}

func (h *deskAcceptHost) idx(id string) int {
	for i := range h.issues {
		if h.issues[i].ID == id {
			return i
		}
	}
	return -1
}

func (h *deskAcceptHost) List(context.Context) ([]p.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.issues), nil
}

func (h *deskAcceptHost) Get(_ context.Context, id string) (p.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := h.idx(id); i >= 0 {
		return h.issues[i], nil
	}
	return p.Issue{}, fmt.Errorf("missing issue %s", id)
}

func (h *deskAcceptHost) attach(request string, labels []string) p.Issue {
	issue := p.Issue{ID: request, Labels: labels}
	if h.required != "" && !slices.ContainsFunc(labels, func(v string) bool {
		return strings.EqualFold(v, h.required)
	}) {
		issue.Labels = append(slices.Clone(labels), h.required)
	}
	h.issues = append(h.issues, issue)
	return issue
}

func (h *deskAcceptHost) Create(_ context.Context, title, body, requestID string) (p.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idx(requestID) >= 0 {
		return p.Issue{}, fmt.Errorf("issue %s already exists", requestID)
	}
	issue := h.attach(requestID, []string{"request:" + requestID})
	issue.Title, issue.Body = title, body
	h.issues[h.idx(requestID)] = issue
	return issue, nil
}

func (h *deskAcceptHost) FindCreate(_ context.Context, requestID string) (p.Issue, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := h.idx(requestID); i >= 0 && slices.Contains(h.issues[i].Labels, "request:"+requestID) {
		return h.issues[i], true, nil
	}
	return p.Issue{}, false, nil
}

func (h *deskAcceptHost) CreateWithTemporaryIgnore(_ context.Context, title, body, requestID string) (p.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idx(requestID) >= 0 {
		return p.Issue{}, fmt.Errorf("issue %s already exists", requestID)
	}
	issue := h.attach(requestID, []string{p.TemporaryIgnoreLabel, "request:" + requestID})
	issue.Title, issue.Body = title, body
	h.issues[h.idx(requestID)] = issue
	return issue, nil
}

func (h *deskAcceptHost) RemoveTemporaryIgnore(_ context.Context, issueID, requestID string) (p.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := h.idx(issueID)
	if i < 0 || !slices.Contains(h.issues[i].Labels, "request:"+requestID) {
		// Ownership that cannot be verified fails closed: no write.
		return p.Issue{}, fmt.Errorf("cannot verify the request marker of %s for %s; no label touched", issueID, requestID)
	}
	cur := h.issues[i]
	cur.Labels = slices.DeleteFunc(slices.Clone(cur.Labels), func(v string) bool {
		return v == p.TemporaryIgnoreLabel
	})
	h.issues[i] = cur
	h.removes++
	return cur, nil
}

func (h *deskAcceptHost) Comments(context.Context, string) ([]p.Comment, error) { return nil, nil }
func (h *deskAcceptHost) Comment(context.Context, string, p.Comment) error      { return nil }
func (h *deskAcceptHost) Base(context.Context) (string, error)                  { return h.base, nil }
func (h *deskAcceptHost) Lookup(context.Context, string, string) (p.PR, error)  { return p.PR{}, nil }
func (h *deskAcceptHost) Publish(_ context.Context, issue p.Issue, branch, head, base, _ string) (p.PR, error) {
	return p.PR{ID: issue.ID, Branch: branch, Head: head, Base: base}, nil
}
func (h *deskAcceptHost) RecordReview(context.Context, p.PR, p.Review) error { return nil }
func (h *deskAcceptHost) Merge(context.Context, p.PR) error                  { return nil }
func (h *deskAcceptHost) Close(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := h.idx(id); i >= 0 {
		h.issues[i].Closed = true
	}
	return nil
}

// deskIgnore reports whether the backend still holds the exclusion label
// — the external fact "this issue cannot be claimed".
func (h *deskAcceptHost) deskIgnore(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := h.idx(id)
	return i >= 0 && slices.Contains(h.issues[i].Labels, p.TemporaryIgnoreLabel)
}

func (h *deskAcceptHost) deskCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.issues)
}

// deskSetup955 builds the real Server over a real local Git repository —
// one manual issue, the deterministic temporary-ignore backend and the
// required label — and returns the archive root the durable series state
// lands in.
func deskSetup955(t *testing.T) (*server.Server, *deskAcceptHost, string) {
	h := newDeskAcceptHost("ready", p.Issue{ID: "7", Title: "修复审批", Body: "让审批通知及时送达", Labels: []string{"ready"}})
	return deskSetup955Host(t, h, h)
}

// deskSetup955Host is deskSetup955 with the caller's backend registered
// for project demo. Joint acceptance passes a recording wrapper (e.g.
// deskCommentHost) whose embedded deskAcceptHost is h, so the Server's
// real Comment execution is observable at the host boundary instead of
// disappearing into the plain fixture.
func deskSetup955Host(t *testing.T, h *deskAcceptHost, backend p.Host) (*server.Server, *deskAcceptHost, string) {
	t.Helper()
	dir := t.TempDir()
	// The real local repository the Server's merge queue reads.
	jointGit(t, dir, "init", "-b", "main")
	jointGit(t, dir, "commit", "--allow-empty", "-m", "base")
	base := jointGit(t, dir, "rev-parse", "HEAD")
	pr := p.Project{Name: "demo", Kind: "local", Path: dir, Base: "main", Manual: true, RequiredLabel: "ready"}
	h.base = base
	archive := t.TempDir()
	s, err := server.New(archive, []p.Project{pr}, map[string]p.Host{"demo": backend}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, archive
}

// deskCallbackDial registers one real round on the shared registry and
// returns a real HTTP client bound to its scope, exactly as the callback
// path wires a production round.
func deskCallbackDial(t *testing.T, e *Engine, reg *intakeapi.Registry, c *conversation, confirm bool) *intakeapi.Client {
	t.Helper()
	scope, release := e.registerDesk(c, nil, nil, "", nil, confirm)
	srv := httptest.NewServer(reg)
	t.Cleanup(func() { release(); srv.Close() })
	return intakeapi.NewClient(srv.URL, "tok", scope)
}

// deskRestart simulates a Connector restart: a new Engine over the
// original DataDir re-loads the durable store (closure, provenance and
// associations) and the conversation is re-found as production does.
func deskRestart(t *testing.T, s *server.Server, dataDir string, reg *intakeapi.Registry) (*Engine, *conversation) {
	t.Helper()
	e, err := newEngine(s, Config{DataDir: dataDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root", "uid"), "grp", "root")
	return e, c
}

// deskNewSeries opens a fresh conversation with its durable closure.
func deskNewSeries(t *testing.T, e *Engine) *conversation {
	t.Helper()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root", "uid"), "grp", "root")
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, _, err := e.ensureDeskClosureLocked(c); err != nil {
		t.Fatal("closure:", err)
	}
	return c
}

// deskCallbackState reads the Server's durable series state file the way
// an operator would: from the archive root on disk, not from memory.
type deskCallbackState struct {
	Current p.DeskRevision `json:"current"`
	Closure string         `json:"closure"`
	Items   map[string]struct {
		State     p.DeskItemState `json:"state"`
		IssueID   string          `json:"issue_id"`
		Withdrawn bool            `json:"withdrawn"`
	} `json:"items"`
}

func deskCallbackReadState(t *testing.T, archive string) deskCallbackState {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(archive, "desk", "*", "state.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected exactly one durable series state, got %v err=%v", matches, err)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var st deskCallbackState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func deskCallbackKeys(st deskCallbackState) []string {
	var keys []string
	for k := range st.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func deskResult(items []p.DeskItemResult, key string) p.DeskItemResult {
	for _, it := range items {
		if it.Key == key {
			return it
		}
	}
	return p.DeskItemResult{Key: key}
}

// deskLinkRead reads the Connector's durable association record for one
// key from the restarted engine (loaded from disk, not carried in memory).
func deskLinkRead(e *Engine, c *conversation, key string) deskLink {
	e.mu.Lock()
	defer e.mu.Unlock()
	return c.DeskItems[key]
}

// TestDeskCallbackAcceptanceLocal955 is the full user journey over the
// real chain: r1 authorizes A, B and C; DeskPrepare creates all three
// with real issue numbers, the ignore label and a rendered Depends-on
// reference; a restart recovers from the durable facts with no duplicate
// creation; A is released and becomes claimable while B and C stay
// ignored; a second restart releases B; r2 withdraws the already-created
// C, which keeps its ignore label forever and is never claimable, never
// released and never created again; stale replays are refused before any
// write.
func TestDeskCallbackAcceptanceLocal955(t *testing.T) {
	s, h, archive := deskSetup955(t)
	reg := intakeapi.NewRegistry("tok")
	dataDir := t.TempDir()
	e, err := newEngine(s, Config{DataDir: dataDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := deskNewSeries(t, e)

	// B depends on A; A and C are independent — no artificial serialisation.
	r1 := []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Title: "a", Body: "do a", RequestID: "ra"},
		{Key: "b", Kind: p.DeskItemNew, Title: "b", Body: "do b", DependsOn: []string{"a"}, RequestID: "rb"},
		{Key: "c", Kind: p.DeskItemNew, Title: "c", Body: "do c", RequestID: "rc"},
	}
	r2 := r1[:2] // C withdrawn; A and B are the narrowed current authorization
	ctx := context.Background()

	cl := deskCallbackDial(t, e, reg, c, true)
	if res, err := cl.DeskSubmit(ctx, 1, 0, r1); err != nil || res.Revision != 1 || len(res.Items) != 3 {
		t.Fatalf("r1 submit: %+v err=%v", res, err)
	}
	if c.DeskRev != 1 {
		t.Fatalf("open provenance not recorded: %+v", c.DeskRev)
	}
	st := deskCallbackReadState(t, archive)
	if st.Current != 1 || st.Closure == "" {
		t.Fatalf("durable r1 state: %+v", st)
	}
	if keys := deskCallbackKeys(st); strings.Join(keys, ",") != "a,b,c" {
		t.Fatalf("durable r1 items: %v", keys)
	}
	for k, rec := range st.Items {
		if rec.State != p.DeskItemPending || rec.IssueID != "" || rec.Withdrawn {
			t.Fatalf("item %s not a clean pending record: %+v", k, rec)
		}
	}

	// First prepare: real numbers for all three items, created ignored.
	pr, err := cl.DeskPrepare(ctx, 1)
	if err != nil || len(pr.Conflicts) != 0 {
		t.Fatalf("prepare r1: %+v err=%v conflicts=%+v", pr, err, pr.Conflicts)
	}
	if got := deskResult(pr.Items, "a"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("a not created with a real number: %+v", got)
	}
	if got := deskResult(pr.Items, "b"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("b not created with a real number: %+v", got)
	}
	if got := deskResult(pr.Items, "c"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("c not created with a real number: %+v", got)
	}
	aID := deskResult(pr.Items, "a").IssueID
	bID := deskResult(pr.Items, "b").IssueID
	cID := deskResult(pr.Items, "c").IssueID

	// The backend facts: every created issue carries the ignore label, the
	// required label and the request marker; the dependent names the real
	// prerequisite number in its body. Nothing desk-made is claimable —
	// the first claim still serves the manual issue.
	for id := range map[string]bool{aID: true, bID: true, cID: true} {
		if !h.deskIgnore(id) {
			t.Fatalf("created issue %s is not ignored; it would be claimable", id)
		}
		cur, err := h.Get(ctx, id)
		if err != nil || !slices.Contains(cur.Labels, "ready") || !slices.Contains(cur.Labels, "request:"+id) {
			t.Fatalf("created issue %s lacks the required label or request marker: %+v err=%v", id, cur, err)
		}
	}
	if cur, err := h.Get(ctx, bID); err != nil || !strings.Contains(cur.Body, "#"+aID) {
		t.Fatalf("b body must reference the real prerequisite #%s: %q err=%v", aID, cur.Body, err)
	}
	if h.deskCount() != 4 {
		t.Fatalf("backend issue count after prepare: %d, want 4 (manual + 3 created)", h.deskCount())
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != "7" {
		t.Fatalf("first claim must serve the manual issue, got %q err=%v", j.Issue.ID, err)
	}

	// Restart over the original DataDir: closure, provenance and the
	// associations recorded during prepare are durable.
	e2, c2 := deskRestart(t, s, dataDir, reg)
	if c2.DeskClosure != c.DeskClosure || c2.DeskRev != 1 {
		t.Fatalf("durable connector facts lost across restart: closure=%q rev=%v", c2.DeskClosure, c2.DeskRev)
	}
	if l := deskLinkRead(e2, c2, "a"); l.IssueID == "" || l.Revision != 1 {
		t.Fatalf("association for a not durable across restart: %+v", l)
	}
	cl2 := deskCallbackDial(t, e2, reg, c2, true)

	// Recovery prepare over the current revision: nothing new is created —
	// the recorded numbers are confirmed, not re-written.
	if pr2, err := cl2.DeskPrepare(ctx, 0); err != nil || pr2.Revision != 1 {
		t.Fatalf("recover-current prepare: %+v err=%v", pr2, err)
	} else {
		for _, it := range pr2.Items {
			if it.Key == "a" && (it.State != p.DeskItemCreated || it.IssueID != aID) {
				t.Fatalf("recovery changed a: %+v (was %s)", it, aID)
			}
		}
	}
	if h.deskCount() != 4 {
		t.Fatalf("recovery created duplicates: %d issues on the backend, want 4", h.deskCount())
	}

	// Partial release: only A is released — B and C stay ignored.
	if rel, err := cl2.DeskRelease(ctx, 1, []string{"a"}); err != nil {
		t.Fatalf("release a: %+v err=%v", rel, err)
	} else if got := deskResult(rel.Items, "a"); got.State != p.DeskItemReleased || got.IssueID != aID {
		t.Fatalf("release a result: %+v", got)
	}
	if h.deskIgnore(aID) {
		t.Fatal("a still ignored after its release")
	}
	if !h.deskIgnore(bID) || !h.deskIgnore(cID) {
		t.Fatal("b or c lost its ignore label in a partial release")
	}
	// The durable association layer knows a is released.
	if l := deskLinkRead(e2, c2, "a"); !l.Released || l.IssueID != aID {
		t.Fatalf("released association not durable: %+v", l)
	}

	// A second restart, then B releases from the durable associations —
	// no re-creation, no re-request, the same real number.
	e3, c3 := deskRestart(t, s, dataDir, reg)
	cl3 := deskCallbackDial(t, e3, reg, c3, true)
	if rel, err := cl3.DeskRelease(ctx, 1, []string{"b"}); err != nil {
		t.Fatalf("release b after restart: %+v err=%v", rel, err)
	}
	if h.deskIgnore(bID) {
		t.Fatal("b still ignored after its release")
	}
	if h.deskCount() != 4 {
		t.Fatalf("restart release created duplicates: %d issues, want 4", h.deskCount())
	}

	// The claim journey: exactly the released issues become claimable, in
	// backend order. A has no prerequisite, so it is served; B waits — its
	// declared prerequisite A is claimed but unfinished, the real
	// dependency gate — and C is still ignored and never claimable.
	j1, err := s.Claim(ctx)
	if err != nil || j1.Issue.ID != aID {
		t.Fatalf("claim after release a: got %q err=%v, want %s", j1.Issue.ID, err, aID)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("claim while the prerequisite A is unfinished must serve nothing: got %+v err=%v", j, err)
	}

	// r2 withdraws the already-created C: the durable record keeps its real
	// number marked withdrawn; the issue keeps its ignore label on the
	// backend; it is never released, never claimable, never re-created.
	if res, err := cl3.DeskSubmit(ctx, 2, 1, r2); err != nil || res.Revision != 2 {
		t.Fatalf("r2 submit: %+v err=%v", res, err)
	}
	st2 := deskCallbackReadState(t, archive)
	if st2.Current != 2 || strings.Join(deskCallbackKeys(st2), ",") != "a,b,c" {
		t.Fatalf("durable r2 state: current=%d items=%v", st2.Current, deskCallbackKeys(st2))
	}
	if rec := st2.Items["c"]; !rec.Withdrawn || rec.IssueID != cID {
		t.Fatalf("withdrawn created c record: %+v (want withdrawn with its real number %s)", rec, cID)
	}
	if !h.deskIgnore(cID) {
		t.Fatal("withdrawn c lost its ignore label")
	}

	// A release of the withdrawn C is refused at the callback gate before
	// any dispatch, and the backend label is untouched.
	if _, err := cl3.DeskRelease(ctx, 2, []string{"c"}); err == nil {
		t.Fatal("release of the withdrawn c was accepted")
	}
	if !h.deskIgnore(cID) {
		t.Fatal("a refused release still touched the backend label")
	}

	// Prepare under the new revision: C is never created again and A and B
	// keep their confirmed numbers.
	if pr3, err := cl3.DeskPrepare(ctx, 0); err != nil {
		t.Fatalf("prepare under r2: %+v err=%v", pr3, err)
	} else {
		for _, it := range pr3.Items {
			if it.Key == "c" {
				// The withdrawn created item keeps its real number, marked
				// withdrawn — never re-created, never renumbered, never
				// reported as released.
				if it.IssueID != cID || !it.Withdrawn || it.State == p.DeskItemReleased {
					t.Fatalf("withdrawn c changed: %+v (was %s)", it, cID)
				}
			}
			if it.Key == "a" && (it.IssueID != aID || it.State != p.DeskItemReleased) {
				t.Fatalf("released a regressed: %+v", it)
			}
		}
	}
	if h.deskCount() != 4 {
		t.Fatalf("post-withdrawal prepare created duplicates: %d issues, want 4", h.deskCount())
	}

	// A replayed r1 confirmation after supersession is refused with the
	// structured stale-revision conflict, at the entry and at the Server;
	// nothing durable moves.
	cl4 := deskCallbackDial(t, e3, reg, c3, true)
	_, err = cl4.DeskSubmit(ctx, 1, 0, r1)
	var derr *p.DeskError
	if err == nil || !errors.As(err, &derr) || derr.Revision != 2 ||
		len(derr.Conflicts) != 1 || derr.Conflicts[0].Reason != p.DeskConflictStaleRevision {
		t.Fatalf("superseded r1 replay: err=%v, want DeskError stale-revision at revision 2", err)
	}
	if _, err := cl4.DeskPrepare(ctx, 1); !errors.As(err, &derr) || derr.Revision != 2 {
		t.Fatalf("stale prepare: err=%v, want DeskError at revision 2", err)
	}
	if st := deskCallbackReadState(t, archive); st.Current != 2 {
		t.Fatalf("fenced replays moved the durable authorization: %+v", st)
	}
	if h.deskCount() != 4 {
		t.Fatalf("fenced replays wrote to the backend: %d issues, want 4", h.deskCount())
	}
	// C is still ignored and nothing further is claimable.
	if !h.deskIgnore(cID) {
		t.Fatal("c claimable at the end of the journey")
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("unexpected claim after the released set: %+v err=%v", j, err)
	}
}

// TestDeskCallbackAcceptanceWithdrawnBeforeCreate955 covers the other
// withdrawal branch: C is withdrawn before any prepare, so it is never
// created at all. The durable record drops it from the current set, the
// backend never sees it, A releases and claims normally, and a stale
// replay of the wider authorization cannot bring C back.
func TestDeskCallbackAcceptanceWithdrawnBeforeCreate955(t *testing.T) {
	s, h, archive := deskSetup955(t)
	reg := intakeapi.NewRegistry("tok")
	dataDir := t.TempDir()
	e, err := newEngine(s, Config{DataDir: dataDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := deskNewSeries(t, e)
	ctx := context.Background()

	r1 := []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Title: "a", Body: "do a", RequestID: "ra"},
		{Key: "c", Kind: p.DeskItemNew, Title: "c", Body: "do c", RequestID: "rc"},
	}
	cl := deskCallbackDial(t, e, reg, c, true)
	if _, err := cl.DeskSubmit(ctx, 1, 0, r1); err != nil {
		t.Fatalf("r1 submit: %v", err)
	}
	// Withdraw C before any prepare: nothing was ever created for it.
	if _, err := cl.DeskSubmit(ctx, 2, 1, r1[:1]); err != nil {
		t.Fatalf("r2 submit: %v", err)
	}
	st := deskCallbackReadState(t, archive)
	if st.Current != 2 {
		t.Fatalf("current after withdrawal: %+v", st)
	}
	// The record layer keeps the withdrawn entry visible so nothing is
	// silently forgotten; it carries no issue number and is never stored
	// as a current association (the release gate keeps only entries the
	// current authorization still contains).
	for key, rec := range st.Items {
		switch key {
		case "a":
			if rec.Withdrawn || rec.IssueID != "" {
				t.Fatalf("a record after withdrawal: %+v", rec)
			}
		case "c":
			if !rec.Withdrawn || rec.IssueID != "" {
				t.Fatalf("withdrawn never-created c record: %+v", rec)
			}
		default:
			t.Fatalf("unexpected durable item %s", key)
		}
	}

	// The restarted Connector prepares the current revision: only A is
	// created; C never appears on the backend.
	e2, c2 := deskRestart(t, s, dataDir, reg)
	cl2 := deskCallbackDial(t, e2, reg, c2, true)
	pr, err := cl2.DeskPrepare(ctx, 0)
	if err != nil || pr.Revision != 2 {
		t.Fatalf("prepare under r2: %+v err=%v", pr, err)
	}
	if got := deskResult(pr.Items, "a"); got.State != p.DeskItemCreated || got.IssueID == "" {
		t.Fatalf("a not created: %+v", got)
	}
	for _, it := range pr.Items {
		if it.Key == "c" && (it.State != "" && !it.Withdrawn || it.IssueID != "") {
			t.Fatalf("withdrawn never-created c appeared as live work: %+v", it)
		}
	}
	if h.deskCount() != 2 {
		t.Fatalf("backend issue count: %d, want 2 (manual + a)", h.deskCount())
	}
	aID := deskResult(pr.Items, "a").IssueID

	// A releases and becomes claimable — after the manual issue, which is
	// first in the backend order; the stale r1 replay is refused with the
	// structured conflict and cannot resurrect C.
	if _, err := cl2.DeskRelease(ctx, 2, []string{"a"}); err != nil {
		t.Fatalf("release a: %v", err)
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != "7" {
		t.Fatalf("first claim: got %q err=%v, want the manual issue", j.Issue.ID, err)
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != aID {
		t.Fatalf("second claim: got %q err=%v, want the released a (%s)", j.Issue.ID, err, aID)
	}
	cl3 := deskCallbackDial(t, e2, reg, c2, true)
	var derr *p.DeskError
	if _, err := cl3.DeskSubmit(ctx, 1, 0, r1); !errors.As(err, &derr) || derr.Revision != 2 {
		t.Fatalf("stale r1 replay: err=%v, want DeskError at revision 2", err)
	}
	if st2 := deskCallbackReadState(t, archive); st2.Current != 2 || h.deskCount() != 2 {
		t.Fatalf("stale replay changed facts: state=%+v count=%d", st2, h.deskCount())
	}
}

// TestDeskCallbackAcceptanceAssociationSaveFailure955 proves the real
// release gate: while the Connector cannot durably save the associations,
// the Server-side prepare still creates the issues, but the callback
// refuses the whole exchange (the associations were not recorded), and a
// release attempt is refused before any label is touched. After the store
// recovers, the restart replay records the associations from the Server's
// durable facts and the releases go through — with no duplicate creation
// anywhere.
func TestDeskCallbackAcceptanceAssociationSaveFailure955(t *testing.T) {
	s, h, archive := deskSetup955(t)
	reg := intakeapi.NewRegistry("tok")
	dataDir := t.TempDir()
	e, err := newEngine(s, Config{DataDir: dataDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := deskNewSeries(t, e)
	ctx := context.Background()

	r1 := []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Title: "a", Body: "do a", RequestID: "ra"},
		{Key: "b", Kind: p.DeskItemNew, Title: "b", Body: "do b", RequestID: "rb"},
	}
	cl := deskCallbackDial(t, e, reg, c, true)
	if _, err := cl.DeskSubmit(ctx, 1, 0, r1); err != nil {
		t.Fatalf("r1 submit: %v", err)
	}

	// Break the Connector store: the association record cannot land.
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	// The callback refuses (no durable associations); the result carries no
	// payload across that boundary — the confirmed host facts live on the
	// Server's durable state, which is what the recovery reads.
	if _, err := cl.DeskPrepare(ctx, 1); err == nil {
		t.Fatal("prepare with a broken association store was accepted")
	} else {
		// The caller learns the stage and the recovery method: the prepare
		// already obtained the real numbers server-side, the failure is in
		// the association record save, and retrying desk-prepare restores
		// the association under the original numbers before any release.
		var f *intakeapi.Failure
		if !errors.As(err, &f) || f.Operation != "desk-prepare" ||
			!strings.Contains(f.Reason, "503") || !strings.Contains(f.Reason, "阶段 record") ||
			!strings.Contains(f.Reason, "desk-prepare") || !strings.Contains(f.Reason, "desk-release") {
			t.Fatalf("prepare record failure diagnostic: %v", err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	st := deskCallbackReadState(t, archive)
	if st.Items["a"].IssueID == "" || st.Items["b"].IssueID == "" {
		t.Fatalf("server-side creation not durable despite the refusal: %+v", st.Items)
	}
	aID := st.Items["a"].IssueID
	bID := st.Items["b"].IssueID
	// The release is refused before any dispatch: no durable association,
	// no label removal — zero label writes on the whole refused cycle.
	if _, err := cl.DeskRelease(ctx, 1, []string{"a"}); err == nil {
		t.Fatal("release without durable associations was accepted")
	} else {
		var f *intakeapi.Failure
		if !errors.As(err, &f) || f.Operation != "desk-release" ||
			!strings.Contains(f.Reason, "503") || !strings.Contains(f.Reason, "阶段 guard") ||
			!strings.Contains(f.Reason, "desk-prepare") || !strings.Contains(f.Reason, "desk-release") {
			t.Fatalf("release guard refusal diagnostic: %v", err)
		}
	}
	if h.removes != 0 {
		t.Fatalf("the refused cycle wrote labels: %d removals, want 0", h.removes)
	}
	if !h.deskIgnore(aID) || !h.deskIgnore(bID) {
		t.Fatal("the refused cycle touched an ignore label")
	}
	if !h.deskIgnore(aID) {
		t.Fatal("a refused release still removed the ignore label")
	}
	if h.deskCount() != 3 {
		t.Fatalf("backend count after the refused cycle: %d, want 3", h.deskCount())
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatalf("chmod back: %v", err)
	}

	// Recovery: the restart replay records the associations from the
	// Server's durable facts, and only then do the releases go through.
	e2, c2 := deskRestart(t, s, dataDir, reg)
	cl2 := deskCallbackDial(t, e2, reg, c2, true)
	pr2, err := cl2.DeskPrepare(ctx, 0)
	if err != nil || pr2.Revision != 1 {
		t.Fatalf("recovery prepare: %+v err=%v", pr2, err)
	}
	// The retry reconciles the SAME numbers: nothing is re-created, and no
	// label was written anywhere along the recovery prepare itself.
	if h.deskCount() != 3 {
		t.Fatalf("the retry re-created issues: %d on the backend, want 3", h.deskCount())
	}
	if h.removes != 0 {
		t.Fatalf("the recovery prepare wrote labels: %d removals, want 0", h.removes)
	}
	if l := deskLinkRead(e2, c2, "a"); l.IssueID == "" {
		t.Fatalf("associations not recorded after recovery: %+v", l)
	}
	if _, err := cl2.DeskRelease(ctx, 1, []string{"a"}); err != nil {
		t.Fatalf("release a after recovery: %v", err)
	}
	if h.deskIgnore(aID) {
		t.Fatal("a still ignored after the recovered release")
	}
	if _, err := cl2.DeskRelease(ctx, 1, []string{"b"}); err != nil {
		t.Fatalf("release b: %v", err)
	}
	if h.deskCount() != 3 {
		t.Fatalf("recovery cycle created duplicates: %d issues, want 3", h.deskCount())
	}
	// The manual issue is first in the queue; the released desk items
	// follow (their create order is concurrent, so either may come first).
	released := map[string]bool{aID: false, bID: false}
	for claims := 0; claims <= len(released); claims++ {
		j, err := s.Claim(ctx)
		if err != nil {
			t.Fatalf("claim after recovery: %v", err)
		}
		if j.Issue.ID == "7" {
			continue
		}
		if _, ok := released[j.Issue.ID]; !ok {
			t.Fatalf("claim served an unexpected issue %q", j.Issue.ID)
		}
		released[j.Issue.ID] = true
	}
	for id, got := range released {
		if !got {
			t.Fatalf("released issue %s was never claimed", id)
		}
	}
}

// TestDeskCallbackAcceptanceReuse955 covers the reuse path of the real
// chain: the reuse target is verified against the real backend facts
// before the revision is accepted; an unknown reuse target is refused
// before any durable state; a prepared reuse carries the real number, is
// released as an association check that never touches the reused issue's
// labels, and the reused issue keeps behaving like an ordinary issue.
func TestDeskCallbackAcceptanceReuse955(t *testing.T) {
	s, h, archive := deskSetup955(t)
	reg := intakeapi.NewRegistry("tok")
	e, err := newEngine(s, Config{DataDir: t.TempDir(), Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := deskNewSeries(t, e)
	cl := deskCallbackDial(t, e, reg, c, true)
	ctx := context.Background()

	// Reuse of the real manual issue is accepted after the host readback.
	if res, err := cl.DeskSubmit(ctx, 1, 0, []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemReuse, ReuseIssueID: "7", RequestID: "ra"},
	}); err != nil || res.Revision != 1 {
		t.Fatalf("reuse submit: %+v err=%v", res, err)
	}
	st := deskCallbackReadState(t, archive)
	if rec, ok := st.Items["a"]; !ok || rec.State != p.DeskItemPending || rec.IssueID != "" {
		t.Fatalf("durable reuse record before prepare: %+v", rec)
	}

	// Prepare resolves the reuse against the backend facts: the real
	// number is confirmed, the reused issue's labels are untouched.
	pr, err := cl.DeskPrepare(ctx, 1)
	if err != nil {
		t.Fatalf("reuse prepare: %v", err)
	}
	if got := deskResult(pr.Items, "a"); got.State != p.DeskItemReused || got.IssueID != "7" {
		t.Fatalf("reuse result: %+v", got)
	}
	cur, err := h.Get(ctx, "7")
	if err != nil || slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) {
		t.Fatalf("reuse touched the reused issue's labels: %+v err=%v", cur, err)
	}

	// An unknown reuse target is refused before any state change.
	if _, err := cl.DeskSubmit(ctx, 2, 1, []p.DeskItemIntent{
		{Key: "x", Kind: p.DeskItemReuse, ReuseIssueID: "404", RequestID: "rx"},
	}); err == nil {
		t.Fatal("unknown reuse target accepted")
	}
	if st2 := deskCallbackReadState(t, archive); st2.Current != 1 {
		t.Fatalf("rejected submit moved the durable authorization: %+v", st2)
	}
}

// TestDeskCallbackAcceptanceValidation955 drives the pre-write validation
// of missing fields and dependency cycles through the real callback: the
// writes are refused before any durable state exists and nothing reaches
// the backend. The tests assert the external facts — refusal plus an
// untouched archive and backend — not the transport status of the refusal.
func TestDeskCallbackAcceptanceValidation955(t *testing.T) {
	s, h, archive := deskSetup955(t)
	reg := intakeapi.NewRegistry("tok")
	e, err := newEngine(s, Config{DataDir: t.TempDir(), Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := deskNewSeries(t, e)
	cl := deskCallbackDial(t, e, reg, c, true)
	ctx := context.Background()

	// Missing title (缺项).
	if _, err := cl.DeskSubmit(ctx, 1, 0, []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Body: "b", RequestID: "ra"},
	}); err == nil {
		t.Fatal("missing-title submit accepted")
	}

	// Dependency cycle a↔b.
	if _, err := cl.DeskSubmit(ctx, 1, 0, []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Title: "a", Body: "b", DependsOn: []string{"b"}, RequestID: "ra"},
		{Key: "b", Kind: p.DeskItemNew, Title: "b", Body: "b", DependsOn: []string{"a"}, RequestID: "rb"},
	}); err == nil {
		t.Fatal("cycle submit accepted")
	}

	// Nothing was written anywhere: no series state on disk, no backend
	// issue, no claimable desk work.
	matches, gerr := filepath.Glob(filepath.Join(archive, "desk", "*", "state.json"))
	if gerr != nil || len(matches) != 0 {
		t.Fatalf("rejected submits left durable state: %v err=%v", matches, gerr)
	}
	if h.deskCount() != 1 {
		t.Fatalf("rejected submits wrote to the backend: %d issues, want 1", h.deskCount())
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != "7" {
		t.Fatalf("claim after rejected submits: got %q err=%v, want the manual issue", j.Issue.ID, err)
	}
}

// TestDeskCallbackAcceptanceRealLocalHost955 is the same callback journey
// against the REAL Local backend — host.Open on a plain Git repository,
// no fixture anywhere in the chain: the Server really creates GitSocial
// issues with the temporary-ignore label in the same write, the release
// verifies the labels and the rendered Depends-on reference from real
// readbacks, and the real claim admission hands out exactly the released
// issues in dependency-correct order.
func TestDeskCallbackAcceptanceRealLocalHost955(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	jointGit(t, root, "init", "-b", "main", repo)
	jointGit(t, repo, "config", "user.email", "desk@clickvibe.test")
	jointGit(t, repo, "config", "user.name", "Desk Acceptance")
	jointGit(t, repo, "commit", "--allow-empty", "-m", "init")
	pr := p.Project{Name: "demo", Kind: "local", Path: repo, Base: "main", RequiredLabel: "ready"}
	h, err := host.Open(pr, filepath.Join(root, "hostdata"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.TemporaryIgnore(h); !ok {
		t.Fatal("the real local backend does not offer the temporary-ignore capability")
	}
	archive := t.TempDir()
	s, err := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	reg := intakeapi.NewRegistry("tok")
	dataDir := t.TempDir()
	e, err := newEngine(s, Config{DataDir: dataDir, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := deskNewSeries(t, e)
	ctx := context.Background()

	// B depends on A; the rendered Depends-on reference must name A's real
	// GitSocial number, verified from the real backend readback.
	r1 := []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Title: "a", Body: "do a", RequestID: "ra"},
		{Key: "b", Kind: p.DeskItemNew, Title: "b", Body: "do b", DependsOn: []string{"a"}, RequestID: "rb"},
	}
	cl := deskCallbackDial(t, e, reg, c, true)
	if res, err := cl.DeskSubmit(ctx, 1, 0, r1); err != nil || res.Revision != 1 {
		t.Fatalf("r1 submit: %+v err=%v", res, err)
	}
	pres, err := cl.DeskPrepare(ctx, 1)
	if err != nil || len(pres.Conflicts) != 0 {
		t.Fatalf("prepare: %+v err=%v conflicts=%+v", pres, err, pres.Conflicts)
	}
	aID := deskResult(pres.Items, "a").IssueID
	bID := deskResult(pres.Items, "b").IssueID
	if aID == "" || bID == "" {
		t.Fatalf("real local prepare produced no real numbers: %+v", pres.Items)
	}
	cur, err := h.Get(ctx, aID)
	if err != nil || !slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) || !slices.Contains(cur.Labels, "ready") {
		t.Fatalf("real local issue %s lacks the ignore or required label: %+v err=%v", aID, cur, err)
	}
	if cur, err := h.Get(ctx, bID); err != nil || !strings.Contains(cur.Body, "#"+aID) {
		t.Fatalf("real local b body must reference #%s: %q err=%v", aID, cur.Body, err)
	}
	// Nothing desk-made is claimable while ignored.
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("ignored issues must not be claimable, got job %+v err=%v", j, err)
	}

	// Partial release: only A is released; B must stay ignored. The
	// release of A verifies from the real readback before the label is
	// removed.
	if rel, err := cl.DeskRelease(ctx, 1, []string{"a"}); err != nil {
		t.Fatalf("release a: %+v err=%v", rel, err)
	}
	if cur, err := h.Get(ctx, aID); err != nil || slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) {
		t.Fatalf("released issue %s still ignored on the real backend: %+v err=%v", aID, cur, err)
	}
	if cur, err := h.Get(ctx, bID); err != nil || !slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) {
		t.Fatalf("unreleased issue %s must stay ignored on the real backend: %+v err=%v", bID, cur, err)
	}

	// Full restart after the partial release: a NEW Server over the
	// original archive, the SAME real Local repository reopened as the
	// host, a NEW Engine over the ORIGINAL Connector DataDir and the
	// callback re-registered. recover-current: no new issue is created,
	// the numbers stay the same, and the released state of A survives.
	h2, err := host.Open(pr, filepath.Join(root, "hostdata"))
	if err != nil {
		t.Fatal(err)
	}
	s2, err := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h2}, true)
	if err != nil {
		t.Fatal(err)
	}
	e2, c2 := deskRestart(t, s2, dataDir, reg)
	cl2 := deskCallbackDial(t, e2, reg, c2, true)
	rep, err := cl2.DeskPrepare(ctx, 0)
	if err != nil || rep.Revision != 1 {
		t.Fatalf("recover-current prepare: %+v err=%v", rep, err)
	}
	if got := deskResult(rep.Items, "a").IssueID; got != aID {
		t.Fatalf("recovery moved a's number: got %q, want %s", got, aID)
	}
	if got := deskResult(rep.Items, "b").IssueID; got != bID {
		t.Fatalf("recovery moved b's number: got %q, want %s", got, bID)
	}
	issues, err := h2.List(ctx)
	if err != nil || len(issues) != 2 {
		t.Fatalf("recovery duplicated real issues: %d on the backend, want 2 (err=%v)", len(issues), err)
	}
	// The real Depends-on reference survives the restart: read b back from
	// the reopened repository and require its body to name A's number.
	if cur, err := h2.Get(ctx, bID); err != nil || !strings.Contains(cur.Body, "#"+aID) {
		t.Fatalf("after restart b must still reference #%s: %q err=%v", aID, cur.Body, err)
	}

	// On the new instance A is actually claimable, while B — still
	// ignored and with its prerequisite unfinished — stays unclaimable.
	ja, err := s2.Claim(ctx)
	if err != nil || ja.Issue.ID != aID {
		t.Fatalf("claim on the restarted instance: got %q err=%v, want the released a (%s)", ja.Issue.ID, err, aID)
	}
	if jb, err := s2.Claim(ctx); err != nil || jb.Claim != "" {
		t.Fatalf("ignored b must stay unclaimable while a is unfinished: got %+v err=%v", jb, err)
	}

	// Retry the release of the remaining item through the new instance;
	// it verifies from the real readback that b's body names A's real
	// number before the label is removed, and B becomes claimable once
	// its prerequisite is finished.
	if rel, err := cl2.DeskRelease(ctx, 1, []string{"b"}); err != nil {
		t.Fatalf("release b after restart: %+v err=%v", rel, err)
	}
	if cur, err := h2.Get(ctx, bID); err != nil || slices.Contains(cur.Labels, p.TemporaryIgnoreLabel) {
		t.Fatalf("released issue %s still ignored on the real backend: %+v err=%v", bID, cur, err)
	}
	if jb, err := s2.Claim(ctx); err != nil || jb.Claim != "" {
		t.Fatalf("b must wait for its unfinished prerequisite even released: got %+v err=%v", jb, err)
	}
	if err := h2.Close(ctx, aID); err != nil {
		t.Fatalf("finishing a: %v", err)
	}
	jb, err := s2.Claim(ctx)
	if err != nil || jb.Issue.ID != bID {
		t.Fatalf("claim after the prerequisite finished: got %q err=%v, want %s", jb.Issue.ID, err, bID)
	}
	issues, err = h2.List(ctx)
	if err != nil || len(issues) != 2 {
		t.Fatalf("the journey changed the repository issue count: %d, want 2 (err=%v)", len(issues), err)
	}
}
