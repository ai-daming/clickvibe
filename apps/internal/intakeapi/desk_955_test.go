package intakeapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskCapture is a desk whose only relevant surface is the three desk
// methods; it records the exact scope and requests it received.
type deskCapture struct {
	p.Desk // anonymous embedding; only the desk methods below are used

	mu       sync.Mutex
	scopes   []p.DeskScope
	submits  []p.DeskSubmitRequest
	prepares []p.DeskScope
	releases []p.DeskReleaseRequest
	submitE  error
	prepareE error
	releaseE error
	// prepareRev/releaseRev override the echoed result revision (fence).
	prepareRev p.DeskRevision
	releaseRev p.DeskRevision
	// submitConflict, when set, is returned as a structured DeskError.
	submitConflict *p.DeskError
}

func (d *deskCapture) DeskSubmit(_ context.Context, req p.DeskSubmitRequest) (p.DeskSubmitResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.scopes = append(d.scopes, req.Scope)
	d.submits = append(d.submits, req)
	if d.submitConflict != nil {
		return p.DeskSubmitResult{}, d.submitConflict
	}
	return p.DeskSubmitResult{Revision: req.Revision}, d.submitE
}

func (d *deskCapture) DeskPrepare(_ context.Context, scope p.DeskScope, revision p.DeskRevision) (p.DeskPrepareResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.scopes = append(d.scopes, scope)
	d.prepares = append(d.prepares, scope)
	rev := revision
	if d.prepareRev != 0 {
		rev = d.prepareRev
	}
	return p.DeskPrepareResult{Revision: rev, Items: []p.DeskItemResult{
		{Key: "a", State: p.DeskItemCreated, IssueID: "11"},
	}}, d.prepareE
}

func (d *deskCapture) DeskRelease(_ context.Context, req p.DeskReleaseRequest) (p.DeskReleaseResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.scopes = append(d.scopes, req.Scope)
	d.releases = append(d.releases, req)
	rev := req.Revision
	if d.releaseRev != 0 {
		rev = d.releaseRev
	}
	var items []p.DeskItemResult
	for _, k := range req.Keys {
		items = append(items, p.DeskItemResult{Key: k, State: p.DeskItemReleased, IssueID: "11"})
	}
	return p.DeskReleaseResult{Revision: rev, Items: items}, d.releaseE
}

// newDeskServer registers one desk session with the given options; a nil
// SeriesKey in opts is replaced by the Connector-owned default.
func newDeskServer(t *testing.T, desk p.Desk, opts DeskOptions) *Client {
	t.Helper()
	if opts.SeriesKey == "" {
		opts.SeriesKey = "series-1"
	}
	reg := NewRegistry("tok")
	scope, release := reg.RegisterDesk("demo", desk, opts)
	t.Cleanup(release)
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "tok", scope)
}

func TestDeskSubmitRequiresTrustedConfirmation(t *testing.T) {
	// Recovery registrations expose prepare/release but can never submit a
	// new revision — adding or withdrawing work needs the explicit flag the
	// Connector sets only on a trusted confirmation round.
	ctx := context.Background()
	items := []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}}
	passGuard := func(p.DeskRevision, []string) (map[string]string, error) { return map[string]string{"a": "11"}, nil }
	c := newDeskServer(t, &deskCapture{}, DeskOptions{Closure: "dcx", AllowSubmit: false, GuardRelease: passGuard})
	if _, err := c.DeskSubmit(ctx, 1, 0, items); err == nil {
		t.Fatal("recovery registration submitted a new revision")
	}
	if _, err := c.DeskPrepare(ctx, 1); err != nil {
		t.Fatalf("recovery DeskPrepare: %v", err)
	}
	if _, err := c.DeskRelease(ctx, 1, []string{"a"}); err != nil {
		t.Fatalf("recovery DeskRelease: %v", err)
	}
	// With AllowSubmit the same call is dispatched.
	c2 := newDeskServer(t, &deskCapture{}, DeskOptions{Closure: "dcx", AllowSubmit: true})
	if _, err := c2.DeskSubmit(ctx, 1, 0, items); err != nil {
		t.Fatalf("confirmed DeskSubmit: %v", err)
	}
}

