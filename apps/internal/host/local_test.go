package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gscache "github.com/gitsocial-org/gitsocial/library/core/cache"
	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gsprotocol "github.com/gitsocial-org/gitsocial/library/core/protocol"
	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"
	gsreview "github.com/gitsocial-org/gitsocial/library/extensions/review"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newLocalProject builds a plain local Git repository (no remote, no origin,
// no gh) plus a fresh data directory, and returns the project bound to it.
func newLocalProject(t *testing.T, checks [][]string) (protocol.Project, string) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	gitRunT(t, root, "init", "-b", "main", repo)
	gitRunT(t, repo, "config", "user.email", "server@clickvibe.test")
	gitRunT(t, repo, "config", "user.name", "ClickVibe Server")
	gitRunT(t, repo, "commit", "--allow-empty", "-m", "init")
	p := protocol.Project{
		Name:   "demo",
		Kind:   "local",
		Path:   repo,
		Base:   "main",
		Checks: checks,
	}
	return p, filepath.Join(root, "data")
}

func gitRunT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ClickVibe Server", "GIT_AUTHOR_EMAIL=server@clickvibe.test",
		"GIT_COMMITTER_NAME=ClickVibe Server", "GIT_COMMITTER_EMAIL=server@clickvibe.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitRevParse(t *testing.T, dir, ref string) string {
	t.Helper()
	return gitRunT(t, dir, "rev-parse", ref)
}

// commitOnBranch creates a commit with one file on branch in the repo and
// returns its full SHA.
func commitOnBranch(t *testing.T, repo, branch, file, content string) string {
	t.Helper()
	gitRunT(t, repo, "switch", "-C", branch)
	filePath := filepath.Join(repo, file)
	if err := os.WriteFile(filePath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
	gitRunT(t, repo, "add", file)
	gitRunT(t, repo, "commit", "-m", "add "+file)
	return gitRevParse(t, repo, "refs/heads/"+branch)
}

func openHost(t *testing.T, p protocol.Project, dataDir string) protocol.Host {
	t.Helper()
	h, err := Open(p, dataDir)
	if err != nil {
		t.Fatalf("Open(%s): %v", p.Name, err)
	}
	return h
}

func TestOpen(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	if h == nil {
		t.Fatal("Open(local) returned a nil host")
	}

	// A github project without a repository is rejected before any gh call.
	pGitHub := p
	pGitHub.Kind = "github"
	pGitHub.Repo = ""
	if _, err := Open(pGitHub, dataDir); err == nil || !strings.Contains(err.Error(), "repo") {
		t.Fatalf("Open(github without repo) error = %v, want a repo rejection without calling gh", err)
	}

	pUnknown := p
	pUnknown.Kind = "gitlab"
	if _, err := Open(pUnknown, dataDir); err == nil {
		t.Fatal("Open(gitlab) succeeded, want an unknown-kind error")
	}

	pMissing := p
	pMissing.Path = filepath.Join(pMissing.Path, "does-not-exist")
	if _, err := Open(pMissing, dataDir); err == nil {
		t.Fatal("Open with a missing project path succeeded, want an error")
	}
}

func TestLocalIssueLifecycle(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	created, err := h.Create(ctx, "Fix the login bug", "steps: reproduce, then fix", "req-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == "" || created.Title != "Fix the login bug" || created.Closed {
		t.Fatalf("created issue = %+v", created)
	}
	if len(created.ID) < 12 || strings.Contains(created.ID, "local:") {
		t.Fatalf("issue ID %q is not a bare native hash", created.ID)
	}

	again, err := h.Create(ctx, "Fix the login bug", "steps: reproduce, then fix", "req-1")
	if err != nil {
		t.Fatalf("Create (same request ID): %v", err)
	}
	if again.ID != created.ID {
		t.Fatalf("idempotent Create returned %q, want the original %q", again.ID, created.ID)
	}

	list, err := h.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("List = %+v, want exactly issue %q", list, created.ID)
	}

	got, err := h.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != created.ID || got.Title != created.Title {
		t.Fatalf("Get = %+v, want %q", got, created.ID)
	}
	if _, err := h.Get(ctx, "no-such-issue"); err == nil {
		t.Fatal("Get of an unknown issue succeeded, want an error")
	}

	if err := h.Close(ctx, created.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed, err := h.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get after Close: %v", err)
	}
	if !closed.Closed {
		t.Fatalf("issue %q is not closed after Close", created.ID)
	}
}

