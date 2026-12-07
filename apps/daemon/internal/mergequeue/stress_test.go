package mergequeue

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestMergeQueueBareGitThousandChanges(t *testing.T) {
	if os.Getenv("CLICKVIBE_GIT_QUEUE_STRESS") != "1" {
		t.Skip("set CLICKVIBE_GIT_QUEUE_STRESS=1 to exercise 1000 real Git changes")
	}
	const total = 1000
	root := t.TempDir()
	remote := filepath.Join(root, "origin.git")
	queueFixtureGit(t, root, "init", "--bare", remote)
	var input strings.Builder
	fmt.Fprintln(&input, "commit refs/heads/dev\nmark :1\ncommitter Queue Test <queue@example.invalid> 1650000000 +0000\ndata 4\nbase")
	failed := map[int]bool{31: true, 181: true, 836: true}
	for i := range total {
		filename := fmt.Sprintf("change-%04d", i)
		if i == 2 || i == 99 {
			filename = "shared"
		}
		if failed[i] {
			filename = fmt.Sprintf("blocked-%04d", i)
		}
		fmt.Fprintf(&input, "commit %s\ncommitter Queue Test <queue@example.invalid> %d +0000\ndata 6\nchange\nfrom :1\nM 100644 inline %s\ndata 4\n%04d\n\n",
			testRequest(i).Ref, 1650000001+i, filename, i)
	}
	fmt.Fprintln(&input, "done")
	importer := exec.CommandContext(t.Context(), "git", "fast-import", "--quiet")
	importer.Dir, importer.Stdin = remote, strings.NewReader(input.String())
	if out, err := importer.CombinedOutput(); err != nil {
		t.Fatalf("create 1000 Git refs: %v\n%s", err, out)
	}
	refHead := make(map[string]string, total)
	for _, line := range strings.Split(queueFixtureGit(t, remote, "for-each-ref",
		"--format=%(refname) %(objectname)", "refs/heads"), "\n") {
		ref, head, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("invalid Git ref record: %s", line)
		}
		refHead[ref] = head
	}

	db, err := store.Open(filepath.Join(root, "queue.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queue := New(db, Git{Root: filepath.Join(root, "integrations")}, 3)
	for i := range total {
		req := testRequest(i)
		if _, err := db.EnqueueMerge(t.Context(), store.MergeQueueEntry{
			Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: refHead[req.Ref],
		}); err != nil {
			t.Fatal(err)
		}
	}
	final := testRequest(total - 1)
	final.Remote, final.Branch, final.Head = remote, "dev", refHead[final.Ref]
	final.CheckCommand = `test -z "$(find . -maxdepth 1 -name 'blocked-*' -print -quit)"`
	result, err := queue.Submit(t.Context(), final)
	if err != nil {
		t.Fatal(err)
	}
	if result.Candidate != queueFixtureGit(t, remote, "rev-parse", "refs/heads/dev") {
		t.Fatalf("queue returned an unconfirmed final candidate: %+v", result)
	}
	failed[99] = true
	repair, err := db.MergeQueueEntries(t.Context(), final.Lane, store.MergeRepair, 0)
	if err != nil || len(repair) != len(failed) {
		t.Fatalf("unexpected failed entries %d: %v", len(repair), err)
	}
	for i := range failed {
		entry, err := db.MergeQueueEntry(t.Context(), final.Lane, testRequest(i).TaskID)
		if err != nil || entry.State != store.MergeRepair {
			t.Fatalf("expected change %d to be isolated, got %+v (%v)", i, entry, err)
		}
	}
	merged, err := db.MergeQueueEntries(t.Context(), final.Lane, store.MergeMerged, 0)
	if err != nil || len(merged) != total-len(failed) {
		t.Fatalf("merged %d entries: %v", len(merged), err)
	}
}
