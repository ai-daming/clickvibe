package connector

import (
	"context"
	"errors"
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