func TestDeskDisabledWithoutClosure(t *testing.T) {
	// Without closure or series key the desk endpoints are disabled,
	// whatever the body.
	ctx := context.Background()
	c := newDeskServer(t, &deskCapture{}, DeskOptions{AllowSubmit: true})
	if _, err := c.DeskSubmit(ctx, 1, 0, []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}}); err == nil {
		t.Fatal("desk-submit accepted without closure")
	}
	if _, err := c.DeskPrepare(ctx, 1); err == nil {
		t.Fatal("desk-prepare accepted without closure")
	}
	if _, err := c.DeskRelease(ctx, 1, []string{"a"}); err == nil {
		t.Fatal("desk-release accepted without closure")
	}
	// Without a Connector-owned series key the desk endpoints stay disabled.
	reg := NewRegistry("tok")
	scopeNoSeries, releaseNoSeries := reg.RegisterDesk("demo", &deskCapture{}, DeskOptions{Closure: "dcx", AllowSubmit: true})
	defer releaseNoSeries()
	srvNoSeries := httptest.NewServer(reg)
	defer srvNoSeries.Close()
	c2 := NewClient(srvNoSeries.URL, "tok", scopeNoSeries)
	if _, err := c2.DeskPrepare(ctx, 1); err == nil {
		t.Fatal("desk-prepare accepted without a series key")
	}
}

func TestDeskScopeIsBuiltServerSide(t *testing.T) {
	desk := &deskCapture{}
	c := newDeskServer(t, desk, DeskOptions{Closure: "dcx-test", AllowSubmit: true,
		GuardRelease: func(p.DeskRevision, []string) (map[string]string, error) { return map[string]string{"a": "11"}, nil }})
	ctx := context.Background()

	items := []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", Body: "b", RequestID: "r1"}}
	if _, err := c.DeskSubmit(ctx, 1, 0, items); err != nil {
		t.Fatalf("DeskSubmit: %v", err)
	}
	if _, err := c.DeskPrepare(ctx, 1); err != nil {
		t.Fatalf("DeskPrepare: %v", err)
	}
	if _, err := c.DeskRelease(ctx, 1, []string{"a"}); err != nil {
		t.Fatalf("DeskRelease: %v", err)
	}
	for _, s := range desk.scopes {
		if s.Project != "demo" || s.Closure != "dcx-test" || s.SeriesKey != "series-1" {
			t.Fatalf("scope not built from the session registration: %+v", s)
		}
	}
	if len(desk.submits) != 1 || desk.submits[0].CAS != 0 || len(desk.submits[0].Items) != 1 || desk.submits[0].Items[0].RequestID != "r1" {
		t.Fatalf("submit request not passed through: %+v", desk.submits)
	}
	if len(desk.releases) != 1 || len(desk.releases[0].Keys) != 1 || desk.releases[0].Keys[0] != "a" {
		t.Fatalf("release request not passed through: %+v", desk.releases)
	}
}

func TestDeskRejectsBodyScopeAndBadInput(t *testing.T) {
	// Strict decoding: any body field outside the desk contract — in
	// particular an Intake-asserted project, closure or series key — is a
	// 400; the scope always comes from the session registration.
	desk := &deskCapture{}
	reg := NewRegistry("tok")
	scope, release := reg.RegisterDesk("demo", desk, DeskOptions{Closure: "dcx-test", SeriesKey: "series-1", AllowSubmit: true})
	defer release()
	srv := httptest.NewServer(reg)
	defer srv.Close()

	posts := []string{
		`{"revision":1,"cas":0,"items":[{"key":"a","kind":"new","title":"t","request_id":"r"}],"project":"other"}`,
		`{"revision":1,"cas":0,"items":[{"key":"a","kind":"new","title":"t","request_id":"r"}],"closure":"x"}`,
		`{"revision":1,"cas":0,"items":[{"key":"a","kind":"new","title":"t","request_id":"r"}],"series_key":"mine"}`,
		`{"revision":0,"cas":0,"items":[{"key":"a"}]}`,
		`{"revision":1,"cas":0,"items":[]}`,
	}
	for _, body := range posts {
		req, _ := http.NewRequest("POST", srv.URL+Prefix+"desk-submit", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set(scopeHeader, scope)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST desk-submit: %v", err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("desk-submit body %q: status %d, want 400", body, res.StatusCode)
		}
	}
	// A GET on a desk path is 405 (with valid auth).
	get, _ := http.NewRequest("GET", srv.URL+Prefix+"desk-submit", nil)
	get.Header.Set("Authorization", "Bearer tok")
	get.Header.Set(scopeHeader, scope)
	if res, err := srv.Client().Do(get); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET desk-submit: status %d err %v", res.StatusCode, err)
	} else {
		res.Body.Close()
	}
	// Bad release input is 400.
	rel, _ := http.NewRequest("POST", srv.URL+Prefix+"desk-release", strings.NewReader(`{"revision":1,"keys":[]}`))
	rel.Header.Set("Authorization", "Bearer tok")
	rel.Header.Set(scopeHeader, scope)
	if res, err := srv.Client().Do(rel); err != nil || res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad desk-release: status %d err %v", res.StatusCode, err)
	} else {
		res.Body.Close()
	}
}