// UpdateBody edits the title and body as one GitSocial commit, keeps the
// create-time idempotency marker intact, and refuses unknown issues.
func TestLocalUpdateBody(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	created, err := h.Create(ctx, "Fix the login bug", "steps: reproduce, then fix", "req-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	editor, ok := h.(protocol.BodyEditor)
	if !ok {
		t.Fatal("the local host must edit issue bodies")
	}
	updated, err := editor.UpdateBody(ctx, created.ID, "Fix the login bug", "## Acceptance Criteria\n- [ ] no timeout on Safari")
	if err != nil {
		t.Fatalf("UpdateBody: %v", err)
	}
	got, err := h.Get(ctx, created.ID)
	if err != nil || got.Title != "Fix the login bug" || got.Body != "## Acceptance Criteria\n- [ ] no timeout on Safari" {
		t.Fatalf("Get after UpdateBody = %+v, %v", got, err)
	}
	_ = updated
	// The create-time request marker survives the correction: replaying the
	// original create request still resolves to the same single issue.
	again, err := h.Create(ctx, "Fix the login bug", "steps: reproduce, then fix", "req-1")
	if err != nil || again.ID != created.ID {
		t.Fatalf("idempotency marker lost after the edit: %+v %v", again, err)
	}
	if list, err := h.List(ctx); err != nil || len(list) != 1 {
		t.Fatalf("the edit must not duplicate the issue: %+v %v", list, err)
	}
	if _, err := editor.UpdateBody(ctx, "no-such-issue", "t", "b"); err == nil {
		t.Fatal("UpdateBody of an unknown issue must fail")
	}
}

func TestLocalCreateRefusesInjectionAndReadFailure(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	// A request ID is reduced to a digest label: a crafted request ID cannot
	// inject issue labels or headers, and the stored marker stays opaque.
	sneaky, err := h.Create(ctx, "Sneaky", "body", `x" labels="evil`)
	if err != nil {
		t.Fatalf("Create with crafted request ID: %v", err)
	}
	got, err := h.Get(ctx, sneaky.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, label := range got.Labels {
		if strings.Contains(label, `"`) || strings.Contains(label, "evil") {
			t.Fatalf("crafted request ID leaked into labels: %q", got.Labels)
		}
	}
	again, err := h.Create(ctx, "Sneaky", "body", `x" labels="evil`)
	if err != nil || again.ID != sneaky.ID {
		t.Fatalf("idempotent Create with crafted ID = %+v, %v", again, err)
	}
}

// TestLocalRequiredLabelFiltersList pins discovery: only issues carrying the
// project's required label are listed.
func TestLocalRequiredLabelFiltersList(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	p.RequiredLabel = "clickvibe"
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	mine, err := h.Create(ctx, "Intake issue", "body", "req-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// An externally created issue without the label must not be listed.
	external, err := createExternalIssue(t, p, "External noise", nil)
	if err != nil {
		t.Fatalf("external CreateIssue: %v", err)
	}
	labeled, err := createExternalIssue(t, p, "External work", []string{"clickvibe"})
	if err != nil {
		t.Fatalf("external CreateIssue: %v", err)
	}

	list, err := h.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	seen := map[string]bool{}
	for _, issue := range list {
		seen[issue.ID] = true
	}
	if !seen[mine.ID] || !seen[gsprotocol.RefHash(labeled.ID)] {
		t.Fatalf("List = %+v, want %q and labeled external %q", list, mine.ID, gsprotocol.RefHash(labeled.ID))
	}
	if seen[gsprotocol.RefHash(external.ID)] {
		t.Fatalf("List includes unlabeled external issue %q", gsprotocol.RefHash(external.ID))
	}
}

// createExternalIssue writes an issue into the project repository the way an
// outside tool would, bypassing the host and its cache: it re-points the
// process-global GitSocial cache, so the host must re-sync to see the write.
func createExternalIssue(t *testing.T, p protocol.Project, subject string, labels []string) (gspm.Issue, error) {
	t.Helper()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if openCacheDir != "" {
		gscache.Reset()
		openCacheDir = ""
	}
	if err := gscache.Open(filepath.Join(filepath.Dir(p.Path), "external-cache")); err != nil {
		return gspm.Issue{}, err
	}
	var opts gspm.CreateIssueOptions
	for _, l := range labels {
		opts.Labels = append(opts.Labels, gspm.Label{Value: l})
	}
	res := gspm.CreateIssue(gsgitmsg.ReadWorkspace(p.Path), subject, "body", opts)
	if !res.Success {
		return gspm.Issue{}, errLocal(res.Error.Code, res.Error.Message)
	}
	return res.Data, nil
}

func errLocal(code, message string) error { return &codeMessage{code: code, message: message} }

type codeMessage struct{ code, message string }

func (e *codeMessage) Error() string { return e.code + ": " + e.message }

// TestLocalInterleavedProjects tracks two independent projects whose data
// directories alternate in the process: every entry re-points the GitSocial
// cache and re-syncs, so a write made to the same repository under another
// cache (simulating another process) becomes visible to the next read.
func TestLocalInterleavedProjects(t *testing.T) {
	pa, dataDirA := newLocalProject(t, nil)
	pb, dataDirB := newLocalProject(t, nil)
	pa.Name, pb.Name = "A", "B"
	ctx := context.Background()

	ha := openHost(t, pa, dataDirA)
	hb := openHost(t, pb, dataDirB)

	issueA, err := ha.Create(ctx, "Issue in A", "body", "req-a")
	if err != nil {
		t.Fatalf("A Create: %v", err)
	}
	issueB, err := hb.Create(ctx, "Issue in B", "body", "req-b")
	if err != nil {
		t.Fatalf("B Create: %v", err)
	}

	// A second host over the same repository A but a different cache writes
	// an issue the way an independent process would.
	ha2 := openHost(t, pa, filepath.Join(filepath.Dir(dataDirA), "data-a2"))
	external, err := ha2.Create(ctx, "External issue in A", "body", "req-a2")
	if err != nil {
		t.Fatalf("A2 Create: %v", err)
	}

	// Back to B: its own cache and facts only.
	listB, err := hb.List(ctx)
	if err != nil {
		t.Fatalf("B List: %v", err)
	}
	if len(listB) != 1 || listB[0].ID != issueB.ID {
		t.Fatalf("B List after interleaving = %+v, want only %q", listB, issueB.ID)
	}

	// Back to A: the entry re-syncs and now sees the external write.
	listA, err := ha.List(ctx)
	if err != nil {
		t.Fatalf("A List: %v", err)
	}
	ids := map[string]bool{}
	for _, issue := range listA {
		ids[issue.ID] = true
	}
	if !ids[issueA.ID] || !ids[external.ID] {
		t.Fatalf("A List after interleaving = %+v, want %q and external %q", listA, issueA.ID, external.ID)
	}
}

// TestLocalPublishReviewMergeClose walks the full offline loop:
// create -> publish PR -> independent review -> merge -> close, and asserts
// the merge is a fast-forward, the worktree stays clean, the issue stays
// open after merge, and the recorded PR reads back as merged.
func TestLocalPublishReviewMergeClose(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	issue, err := h.Create(ctx, "Fix the login bug", "steps", "req-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	base, err := h.Base(ctx)
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	branch := "worker/fix-login"
	head := commitOnBranch(t, p.Path, branch, "fix.txt", "fixed")

	if pr := mustLookup(t, h, ctx, issue.ID, branch); pr.ID != "" || pr.Branch != "" {
		t.Fatalf("Lookup before publish = %+v, want an empty PR", pr)
	}

	pr, err := h.Publish(ctx, issue, branch, head, base, "fix the login bug")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if pr.ID == "" || pr.Branch != branch || pr.Head != head || pr.Base != base || pr.Merged || pr.Closed {
		t.Fatalf("published PR = %+v", pr)
	}
	if strings.Contains(pr.ID, "local:") || len(pr.ID) < 12 {
		t.Fatalf("PR ID %q is not a bare native hash", pr.ID)
	}

	// Publishing the same candidate again returns the recorded PR.
	prAgain, err := h.Publish(ctx, issue, branch, head, base, "fix the login bug")
	if err != nil {
		t.Fatalf("Publish again: %v", err)
	}
	if prAgain.ID != pr.ID {
		t.Fatalf("idempotent Publish returned %q, want %q", prAgain.ID, pr.ID)
	}

	if got := mustLookup(t, h, ctx, issue.ID, branch); got.ID != pr.ID || got.Head != head || got.Base != base {
		t.Fatalf("Lookup after publish = %+v, want PR %q at head %s", got, pr.ID, head)
	}
	if got := mustLookup(t, h, ctx, issue.ID, "worker/other"); got.ID != "" {
		t.Fatalf("Lookup of another branch = %+v, want an empty PR", got)
	}

	if err := h.RecordReview(ctx, pr, protocol.Review{Decision: "approve", Message: "verified", Head: head, Base: base, Digest: "d1"}); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	// The same review recorded again must dedupe, not duplicate.
	if err := h.RecordReview(ctx, pr, protocol.Review{Decision: "approve", Message: "verified", Head: head, Base: base, Digest: "d1"}); err != nil {
		t.Fatalf("RecordReview replay: %v", err)
	}
	if n := countFeedback(t, p, pr); n != 1 {
		t.Fatalf("feedback count after replay = %d, want exactly 1", n)
	}

	if err := h.Merge(ctx, pr); err != nil {
		t.Fatalf("Merge: %v", err)
	}

	if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != head {
		t.Fatalf("main tip after merge = %s, want the candidate %s", tip, head)
	}
	if status := gitRunT(t, p.Path, "status", "--porcelain"); status != "" {
		t.Fatalf("worktree is dirty after merge: %q", status)
	}
	merged := mustLookup(t, h, ctx, issue.ID, branch)
	if !merged.Merged || merged.Closed {
		t.Fatalf("PR after merge = %+v, want merged and not closed", merged)
	}

	// Merge only merges and records the PR; closing the issue is separate.
	stillOpen, err := h.Get(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Get after merge: %v", err)
	}
	if stillOpen.Closed {
		t.Fatal("the issue was closed by Merge; Close must stay a separate step")
	}

	if err := h.Close(ctx, issue.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if done, err := h.Get(ctx, issue.ID); err != nil || !done.Closed {
		t.Fatalf("issue after Close: %+v, %v", done, err)
	}
}

func countComments(t *testing.T, p protocol.Project, pr protocol.PR) int {
	t.Helper()
	ws := gsgitmsg.ReadWorkspace(p.Path)
	res := gsreview.GetCommentsByKey(gsprotocol.CommitKey{RepoURL: ws.RepoURL, Hash: gsprotocol.RefHash(pr.ID)}, pr.ID)
	if !res.Success {
		t.Fatalf("GetCommentsByKey: %s: %s", res.Error.Code, res.Error.Message)
	}
	return len(res.Data)
}

func countFeedback(t *testing.T, p protocol.Project, pr protocol.PR) int {
	t.Helper()
	ws := gsgitmsg.ReadWorkspace(p.Path)
	res := gsreview.GetFeedbackForPR(ws, gsprotocol.CommitKey{RepoURL: ws.RepoURL, Hash: gsprotocol.RefHash(pr.ID)})
	if !res.Success {
		t.Fatalf("GetFeedbackForPR: %s: %s", res.Error.Code, res.Error.Message)
	}
	return len(res.Data)
}

// TestLocalReviewRecorded pins the read-only duplicate check: approve and
// changes-requested both count, content and identity must match, a replay
// dedupes, and a mis-bound review is refused.
func TestLocalReviewRecorded(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishOnly(t, p, dataDir)
	ctx := context.Background()

	approve := protocol.Review{Decision: "approve", Message: "verified", Head: pr.Head, Base: pr.Base, Digest: "d1"}
	recorded, err := h.(interface {
		ReviewRecorded(context.Context, protocol.PR, protocol.Review) (bool, error)
	}).ReviewRecorded(ctx, pr, approve)
	if err != nil {
		t.Fatalf("ReviewRecorded before recording: %v", err)
	}
	if recorded {
		t.Fatal("ReviewRecorded reports a review nobody recorded")
	}
	if err := h.RecordReview(ctx, pr, approve); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	recorded, err = h.(interface {
		ReviewRecorded(context.Context, protocol.PR, protocol.Review) (bool, error)
	}).ReviewRecorded(ctx, pr, approve)
	if err != nil || !recorded {
		t.Fatalf("ReviewRecorded after recording = %v, %v; want true", recorded, err)
	}

	// A different digest is a different review, not a duplicate.
	other := approve
	other.Digest = "d2"
	if recorded, err := h.(interface {
		ReviewRecorded(context.Context, protocol.PR, protocol.Review) (bool, error)
	}).ReviewRecorded(ctx, pr, other); err != nil || recorded {
		t.Fatalf("ReviewRecorded of a different digest = %v, %v; want false", recorded, err)
	}

	// A review bound to another candidate is a caller bug, refused.
	misbound := approve
	misbound.Head = strings.Repeat("a", 40)
	if _, err := h.(interface {
		ReviewRecorded(context.Context, protocol.PR, protocol.Review) (bool, error)
	}).ReviewRecorded(ctx, pr, misbound); err == nil {
		t.Fatal("ReviewRecorded accepted a review bound to another head")
	}
	if err := h.RecordReview(ctx, pr, misbound); err == nil {
		t.Fatal("RecordReview accepted a review bound to another head")
	}

	// Changes-requested is recorded and detected the same way.
	changes := protocol.Review{Decision: "changes", Message: "add tests", Head: pr.Head, Base: pr.Base, Digest: "d3"}
	if err := h.RecordReview(ctx, pr, changes); err != nil {
		t.Fatalf("RecordReview(changes): %v", err)
	}
	if recorded, err := h.(interface {
		ReviewRecorded(context.Context, protocol.PR, protocol.Review) (bool, error)
	}).ReviewRecorded(ctx, pr, changes); err != nil || !recorded {
		t.Fatalf("ReviewRecorded(changes) = %v, %v; want true", recorded, err)
	}
	if n := countFeedback(t, p, pr); n != 2 {
		t.Fatalf("feedback count = %d, want approve and changes only", n)
	}
}

// TestLocalWaitReviewDedupes records a wait review as a comment and proves
// the replay is deduped through ReviewRecorded.
func TestLocalWaitReviewDedupes(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishOnly(t, p, dataDir)
	ctx := context.Background()
	wait := protocol.Review{Decision: "wait", Message: "need perf numbers", Head: pr.Head, Base: pr.Base, Digest: "w1"}
	if err := h.RecordReview(ctx, pr, wait); err != nil {
		t.Fatalf("RecordReview(wait): %v", err)
	}
	recorder := h.(interface {
		ReviewRecorded(context.Context, protocol.PR, protocol.Review) (bool, error)
	})
	recorded, err := recorder.ReviewRecorded(ctx, pr, wait)
	if err != nil || !recorded {
		t.Fatalf("ReviewRecorded(wait) = %v, %v; want true", recorded, err)
	}
	if err := h.RecordReview(ctx, pr, wait); err != nil {
		t.Fatalf("RecordReview(wait) replay: %v", err)
	}
	if posts := countComments(t, p, pr); posts != 1 {
		t.Fatalf("wait comment count = %d, want exactly 1", posts)
	}
}

// TestLocalMergeGuards pins the approval bindings: a moved candidate, an
// advanced baseline and a dirty worktree each refuse the merge and leave the
// baseline unchanged. The server never executes project checks; a marker
// command configured as a check must leave no trace.
func TestLocalMergeGuards(t *testing.T) {
	t.Run("head moved after review", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, issue, pr, base := publishApproved(t, p, dataDir)
		ctx := context.Background()
		commitOnBranch(t, p.Path, pr.Branch, "extra.txt", "late change")
		if err := h.Merge(ctx, pr); err == nil {
			t.Fatal("Merge of a moved candidate succeeded, want an error")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main tip after refused merge = %s, want %s", tip, base)
		}
		if got := mustLookup(t, h, ctx, issue.ID, pr.Branch); got.Merged {
			t.Fatalf("PR after refused merge = %+v, want not merged", got)
		}
	})

	t.Run("baseline advanced after review", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		gitRunT(t, p.Path, "switch", "main")
		gitRunT(t, p.Path, "commit", "--allow-empty", "-m", "unrelated advance")
		if err := h.Merge(context.Background(), pr); err == nil {
			t.Fatal("Merge onto an advanced baseline succeeded, want an error")
		} else if !errors.Is(err, protocol.ErrBaseChanged) {
			t.Fatal("expected branch advance", err)
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip == base {
			t.Fatal("main did not advance, fixture is broken")
		}
	})

	t.Run("dirty worktree", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		gitRunT(t, p.Path, "switch", "main")
		if err := os.WriteFile(filepath.Join(p.Path, "scratch.txt"), []byte("wip"), 0o644); err != nil {
			t.Fatalf("dirty the worktree: %v", err)
		}
		if err := h.Merge(context.Background(), pr); err == nil {
			t.Fatal("Merge on a dirty worktree succeeded, want an error")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main tip after refused merge = %s, want %s", tip, base)
		}
	})

	// The server must not execute project checks: the Worker ran them. A
	// marker command configured as a check must run nowhere and the merge
	// must still proceed.
	t.Run("server does not run checks", func(t *testing.T) {
		p, dataDir := newLocalProject(t, [][]string{{"touch", "clickvibe-ran-checks"}})
		h, _, pr, _ := publishApproved(t, p, dataDir)
		gitRunT(t, p.Path, "switch", "main")
		if err := h.Merge(context.Background(), pr); err != nil {
			t.Fatalf("Merge: %v", err)
		}
		if _, err := os.Stat(filepath.Join(p.Path, "clickvibe-ran-checks")); err == nil {
			t.Fatal("project check was executed in the project worktree")
		}
		if out := gitRunT(t, p.Path, "ls-tree", "--name-only", "refs/heads/main"); strings.Contains(out, "clickvibe-ran-checks") {
			t.Fatal("project check left a marker in the merged tree")
		}
	})
}

// TestLocalMergeRetroactiveRecord covers the lost merge-record path: Git
// already fast-forwarded the baseline, but the PR record was never updated.
// Merge must read the Git state, record the PR as merged, and not merge again.
func TestLocalMergeRetroactiveRecord(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, issue, pr, _ := publishApproved(t, p, dataDir)
	ctx := context.Background()
	gitRunT(t, p.Path, "update-ref", "refs/heads/main", pr.Head)
	if err := h.Merge(ctx, pr); err != nil {
		t.Fatalf("Merge after an already-merged baseline: %v", err)
	}
	if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != pr.Head {
		t.Fatalf("main tip = %s, want %s", tip, pr.Head)
	}
	merged := mustLookup(t, h, ctx, issue.ID, pr.Branch)
	if !merged.Merged {
		t.Fatalf("PR after retroactive record = %+v, want merged", merged)
	}
}

// fakeID returns a well-formed but unknown commit-style hash for forged
// caller copies.
func fakeID() string { return strings.Repeat("beef", 10) }

// closeExternalPR closes the recorded pull request the way an outside tool
// would, bypassing the host and its cache: it re-points the process-global
// GitSocial cache, so the host must re-sync to see the state.
func closeExternalPR(t *testing.T, p protocol.Project, pr protocol.PR) {
	t.Helper()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	closed := gsreview.PRStateClosed
	res := gsreview.UpdatePR(gsgitmsg.ReadWorkspace(p.Path), pr.ID, gsreview.UpdatePROptions{State: &closed})
	if !res.Success {
		t.Fatalf("external UpdatePR: %s: %s", res.Error.Code, res.Error.Message)
	}
}

// reviewBranchCommits counts the commits on the review message branch, so a
// test can prove a step recorded nothing new.
func reviewBranchCommits(t *testing.T, repo string) string {
	t.Helper()
	return gitRunT(t, repo, "rev-list", "--count", "refs/heads/gitmsg/review")
}

// TestLocalMergeRefusesForeignPR pins the identity gate: before any Git
// write, Merge reads the recorded pull request back from the review branch
// and refuses an unknown ID, a wrong branch, a wrong head, a wrong baseline,
// a closed PR, and a record of another candidate.
func TestLocalMergeRefusesForeignPR(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown id", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		forged := pr
		forged.ID = fakeID()
		if err := h.Merge(ctx, forged); err == nil {
			t.Fatal("Merge accepted an unknown PR ID")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main moved to %s despite the refusal, want %s", tip, base)
		}
	})

	t.Run("wrong branch", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		forged := pr
		forged.Branch = "worker/other"
		if err := h.Merge(ctx, forged); err == nil {
			t.Fatal("Merge accepted a PR claiming another branch")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main moved to %s despite the refusal, want %s", tip, base)
		}
	})

	t.Run("wrong head", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		other := commitOnBranch(t, p.Path, "worker/other", "other.txt", "other")
		forged := pr
		forged.Head = other
		if err := h.Merge(ctx, forged); err == nil {
			t.Fatal("Merge accepted a PR claiming another head")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main moved to %s despite the refusal, want %s", tip, base)
		}
	})

	t.Run("wrong baseline", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		forged := pr
		forged.Base = fakeID()
		if err := h.Merge(ctx, forged); err == nil {
			t.Fatal("Merge accepted a PR claiming another baseline")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main moved to %s despite the refusal, want %s", tip, base)
		}
	})

	t.Run("closed", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, base := publishApproved(t, p, dataDir)
		closeExternalPR(t, p, pr)
		if err := h.Merge(ctx, pr); err == nil {
			t.Fatal("Merge accepted a closed PR")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != base {
			t.Fatalf("main moved to %s despite the refusal, want %s", tip, base)
		}
	})

	t.Run("another candidate", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, _ := publishApproved(t, p, dataDir)
		other := commitOnBranch(t, p.Path, "worker/other", "other.txt", "other")
		claim := protocol.PR{ID: pr.ID, Branch: "worker/other", Head: other, Base: pr.Base}
		if err := h.Merge(ctx, claim); err == nil {
			t.Fatal("Merge accepted a PR whose record points at another candidate")
		}
		if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != pr.Base {
			t.Fatalf("main moved to %s despite the refusal, want %s", tip, pr.Base)
		}
	})
}

