package host

// Focused tests for the desk write-time authorization checkpoint (#955)
// on the real Local backend: a real isolated GitSocial repository, the
// real CreateWithTemporaryIgnore / RemoveTemporaryIgnore entry points,
// with the gate injected into the request context. Each refusal must be
// a zero-write outcome — the pm branch must gain no commit at all.

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gateStub is the minimal DeskWriteGate used here; the Server-backed
// gate's own judgement is covered by the server package tests.
type gateStub struct {
	refuse bool
	ops    []protocol.DeskWriteOp
}

func (g *gateStub) AllowWrite(op protocol.DeskWriteOp, requestID string) error {
	g.ops = append(g.ops, op)
	if g.refuse {
		return &protocol.DeskError{Conflicts: []protocol.DeskConflict{{
			Reason: protocol.DeskConflictStaleRevision, Detail: "test refusal",
		}}}
	}
	return nil
}

func gateContext(t *testing.T, g *gateStub) context.Context {
	t.Helper()
	return protocol.WithDeskWriteGate(context.Background(), g)
}

// gitObjectCount counts every object in the repository, reachable or not:
// after a gate refusal at the split checkpoint the prepared commit object
// exists but nothing references it.
func gitObjectCount(t *testing.T, repo string) int {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "cat-file", "--batch-all-objects", "--batch-check").CombinedOutput()
	if err != nil {
		t.Fatalf("count git objects: %v: %s", err, out)
	}
	return len(strings.Fields(strings.TrimSpace(string(out)))) / 3
}

func TestDeskGate955LocalCreateAllowedUnchanged(t *testing.T) {
	capable, h := newIgnoreHost(t)
	before := pmCommitCount(t, localRepo(h))
	g := &gateStub{}
	issue, err := capable.CreateWithTemporaryIgnore(gateContext(t, g), "t", "do it", "r1")
	if err != nil || issue.ID == "" || !hasIssueLabel(issue, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("allowed create must proceed unchanged: %+v err=%v", issue, err)
	}
	if len(g.ops) != 1 || g.ops[0] != protocol.DeskWriteCreate {
		t.Fatalf("gate must see exactly one create checkpoint: %+v", g.ops)
	}
	if got := pmCommitCount(t, localRepo(h)); got != before+1 {
		t.Fatalf("exactly one pm commit expected, got %d (before %d)", got, before)
	}
}

func TestDeskGate955LocalCreateRefusedBeforeWrite(t *testing.T) {
	capable, h := newIgnoreHost(t)
	repo := localRepo(h)
	before := pmCommitCount(t, repo)
	objBefore := gitObjectCount(t, repo)
	g := &gateStub{refuse: true}
	issue, err := capable.CreateWithTemporaryIgnore(gateContext(t, g), "t", "do it", "r1")
	if err == nil || issue.ID != "" {
		t.Fatalf("refusal must not create anything: %+v err=%v", issue, err)
	}
	var pre *protocol.PreflightError
	if !errors.As(err, &pre) {
		t.Fatalf("refusal must be a zero-write PreflightError: %T %v", err, err)
	}
	if !errors.Is(err, protocol.ErrDeskWriteRefused) {
		t.Fatalf("refusal must unwrap to ErrDeskWriteRefused: %v", err)
	}
	if got := pmCommitCount(t, repo); got != before {
		t.Fatalf("refused create must leave the pm branch untouched: %d commits (before %d)", got, before)
	}
	// Late-checkpoint proof (#955): the refusal is judged after the
	// creation commit object was prepared, so exactly one unreferenced
	// object was added — the gate sits between commit-tree and the ref
	// update, not before the whole write.
	if got, want := gitObjectCount(t, repo), objBefore+1; got != want {
		t.Fatalf("refused create must leave exactly the prepared commit object: %d objects (before %d)", got, want)
	}
}

func TestDeskGate955LocalReleaseRaceWithAllowingGate(t *testing.T) {
	// Even an allowing gate cannot open the CAS window: a real concurrent
	// repository write landing after the removal commit is prepared fails
	// the compare-and-swap closed, and only the concurrent write lands.
	capable, h := newIgnoreHost(t)
	issue, cerr := capable.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if cerr != nil {
		t.Fatal("setup create:", cerr)
	}
	repo := localRepo(h)
	before := pmCommitCount(t, repo)
	g := &gateStub{}
	previous := ignoreBeforeCAS
	ignoreBeforeCAS = func(*localHost) {
		manualSetLabels(t, repo, issue.ID, []gspm.Label{
			{Scope: issueLabelScope, Value: requestDigest("r1")},
			{Value: ignoreTestRequiredLabel},
			{Value: protocol.TemporaryIgnoreLabel},
		})
	}
	defer func() { ignoreBeforeCAS = previous }()
	if _, err := capable.RemoveTemporaryIgnore(gateContext(t, g), issue.ID, "r1"); err == nil {
		t.Fatal("removal succeeded although a concurrent write landed; want the compare-and-swap to fail closed")
	}
	if len(g.ops) != 1 || g.ops[0] != protocol.DeskWriteRelease {
		t.Fatalf("gate must see exactly one release checkpoint before the CAS: %+v", g.ops)
	}
	if n := pmCommitCount(t, repo); n != before+1 {
		t.Fatalf("pm commits after the race = %d, want %d (only the concurrent write)", n, before+1)
	}
}