func TestDeskPendingMapsTo503AndErrorsTo502(t *testing.T) {
	// The shared sentinel means "capability not enabled" (503), never a
	// failed authorized write; any other error is a fixed upstream failure.
	pendingDesk := &pendingDeskShell{}
	c := newDeskServer(t, pendingDesk, DeskOptions{Closure: "dcx", AllowSubmit: true,
		GuardRelease: func(p.DeskRevision, []string) (map[string]string, error) { return map[string]string{"a": "11"}, nil }})
	ctx := context.Background()
	checkReason := func(op string, err error, want string) {
		var f *Failure
		if !errors.As(err, &f) || !strings.Contains(f.Reason, want) {
			t.Fatalf("pending %s: %v, want reason containing %q", op, err, want)
		}
	}
	_, err := c.DeskSubmit(ctx, 1, 0, []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}})
	checkReason("DeskSubmit", err, "503")
	_, err = c.DeskPrepare(ctx, 1)
	checkReason("DeskPrepare", err, "503")
	_, err = c.DeskRelease(ctx, 1, []string{"a"})
	checkReason("DeskRelease", err, "503")

	failing := &deskCapture{submitE: errors.New("disk full"), prepareE: errors.New("disk full"), releaseE: errors.New("disk full")}
	c2 := newDeskServer(t, failing, DeskOptions{Closure: "dcx", AllowSubmit: true,
		GuardRelease: func(p.DeskRevision, []string) (map[string]string, error) { return map[string]string{"a": "11"}, nil }})
	_, err = c2.DeskSubmit(ctx, 1, 0, []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}})
	checkReason("failed DeskSubmit", err, "502")
	_, err = c2.DeskPrepare(ctx, 1)
	checkReason("failed DeskPrepare", err, "502")
	_, err = c2.DeskRelease(ctx, 1, []string{"a"})
	checkReason("failed DeskRelease", err, "502")
}

// pendingDeskShell mimics the Server desk shell before implementation: the
// methods return the shared ErrDeskNotEnabled sentinel.
type pendingDeskShell struct {
	p.Desk
}

func (*pendingDeskShell) DeskSubmit(context.Context, p.DeskSubmitRequest) (p.DeskSubmitResult, error) {
	return p.DeskSubmitResult{}, p.ErrDeskNotEnabled
}
func (*pendingDeskShell) DeskPrepare(context.Context, p.DeskScope, p.DeskRevision) (p.DeskPrepareResult, error) {
	return p.DeskPrepareResult{}, p.ErrDeskNotEnabled
}
func (*pendingDeskShell) DeskRelease(context.Context, p.DeskReleaseRequest) (p.DeskReleaseResult, error) {
	return p.DeskReleaseResult{}, p.ErrDeskNotEnabled
}

func TestDeskStructuredConflictSurvivesCallback(t *testing.T) {
	// A pre-write conflict crosses the callback as a structured DeskError
	// (HTTP 409 + JSON body), never as a generic transport failure.
	desk := &deskCapture{submitConflict: &p.DeskError{Revision: 3, Conflicts: []p.DeskConflict{
		{Key: "c", Reason: p.DeskConflictDependencyCycle, Detail: "cycle a-b-c"},
	}}}
	c := newDeskServer(t, desk, DeskOptions{Closure: "dcx", AllowSubmit: true})
	_, err := c.DeskSubmit(context.Background(), 3, 2, []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}})
	var derr *p.DeskError
	if !errors.As(err, &derr) || derr.Revision != 3 || len(derr.Conflicts) != 1 || derr.Conflicts[0].Reason != p.DeskConflictDependencyCycle {
		t.Fatalf("structured conflict lost: %v", err)
	}
}