// TestLocalRecordReviewRefusesForeignPR pins the identity gate of the
// review record: an unknown ID, a wrong branch and a closed PR are refused
// before any review message is written.
func TestLocalRecordReviewRefusesForeignPR(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown id", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, _ := publishOnly(t, p, dataDir)
		forged := pr
		forged.ID = fakeID()
		v := protocol.Review{Decision: "approve", Message: "ok", Head: pr.Head, Base: pr.Base}
		if err := h.RecordReview(ctx, forged, v); err == nil {
			t.Fatal("RecordReview accepted an unknown PR ID")
		}
		if n := countFeedback(t, p, pr); n != 0 {
			t.Fatalf("feedback count after refused review = %d, want 0", n)
		}
	})

	t.Run("wrong branch", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, _ := publishOnly(t, p, dataDir)
		forged := pr
		forged.Branch = "worker/other"
		v := protocol.Review{Decision: "approve", Message: "ok", Head: pr.Head, Base: pr.Base}
		if err := h.RecordReview(ctx, forged, v); err == nil {
			t.Fatal("RecordReview accepted a PR claiming another branch")
		}
		if n := countFeedback(t, p, pr); n != 0 {
			t.Fatalf("feedback count after refused review = %d, want 0", n)
		}
	})

	t.Run("closed", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, _, pr, _ := publishOnly(t, p, dataDir)
		closeExternalPR(t, p, pr)
		v := protocol.Review{Decision: "approve", Message: "ok", Head: pr.Head, Base: pr.Base}
		if err := h.RecordReview(ctx, pr, v); err == nil {
			t.Fatal("RecordReview accepted a closed PR")
		}
	})
}

