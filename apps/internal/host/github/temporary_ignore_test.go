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
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"issue create --repo acme/demo*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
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
	if !strings.Contains(full, "issue create") {
		t.Fatal("create never ran")
	}
	if strings.Count(full, "--label") != 2 ||
		!strings.Contains(full, "--label clickvibe ") && !strings.Contains(full, "--label clickvibe\\t") ||
		!strings.Contains(full, "--label clickvibe:ignore") {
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
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "]" + "\\n", ""},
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
}

func TestCreateWithTemporaryIgnoreRefusesOrdinaryIssueOfSameRequest(t *testing.T) {
	// The same request previously created an ordinary issue without the
	// exclusion label: reusing it would perform a different write and a
	// second create would duplicate the issue. Fail before any mutation.
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "]" + "\\n", ""},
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
		{"issue create --repo acme/demo*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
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
		{"issue create --repo acme/demo*", "1", "", "gh: connection reset\\n"},
		{"@2:issue list --repo acme/demo --state all --search *", "0",
			`[` + tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"}`, tiBodyMarker) + "]" + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.CreateWithTemporaryIgnore(context.Background(), "t", "do it", "r1")
	if err != nil {
		t.Fatalf("lost receipt must reconcile to the created issue, got %v", err)
	}
	if issue.ID != "9" {
		t.Fatalf("expected recovered issue 9, got %+v", issue)
	}
	if strings.Count(tiLog(t), "issue create") != 1 {
		t.Fatal("uncertain create must never be re-driven")
	}
}

func TestCreateWithTemporaryIgnoreFreshReadFailsKeepsIdentity(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"issue list --repo acme/demo --state all --search*", "0", "[]\\n", ""},
		{"issue create --repo acme/demo*", "0", "https://github.com/acme/demo/issues/9\\n", ""},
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

func TestRemoveTemporaryIgnoreRemovesOnlyTheNamedLabel(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"@1:" + tiViewArgs, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"clickvibe:ignore"},{"name":"human-added"}`, tiBodyMarker) + "\\n", ""},
		{"issue edit 9 --repo acme/demo --remove-label clickvibe:ignore", "0", "", ""},
		{"@2:" + tiViewArgs, "0",
			tiIssueJSON(`{"name":"clickvibe"},{"name":"human-added"}`, tiBodyMarker) + "\\n", ""},
	}...)
	h := tiHost(t)
	issue, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1")
	if err != nil {
		t.Fatalf("RemoveTemporaryIgnore: %v", err)
	}
	if issue.ID != "9" || hasLabel(issue.Labels, "clickvibe:ignore") {
		t.Fatalf("expected fresh issue without the label: %+v", issue)
	}
	for _, keep := range []string{"clickvibe", "human-added"} {
		if !hasLabel(issue.Labels, keep) {
			t.Fatalf("label %q must survive removal: %+v", keep, issue.Labels)
		}
	}
	full := tiLog(t)
	if strings.Count(full, "issue edit") != 1 || !strings.Contains(full, "--remove-label clickvibe:ignore") {
		t.Fatalf("removal must be one selective edit: %s", full)
	}
	if strings.Contains(full, "--remove-label clickvibe ") || strings.Contains(full, "--remove-label human-added") {
		t.Fatalf("only the temporary label may be removed: %s", full)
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
	// manual decision.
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
	if strings.Contains(tiLog(t), "issue edit") {
		t.Fatal("absence must not trigger a removal write")
	}
}

func TestRemoveTemporaryIgnoreLostReceipt(t *testing.T) {
	t.Run("write errored but label gone", func(t *testing.T) {
		fakeBin(t, []fakeRule{
			{"@1:" + tiViewArgs, "0",
				tiIssueJSON(`{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
			{"issue edit 9 --repo acme/demo --remove-label clickvibe:ignore", "1", "", "gh: connection reset\\n"},
			{"@2:" + tiViewArgs, "0", tiIssueJSON(`{"name":"clickvibe"}`, tiBodyMarker) + "\\n", ""},
		}...)
		h := tiHost(t)
		issue, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1")
		if err != nil {
			t.Fatalf("read-back proves the removal landed, got %v", err)
		}
		if hasLabel(issue.Labels, "clickvibe:ignore") {
			t.Fatalf("unexpected labels: %+v", issue.Labels)
		}
		if strings.Count(tiLog(t), "issue edit") != 1 {
			t.Fatal("uncertain removal must never be retried")
		}
	})
	t.Run("label still present after write", func(t *testing.T) {
		labels := `{"name":"clickvibe:ignore"}`
		fakeBin(t, []fakeRule{
			{"@1:" + tiViewArgs, "0", tiIssueJSON(labels, tiBodyMarker) + "\\n", ""},
			{"issue edit 9 --repo acme/demo --remove-label clickvibe:ignore", "0", "", ""},
			{"@2:" + tiViewArgs, "0", tiIssueJSON(labels, tiBodyMarker) + "\\n", ""},
		}...)
		h := tiHost(t)
		issue, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1")
		if err == nil || !strings.Contains(err.Error(), "still present") {
			t.Fatalf("expected still-present error, got %v", err)
		}
		if issue.ID != "9" || !hasLabel(issue.Labels, "clickvibe:ignore") {
			t.Fatalf("read-back issue must be returned with the error: %+v", issue)
		}
		if strings.Count(tiLog(t), "issue edit") != 1 {
			t.Fatal("ambiguous removal must not be retried")
		}
	})
	t.Run("read-back fails after write", func(t *testing.T) {
		fakeBin(t, []fakeRule{
			{"@1:" + tiViewArgs, "0",
				tiIssueJSON(`{"name":"clickvibe:ignore"}`, tiBodyMarker) + "\\n", ""},
			{"issue edit 9 --repo acme/demo --remove-label clickvibe:ignore", "0", "", ""},
			{"@2:" + tiViewArgs, "1", "", "gh: HTTP 502\\n"},
		}...)
		h := tiHost(t)
		_, err := h.RemoveTemporaryIgnore(context.Background(), "9", "r1")
		var wa protocol.WriteAttempted
		if err == nil || !errors.As(err, &wa) {
			t.Fatalf("expected an attempted-write error for the lost receipt, got %v", err)
		}
	})
}
