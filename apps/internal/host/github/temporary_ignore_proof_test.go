package github

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Fixtures for the proof-carrying temporary-ignore path. The GraphQL
// response shapes mirror the live probes recorded in
// github-label-history-probe-951.md: the createIssue mutation returns the
// created issue with the labels the write attached (immutable global node
// ids), LabeledEvent/UnlabeledEvent nodes carry the same id, and the REST
// create 201, the issue read and the timeline event agree on it.
const (
	proofIssueNodeID = "I_kwDOABCDEF123456"
	proofRepoNodeID  = "R_kwDOABCDEF000000"
	proofLabelNodeID = "LA_kwDOABCDEF654321"
	otherLabelNodeID = "LA_kwDOABCDEF999999"

	tiViewArgs9 = "issue view 9 --repo acme/demo --json number,title,body,url,state,labels*"
)

func proofJSON() string {
	return `{"issue_node_id":"` + proofIssueNodeID + `","name":"clickvibe:ignore","node_id":"` + proofLabelNodeID + `"}`
}

// tiPreflightGraphQL is the capability preflight response: repository node
// id, this token's viewer permission, and the resolved label node ids.
// reqID is "" for projects without a required label (the fixture's req
// alias is then simply null).
func tiPreflightGraphQL(reqID string) string {
	req := `null`
	if reqID != "" {
		req = `{"id":"` + reqID + `"}`
	}
	return `{"data":{"repository":{"id":"` + proofRepoNodeID + `","viewerPermission":"WRITE","req":` + req +
		`,"ign":{"id":"` + proofLabelNodeID + `","name":"clickvibe:ignore"}}}}`
}

// tiCreateMutationOK is the createIssue receipt: the issue and the labels
// the single write attached, with their node ids.
func tiCreateMutationOK() string {
	return `{"data":{"createIssue":{"issue":{"id":"` + proofIssueNodeID + `","number":9,` +
		`"labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + proofLabelNodeID + `","name":"clickvibe:ignore"},{"id":"` + otherLabelNodeID + `","name":"clickvibe"}]}}}}}`
}

func tiGraphQLLabels(labelID, labelName string) string {
	return `{"data":{"repository":{"issue":{"id":"` + proofIssueNodeID + `","labels":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"` + otherLabelNodeID + `","name":"clickvibe"},{"id":"` + labelID + `","name":"` + labelName + `"}]}}}}}`
}

func tiEvent(typ, labelID string) string {
	return `{"__typename":"` + typ + `","label":{"id":"` + labelID + `","name":"clickvibe:ignore"}}`
}

func tiTimeline(events string, more bool) string {
	next := "false"
	cursor := ""
	if more {
		next = "true"
		cursor = `,"endCursor":"CUR1"`
	}
	return `{"data":{"repository":{"issue":{"id":"` + proofIssueNodeID + `","timelineItems":{"pageInfo":{"hasNextPage":` + next + cursor + `},"nodes":[` + events + `]}}}}}`
}

func tiMutationOK() fakeRule {
	return fakeRule{"*removeLabelsFromLabelable*", "0",
		`{"data":{"removeLabelsFromLabelable":{"clientMutationId":"x"}}}`, ""}
}

// tiGraphQLRules wires the standard removal scenario: preflight view with
// the label present, complete one-page history proving ownership, one
// removal mutation, read-back without the label.
func tiGraphQLRules(timeline string) []fakeRule {
	return []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0", timeline, ""},
		tiMutationOK(),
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
	// The create is one GraphQL createIssue mutation carrying the resolved
	// label node ids; its own response carries the labels with node ids and
	// doubles as the ownership proof. No second label write may follow.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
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
	if !strings.Contains(full, "createIssue(input:") {
		t.Fatalf("create never ran as the createIssue mutation: %s", full)
	}
	if !strings.Contains(full, `repositoryId:"`+proofRepoNodeID) && !strings.Contains(full, "-f repo="+proofRepoNodeID) {
		t.Fatalf("the mutation must target the repository resolved in the preflight: %s", full)
	}
	if !strings.Contains(full, "clickvibe:request:r1") {
		t.Fatal("request marker missing from the create body")
	}
	if strings.Contains(full, "issue edit") || strings.Contains(full, "issues/9/labels") ||
		strings.Contains(full, "removeLabelsFromLabelable") {
		t.Fatalf("labels must not be touched in a second write: %s", full)
	}
}

