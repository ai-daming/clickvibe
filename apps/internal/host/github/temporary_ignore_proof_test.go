package github

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Fixtures for the proof-carrying temporary-ignore path. The GraphQL
// response shapes mirror the live probe recorded in
// github-label-history-probe-951.md: LabeledEvent/UnlabeledEvent nodes
// carry an immutable label id that equals the REST create response's
// node_id and the issue's current label node id.
const (
	proofIssueNodeID = "I_kwDOABCDEF123456"
	proofLabelNodeID = "LA_kwDOABCDEF654321"
	otherLabelNodeID = "LA_kwDOABCDEF999999"

	tiCreateArgs = "api repos/acme/demo/issues -f title=t -f body=*"
	tiViewArgs9  = "issue view 9 --repo acme/demo --json number,title,body,url,state,labels*"
)

func proofJSON() string {
	return `{"name":"clickvibe:ignore","node_id":"` + proofLabelNodeID + `"}`
}

func tiCreate201(extra string) string {
	return `{"number":9,"html_url":"https://github.com/acme/demo/issues/9","labels":[{"name":"clickvibe","node_id":"` + otherLabelNodeID + `"},{"name":"clickvibe:ignore","node_id":"` + proofLabelNodeID + `"}]` + extra + "}"
}

func tiGraphQLLabels(labelID, labelName string) string {
	return `{"data":{"repository":{"issue":{"id":"` + proofIssueNodeID + `","labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + otherLabelNodeID + `","name":"clickvibe"},{"id":"` + labelID + `","name":"` + labelName + `"}]}}}}}`
}

func tiEvent(typ, labelID string) string {
	return `{"__typename":"` + typ + `","label":{"id":"` + labelID + `","name":"clickvibe:ignore"}}`
}

func tiTimeline(events string, more bool) string {
	return `{"data":{"repository":{"issue":{"timelineItems":{"pageInfo":{"hasNextPage":` +
		boolJSON(more) + `,"endCursor":"CUR1"},"nodes":[` + events + `]}}}}}`
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func tiGraphQLRules(timeline string) []fakeRule {
	return []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0", timeline, ""},
		{"*removeLabelsFromLabelable*", "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"x"}}}`, ""},
		{"@2:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}
}

func tiProofHost(t *testing.T) *Host {
	t.Helper()
	p := testProject(t)
	p.RequiredLabel = "clickvibe"
	return &Host{project: p, login: "octocat"}
}

func assertPreserved(t *testing.T, issue protocol.Issue, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a preserve refusal, got nil error")
	}
	if _, ok := err.(*protocol.PreflightError); !ok {
		t.Fatalf("zero-write preserve must be a PreflightError: %v", err)
	}
	if issue.ID != "9" || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("preserve must return the known issue with the label intact: %+v", issue)
	}
	if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "preserved") {
		t.Fatalf("refusal must name the preserved label and the reason %q: %v", want, err)
	}
}

