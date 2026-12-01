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
