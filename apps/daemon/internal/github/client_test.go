package github

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

func TestCheckGate(t *testing.T) {
	for _, tc := range []struct {
		name, status, raw, job   string
		empty, green, pending, e bool
	}{
		{"green result", "CLEAN", `[{"bucket":"pass"}]`, "", false, true, false, false},
		{"reported failure", "CLEAN", `[{"bucket":"fail"}]`, "", false, false, false, false},
		{"still running", "CLEAN", `[{"bucket":"pending"}]`, "", false, false, true, false},
		{"required contexts missing", "BLOCKED", "", "", true, false, true, false},
		{"no required contexts", "CLEAN", "", "", true, true, false, false},
		{"malformed evidence", "CLEAN", "garbage", "", false, false, false, true},
		{"check in progress on unstable PR", "UNSTABLE", "", "IN_PROGRESS", true, false, true, false},
		{"required failure while another check runs", "UNSTABLE", `[{"bucket":"fail"}]`, "IN_PROGRESS", false, false, false, false},
		{"unstable after all checks complete", "UNSTABLE", "", "COMPLETED", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			green, pending, err := checkGate(tc.status, []byte(tc.raw), tc.empty, []merge.CheckEvidence{{Status: tc.job}})
			if green != tc.green || pending != tc.pending || (err != nil) != tc.e {
				t.Fatalf("got green=%v pending=%v error=%v", green, pending, err)
			}
		})
	}
}

func fakeGH(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestListIssuesGetsNativeCrossRepoDependencies(t *testing.T) {
	fakeGH(t, `case "$4" in
  repos/testorg/project/issues)
    echo '[[{"number":113,"state":"open","created_at":"2026-12-01T00:00:01Z","title":"a"}]]';;
  repos/testorg/project/issues/113/dependencies/blocked_by)
    echo '[[{"number":17,"state":"open","repository_url":"https://api.github.com/repos/Other/Service"}]]';;
  *)
    exit 31;;
esac
`)
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	issues, err := New(nil).ListIssues(context.Background(), config.Repo{Repo: "testorg/project"}, since)
	if err != nil || len(issues) != 1 || strings.Join(issues[0].Dependencies, ",") != "other/service#17" {
		t.Fatalf("unexpected discovery evidence: issues=%+v err=%v", issues, err)
	}
}

func TestMergeUsesExactHeadAndRequiresMergedReceipt(t *testing.T) {
	fakeGH(t, `case "$*" in
  *"repos/testorg/project/pulls/17/merge --method PUT -f sha=exact-head"*)
    printf '{"sha":"merge-sha","merged":%s}\n' "$MOCK_MERGED";;
  *) exit 31;;
esac
`)
	c := New(nil)
	repo := config.Repo{Repo: "testorg/project"}
	t.Setenv("MOCK_MERGED", "false")
	if err := c.MergePR(context.Background(), repo, 17, "exact-head"); err == nil {
		t.Fatal("non-merging receipt advanced the task")
	}
	t.Setenv("MOCK_MERGED", "true")
	if err := c.MergePR(context.Background(), repo, 17, "exact-head"); err != nil {
		t.Fatal(err)
	}
}

func TestPRReadsAndUpdatesMarkdownBody(t *testing.T) {
	fakeGH(t, `case "$1 $2" in
  "pr view")
    case "$*" in *number,url,title,body,*) ;; *) exit 32;; esac
    printf '%s\n' '{"number":17,"url":"https://example.test/pull/17","state":"OPEN","title":"Candidate title","body":"Compatibility note\n\n- Test passed","headRefName":"candidate","headRefOid":"head","baseRefName":"main","baseRefOid":"base","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"}';;
  "pr checks") printf '%s\n' '[{"bucket":"pass"}]';;
  "pr edit")
    [ "$#" -eq 6 ] && [ "$3" = 17 ] && [ "$4" = --repo ] &&
    [ "$5" = testorg/project ] && [ "$6" = "--body=$EXPECTED_BODY" ];;
  *) exit 31;;
esac
`)
	const body = "Compatibility note\n\n- Test passed"
	t.Setenv("EXPECTED_BODY", body)
	c := New(nil)
	repo := config.Repo{Repo: "testorg/project"}
	pr, err := c.GetPR(t.Context(), repo, 17)
	if err != nil || pr.Title != "Candidate title" || pr.Body != body || !pr.ChecksGreen {
		t.Fatalf("GitHub PR snapshot = %+v, error = %v", pr, err)
	}
	if err := c.UpdatePRBody(t.Context(), repo, pr.Number, body); err != nil {
		t.Fatal(err)
	}
}