func TestCreateWithTemporaryIgnoreProofMintsProofFromCreateResponse(t *testing.T) {
	// The create is a single `gh api POST` whose 201 response carries the
	// labels with their node ids; no second label write may follow.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{tiCreateArgs, "0", tiCreate201("") + "\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
	if err != nil {
		t.Fatalf("CreateWithTemporaryIgnoreProof: %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	if proof != proofJSON() {
		t.Fatalf("proof must be the create response's label node id: %q", proof)
	}
	full := tiLog(t)
	if !strings.Contains(full, tiCreateArgs[:len("api repos/acme/demo/issues")]) {
		t.Fatalf("create never ran via gh api: %s", full)
	}
	if !strings.Contains(full, "clickvibe:request:r1") {
		t.Fatal("request marker missing from the create body")
	}
	if strings.Contains(full, "issue edit") || strings.Contains(full, "issues/9/labels") ||
		strings.Contains(full, "removeLabelsFromLabelable") {
		t.Fatalf("labels must not be touched in a second write: %s", full)
	}
}

func TestCreateWithTemporaryIgnoreProofWithoutRequiredLabel(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"api repos/acme/demo/issues -f title=t -f body=*", "0", tiCreate201("") + "\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := testHost(t)
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
	if err != nil || issue.ID != "9" || proof != proofJSON() {
		t.Fatalf("create: %v / %+v / %q", err, issue, proof)
	}
	if strings.Contains(tiLog(t), "labels[]=clickvibe\\t") || strings.Contains(tiLog(t), "labels[]=clickvibe ") {
		t.Fatalf("a project without a required label must not attach one: %s", tiLog(t))
	}
}

func TestCreateWithTemporaryIgnoreProofLostReceiptRecoversWithoutProof(t *testing.T) {
	// A lost create receipt recovers the issue by the marker search, but
	// the recovered issue proves nothing about label ownership: the proof
	// stays empty so a later removal preserves the label.
	fakeBin(t, []fakeRule{
		{"@1:issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{tiCreateArgs, "1", "", "gh: connection reset\\n"},
		{"@2:issue list --repo acme/demo --state all --search*", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "]\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
	if err != nil {
		t.Fatalf("recovery must keep the known issue: %v", err)
	}
	if issue.ID != "9" || proof != "" {
		t.Fatalf("recovered issue must carry no proof: %+v %q", issue, proof)
	}
	if strings.Count(tiLog(t), "repos/acme/demo/issues") != 1 {
		t.Fatalf("no blind second create allowed: %s", tiLog(t))
	}
}

func TestCreateWithTemporaryIgnoreProofResponseWithoutLabelFailsClosed(t *testing.T) {
	// A create response that does not carry the exclusion label means the
	// write did not attach it: fail with the actual risk, no second write,
	// and no proof.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{tiCreateArgs, "0",
			`{"number":9,"html_url":"https://github.com/acme/demo/issues/9","labels":[{"name":"clickvibe","node_id":"` + otherLabelNodeID + `"}]}` + "\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
	if err == nil || !strings.Contains(err.Error(), "not protected") {
		t.Fatalf("missing exclusion label must report the risk: %v", err)
	}
	if issue.ID != "9" || proof != "" {
		t.Fatalf("no proof without the create response carrying the label: %+v %q", issue, proof)
	}
	if strings.Contains(tiLog(t), "issues/9/labels") || strings.Contains(tiLog(t), "issue edit") {
		t.Fatalf("no repair write allowed: %s", tiLog(t))
	}
}

func TestRemoveTemporaryIgnoreWithProofDeletesOnceAndReadsBack(t *testing.T) {
	fakeBin(t, tiGraphQLRules(tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false))...)
	h := tiProofHost(t)
	fresh, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	if err != nil {
		t.Fatalf("RemoveTemporaryIgnoreWithProof: %v", err)
	}
	if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("read-back must show the label gone: %+v", fresh)
	}
	if !hasLabel(fresh.Labels, "clickvibe") {
		t.Fatalf("other labels must survive: %+v", fresh)
	}
	full := tiLog(t)
	if strings.Count(full, "removeLabelsFromLabelable") != 1 {
		t.Fatalf("exactly one removal write allowed: %s", full)
	}
	if !strings.Contains(full, "remove-ti-9") {
		t.Fatalf("removal must be bound to the issue: %s", full)
	}
}

func TestRemoveTemporaryIgnoreWithProofPaginatesFullHistory(t *testing.T) {
	// Two-page history: page 1 carries the create attach plus an unrelated
	// event, page 2 completes with another other-label event. Both pages
	// must be fetched (cursor embedded) before the single write.
	page1 := tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID)+","+tiEvent("LabeledEvent", otherLabelNodeID), true)
	page2 := `{"data":{"repository":{"issue":{"timelineItems":{"pageInfo":{"hasNextPage":false},"nodes":[` +
		tiEvent("UnlabeledEvent", otherLabelNodeID) + `]}}}}}`
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"@1:*timelineItems(first:100*LABELED_EVENT*", "0", page1, ""},
		{"@2:*timelineItems(first:100*LABELED_EVENT*", "0", page2, ""},
		{"*removeLabelsFromLabelable*", "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"x"}}}`, ""},
		{"@2:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	fresh, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	if err != nil {
		t.Fatalf("paginated history must still prove and remove: %v", err)
	}
	if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("read-back must show the label gone: %+v", fresh)
	}
	full := tiLog(t)
	if strings.Count(full, "timelineItems(first:100") != 2 {
		t.Fatalf("both history pages must be fetched: %s", full)
	}
	if !strings.Contains(full, `after:"CUR1"`) {
		t.Fatalf("page 2 must continue from the page-1 cursor: %s", full)
	}
	if strings.Count(full, "removeLabelsFromLabelable") != 1 {
		t.Fatalf("exactly one removal write allowed: %s", full)
	}
}

func TestRemoveTemporaryIgnoreWithProofHumanReAddPreserves(t *testing.T) {
	// The excluded-race predecessor: a human removed and re-added the same
	// label before this call. The history shows it; the label is preserved.
	timeline := tiTimeline(
		tiEvent("LabeledEvent", proofLabelNodeID)+","+tiEvent("UnlabeledEvent", proofLabelNodeID)+","+tiEvent("LabeledEvent", proofLabelNodeID), false)
	fakeBin(t, tiGraphQLRules(timeline)...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "removal event")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("a re-added label must never be removed automatically")
	}
}

