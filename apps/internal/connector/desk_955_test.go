package connector

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskTestEngine returns an engine over a fresh store in dir plus one
// conversation, mirroring the ordinary Feishu topic setup.
func deskTestEngine(t *testing.T, dir string) (*Engine, *conversation) {
	t.Helper()
	e, err := newEngine(newMockDesk(), Config{DataDir: dir, Registry: intakeapi.NewRegistry("tok")})
	if err != nil {
		t.Fatal(err)
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root", "uid"), "grp", "root")
	return e, c
}

// mergeItems builds one item result list from key/state/issue triples.
func mergeItems(rows ...[3]any) []p.DeskItemResult {
	var items []p.DeskItemResult
	for _, r := range rows {
		items = append(items, p.DeskItemResult{
			Key:     r[0].(string),
			State:   r[1].(p.DeskItemState),
			IssueID: r[2].(string),
		})
	}
	return items
}

func TestRecordDeskItemsMergeFence(t *testing.T) {
	dir := t.TempDir()
	e, c := deskTestEngine(t, dir)

	// First: item a created under revision 1.
	if err := e.recordDeskItems(c, 1, mergeItems([3]any{"a", p.DeskItemCreated, "11"})); err != nil {
		t.Fatalf("record: %v", err)
	}
	if l := c.DeskItems["a"]; l.IssueID != "11" || l.Revision != 1 || l.Released {
		t.Fatalf("recorded: %+v", l)
	}

	// Stale revision-1 result without an issue never regresses the record.
	if err := e.recordDeskItems(c, 1, mergeItems([3]any{"a", p.DeskItemPending, ""})); err != nil {
		t.Fatalf("record stale: %v", err)
	}
	if l := c.DeskItems["a"]; l.IssueID != "11" {
		t.Fatalf("stale result regressed the recorded issue: %+v", l)
	}

	// An older revision can never replace the accepted record.
	if err := e.recordDeskItems(c, 0, mergeItems([3]any{"a", p.DeskItemReleased, "99"})); err != nil {
		t.Fatalf("record older: %v", err)
	}
	if l := c.DeskItems["a"]; l.IssueID != "11" || l.Released {
		t.Fatalf("older revision clobbered the accepted record: %+v", l)
	}

	// A newer revision replaces the record; released only moves forward.
	if err := e.recordDeskItems(c, 2, mergeItems([3]any{"a", p.DeskItemCreated, "12"})); err != nil {
		t.Fatalf("record newer: %v", err)
	}
	if l := c.DeskItems["a"]; l.IssueID != "12" || l.Revision != 2 {
		t.Fatalf("newer revision not applied: %+v", l)
	}
	if err := e.recordDeskItems(c, 2, mergeItems([3]any{"a", p.DeskItemReleased, "12"})); err != nil {
		t.Fatalf("record release: %v", err)
	}
	if l := c.DeskItems["a"]; !l.Released || l.IssueID != "12" {
		t.Fatalf("release not recorded: %+v", l)
	}
}

func TestGuardDeskReleaseCompleteMap(t *testing.T) {
	e, c := deskTestEngine(t, t.TempDir())
	c.DeskItems = map[string]deskLink{
		"a": {Revision: 1, IssueID: "11"},
		"b": {Revision: 1, IssueID: "12"},
		"x": {Revision: 2, IssueID: "13"}, // superseded revision
		"c": {Revision: 1},                // recorded without a confirmed issue
	}
	assoc, err := e.guardDeskRelease(c, 1, []string{"a"})
	if err != nil {
		t.Fatalf("guard passed item refused: %v", err)
	}
	// The complete exact revision map travels, not only the requested keys.
	if len(assoc) != 2 || assoc["a"] != "11" || assoc["b"] != "12" {
		t.Fatalf("incomplete revision map: %+v", assoc)
	}
	for _, k := range []string{"x", "c", "missing"} {
		if _, err := e.guardDeskRelease(c, 1, []string{k}); !errors.Is(err, errDeskAssociation) {
			t.Fatalf("guard key %q: %v, want errDeskAssociation", k, err)
		}
	}
	// A partial set is refused as a whole — never partially released.
	if _, err := e.guardDeskRelease(c, 1, []string{"a", "c"}); !errors.Is(err, errDeskAssociation) {
		t.Fatalf("guard mixed set: %v", err)
	}
}

func TestEnsureDeskClosureDurableAndDigestOnly(t *testing.T) {
	dir := t.TempDir()
	e, c := deskTestEngine(t, dir)
	e.mu.Lock()
	closure, saved, err := e.ensureDeskClosureLocked(c)
	e.mu.Unlock()
	if err != nil || !saved || closure == "" {
		t.Fatalf("first ensure: closure=%q saved=%v err=%v", closure, saved, err)
	}

	// The credential is durable: a fresh engine over the same store finds it.
	e2, c2 := deskTestEngine(t, dir)
	if c2.DeskClosure != closure {
		t.Fatalf("closure not durable across restart: %q != %q", c2.DeskClosure, closure)
	}
	e2.mu.Lock()
	_, saved2, err := e2.ensureDeskClosureLocked(c2)
	e2.mu.Unlock()
	if err != nil || saved2 {
		t.Fatalf("second ensure: saved=%v err=%v", saved2, err)
	}

	// Only the scoped digest travels; it is deterministic for the
	// (project, secret) pair and never the raw secret.
	digest := deskClosureDigest("demo", closure)
	if digest == closure || digest == "" {
		t.Fatalf("digest not scoped: %q", digest)
	}
	if again := deskClosureDigest("demo", closure); again != digest {
		t.Fatalf("digest not deterministic: %q != %q", again, digest)
	}
	if other := deskClosureDigest("other", closure); other == digest {
		t.Fatal("digest not project-scoped")
	}
}

func TestRecordSaveFailureRollsBackAndRefusesRelease(t *testing.T) {
	dir := t.TempDir()
	e, c := deskTestEngine(t, dir)

	// Durable baseline: item a created under revision 1.
	if err := e.recordDeskItems(c, 1, mergeItems([3]any{"a", p.DeskItemCreated, "11"})); err != nil {
		t.Fatalf("baseline record: %v", err)
	}

	// Break the store: an unwritable state directory fails the save.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	err := e.recordDeskItems(c, 1, mergeItems([3]any{"b", p.DeskItemCreated, "12"}))
	if err == nil {
		t.Fatal("save failure not reported")
	}
	// Rollback: memory is exactly the durable baseline; no unsaved entry.
	if l, ok := c.DeskItems["b"]; ok {
		t.Fatalf("failed save left unsaved memory: %+v", l)
	}
	if l := c.DeskItems["a"]; l.IssueID != "11" {
		t.Fatalf("failed save corrupted the accepted record: %+v", l)
	}
	// The guard refuses — unsaved memory can never vouch for a release.
	if _, gerr := e.guardDeskRelease(c, 1, []string{"b"}); !errors.Is(gerr, errDeskAssociation) {
		t.Fatalf("guard after failed save: %v, want errDeskAssociation", gerr)
	}

	// Recover the store and retry: the same result now records durably.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod back: %v", err)
	}
	if err := e.recordDeskItems(c, 1, mergeItems([3]any{"b", p.DeskItemCreated, "12"})); err != nil {
		t.Fatalf("retry record: %v", err)
	}
	if _, gerr := e.guardDeskRelease(c, 1, []string{"a", "b"}); gerr != nil {
		t.Fatalf("guard after successful retry: %v", gerr)
	}

	// A restart sees the durable mapping, including the retried entry.
	e2, _ := deskTestEngine(t, dir)
	if l := e2.convDeskItem(t, "root", "b"); l.IssueID != "12" || l.Revision != 1 {
		t.Fatalf("durable mapping lost across restart: %+v", l)
	}
}

