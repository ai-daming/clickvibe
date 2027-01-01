package github

// Focused tests for the desk write-time authorization checkpoint (#955)
// on the GitHub backend, exercised through a simulated gh CLI. Each
// refusal must be a zero-write outcome: the mutation the checkpoint
// guards (createIssue / removeLabelsFromLabelable) must not appear in
// the fake CLI log at all.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// stubGate is a minimal DeskWriteGate the tests inject directly; the
// Server-backed gate's own judgement is covered by the server package.
type stubGate struct {
	refuse bool
	ops    []protocol.DeskWriteOp
}

func (g *stubGate) AllowWrite(op protocol.DeskWriteOp, requestID string) error {
	g.ops = append(g.ops, op)
	if g.refuse {
		return &protocol.DeskError{Conflicts: []protocol.DeskConflict{{
			Reason: protocol.DeskConflictStaleRevision, Detail: "test refusal",
		}}}
	}
	return nil
}

func gateCtx(t *testing.T, g *stubGate) context.Context {
	t.Helper()
	return protocol.WithDeskWriteGate(context.Background(), g)
}

func TestDeskGate955GitHubCreateAllowedPassesThrough(t *testing.T) {
	// With an allowing gate the protected create proceeds exactly as the
	// historical path: one createIssue mutation, labels attached, proof
	// minted from the create response itself.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	g := &stubGate{}
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(gateCtx(t, g), "t", "do it", "r1")
	if err != nil || issue.ID != "9" || proof == "" {
		t.Fatalf("allowed create must proceed unchanged: issue=%+v proof=%q err=%v", issue, proof, err)
	}
	if len(g.ops) != 1 || g.ops[0] != protocol.DeskWriteCreate {
		t.Fatalf("gate must see exactly one create checkpoint: %+v", g.ops)
	}
	if strings.Count(tiLog(t), "createIssue(input:") != 1 {
		t.Fatalf("exactly one createIssue mutation expected: %s", tiLog(t))
	}
}

func TestDeskGate955GitHubCreateRefusedBeforeMutation(t *testing.T) {
	// A refused gate stops the write after the preflight: the capability
	// and label reads happened (preparation), but no issue is created.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
	}...)
	h := tiHost(t)
	g := &stubGate{refuse: true}
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(gateCtx(t, g), "t", "do it", "r1")
	if err == nil || issue.ID != "" || proof != "" {
		t.Fatalf("refusal must be empty on every channel: issue=%+v proof=%q err=%v", issue, proof, err)
	}
	var pre *protocol.PreflightError
	if !errors.As(err, &pre) {
		t.Fatalf("refusal must be a zero-write PreflightError: %T %v", err, err)
	}
	if !errors.Is(err, protocol.ErrDeskWriteRefused) {
		t.Fatalf("refusal must unwrap to ErrDeskWriteRefused: %v", err)
	}
	if strings.Contains(tiLog(t), "createIssue(input:") {
		t.Fatalf("refused create must not issue the mutation: %s", tiLog(t))
	}
	if !strings.Contains(tiLog(t), "viewerPermission") {
		t.Fatalf("the refusal must come after the create preflight: %s", tiLog(t))
	}
}

func TestDeskGate955GitHubReleaseRefusedBeforeMutation(t *testing.T) {
	// A refused gate stops the label removal after the full ownership
	// proof (preflight view, label read, complete history) and before the
	// removeLabels mutation; the known issue is returned with its label
	// intact and a zero-write PreflightError.
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		tiMutationOK(),
	}...)
	h := tiProofHost(t)
	g := &stubGate{refuse: true}
	issue, err := h.RemoveTemporaryIgnoreWithProof(gateCtx(t, g), "9", "r1", proofJSON())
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
	if issue.ID != "9" || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("refused release must return the known issue with the label: %+v", issue)
	}
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatalf("refused release must not issue the mutation: %s", tiLog(t))
	}
	if len(g.ops) != 1 || g.ops[0] != protocol.DeskWriteRelease {
		t.Fatalf("gate must see exactly one release checkpoint: %+v", g.ops)
	}
}

func TestDeskGate955GitHubReleaseAllowedPassesThrough(t *testing.T) {
	// With an allowing gate the proof-verified removal proceeds exactly
	// as the historical path: one guarded mutation and a fresh read-back
	// without the label.
	fakeBin(t, tiGraphQLRules(tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false))...)
	h := tiProofHost(t)
	g := &stubGate{}
	issue, err := h.RemoveTemporaryIgnoreWithProof(gateCtx(t, g), "9", "r1", proofJSON())
	if err != nil || hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("allowed release must proceed unchanged: issue=%+v err=%v", issue, err)
	}
	if strings.Count(tiLog(t), "removeLabelsFromLabelable") != 1 {
		t.Fatalf("exactly one guarded mutation expected: %s", tiLog(t))
	}
}

func TestDeskGate955NoGateKeepsHistoricalBehaviour(t *testing.T) {
	// Without a desk context in the request the checkpoint is absent and
	// the historical single-item behaviour is byte-for-byte unchanged:
	// the plain create runs with no gate involvement at all.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err != nil || issue.ID != "9" || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("no-gate create must behave exactly as before: %+v err=%v", issue, err)
	}
}

func TestDeskProvisionIgnore(t *testing.T) {
	const post = "api -X POST repos/acme/demo/labels -f name=clickvibe:ignore -f color=ededed"
	const absent = `{"data":{"repository":{"id":"R","viewerPermission":"WRITE","req":{"id":"required"},"ign":null}}}`
	for _, tc := range []struct {
		name              string
		refuse, confirmed bool
	}{
		{"confirmed after lost response", false, true}, {"unconfirmed", false, false}, {"stale", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := absent
			if tc.confirmed {
				next = tiPreflightGraphQL(otherLabelNodeID)
			}
			fakeBin(t, fakeRule{"issue list *", "0", "[]", ""}, fakeRule{"@1:*viewerPermission*", "0", absent, ""}, fakeRule{"*viewerPermission*", "0", next, ""}, fakeRule{post, "1", "", "connection reset"}, fakeRule{"*createIssue(input:*", "0", tiCreateMutationOK(), ""}, fakeRule{tiViewArgs9, "0", tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker), ""})
			_, _, err := tiHost(t).CreateWithTemporaryIgnoreProof(gateCtx(t, &stubGate{refuse: tc.refuse}), "t", "do it", "r1")
			if (err == nil) != tc.confirmed || hasCall(t, post) == tc.refuse || strings.Contains(tiLog(t), "createIssue(input:") != tc.confirmed {
				t.Fatalf("err=%v log=%s", err, tiLog(t))
			}
		})
	}
}