func TestRemoveTemporaryIgnoreWithProofRecreatedLabelPreserves(t *testing.T) {
	// Same name, different object: deleting and recreating the label mints
	// a new node id, so the current label is not the created one.
	recreated := tiGraphQLLabels("LA_kwDOABCDEF777777", "clickvibe:ignore")
	fakeBin(t, []fakeRule{
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0", recreated, ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		{"*removeLabelsFromLabelable*", "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"x"}}}`, ""},
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "node id")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("a recreated look-alike must never be removed")
	}
}

func TestRemoveTemporaryIgnoreWithProofRenamedLabelPreserves(t *testing.T) {
	// The created object still exists (same id) but was renamed: it no
	// longer matches the temporary ignore label, so it is preserved.
	renamed := tiGraphQLLabels(proofLabelNodeID, "renamed:ignore")
	fakeBin(t, []fakeRule{
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0", renamed, ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		{"*removeLabelsFromLabelable*", "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"x"}}}`, ""},
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "renamed")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("a renamed label must not be removed under the old identity")
	}
}

func TestRemoveTemporaryIgnoreWithProofUnidentifiableEventPreserves(t *testing.T) {
	// A history node without a readable label is unidentifiable: preserve.
	timeline := tiTimeline(`{"__typename":"LabeledEvent","label":null}`, false)
	fakeBin(t, tiGraphQLRules(timeline)...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "unidentifiable")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("unidentifiable history must zero-write")
	}
}

func TestRemoveTemporaryIgnoreWithProofIncompleteHistoryPreserves(t *testing.T) {
	// A history whose second page fails is not exhaustively verifiable:
	// preserve, zero writes.
	page1 := tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), true)
	fakeBin(t, []fakeRule{
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"@1:*timelineItems(first:100*LABELED_EVENT*", "0", page1, ""},
		{"@2:*timelineItems(first:100*LABELED_EVENT*", "1", "", "gh: connection reset\\n"},
		{"*removeLabelsFromLabelable*", "0", `{"data":{"removeLabelsFromLabelable":{"clientMutationId":"x"}}}`, ""},
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "exhaustively")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("an incomplete history must never reach the write")
	}
}

func TestRemoveTemporaryIgnoreWithProofWithoutProofPreserves(t *testing.T) {
	// An empty or unusable credential behaves like the plain removal:
	// the label stays, no GraphQL verification or write is even attempted.
	fakeBin(t, []fakeRule{
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	for _, proof := range []string{"", "{not json}", `{"name":"other","node_id":"LA_x"}`} {
		issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proof)
		assertPreserved(t, issue, err, "credential")
	}
	if strings.Contains(tiLog(t), "graphql") {
		t.Fatalf("an unusable proof must not verify anything: %s", tiLog(t))
	}
}

func TestRemoveTemporaryIgnoreWithProofLostReceiptReadsFacts(t *testing.T) {
	// Uncertain removal receipt: read the facts once. Label gone = done;
	// label still there = unresolved pending, never a second write.
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		{"*removeLabelsFromLabelable*", "1", "", "gh: connection reset\\n"},
		{"@2:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	fresh, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	if err != nil {
		t.Fatalf("a removal that took effect must be reported by the fresh read: %v", err)
	}
	if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("read-back must show the label gone: %+v", fresh)
	}
	if strings.Count(tiLog(t), "removeLabelsFromLabelable") != 1 {
		t.Fatalf("never rewrite on an uncertain receipt: %s", tiLog(t))
	}
}

func TestRemoveTemporaryIgnoreWithProofUnresolvedReceiptStaysPending(t *testing.T) {
	// Uncertain receipt AND the fresh read still shows the label: the
	// outcome stays pending with the known issue; no rewrite.
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		{"*removeLabelsFromLabelable*", "1", "", "gh: connection reset\\n"},
		{"@2:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	if err == nil {
		t.Fatal("an unresolved removal must stay pending")
	}
	if issue.ID != "9" || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("the known issue must be returned: %+v", issue)
	}
	if strings.Count(tiLog(t), "removeLabelsFromLabelable") != 1 {
		t.Fatalf("never rewrite on an unresolved receipt: %s", tiLog(t))
	}
}

func TestRemoveTemporaryIgnoreWithProofForeignMarkerFailsClosed(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue view 9 --repo acme/demo --json number,title,body,url,state,labels*", "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r2", proofJSON())
	if err == nil || !strings.Contains(err.Error(), "refus") {
		t.Fatalf("foreign marker must refuse: %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("the known issue must be returned: %+v", issue)
	}
	if strings.Contains(tiLog(t), "graphql") || strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("ownership failure must zero-write")
	}
}

func tiProofHostWithTimeline(t *testing.T, timeline string) *Host {
	t.Helper()
	fakeBin(t, tiGraphQLRules(timeline)...)
	return tiProofHost(t)
}