func TestDeskRecordFailureKeepsReleaseRefused(t *testing.T) {
	desk := &deskCapture{}
	c := newDeskServer(t, desk, DeskOptions{
		Closure: "dcx",
		Record:  func(p.DeskRevision, []p.DeskItemResult) error { return errors.New("save failed") },
	})
	ctx := context.Background()
	// Prepare reports the created facts, but the association save failed:
	// the caller sees 503 with a bounded diagnostic naming the record stage
	// and the recovery method — retry prepare to restore the association
	// under the already-confirmed numbers, then release.
	_, err := c.DeskPrepare(ctx, 1)
	checkDeskDiag(t, "prepare record failure", err, "desk-prepare", "阶段 record")
	// A release without a trusted guard is refused outright — request-
	// supplied association evidence is never a fallback.
	desk2 := &deskCapture{}
	c2 := newDeskServer(t, desk2, DeskOptions{Closure: "dcx"})
	_, err = c2.DeskRelease(ctx, 1, []string{"a"})
	if ferr := (*Failure)(nil); !errors.As(err, &ferr) || ferr.Operation != "desk-release" || !strings.Contains(ferr.Reason, "403") {
		t.Fatalf("unguarded release: %v, want the fixed 403 refusal", err)
	}
	if len(desk2.releases) != 0 {
		t.Fatalf("unguarded release reached the desk: %+v", desk2.releases)
	}
	// A trusted guard that refuses also stops the dispatch.
	c3 := newDeskServer(t, &deskCapture{}, DeskOptions{
		Closure:      "dcx",
		GuardRelease: func(p.DeskRevision, []string) (map[string]string, error) { return nil, errors.New("not durable") },
	})
	_, err = c3.DeskRelease(ctx, 1, []string{"a"})
	checkDeskDiag(t, "refusing guard", err, "desk-release", "阶段 guard")
	// The fixed "not enabled" sentinel keeps its plain 503 — its semantics
	// and body are unchanged by the stage diagnostics.
	pending := newDeskServer(t, &pendingDeskShell{}, DeskOptions{Closure: "dcx"})
	if _, err := pending.DeskPrepare(ctx, 1); err == nil {
		t.Fatal("sentinel prepare accepted")
	} else {
		var f *Failure
		if !errors.As(err, &f) || f.Reason != "upstream HTTP 503" {
			t.Fatalf("sentinel 503 semantics changed: %v", err)
		}
	}
}

// checkDeskDiag asserts one stage diagnostic: still HTTP 503 (a *Failure
// carrying the status), naming the endpoint and the affected stage, and
// naming the prepare-then-release recovery. The body is fixed and redacted
// by construction — the test pins only the bounded category words.
func checkDeskDiag(t *testing.T, what string, err error, op, stage string) {
	t.Helper()
	var f *Failure
	if !errors.As(err, &f) {
		t.Fatalf("%s: %v, want a 503 Failure", what, err)
	}
	if f.Operation != op || !strings.Contains(f.Reason, "503") || !strings.Contains(f.Reason, stage) {
		t.Fatalf("%s: op=%q reason=%q, want op %q, status 503 and stage %q", what, f.Operation, f.Reason, op, stage)
	}
	if !strings.Contains(f.Reason, "desk-prepare") || !strings.Contains(f.Reason, "desk-release") {
		t.Fatalf("%s: recovery method missing: %q", what, f.Reason)
	}
}