func TestDeskRoundAuthorizedGating(t *testing.T) {
	// Only a trusted explicit confirmation may submit a new revision;
	// recovery of an existing series (or a pending single-create) never
	// grants it.
	if deskRoundAuthorized(false) {
		t.Fatal("ordinary round may submit")
	}
	if !deskRoundAuthorized(true) {
		t.Fatal("confirmation round may not submit")
	}
}

func TestRegisterDeskGatingAndHooks(t *testing.T) {
	dir := t.TempDir()
	e, c := deskTestEngine(t, dir)
	e.mu.Lock()
	closure, _, err := e.ensureDeskClosureLocked(c)
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("closure: %v", err)
	}
	nilCreate := func(context.Context, string, string, string) (p.Issue, error) { return p.Issue{}, nil }
	nilRead := func(string) ([]byte, error) { return nil, nil }

	// An ordinary round registers recovery: digest closure, fixed series
	// key and hooks, but no submit.
	e.mu.Lock()
	opts := e.buildDeskOptions(c, nilCreate, nilRead, "", nil, false)
	e.mu.Unlock()
	if want := deskClosureDigest("demo", closure); opts.Closure != want {
		t.Fatalf("closure %q, want digest %q", opts.Closure, want)
	}
	if opts.SeriesKey == "" {
		t.Fatal("Connector-owned series key missing")
	}
	if opts.AllowSubmit {
		t.Fatal("ordinary round may submit")
	}

	// A confirmation round additionally allows submit.
	e.mu.Lock()
	opts2 := e.buildDeskOptions(c, nilCreate, nilRead, "", nil, true)
	e.mu.Unlock()
	if opts2.Closure != opts.Closure || opts2.SeriesKey != opts.SeriesKey {
		t.Fatal("confirmation round changed the series binding")
	}
	if !opts2.AllowSubmit {
		t.Fatal("confirmation round may not submit")
	}
	if err := opts2.Record(1, mergeItems([3]any{"a", p.DeskItemCreated, "11"})); err != nil {
		t.Fatalf("record hook: %v", err)
	}
	assoc, gerr := opts2.GuardRelease(1, []string{"a"})
	if gerr != nil || assoc["a"] != "11" {
		t.Fatalf("guard hook: assoc=%+v err=%v", assoc, gerr)
	}
	if _, gerr := opts2.GuardRelease(1, []string{"a", "unknown"}); !errors.Is(gerr, errDeskAssociation) {
		t.Fatalf("guard hook unknown key: %v", gerr)
	}

	// A full registration through the registry also succeeds.
	scope3, release3 := e.registerDesk(c, nilCreate, nilRead, "", nil, true)
	if scope3 == "" {
		t.Fatal("authorized round got no callback scope")
	}
	release3()
}