// TestLocalMergeAlreadyRecordedMergedSkipsWrite covers the replayed merge:
// once the PR is recorded merged and the baseline contains the candidate,
// a repeated Merge succeeds without writing anything new.
func TestLocalMergeAlreadyRecordedMergedSkipsWrite(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishApproved(t, p, dataDir)
	ctx := context.Background()
	if err := h.Merge(ctx, pr); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	before := reviewBranchCommits(t, p.Path)
	if err := h.Merge(ctx, pr); err != nil {
		t.Fatalf("replayed Merge of a recorded merged PR: %v", err)
	}
	if after := reviewBranchCommits(t, p.Path); after != before {
		t.Fatalf("replayed Merge wrote review commits (%s -> %s), want none", before, after)
	}
	if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != pr.Head {
		t.Fatalf("main tip after replayed merge = %s, want %s", tip, pr.Head)
	}
}

// TestLocalPublishGuards pins the publish reconciliation: an empty baseline
// is refused, a retry against the recorded candidate verifies the recorded
// branch and baseline, and a closed record is refused.
func TestLocalPublishGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("advanced before publish", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h := openHost(t, p, dataDir)
		i, err := h.Create(ctx, "task", "description", "request")
		if err != nil {
			t.Fatal(err)
		}
		base := gitRevParse(t, p.Path, "main")
		head := commitOnBranch(t, p.Path, "task", "change.txt", "task")
		gitRunT(t, p.Path, "switch", "main")
		gitRunT(t, p.Path, "commit", "--allow-empty", "-m", "advance")
		if _, err := h.Publish(ctx, i, "task", head, base, "summary"); !errors.Is(err, protocol.ErrBaseChanged) {
			t.Fatal("expected target advance before write", err)
		}
		if pr := mustLookup(t, h, ctx, i.ID, "task"); pr.ID != "" {
			t.Fatal("unexpected PR", pr)
		}
	})

	t.Run("empty baseline", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, issue, pr, _ := publishOnly(t, p, dataDir)
		if _, err := h.Publish(ctx, issue, pr.Branch, pr.Head, "", "s"); err == nil {
			t.Fatal("Publish accepted an empty baseline")
		}
	})

	t.Run("wrong baseline on retry", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, issue, pr, _ := publishOnly(t, p, dataDir)
		if _, err := h.Publish(ctx, issue, pr.Branch, pr.Head, fakeID(), "s"); err == nil {
			t.Fatal("Publish retry accepted a baseline the record does not carry")
		}
	})

	t.Run("closed", func(t *testing.T) {
		p, dataDir := newLocalProject(t, nil)
		h, issue, pr, base := publishOnly(t, p, dataDir)
		closeExternalPR(t, p, pr)
		if _, err := h.Publish(ctx, issue, pr.Branch, pr.Head, base, "s"); err == nil {
			t.Fatal("Publish accepted a closed PR")
		}
	})
}

