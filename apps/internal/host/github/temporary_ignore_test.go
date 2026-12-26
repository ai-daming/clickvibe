package github

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boundary fixtures shared by the temporary-ignore tests.
const (
	tiBodyMarker = `do it\\n\\n<!-- clickvibe:request:r1 -->`
	tiViewArgs   = "issue view 9 --repo acme/demo --json number,title,body,url,state,labels*"
)

func tiIssueJSON(labels string, body string) string {
	return `{"number":9,"title":"t","body":"` + body + `","url":"https://github.com/acme/demo/issues/9","state":"OPEN","labels":[` + labels + `]}`
}

func tiHost(t *testing.T) *Host {
	t.Helper()
	p := testProject(t)
	p.RequiredLabel = "clickvibe"
	return &Host{project: p, login: "octocat"}
}

func tiLog(t *testing.T) string {
	t.Helper()
	return strings.Join(logLines(t), "\\n")
}

func TestCreateWithTemporaryIgnoreSingleWrite(t *testing.T) {
	// Boundary note (gh CLI source, v2.72.0 on this machine): pkg/cmd/issue/
	// create/create.go runs AddMetadataToIssueParams then api.IssueCreate,
	// and api/queries_issue.go's IssueCreate places labelIds in the single
	// createIssue GraphQL mutation; later writes only cover projectV2Ids
	// that were not passed. Server-side atomicity of the labels therefore
	// rests on that documented single-mutation behavior, NOT on the CLI
	// call count — this fake only proves the argv carries both labels and
	// the marker in one call and that no second label write is issued.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
		{tiViewArgs, "0", tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err != nil {
		t.Fatalf("CreateWithTemporaryIgnore: %v", err)
	}
	if issue.ID != "9" || !hasLabel(issue.Labels, "clickvibe") || !hasLabel(issue.Labels, "clickvibe:ignore") {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	full := tiLog(t)
	if strings.Count(full, "createIssue(input:") != 1 {
		t.Fatalf("create must be exactly one createIssue mutation: %s", full)
	}
	// Both labels ride in the same write as resolved node ids.
	if !strings.Contains(full, proofLabelNodeID) || !strings.Contains(full, otherLabelNodeID) {
		t.Fatalf("create must carry both labels in one write: %s", full)
	}
	if strings.Contains(full, "issue edit") || strings.Contains(full, "issues/9/labels") {
		t.Fatalf("labels must not be attached in a second write: %s", full)
	}
	if !strings.Contains(full, "clickvibe:request:r1") {
		t.Fatalf("request marker missing from the create: %s", full)
	}
}

func TestCreateWithTemporaryIgnoreReusesProtectedIssue(t *testing.T) {
	// The search hit is only a locator: the host must re-read the issue
	// fresh by ID before judging protection (search output can be stale).
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "]" + "\\n", ""},
		{tiViewArgs, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err != nil {
		t.Fatalf("CreateWithTemporaryIgnore: %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("expected existing issue 9, got %+v", issue)
	}
	if strings.Contains(tiLog(t), "issue create") {
		t.Fatal("duplicate create happened")
	}
	if !strings.Contains(tiLog(t), "issue view 9") {
		t.Fatal("search hit must be fresh-read by ID, not trusted")
	}
}

func TestCreateWithTemporaryIgnorePreflightFreshReadFailsKeepsID(t *testing.T) {
	// A stale search hit whose fresh read by ID fails must keep the known
	// identity and surface the read failure — never trust search output.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "]" + "\\n", ""},
		{tiViewArgs, "1", "", "gh: HTTP 502\\n"},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err == nil {
		t.Fatal("expected fresh-read failure on preflight hit")
	}
	if issue.ID != "9" {
		t.Fatalf("known identity must survive the fresh-read failure, got %+v", issue)
	}
	if strings.Contains(tiLog(t), "issue create") {
		t.Fatal("failed read must not trigger a duplicate create")
	}
}

func TestCreateWithTemporaryIgnoreRefusesOrdinaryIssueOfSameRequest(t *testing.T) {
	// The same request previously created an ordinary issue without the
	// exclusion label: reusing it would perform a different write and a
	// second create would duplicate the issue. Fail before any mutation.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "]" + "\\n", ""},
		{tiViewArgs, "0", tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err == nil || !strings.Contains(err.Error(), "clickvibe:ignore") {
		t.Fatalf("expected refusal for reused request, got %v (%+v)", err, issue)
	}
	if issue.ID != "9" {
		t.Fatalf("confirmed identity must survive the refusal, got %+v", issue)
	}
	full := tiLog(t)
	if strings.Contains(full, "issue create") || strings.Contains(full, "issue edit") {
		t.Fatalf("refusal must not mutate: %s", full)
	}
}

func TestCreateWithTemporaryIgnoreReadBackMissingLabel(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0",
			`{"data":{"createIssue":{"issue":{"id":"` + proofIssueNodeID + `","number":9,"labels":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"` + otherLabelNodeID + `","name":"clickvibe"}]}}}}}` + "\\n", ""},
		{tiViewArgs, "0", tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err == nil || !strings.Contains(err.Error(), "not protected") {
		t.Fatalf("expected missing-protection error, got %v", err)
	}
	if issue.ID != "9" || !hasLabel(issue.Labels, "clickvibe") {
		t.Fatalf("read-back issue must be returned with the error: %+v", issue)
	}
}

func TestCreateWithTemporaryIgnoreLostReceiptRecovers(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"@1:issue list --repo acme/demo --state all --search *", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "1", "", "gh: connection reset\\n"},
		{"@2:issue list --repo acme/demo --state all --search *", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "]" + "\\n", ""},
		{tiViewArgs, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err != nil {
		t.Fatalf("lost receipt must reconcile to the created issue, got %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("expected recovered issue 9, got %+v", issue)
	}
	if strings.Count(tiLog(t), "createIssue(input:") != 1 {
		t.Fatal("uncertain create must never be re-driven")
	}
}

func TestCreateWithTemporaryIgnoreFreshReadFailsKeepsIdentity(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"*viewerPermission*", "0", tiPreflightGraphQL(otherLabelNodeID), ""},
		{"*createIssue(input:*", "0", tiCreateMutationOK() + "\\n", ""},
		{tiViewArgs, "1", "", "gh: HTTP 502\\n"},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err == nil {
		t.Fatal("expected fresh read failure")
	}
	if issue.ID != "9" {
		t.Fatalf("confirmed identity must survive the read failure, got %+v", issue)
	}
}

func TestRemoveTemporaryIgnorePreservesPresentLabelWithoutWriting(t *testing.T) {
	// The label is still on the issue and stays there: automatic removal
	// is unguarded on GitHub (no conditional label write), so the known
	// issue is returned with the reason and zero writes.
	fakeBin(t, []fakeRule{
		{tiViewArgs, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"},{"name":"human-added"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1")
	if err == nil || !strings.Contains(err.Error(), "preserved") {
		t.Fatalf("expected preserved-label refusal, got %v (%+v)", err, issue)
	}
	var pre *protocol.PreflightError
	if !errors.As(err, &pre) {
		t.Fatal("preserved refusal must be a PreflightError: this call wrote nothing")
	}
	if issue.ID != "9" || !hasLabel(issue.Labels, "clickvibe:ignore") {
		t.Fatalf("current issue with the label must be returned: %+v", issue)
	}
	if !hasLabel(issue.Labels, "human-added") {
		t.Fatalf("human labels must be untouched: %+v", issue.Labels)
	}
	full := tiLog(t)
	if strings.Contains(full, "issue edit") || strings.Contains(full, " api ") {
		t.Fatalf("preservation must never write or read more than the one issue view: %s", full)
	}
}

func TestRemoveTemporaryIgnoreFailsClosedWithoutOwnership(t *testing.T) {
	for name, body := range map[string]string{
		"no marker":   "some body without a marker",
		"foreign req": `do it\\n\\n<!-- clickvibe:request:r-other -->`,
	} {
		t.Run(name, func(t *testing.T) {
			fakeBin(t, []fakeRule{
				{tiViewArgs, "0", tiIssueJSON(`{"name":"clickvibe:ignore"}`, body) + "\\n", ""},
			}...)
			h := tiHost(t)
			if _, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1"); err == nil || !strings.Contains(err.Error(), "refus") {
				t.Fatalf("expected fail-closed refusal, got %v", err)
			}
			if strings.Contains(tiLog(t), "issue edit") {
				t.Fatal("ownership failure must not mutate labels")
			}
		})
	}
}

func TestRemoveTemporaryIgnoreFailsClosedOnUnreadableIssue(t *testing.T) {
	fakeBin(t, []fakeRule{
		{tiViewArgs, "1", "", "gh: HTTP 502\\n"},
	}...)
	h := tiHost(t)
	if _, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1"); err == nil {
		t.Fatal("expected fail-closed error on unreadable issue")
	}
	if strings.Contains(tiLog(t), "issue edit") {
		t.Fatal("unreadable issue must not be mutated")
	}
}

func TestRemoveTemporaryIgnoreAlreadyAbsentIsReadOnly(t *testing.T) {
	// Marker binding holds but the label is already gone: current facts
	// establish absence; no removal write may be re-driven over a possible
	// manual decision, and nothing beyond the one issue view is read.
	fakeBin(t, []fakeRule{
		{tiViewArgs, "0", tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1")
	if err != nil {
		t.Fatalf("absent label must reconcile read-only, got %v", err)
	}
	if issue.ID != "9" || hasLabel(issue.Labels, "clickvibe:ignore") {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	full := tiLog(t)
	if strings.Contains(full, "issue edit") || strings.Contains(full, "api ") {
		t.Fatalf("absence must trigger only the identity read, never a write: %s", full)
	}
}

// A project whose required label IS the temporary ignore label can never
// have that label removed without stripping its own admission requirement,
// and a temporary create of it could never be undone. Both operations are
// refused before any gh call and before any mutation.
func TestRequiredLabelConflictsWithTemporaryIgnoreRefused(t *testing.T) {
	fakeBin(t, []fakeRule{{"*", "0", "", ""}}...) // any gh call is a test failure
	h := tiHost(t)
	h.project.RequiredLabel = protocol.TemporaryIgnoreLabel

	if _, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "body", "r1"); err == nil {
		t.Fatal("temporary create with a conflicting required label succeeded; want a refusal")
	}
	if _, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1"); err == nil {
		t.Fatal("temporary remove with a conflicting required label succeeded; want a refusal")
	}
	if logLines := tiLog(t); strings.Contains(logLines, "gh ") || len(strings.Fields(logLines)) > 0 {
		t.Fatalf("the refusals ran gh commands: %q", logLines)
	}
}