func TestRestartWindowBetweenSubmitAndPrepare(t *testing.T) {
	dir := t.TempDir()
	e, c := deskTestEngine(t, dir)

	// DeskSubmit was accepted (response may have been lost): the only local
	// provenance is the minimal open marker at the accepted revision, and
	// DeskItems is still empty.
	if err := e.openDeskSeries(c, 1); err != nil {
		t.Fatalf("open: %v", err)
	}
	if len(c.DeskItems) != 0 {
		t.Fatalf("unexpected item facts in the window: %+v", c.DeskItems)
	}

	// A restart: an ordinary round (no confirmation, no pending) can still
	// prepare and release the existing series, and can never submit.
	e2, c2 := deskTestEngine(t, dir)
	if c2.DeskRev != 1 {
		t.Fatalf("open provenance lost across restart: %+v", c2.DeskRev)
	}
	e2.mu.Lock()
	opts := e2.buildDeskOptions(c2, nil, nil, "", nil, false)
	e2.mu.Unlock()
	if opts.Closure == "" || opts.SeriesKey == "" || opts.Record == nil || opts.GuardRelease == nil {
		t.Fatalf("recovery not available in the restart window: %+v", opts)
	}
	if opts.AllowSubmit {
		t.Fatal("ordinary recovery round may submit")
	}
	// Prepare results recorded after the window make the release path whole.
	if err := opts.Record(1, mergeItems([3]any{"a", p.DeskItemCreated, "11"})); err != nil {
		t.Fatalf("record after window: %v", err)
	}
	if assoc, gerr := opts.GuardRelease(1, []string{"a"}); gerr != nil || assoc["a"] != "11" {
		t.Fatalf("guard after window: assoc=%+v err=%v", assoc, gerr)
	}
	// An older open marker never regresses.
	if err := e2.openDeskSeries(c2, 0); err != nil {
		t.Fatalf("open older: %v", err)
	}
	if c2.DeskRev != 1 {
		t.Fatalf("older revision regressed the open marker: %+v", c2.DeskRev)
	}
}