// TestLocalMergeOffCheckedOutBranch merges while the project worktree is not
// on the base branch: the fast-forward goes through a compare-and-swap ref
// update and no worktree moves.
func TestLocalMergeOffCheckedOutBranch(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishApproved(t, p, dataDir)
	gitRunT(t, p.Path, "switch", "-C", "observer")
	before := gitRevParse(t, p.Path, "HEAD")
	if err := h.Merge(context.Background(), pr); err != nil {
		t.Fatalf("Merge off the checked-out base: %v", err)
	}
	if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != pr.Head {
		t.Fatalf("main tip after merge = %s, want %s", tip, pr.Head)
	}
	if now := gitRevParse(t, p.Path, "HEAD"); now != before {
		t.Fatalf("HEAD moved from %s to %s during a ref-only merge", before, now)
	}
	if status := gitRunT(t, p.Path, "status", "--porcelain"); status != "" {
		t.Fatalf("worktree is dirty after merge: %q", status)
	}
}

// TestLocalMergeRefusesBaseCheckedOutElsewhere refuses a ref-only merge when
// the base branch is checked out in a worktree the host does not own: moving
// the ref would leave that worktree stale, which counts as dirtying it.
func TestLocalMergeRefusesBaseCheckedOutElsewhere(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishApproved(t, p, dataDir)
	gitRunT(t, p.Path, "switch", "--detach", "main")
	other := filepath.Join(filepath.Dir(p.Path), "wt-main")
	gitRunT(t, p.Path, "worktree", "add", other, "main")
	if err := h.Merge(context.Background(), pr); err == nil {
		t.Fatal("Merge with the base checked out in another worktree succeeded, want a refusal")
	}
	if tip := gitRevParse(t, p.Path, "refs/heads/main"); tip != pr.Base {
		t.Fatalf("main moved despite the refusal: %s", tip)
	}
	if status := gitRunT(t, other, "status", "--porcelain"); status != "" {
		t.Fatalf("the other worktree got dirty: %q", status)
	}
}