func TestDeskReleaseRecordsOutcomes(t *testing.T) {
	desk := &deskCapture{}
	var recorded []p.DeskItemResult
	c := newDeskServer(t, desk, DeskOptions{
		Closure:      "dcx",
		GuardRelease: func(p.DeskRevision, []string) (map[string]string, error) { return map[string]string{"a": "11"}, nil },
		Record: func(_ p.DeskRevision, items []p.DeskItemResult) error {
			recorded = append(recorded, items...)
			return nil
		},
	})
	ctx := context.Background()
	res, err := c.DeskRelease(ctx, 1, []string{"a"})
	if err != nil {
		t.Fatalf("DeskRelease: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].State != p.DeskItemReleased {
		t.Fatalf("release result: %+v", res)
	}
	if len(recorded) != 1 || recorded[0].Key != "a" {
		t.Fatalf("release outcome not recorded: %+v", recorded)
	}
	// The complete durable revision map travelled with the release.
	if len(desk.releases) != 1 || desk.releases[0].Associations["a"] != "11" {
		t.Fatalf("associations not forwarded: %+v", desk.releases)
	}
}

func TestDeskRecordFencedOnExactRevision(t *testing.T) {
	// A response naming another revision is a stale reply: never recorded,
	// reported as a fixed upstream failure instead of trusted.
	desk := &deskCapture{prepareRev: 2, releaseRev: 2}
	var recorded int
	c := newDeskServer(t, desk, DeskOptions{
		Closure: "dcx",
		Record: func(p.DeskRevision, []p.DeskItemResult) error {
			recorded++
			return nil
		},
	})
	ctx := context.Background()
	if _, err := c.DeskPrepare(ctx, 1); err == nil {
		t.Fatal("stale prepare response accepted")
	}
	if _, err := c.DeskRelease(ctx, 1, []string{"a"}); err == nil {
		t.Fatal("stale release response accepted")
	}
	if recorded != 0 {
		t.Fatalf("stale responses were recorded %d times", recorded)
	}
}

func TestDeskSubmitOpenProvenanceHook(t *testing.T) {
	// An accepted submit durably records the accepted revision at the
	// confirmation/callback boundary; an open-save failure is recoverable
	// and never hides the confirmed submission.
	desk := &deskCapture{}
	var opened p.DeskRevision
	c := newDeskServer(t, desk, DeskOptions{
		Closure:     "dcx",
		AllowSubmit: true,
		OpenSeries: func(rev p.DeskRevision) error {
			opened = rev
			return nil
		},
	})
	if _, err := c.DeskSubmit(context.Background(), 4, 3, []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}}); err != nil {
		t.Fatalf("DeskSubmit: %v", err)
	}
	if opened != 4 {
		t.Fatalf("open provenance not recorded: %v", opened)
	}
}

func TestDeskRegisterScopedKeepsDeskDisabled(t *testing.T) {
	// The legacy registration path must not gain the capability by accident.
	desk := &deskCapture{}
	reg := NewRegistry("tok")
	scope, release := reg.RegisterScoped("demo", desk, nil, nil, "", nil)
	defer release()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	c := NewClient(srv.URL, "tok", scope)
	if _, err := c.DeskPrepare(context.Background(), 1); err == nil {
		t.Fatal("desk-prepare accepted through legacy registration")
	}
}

func TestDeskPrepareRecoverCurrent(t *testing.T) {
	// Revision 0 is the recover-current entry: the request reaches the desk
	// as 0, the Server's answer names the authoritative current revision,
	// and the facts are recorded under exactly that revision — the adapter
	// never consults a locally remembered revision.
	desk := &deskCapture{prepareRev: 2}
	var recordedRev p.DeskRevision
	var recordedItems []p.DeskItemResult
	c := newDeskServer(t, desk, DeskOptions{
		Closure: "dcx",
		Record: func(rev p.DeskRevision, items []p.DeskItemResult) error {
			recordedRev, recordedItems = rev, items
			return nil
		},
	})
	ctx := context.Background()
	res, err := c.DeskPrepare(ctx, 0)
	if err != nil {
		t.Fatalf("recover-current prepare: %v", err)
	}
	if res.Revision != 2 {
		t.Fatalf("recover-current result revision: %+v", res.Revision)
	}
	if desk.prepares == nil {
		t.Fatal("prepare never reached the desk")
	}
	if recordedRev != 2 || len(recordedItems) != 1 || recordedItems[0].Key != "a" {
		t.Fatalf("recover-current facts recorded under the wrong revision: rev=%d items=%+v", recordedRev, recordedItems)
	}

	// A recover-current answer without a resolvable current revision is a
	// fixed upstream failure, never an accepted fact.
	desk2 := &deskCapture{} // echoes the requested revision 0 back
	c2 := newDeskServer(t, desk2, DeskOptions{Closure: "dcx"})
	if _, err := c2.DeskPrepare(ctx, 0); err == nil {
		t.Fatal("recover-current with no accepted revision accepted")
	}

	// Negative revisions stay invalid.
	if _, err := c.DeskPrepare(ctx, -1); err == nil {
		t.Fatal("negative revision accepted")
	}
}

