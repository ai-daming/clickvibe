package integration

// End-to-end regression for the review-blocking case in #689: a claim
// starts under requirement A, the platform edits the issue to B while that
// same Team still owns the claim, the Team observes and adopts B through
// the normal Issue read channel, integrates a candidate for B, and is
// interrupted before review. The Server must accept that saved progress;
// the next Runner claims the real B candidate and confirmed version while
// the formal task branch and target stay untouched.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDevProgressSavesCandidateAfterRequirementChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	project := repo(t)
	archive := t.TempDir()
	desk, host := open(t, project, archive)
	editor, ok := host.(p.BodyEditor)
	if !ok {
		t.Fatal("local host cannot edit issue bodies")
	}
	const requirementA = "implement feature.txt for requirement A"
	const requirementB = "implement feature.txt for requirement B"
	issueA, err := desk.Create(ctx, project.Name, "progress after edited requirement", requirementA, "devprogress-revised")
	if err != nil {
		t.Fatal(err)
	}
	digestA := p.Digest(issueA)
	mainBefore := git(t, project.Path, "rev-parse", "main")
	httpd, uploads := serveCaptureProgress(t, desk)
	defer httpd.Close()

	// Coordinate the platform edit deterministically over HTTP (the model
	// sandbox only reaches the network and its own TMPDIR): the Lead's first
	// turn proves the Team claimed A, then waits for the test to edit the
	// issue and release it before assigning the worker for B.
	claimedA := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/claimed" {
			http.NotFound(w, r)
			return
		}
		select {
		case claimedA <- struct{}{}:
		default:
		}
		select {
		case <-releaseA:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer gate.Close()
	const interruptMarker = "fixture interrupted after integration"
	leadPre := fmt.Sprintf(`
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 24; }
if [ -f "$TMPDIR/assigned" ]; then
  if [ -f "$TMPDIR/integrated" ]; then
    # The hand-back integrate finished: record the real candidate and
    # interrupt before checks and Reviewer.
    git rev-parse HEAD > "$TMPDIR/integrated" || exit 24
    echo '%s' >&2
    exit 25
  fi
  if [ -f "$TMPDIR/waited" ]; then
    touch "$TMPDIR/integrated"
    call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"cv_integrate","arguments":{}}}' || exit 24
    exit 0
  fi
  touch "$TMPDIR/waited"
  call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_wait","arguments":{}}}'
  exit $?
fi
if [ ! -f "$TMPDIR/held" ]; then
  touch "$TMPDIR/held"
  curl -fsS --noproxy '*' -X POST %s/claimed >/dev/null || exit 31
  echo 'I finished this turn.'
  exit 0
fi
touch "$TMPDIR/assigned"
call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"implement requirement B"}]}}}' || exit 24
echo 'I finished this turn.'
exit 0
`, interruptMarker, fmt.Sprintf("%q", gate.URL))

	oldRuntime := t.TempDir()
	cfg := node.Config{Server: httpd.URL, Runtime: oldRuntime, Capacity: 1, PollSeconds: 1,
		Models: reviewRunnerModels(t, t.TempDir(), leadPre, "printf requirement-b > feature.txt\n", "unexpected approval")}
	oldCap := &progressTeamCapture{}
	oldCtx, cancelOld := context.WithCancel(ctx)
	defer cancelOld()
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- node.Serve(oldCtx, cfg, "secret", "", true, oldCap.run)
	}()

	select {
	case <-claimedA:
	case err := <-oldDone:
		t.Fatalf("old Runner ended before the claim waited for the edit: %v", err)
	case <-time.After(45 * time.Second):
		t.Fatal("old Runner never reached its first Lead turn under requirement A")
	}
	issueB, err := editor.UpdateBody(ctx, issueA.ID, issueA.Title, requirementB)
	if err != nil {
		t.Fatal(err)
	}
	digestB := p.Digest(issueB)
	if digestB == digestA {
		t.Fatalf("requirement edit did not change the digest: %q", digestB)
	}
	close(releaseA)

	var oldErr error
	select {
	case oldErr = <-oldDone:
	case <-time.After(75 * time.Second):
		cancelOld()
		t.Fatal("old Runner did not stop after integrating the B candidate")
	}
	oldCap.saver(t)
	oldJob := oldCap.last(t)
	if oldJob.Digest != digestA {
		t.Fatalf("claim Digest = %s, want the claimed A digest %s", oldJob.Digest, digestA)
	}
	candidate := readLeadFile(t, oldRuntime, oldJob.Claim, "integrated")
	if !p.GitOID(candidate) || candidate == oldJob.Base {
		t.Fatalf("Lead did not integrate a candidate: %q", candidate)
	}
	if err := os.RemoveAll(oldRuntime); err != nil {
		t.Fatal(err)
	}

	got := uploads()
	if len(got) != 1 {
		t.Fatalf("captured %d progress uploads, want exactly the one save", len(got))
	}
	if got[0].upload.Progress.Digest != digestB {
		t.Fatalf("uploaded progress Digest = %s, want the adopted B digest %s",
			got[0].upload.Progress.Digest, digestB)
	}
	if got[0].status != http.StatusOK {
		t.Fatalf("progress upload of the B-adopted candidate answered %d, want 200: the Server refused the version the same claim observed",
			got[0].status)
	}
	ref := devProgressIssueRef(t, issueA.ID)
	tip, meta := devProgressTip(t, project, issueA.ID)
	devProgressSources(t, project, oldJob.Base, candidate, meta.Sources)
	if meta.Candidate != candidate || meta.Base != oldJob.Base || meta.Digest != digestB {
		t.Fatalf("progress metadata = %+v, want Candidate=%s Base=%s Digest=%s",
			meta, candidate, oldJob.Base, digestB)
	}
	assertProgressUpload(t, got[0], ref, candidate, oldJob.Base, digestB, tip, "")
	assertFormalUntouched(t, project, oldJob.Branch, candidate)
	if after := git(t, project.Path, "rev-parse", "main"); after != mainBefore {
		t.Fatalf("target branch moved from %s to %s while progress was saved", mainBefore, after)
	}

	resumeAfterInterrupt(t, desk, ctx, project, issueA.ID, interruptMarker, oldErr)
	const resumedMarker = "fixture verified the B candidate and version from saved progress"
	check := `test "$(cat feature.txt)" = requirement-b && test "$(git rev-parse HEAD)" = ` + candidate +
		` && git rev-parse HEAD > "$TMPDIR/resumed-head"`
	newRuntime := t.TempDir()
	newCap := &reviewJobCapture{}
	cfg.Runtime = newRuntime
	cfg.Models = resumeCheckModels(t, t.TempDir(), check, resumedMarker)
	err = node.Serve(ctx, cfg, "secret", "", true, newCap.run)
	job := newCap.last(t)
	if job.Head != "" || job.Base != oldJob.Base || job.Digest != digestB {
		t.Fatalf("resumed claim = Head:%q Base:%s Digest:%s, want empty Head, Base=%s, Digest=%s; Runner: %v",
			job.Head, job.Base, job.Digest, oldJob.Base, digestB, err)
	}
	assertJobProgress(t, job, ref, candidate, oldJob.Base, digestB, tip)
	if err == nil || !strings.Contains(err.Error(), resumedMarker) {
		t.Fatalf("new Team did not resume from the saved B candidate: %v", err)
	}
	if head := readLeadFile(t, newRuntime, job.Claim, "resumed-head"); head != candidate {
		t.Fatalf("resumed Lead workspace HEAD = %s, want the saved B candidate %s", head, candidate)
	}
	assertFormalUntouched(t, project, oldJob.Branch, candidate)
	if after := git(t, project.Path, "rev-parse", "main"); after != mainBefore {
		t.Fatalf("target branch moved from %s to %s during resumption", mainBefore, after)
	}
	if tip2, _ := devProgressTip(t, project, issueA.ID); tip2 != tip {
		t.Fatalf("resumption moved the progress ref to %s, want %s untouched", tip2, tip)
	}
	if got := uploads(); len(got) != 1 {
		t.Fatalf("resumption uploaded progress %d more times without a new integration", len(got)-1)
	}
}