// convDeskItem reads one desk item of the named conversation from the
// durable store of a freshly opened engine.
func (e *Engine) convDeskItem(t *testing.T, root, key string) deskLink {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.st.st.Convs {
		if c.Root == root {
			return c.DeskItems[key]
		}
	}
	t.Fatalf("conversation with root %q not found", root)
	return deskLink{}
}

func TestDeskWithdrawnNeverCurrentAssociation(t *testing.T) {
	// A withdrawn result entry carrying an issue ID from an older revision
	// is never stored as a current release association — the durable map
	// keeps only entries the current authorization still contains.
	e, c := deskTestEngine(t, t.TempDir())
	withdrawn := []p.DeskItemResult{
		{Key: "c", State: p.DeskItemCreated, IssueID: "33", Withdrawn: true},
		{Key: "a", State: p.DeskItemCreated, IssueID: "11"},
	}
	if err := e.recordDeskItems(c, 2, withdrawn); err != nil {
		t.Fatalf("record: %v", err)
	}
	if l, ok := c.DeskItems["c"]; ok {
		t.Fatalf("withdrawn entry stored as a current association: %+v", l)
	}
	assoc, err := e.guardDeskRelease(c, 2, []string{"a"})
	if err != nil {
		t.Fatalf("guard: %v", err)
	}
	if len(assoc) != 1 || assoc["a"] != "11" {
		t.Fatalf("narrow current map polluted: %+v", assoc)
	}
	if _, gerr := e.guardDeskRelease(c, 2, []string{"c"}); !errors.Is(gerr, errDeskAssociation) {
		t.Fatalf("withdrawn key released: %v, want errDeskAssociation", gerr)
	}
	// The withdrawn entry also never clobbers an earlier record of the key.
	e2, c2 := deskTestEngine(t, t.TempDir())
	if err := e2.recordDeskItems(c2, 1, mergeItems([3]any{"c", p.DeskItemCreated, "33"})); err != nil {
		t.Fatalf("baseline record: %v", err)
	}
	if err := e2.recordDeskItems(c2, 2, []p.DeskItemResult{{Key: "c", State: p.DeskItemCreated, IssueID: "33", Withdrawn: true}}); err != nil {
		t.Fatalf("record withdrawn: %v", err)
	}
	if l := c2.DeskItems["c"]; l.Revision != 1 || l.IssueID != "33" || l.Released {
		t.Fatalf("withdrawn entry clobbered the older record: %+v", l)
	}
}

func TestDeskCurrentRevReaderFencesSupersession(t *testing.T) {
	// The runtime reader of the durable open-series provenance feeds the
	// registration: desk-submit refuses a strictly older confirmation
	// before it reaches the Server; the current revision itself is not
	// fenced locally.
	dir := t.TempDir()
	e, c := deskTestEngine(t, dir)
	if rev := e.deskCurrentRevLocked(c); rev != 0 {
		t.Fatalf("fresh conversation has provenance: %v", rev)
	}
	if err := e.openDeskSeries(c, 3); err != nil {
		t.Fatalf("open: %v", err)
	}
	e.mu.Lock()
	opts := e.buildDeskOptions(c, nil, nil, "", nil, true)
	e.mu.Unlock()
	if opts.KnownRev != 3 {
		t.Fatalf("KnownRev not propagated from the runtime reader: %+v", opts)
	}
	// A restart reads the same provenance from the durable store.
	e2, c2 := deskTestEngine(t, dir)
	if rev := e2.deskCurrentRevLocked(c2); rev != 3 {
		t.Fatalf("durable provenance lost across restart: %v", rev)
	}
}