func TestCreateWithTemporaryIgnoreProofChecksWriteCapability(t *testing.T) {
	// AC2: a token whose identity lacks push would silently drop labels
	// from a REST create. The proof path checks viewerPermission (the
	// permission of THIS token's identity) and refuses before any write.
	for _, perm := range []string{"READ", "TRIAGE"} {
		t.Run(perm, func(t *testing.T) {
			fakeBin(t, []fakeRule{
				{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
				{"*viewerPermission*", "0",
					`{"data":{"repository":{"id":"` + proofRepoNodeID + `","viewerPermission":"` + perm + `","req":{"id":"` + otherLabelNodeID + `"},"ign":{"id":"` + proofLabelNodeID + `"}}}}`, ""},
			}...)
			h := tiProofHost(t)
			issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
			if err == nil || !strings.Contains(err.Error(), "push-level") {
				t.Fatalf("weak permission %s must refuse before any write: %v", perm, err)
			}
			if _, ok := err.(*protocol.PreflightError); !ok {
				t.Fatalf("capability refusal must be a PreflightError: %v", err)
			}
			if issue.ID != "" || proof != "" {
				t.Fatalf("nothing may be created: %+v %q", issue, proof)
			}
			if strings.Contains(tiLog(t), "createIssue") {
				t.Fatal("a refused create must never reach the mutation")
			}
		})
	}
}

func TestCreateWithTemporaryIgnoreProofRefusesUnresolvableLabels(t *testing.T) {
	// A label that cannot be resolved by name would silently drop from a
	// REST create; here it refuses the whole operation, zero creation.
	t.Run("ignore label missing", func(t *testing.T) {
		fakeBin(t, []fakeRule{
			{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
			{"*viewerPermission*", "0",
				`{"data":{"repository":{"id":"` + proofRepoNodeID + `","viewerPermission":"WRITE","req":{"id":"` + otherLabelNodeID + `"},"ign":null}}}`, ""},
		}...)
		h := tiProofHost(t)
		issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
		if err == nil || !strings.Contains(err.Error(), "claimable") {
			t.Fatalf("unresolvable ignore label must refuse: %v", err)
		}
		if issue.ID != "" || proof != "" {
			t.Fatalf("nothing may be created: %+v %q", issue, proof)
		}
		if strings.Contains(tiLog(t), "createIssue") {
			t.Fatal("a refused create must never reach the mutation")
		}
	})
	t.Run("required label missing", func(t *testing.T) {
		fakeBin(t, []fakeRule{
			{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
			{"*viewerPermission*", "0", tiPreflightGraphQL(""), ""},
		}...)
		h := tiProofHost(t)
		issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
		if err == nil || !strings.Contains(err.Error(), "required label") {
			t.Fatalf("unresolvable required label must refuse: %v", err)
		}
		if issue.ID != "" || proof != "" {
			t.Fatalf("nothing may be created: %+v %q", issue, proof)
		}
	})
}

func TestCreateWithTemporaryIgnoreRejectedMutationRecoversWithoutProof(t *testing.T) {
	// GitHub rejects the whole createIssue mutation when a label cannot be
	// applied (verified live: createIssue:null + errors, no issue). The
	// host reconciles by the marker search and never mints a proof from a
	// rejected write.
	fakeBin(t, []fakeRule{
		{"@1:issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "1", "", "gh: HTTP 422\\n"},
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
		t.Fatalf("a recovered issue must carry no proof: %+v %q", issue, proof)
	}
	if strings.Count(tiLog(t), "createIssue") != 1 {
		t.Fatalf("no blind second create allowed: %s", tiLog(t))
	}
}

func TestCreateWithTemporaryIgnoreProofIntVariablesAreTyped(t *testing.T) {
	// GraphQL Int! variables must arrive as JSON numbers: gh -f always
	// sends strings, which GitHub rejects ("Could not coerce value to
	// Int" — verified live). The number variables must therefore use -F.
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		tiMutationOK(),
		{"@2:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiProofHost(t)
	if _, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON()); err != nil {
		t.Fatalf("RemoveTemporaryIgnoreWithProof: %v", err)
	}
	full := tiLog(t)
	if !strings.Contains(full, "-F number=9") {
		t.Fatalf("Int! variables must use -F: %s", full)
	}
	if strings.Contains(full, "-f number=") {
		t.Fatalf("-f sends strings and must never carry Int! variables: %s", full)
	}
}

func TestCreateWithTemporaryIgnoreProofWithoutRequiredLabel(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(""), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
		{tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := testHost(t)
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
	if err != nil || issue.ID != "9" || proof != proofJSON() {
		t.Fatalf("create: %v / %+v / %q", err, issue, proof)
	}
	full := tiLog(t)
	if strings.Contains(full, "labels:") && !strings.Contains(full, proofLabelNodeID) {
		t.Fatalf("the mutation must carry the resolved label ids: %s", full)
	}
	if strings.Count(full, `labelIds:[`) != 1 || strings.Contains(full, otherLabelNodeID) {
		t.Fatalf("a project without a required label must attach only the ignore label: %s", full)
	}
}

func TestCreateWithTemporaryIgnoreProofLostReceiptRecoversWithoutProof(t *testing.T) {
	// A lost create receipt recovers the issue by the marker search, but
	// the recovered issue proves nothing about label ownership: the proof
	// stays empty so a later removal preserves the label.
	fakeBin(t, []fakeRule{
		{"@1:issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "1", "", "gh: connection reset\\n"},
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
	if strings.Count(tiLog(t), "createIssue") != 1 {
		t.Fatalf("no blind second create allowed: %s", tiLog(t))
	}
}

func TestCreateWithTemporaryIgnoreProofResponseWithoutLabelFailsClosed(t *testing.T) {
	// A create receipt whose labels do not carry the exclusion label means
	// the write did not attach it: fail with the actual risk, no second
	// write, and no proof.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0",
			`{"data":{"createIssue":{"issue":{"id":"` + proofIssueNodeID + `","number":9,"labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + otherLabelNodeID + `","name":"clickvibe"}]}}}}}` + "\\n", ""},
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
	if !strings.Contains(full, proofLabelNodeID) || !strings.Contains(full, proofIssueNodeID) {
		t.Fatalf("removal must be issued by the proven ids: %s", full)
	}
}

func TestRemoveTemporaryIgnoreWithProofPaginatesFullHistory(t *testing.T) {
	// Two-page history: page 1 carries the create attach plus an unrelated
	// event, page 2 completes with another other-label event. Both pages
	// must be fetched (cursor embedded) before the single write.
	page1 := tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID)+","+tiEvent("LabeledEvent", otherLabelNodeID), true)
	page2 := `{"data":{"repository":{"issue":{"id":"` + proofIssueNodeID + `","timelineItems":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[` +
		tiEvent("UnlabeledEvent", otherLabelNodeID) + `]}}}}}`
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"@1:*timelineItems(first:100*LABELED_EVENT*", "0", page1, ""},
		{"@2:*timelineItems(first:100*LABELED_EVENT*", "0", page2, ""},
		tiMutationOK(),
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

func TestRemoveTemporaryIgnoreWithProofRejectsBrokenPagination(t *testing.T) {
	// A page missing pageInfo (or nodes, or with a stalled cursor) must
	// never be read as "the history ends here": preserve, zero writes.
	page1 := tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), true)
	cases := map[string]struct {
		page2 string
		want  string
	}{
		"missing pageInfo": {
			page2: `{"data":{"repository":{"issue":{"timelineItems":{"nodes":[]}}}}}`,
			want:  "pagination or node facts",
		},
		"null nodes": {
			page2: `{"data":{"repository":{"issue":{"timelineItems":{"pageInfo":{"hasNextPage":false},"nodes":null}}}}}`,
			want:  "pagination or node facts",
		},
		"repeated cursor": {
			page2: `{"data":{"repository":{"issue":{"id":"` + proofIssueNodeID + `","timelineItems":{"pageInfo":{"hasNextPage":true,"endCursor":"CUR1"},"nodes":[` +
				tiEvent("LabeledEvent", otherLabelNodeID) + `]}}}}}`,
			want: "stalled",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fakeBin(t, []fakeRule{
				{"@1:" + tiViewArgs9, "0",
					tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
				{"*labels(first:100*hasNextPage*", "0",
					tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
				{"@1:*timelineItems(first:100*LABELED_EVENT*", "0", page1, ""},
				{"@2:*timelineItems(first:100*LABELED_EVENT*", "0", tc.page2, ""},
				tiMutationOK(),
			}...)
			h := tiProofHost(t)
			issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
			assertPreserved(t, issue, err, tc.want)
			if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
				t.Fatal("broken pagination must never reach the write")
			}
		})
	}
}

func TestRemoveTemporaryIgnoreWithProofIssueIdentityChangePreserves(t *testing.T) {
	// A second labels page reporting a different issue id must abort the
	// verification: the read cannot be trusted.
	page1 := `{"data":{"repository":{"issue":{"id":"` + proofIssueNodeID + `","labels":{"pageInfo":{"hasNextPage":true,"endCursor":"L1"},"nodes":[{"id":"` + otherLabelNodeID + `","name":"clickvibe"}]}}}}}`
	page2 := `{"data":{"repository":{"issue":{"id":"I_kwDOOTHER000000","labels":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"` + proofLabelNodeID + `","name":"clickvibe:ignore"}]}}}}}`
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"@1:*labels(first:100*hasNextPage*", "0", page1, ""},
		{"@2:*labels(first:100*hasNextPage*", "0", page2, ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		tiMutationOK(),
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "changed")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("an untrustworthy read must never reach the write")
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

func TestRemoveTemporaryIgnoreWithProofUnknownTypenamePreserves(t *testing.T) {
	// An unknown event typename is unidentifiable history even when its
	// label id differs from the proof: preserve.
	timeline := tiTimeline(`{"__typename":"SomeFutureEvent","label":{"id":"`+otherLabelNodeID+`","name":"clickvibe"}}`, false)
	fakeBin(t, tiGraphQLRules(timeline)...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	assertPreserved(t, issue, err, "unidentifiable")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("unidentifiable history must zero-write")
	}
}

func TestRemoveTemporaryIgnoreWithProofRecreatedLabelPreserves(t *testing.T) {
	// Same name, different object: deleting and recreating the label mints
	// a new node id, so the current label is not the created one.
	recreated := tiGraphQLLabels("LA_kwDOABCDEF777777", "clickvibe:ignore")
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0", recreated, ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		tiMutationOK(),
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
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0", renamed, ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		tiMutationOK(),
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
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"@1:*timelineItems(first:100*LABELED_EVENT*", "0", page1, ""},
		{"@2:*timelineItems(first:100*LABELED_EVENT*", "1", "", "gh: connection reset\\n"},
		tiMutationOK(),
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
	for _, proof := range []string{"", "{not json}", `{"name":"other","node_id":"LA_x"}`, `{"name":"clickvibe:ignore","node_id":""}` + strings.Repeat("x", 600)} {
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
	var pre *protocol.PreflightError
	if !errorsAs(err, &pre) {
		t.Fatalf("zero-write preflight failure must be a PreflightError so the caller is not left pending: %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("the known issue must be returned: %+v", issue)
	}
	if strings.Contains(tiLog(t), "graphql") || strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("ownership failure must zero-write")
	}
}

func TestRemoveTemporaryIgnoreWithProofForeignIssueNodePreserves(t *testing.T) {
	// A proof minted for a different issue node must not be spent here:
	// the current labels and history demonstrably come from another node.
	other := `{"issue_node_id":"I_kwDOOTHER000000","name":"clickvibe:ignore","node_id":"` + proofLabelNodeID + `"}`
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
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", other)
	assertPreserved(t, issue, err, "preserved")
	if strings.Contains(tiLog(t), "removeLabelsFromLabelable") {
		t.Fatal("a foreign-issue proof must never reach the write")
	}
}

func TestCreateWithTemporaryIgnoreProofIncompleteLabelFactsKeepNumber(t *testing.T) {
	// A create receipt with a trustworthy issue number but a missing
	// pageInfo: the identity survives without relying on the marker
	// search, the label facts stay unknown, and no proof is minted.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0",
			`{"data":{"createIssue":{"issue":{"id":"` + proofIssueNodeID + `","number":9,"labels":{"nodes":[{"id":"` + proofLabelNodeID + `","name":"clickvibe:ignore"}]}}}}}` + "\\n", ""},
	}...)
	h := tiProofHost(t)
	issue, proof, err := h.CreateWithTemporaryIgnoreProof(context.Background(), "t", "do it", "r1")
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("incomplete label facts must be reported: %v", err)
	}
	if issue.ID != "9" || proof != "" {
		t.Fatalf("the known number must survive without a search: %+v %q", issue, proof)
	}
	if strings.Contains(tiLog(t), "issue list --repo acme/demo --state all --search clickvibe:request:r1 --limit") &&
		strings.Count(tiLog(t), "issue list") != 1 {
		t.Fatalf("recovery must not depend on a second search: %s", tiLog(t))
	}
}

func TestRemoveTemporaryIgnoreWithProofReadbackFailureReturnsPreWriteSnapshot(t *testing.T) {
	// The write was accepted but the read-back fails: the caller gets the
	// PRE-WRITE snapshot with an error that names it as such, never as
	// current evidence.
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs9, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
		{"*labels(first:100*hasNextPage*", "0",
			tiGraphQLLabels(proofLabelNodeID, "clickvibe:ignore"), ""},
		{"*timelineItems(first:100*LABELED_EVENT*", "0",
			tiTimeline(tiEvent("LabeledEvent", proofLabelNodeID), false), ""},
		tiMutationOK(),
		{"@2:" + tiViewArgs9, "1", "", "gh: HTTP 502\\n"},
	}...)
	h := tiProofHost(t)
	issue, err := h.RemoveTemporaryIgnoreWithProof(context.Background(), "9", "r1", proofJSON())
	if err == nil || !strings.Contains(err.Error(), "PRE-WRITE snapshot") {
		t.Fatalf("read-back failure must return the labelled pre-write snapshot: %v", err)
	}
	if issue.ID != "9" || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) || !hasLabel(issue.Labels, "clickvibe") {
		t.Fatalf("the pre-write snapshot must keep the known labels: %+v", issue)
	}
	if strings.Count(tiLog(t), "removeLabelsFromLabelable") != 1 {
		t.Fatalf("never rewrite on a failed read-back: %s", tiLog(t))
	}
}

// errorsAs mirrors errors.As without importing errors just for one call.
func errorsAs(err error, target *(*protocol.PreflightError)) bool {
	for err != nil {
		if e, ok := err.(*protocol.PreflightError); ok {
			*target = e
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