func TestDeskGate955LocalReleaseRefusedBeforeRefUpdate(t *testing.T) {
	capable, h := newIgnoreHost(t)
	issue, cerr := capable.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if cerr != nil {
		t.Fatal("setup create:", cerr)
	}
	before := pmCommitCount(t, localRepo(h))
	g := &gateStub{refuse: true}
	after, err := capable.RemoveTemporaryIgnore(gateContext(t, g), issue.ID, "r1")
	if err == nil {
		t.Fatal("expected a refusal, got nil error")
	}
	var pre *protocol.PreflightError
	if !errors.As(err, &pre) {
		t.Fatalf("refusal must be a zero-write PreflightError: %T %v", err, err)
	}
	if !errors.Is(err, protocol.ErrDeskWriteRefused) {
		t.Fatalf("refusal must unwrap to ErrDeskWriteRefused: %v", err)
	}
	if after.ID != issue.ID {
		t.Fatalf("refused release must keep the known issue ID: %+v", after)
	}
	if got := pmCommitCount(t, localRepo(h)); got != before {
		t.Fatalf("refused release must leave the pm branch untouched: %d commits (before %d)", got, before)
	}
	if len(g.ops) != 1 || g.ops[0] != protocol.DeskWriteRelease {
		t.Fatalf("gate must see exactly one release checkpoint: %+v", g.ops)
	}
}

func TestDeskGate955LocalReleaseAllowedUnchanged(t *testing.T) {
	capable, h := newIgnoreHost(t)
	issue, cerr := capable.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if cerr != nil {
		t.Fatal("setup create:", cerr)
	}
	before := pmCommitCount(t, localRepo(h))
	g := &gateStub{}
	after, err := capable.RemoveTemporaryIgnore(gateContext(t, g), issue.ID, "r1")
	if err != nil || hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("allowed release must proceed unchanged: %+v err=%v", after, err)
	}
	if got := pmCommitCount(t, localRepo(h)); got != before+1 {
		t.Fatalf("exactly one removal commit expected, got %d (before %d)", got, before)
	}
}

func TestDeskGate955LocalAbsentHistoryReadonlyReconciliation(t *testing.T) {
	// The absence reconciliation (a manual removal observed as a fact) is
	// read-only and must stay reachable even with a refusing gate: the
	// checkpoint guards the write, not the fact read.
	capable, h := newIgnoreHost(t)
	issue, cerr := capable.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if cerr != nil {
		t.Fatal("setup create:", cerr)
	}
	// A human removed exactly the temporary label; the request marker and
	// the required label survive as the repository's current facts.
	manualSetLabels(t, localRepo(h), issue.ID, []gspm.Label{
		{Scope: issueLabelScope, Value: requestDigest("r1")},
		{Value: ignoreTestRequiredLabel},
	})
	before := pmCommitCount(t, localRepo(h))
	g := &gateStub{refuse: true}
	after, err := capable.RemoveTemporaryIgnore(gateContext(t, g), issue.ID, "r1")
	if err != nil {
		t.Fatalf("absent label is a read-only fact, no refusal expected: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("absence must be reported as observed: %+v", after)
	}
	if len(g.ops) != 0 {
		t.Fatalf("read-only reconciliation must not reach the write checkpoint: %+v", g.ops)
	}
	if got := pmCommitCount(t, localRepo(h)); got != before {
		t.Fatalf("read-only reconciliation must not write: %d commits (before %d)", got, before)
	}
}

func TestDeskGate955NoGateKeepsHistoricalBehaviour(t *testing.T) {
	// Without a desk context the historical single-item behaviour is
	// unchanged: create, remove, and no checkpoint is consulted anywhere.
	capable, _ := newIgnoreHost(t)
	issue, cerr := capable.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if cerr != nil || !hasIssueLabel(issue, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("no-gate create: %+v err=%v", issue, cerr)
	}
	after, err := capable.RemoveTemporaryIgnore(context.Background(), issue.ID, "r1")
	if err != nil || hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("no-gate remove: %+v err=%v", after, err)
	}
}