func TestLocalBranchValidation(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h, _, pr, _ := publishApproved(t, p, dataDir)
	ctx := context.Background()

	base, err := h.Base(ctx)
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	if err := h.Merge(ctx, protocol.PR{ID: pr.ID, Branch: p.Base, Head: pr.Head, Base: base}); err == nil {
		t.Fatal("Merge accepted the base branch as its own candidate")
	}
	if err := h.Merge(ctx, protocol.PR{ID: pr.ID, Branch: "", Head: pr.Head, Base: base}); err == nil {
		t.Fatal("Merge accepted an empty candidate branch")
	}
	issue, err := h.Create(ctx, "t", "b", "req-bv")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, err = h.Publish(ctx, issue, p.Base, pr.Head, base, "s")
	if err == nil {
		t.Fatal("Publish accepted the base branch as a candidate branch")
	}
	_, err = h.Publish(ctx, issue, "worker/x", "", base, "s")
	if err == nil {
		t.Fatal("Publish accepted an empty head")
	}
}

func TestLocalContextCancellation(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Create(ctx, "x", "y", "req-1"); err == nil {
		t.Fatal("Create on a cancelled context succeeded")
	}
	if _, err := h.List(ctx); err == nil {
		t.Fatal("List on a cancelled context succeeded")
	}
}