func TestDeskSubmitSupersessionFence(t *testing.T) {
	// A confirmation strictly older than the Connector's durably recorded
	// revision is refused at the callback entry with the structured
	// stale-revision conflict — nothing reaches the desk. The identical
	// replay of the current revision stays possible.
	desk := &deskCapture{}
	items := []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}}
	c := newDeskServer(t, desk, DeskOptions{Closure: "dcx", AllowSubmit: true, KnownRev: 2})
	ctx := context.Background()
	_, err := c.DeskSubmit(ctx, 1, 0, items)
	var derr *p.DeskError
	if err == nil || !errors.As(err, &derr) || derr.Revision != 2 ||
		len(derr.Conflicts) != 1 || derr.Conflicts[0].Reason != p.DeskConflictStaleRevision {
		t.Fatalf("superseded submit: err=%v, want DeskError stale-revision at revision 2", err)
	}
	if len(desk.submits) != 0 {
		t.Fatalf("superseded submit reached the desk: %+v", desk.submits)
	}
	// The current revision itself is not fenced locally; the desk decides.
	c2 := newDeskServer(t, desk, DeskOptions{Closure: "dcx", AllowSubmit: true, KnownRev: 2})
	if _, err := c2.DeskSubmit(ctx, 2, 1, items); err != nil {
		t.Fatalf("current-revision submit fenced locally: %v", err)
	}
	if len(desk.submits) != 1 {
		t.Fatalf("current-revision submit never reached the desk: %+v", desk.submits)
	}
	// Without provenance the fence stays silent.
	c3 := newDeskServer(t, desk, DeskOptions{Closure: "dcx", AllowSubmit: true})
	if _, err := c3.DeskSubmit(ctx, 1, 0, items); err != nil {
		t.Fatalf("submit without provenance fenced: %v", err)
	}
}

func TestDeskSubmitOpenSaveFailureSurfacesPhase(t *testing.T) {
	// The confirmed submit stays the successful host fact; the failed
	// Connector-side open save surfaces as a bounded warning naming the
	// affected phase instead of being swallowed.
	desk := &deskCapture{}
	c := newDeskServer(t, desk, DeskOptions{
		Closure:     "dcx",
		AllowSubmit: true,
		OpenSeries:  func(p.DeskRevision) error { return errors.New("save failed") },
	})
	res, err := c.DeskSubmit(context.Background(), 1, 0, []p.DeskItemIntent{{Key: "a", Kind: p.DeskItemNew, Title: "t", RequestID: "r"}})
	if err != nil {
		t.Fatalf("DeskSubmit: %v", err)
	}
	if res.Revision != 1 || len(res.Items) != 0 {
		t.Fatalf("confirmed host fact altered: %+v", res)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "phase open") {
		t.Fatalf("open-save failure not surfaced with the phase: %+v", res.Warnings)
	}
}

func TestDeskReleaseRecordFailureSurfacesPhase(t *testing.T) {
	// The releases are confirmed server-side; a failed Connector-side
	// record save keeps the host facts and surfaces the phase.
	desk := &deskCapture{}
	c := newDeskServer(t, desk, DeskOptions{
		Closure:      "dcx",
		GuardRelease: func(p.DeskRevision, []string) (map[string]string, error) { return map[string]string{"a": "11"}, nil },
		Record:       func(p.DeskRevision, []p.DeskItemResult) error { return errors.New("save failed") },
	})
	res, err := c.DeskRelease(context.Background(), 1, []string{"a"})
	if err != nil {
		t.Fatalf("DeskRelease: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].State != p.DeskItemReleased {
		t.Fatalf("confirmed release facts altered: %+v", res)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "phase record") {
		t.Fatalf("release record failure not surfaced with the phase: %+v", res.Warnings)
	}
}