func TestDeskR2NarrowCurrentMapJoint955(t *testing.T) {
	// Joint acceptance over the real wire: the real Server's DeskSubmit
	// authorization and the adapter's durable association layer agree on
	// the r2(A,B) supersession — the narrow current map holds exactly A
	// and B, the withdrawn C never enters it, and a replayed older
	// confirmation is refused at the callback entry.
	s, _, _, _ := jointSetup(t)
	reg := intakeapi.NewRegistry("tok")
	e, err := newEngine(s, Config{DataDir: t.TempDir(), Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root", "uid"), "grp", "root")
	e.mu.Lock()
	if _, _, err := e.ensureDeskClosureLocked(c); err != nil {
		e.mu.Unlock()
		t.Fatal("closure:", err)
	}
	e.mu.Unlock()

	r1 := []p.DeskItemIntent{
		{Key: "a", Kind: p.DeskItemNew, Title: "a", Body: "b", RequestID: "ra"},
		{Key: "b", Kind: p.DeskItemNew, Title: "b", Body: "b", RequestID: "rb"},
		{Key: "c", Kind: p.DeskItemNew, Title: "c", Body: "b", RequestID: "rc"},
	}
	r2 := r1[:2] // C withdrawn: the narrower authorization of A and B

	drive := func() *intakeapi.Client {
		scope, release := e.registerDesk(c, nil, nil, "", nil, true)
		srv := httptest.NewServer(reg)
		t.Cleanup(func() { release(); srv.Close() })
		return intakeapi.NewClient(srv.URL, "tok", scope)
	}
	ctx := context.Background()

	// r1 accepted; the open provenance is durably recorded at the callback.
	cl1 := drive()
	res1, err := cl1.DeskSubmit(ctx, 1, 0, r1)
	if err != nil {
		t.Fatalf("r1 submit: %v", err)
	}
	if res1.Revision != 1 || len(res1.Items) != 3 {
		t.Fatalf("r1 result: %+v", res1)
	}
	if c.DeskRev != 1 {
		t.Fatalf("open provenance not recorded: %+v", c.DeskRev)
	}

	// A restart round: the identical replay of the current revision is not
	// fenced locally and the Server accepts it idempotently.
	cl2 := drive()
	res1b, err := cl2.DeskSubmit(ctx, 1, 0, r1)
	if err != nil {
		t.Fatalf("r1 identical replay: %v", err)
	}
	if res1b.Revision != 1 {
		t.Fatalf("replay result: %+v", res1b)
	}

	// r2(A,B) narrows the current authorization; C is withdrawn.
	res2, err := cl2.DeskSubmit(ctx, 2, 1, r2)
	if err != nil {
		t.Fatalf("r2 submit: %v", err)
	}
	if res2.Revision != 2 || len(res2.Items) != 2 {
		t.Fatalf("r2 result not narrow: %+v", res2)
	}
	for _, it := range res2.Items {
		if it.Key == "c" || it.Withdrawn {
			t.Fatalf("withdrawn C leaked into the r2 result: %+v", it)
		}
	}
	if c.DeskRev != 2 {
		t.Fatalf("r2 open provenance not recorded: %+v", c.DeskRev)
	}

	// The adapter records the r2 result; the durable map holds exactly the
	// narrow current set — never the withdrawn C.
	if err := e.recordDeskItems(c, res2.Revision, res2.Items); err != nil {
		t.Fatalf("record r2: %v", err)
	}
	if len(c.DeskItems) != 2 {
		t.Fatalf("narrow map polluted: %+v", c.DeskItems)
	}
	if _, ok := c.DeskItems["c"]; ok {
		t.Fatal("withdrawn C entered the current association map")
	}
	// Pending items have no confirmed issue yet: the guard refuses a
	// release — a real business refusal, not an environment exemption.
	if _, gerr := e.guardDeskRelease(c, 2, []string{"a", "b"}); !errors.Is(gerr, errDeskAssociation) {
		t.Fatalf("release with unconfirmed associations passed: %v", gerr)
	}

	// A replayed r1 confirmation after supersession is refused at the
	// callback entry with the structured stale-revision conflict and never
	// reaches the Server: the durable authorization stays r2(A,B).
	cl3 := drive()
	_, err = cl3.DeskSubmit(ctx, 1, 0, r1)
	var derr *p.DeskError
	if err == nil || !errors.As(err, &derr) || derr.Revision != 2 ||
		len(derr.Conflicts) != 1 || derr.Conflicts[0].Reason != p.DeskConflictStaleRevision {
		t.Fatalf("superseded r1 confirmation: err=%v, want DeskError stale-revision at revision 2", err)
	}
	res2b, err := cl3.DeskSubmit(ctx, 2, 1, r2)
	if err != nil || res2b.Revision != 2 {
		t.Fatalf("r2 current-revision submit after supersession: %+v err=%v", res2b, err)
	}
}