// TestLocalCacheRebuild clears the GitSocial cache entirely and reopens the
// host on a fresh data directory: every business fact must rebuild from Git
// alone, with no origin and no network.
func TestLocalCacheRebuild(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	h := openHost(t, p, dataDir)
	ctx := context.Background()

	issue, err := h.Create(ctx, "Fix the login bug", "steps", "req-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	base, err := h.Base(ctx)
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	branch := "worker/fix-login"
	head := commitOnBranch(t, p.Path, branch, "fix.txt", "fixed")
	pr, err := h.Publish(ctx, issue, branch, head, base, "fix the login bug")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := h.RecordReview(ctx, pr, protocol.Review{Decision: "approve", Message: "ok", Head: head, Base: base}); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	if err := h.Merge(ctx, pr); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if err := h.Close(ctx, issue.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Drop the whole cache: reopen on an empty data directory.
	freshData := filepath.Join(filepath.Dir(dataDir), "data-rebuilt")
	reopened := openHost(t, p, freshData)

	list, err := reopened.List(ctx)
	if err != nil {
		t.Fatalf("List after rebuild: %v", err)
	}
	if len(list) != 1 || list[0].ID != issue.ID || !list[0].Closed {
		t.Fatalf("List after rebuild = %+v, want closed issue %q", list, issue.ID)
	}
	got, err := reopened.Get(ctx, issue.ID)
	if err != nil || got.Title != "Fix the login bug" {
		t.Fatalf("Get after rebuild = %+v, %v", got, err)
	}
	if again, err := reopened.Create(ctx, "Fix the login bug", "steps", "req-1"); err != nil || again.ID != issue.ID {
		t.Fatalf("idempotent Create after rebuild = %+v, %v", again, err)
	}
	merged := mustLookup(t, reopened, ctx, issue.ID, branch)
	if !merged.Merged || merged.Head != head {
		t.Fatalf("Lookup after rebuild = %+v, want the merged PR at %s", merged, head)
	}
}

func publishOnly(t *testing.T, p protocol.Project, dataDir string) (protocol.Host, protocol.Issue, protocol.PR, string) {
	t.Helper()
	h := openHost(t, p, dataDir)
	ctx := context.Background()
	issue, err := h.Create(ctx, "Fix the login bug", "steps", "req-"+strings.ReplaceAll(t.Name(), "/", "-"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	base, err := h.Base(ctx)
	if err != nil {
		t.Fatalf("Base: %v", err)
	}
	branch := "worker/fix-login"
	head := commitOnBranch(t, p.Path, branch, "fix.txt", "fixed")
	pr, err := h.Publish(ctx, issue, branch, head, base, "fix the login bug")
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	return h, issue, pr, base
}

func publishApproved(t *testing.T, p protocol.Project, dataDir string) (protocol.Host, protocol.Issue, protocol.PR, string) {
	t.Helper()
	h, issue, pr, _ := publishOnly(t, p, dataDir)
	if err := h.RecordReview(context.Background(), pr, protocol.Review{Decision: "approve", Message: "ok", Head: pr.Head, Base: pr.Base}); err != nil {
		t.Fatalf("RecordReview: %v", err)
	}
	return h, issue, pr, pr.Base
}

func mustLookup(t *testing.T, h protocol.Host, ctx context.Context, issueID, branch string) protocol.PR {
	t.Helper()
	pr, err := h.Lookup(ctx, issueID, branch)
	if err != nil {
		t.Fatalf("Lookup(%s, %s): %v", issueID, branch, err)
	}
	return pr
}
