package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

const (
	reviewTestHead  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reviewTestOther = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	reviewTestBase  = "cccccccccccccccccccccccccccccccccccccccc"
	reviewTestMark  = "<!-- audit:test -->"
	reviewTestPath  = "repos/acme/project/pulls/17"
)

type reviewGHStep struct {
	args, response, stderr string
	timeout                bool
}

func reviewTestSnapshot(head, base string) reviewGHStep {
	return reviewGHStep{
		args:     reviewTestPath + " --method GET --jq {head: {sha: .head.sha}, base: {sha: .base.sha}}",
		response: fmt.Sprintf(`{"head":{"sha":%q},"base":{"sha":%q}}`, head, base),
	}
}

func reviewTestPatch(response string) reviewGHStep {
	return reviewGHStep{args: reviewTestPath + "/files?per_page=100 --method GET", response: response}
}

func reviewTestPost(status int, response, stderr string) reviewGHStep {
	return reviewGHStep{
		args:     reviewTestPath + "/reviews --method POST --include --header Content-Type: application/json --input",
		response: fmt.Sprintf("HTTP/2.0 %d\nContent-Type: application/json\r\n\r\n%s", status, response),
		stderr:   stderr,
	}
}

func reviewTestList(page int, response string) reviewGHStep {
	return reviewGHStep{
		args:     fmt.Sprintf("%s/reviews?per_page=100&page=%d --method GET", reviewTestPath, page),
		response: response,
	}
}

func reviewTestResponse(id int, commit, state, body string) string {
	return fmt.Sprintf(`{"id":%d,"commit_id":%q,"state":%q,"body":%q,"html_url":"https://untrusted.example/review"}`, id, commit, state, body)
}

func reviewTestClient(t *testing.T, steps ...reviewGHStep) (*Client, func(int) prReviewPayload) {
	t.Helper()
	dir := t.TempDir()
	counter := filepath.Join(dir, "calls")
	t.Setenv("REVIEW_TEST_DATA", dir)
	for i, step := range steps {
		prefix := filepath.Join(dir, fmt.Sprint(i+1))
		for suffix, value := range map[string]string{".args": step.args, ".out": step.response, ".err": step.stderr} {
			if err := os.WriteFile(prefix+suffix, []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if step.timeout {
			if err := os.WriteFile(prefix+".timeout", nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	countingGH(t, counter, `[ "$1" = api ] && [ "$2" = --hostname ] && [ "$3" = github.com ] || exit 30
shift 3
step="$REVIEW_TEST_DATA/$n"
[ -f "$step.args" ] || exit 31
expected=$(cat "$step.args")
if [ "$3" = POST ]; then
    [ "$#" -eq 8 ] && [ "$6" = 'Content-Type: application/json' ] && [ "$8" != "" ] || exit 32
    [ "$1 $2 $3 $4 $5 $6 $7" = "$expected" ] || exit 33
    cat "$8" > "$step.payload" || exit 34
    printf '%s' "$8" > "$step.input.tmp" && mv "$step.input.tmp" "$step.input" || exit 34
    : > "$step.ready"
else
    [ "$*" = "$expected" ] || exit 35
fi
if [ -f "$step.timeout" ]; then exec sleep 5; fi
cat "$step.out"
if [ -s "$step.err" ]; then cat "$step.err" >&2; exit 1; fi
`)
	t.Cleanup(func() {
		if n := callCount(t, counter); n != len(steps) {
			t.Errorf("gh calls = %d, want %d", n, len(steps))
		}
	})
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	return client, func(step int) prReviewPayload {
		t.Helper()
		prefix := filepath.Join(dir, fmt.Sprint(step))
		out, err := os.ReadFile(prefix + ".payload")
		if err != nil {
			t.Fatal(err)
		}
		input, err := os.ReadFile(prefix + ".input")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(string(input)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("review payload should be cleaned up, stat error = %v", err)
		}
		var payload prReviewPayload
		if err := json.Unmarshal(out, &payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
}

func reviewTestRequest(event string) PRReviewRequest {
	return PRReviewRequest{Head: reviewTestHead, Event: event, Body: "Original verdict.", Marker: reviewTestMark}
}

func TestPublishPRReviewAnchorsOnlyProvenRightSideLines(t *testing.T) {
	const files = `[
		{"filename":"new.go","status":"renamed","previous_filename":"old.go","additions":2,"deletions":1,"patch":"@@ -5,2 +5,3 @@\n stay\n-old\n+first\n+second"},
		{"filename":"truncated.go","status":"modified","additions":2,"deletions":0,"patch":"@@ -0,0 +1,2 @@\n+visible"},
		{"filename":"removed.go","status":"removed","additions":0,"deletions":1,"patch":"@@ -1 +0,0 @@\n-gone"}
	]`
	snapshot := reviewTestSnapshot(reviewTestHead, reviewTestBase)
	client, payloadAt := reviewTestClient(t, snapshot, reviewTestPatch(files), snapshot,
		reviewTestPost(200, reviewTestResponse(71, reviewTestHead, "CHANGES_REQUESTED", reviewTestMark), ""))
	request := reviewTestRequest("REQUEST_CHANGES")
	request.Findings = []PRReviewFinding{
		{Path: "new.go", Line: 5, Body: "Context"},
		{Path: "new.go", Line: 7, Body: "Added"},
		{Path: "new.go", Line: 8, Body: "Outside"},
		{Path: "old.go", Line: 5, Body: "Old name"},
		{Path: "removed.go", Line: 1, Body: "Removed"},
		{Path: "truncated.go", Line: 1, Body: "Truncated"},
		{Body: "No path or line"},
	}
	result, err := client.PublishPRReview(t.Context(), config.Repo{Repo: "acme/project"}, 17, request)
	if err != nil || result.ID != 71 || result.Note != nil {
		t.Fatalf("review = %+v, %v", result, err)
	}
	payload := payloadAt(4)
	if payload.Commit != reviewTestHead || payload.Event != "REQUEST_CHANGES" {
		t.Fatalf("unexpected review identity: %+v", payload)
	}
	if got := payload.Comments; len(got) != 2 ||
		got[0] != (prReviewComment{"new.go", 5, "RIGHT", "Context"}) ||
		got[1] != (prReviewComment{"new.go", 7, "RIGHT", "Added"}) {
		t.Fatalf("unexpected inline findings: %+v", got)
	}
	wantBody := "Original verdict.\n\nOutside\n\nOld name\n\nRemoved\n\nTruncated\n\nNo path or line\n\n" + reviewTestMark
	if payload.Body != wantBody {
		t.Errorf("review body = %q, want %q", payload.Body, wantBody)
	}
}

func TestPublishPRReviewRevisionChanges(t *testing.T) {
	const patch = `[{"filename":"new.go","status":"added","additions":1,"deletions":0,"patch":"@@ -0,0 +1 @@\n+new"}]`
	for _, tc := range []struct {
		name, head, initial, rechecked, base, event string
		wantPatch, historical                       bool
	}{
		{"first reviewed SHA", reviewTestHead, reviewTestHead, "", "", "APPROVE", false, false},
		{"second reviewed SHA", reviewTestOther, reviewTestOther, "", "", "APPROVE", false, false},
		{"already stale", reviewTestHead, reviewTestOther, "", "", "COMMENT", false, true},
		{"head moved during lookup", reviewTestHead, reviewTestHead, reviewTestOther, reviewTestBase, "COMMENT", true, true},
		{"base moved during lookup", reviewTestHead, reviewTestHead, reviewTestHead, reviewTestOther, "APPROVE", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := reviewTestRequest("APPROVE")
			request.Head = tc.head
			request.Findings = []PRReviewFinding{{Body: "Finding without a line"}}
			steps := []reviewGHStep{reviewTestSnapshot(tc.initial, reviewTestBase)}
			if tc.wantPatch {
				request.Findings[0] = PRReviewFinding{Path: "new.go", Line: 1, Body: request.Findings[0].Body}
				steps = append(steps, reviewTestPatch(patch), reviewTestSnapshot(tc.rechecked, tc.base))
			}
			if tc.historical && !tc.wantPatch {
				request.Findings[0].Path, request.Findings[0].Line = "new.go", 1
			}
			steps = append(steps, reviewTestPost(200, reviewTestResponse(72, tc.head, prReviewEventState(tc.event), reviewTestMark), ""))
			client, payloadAt := reviewTestClient(t, steps...)
			result, err := client.PublishPRReview(t.Context(), config.Repo{Repo: "acme/project"}, 17, request)
			if err != nil || result.ID != 72 {
				t.Fatalf("review = %+v, %v", result, err)
			}
			payload := payloadAt(len(steps))
			if payload.Event != tc.event || payload.Commit != tc.head || len(payload.Comments) != 0 ||
				strings.Contains(payload.Body, prReviewHistorical) != tc.historical ||
				!strings.Contains(payload.Body, request.Findings[0].Body) {
				t.Errorf("unexpected payload: %+v", payload)
			}
		})
	}
}

func TestPublishPRReviewDowngradesOnlySpecificDenials(t *testing.T) {
	for _, tc := range []struct {
		name, event, response, stderr string
		status                        int
		fallback                      bool
	}{
		{"self approval", "APPROVE", `{"message":"Validation Failed","errors":[{"message":"Can not approve your own pull request"}]}`,
			"gh: Validation Failed (HTTP 422)", 422, true},
		{"self change request", "REQUEST_CHANGES", `{"message":"Review Can not request changes on your own pull request"}`,
			"gh: forbidden (HTTP 403)", 403, true},
		{"generic validation", "APPROVE", `{"message":"Validation Failed"}`, "gh: invalid (HTTP 422)", 422, false},
		{"generic forbidden", "APPROVE", `{"message":"Forbidden"}`, "gh: forbidden (HTTP 403)", 403, false},
		{"rate limit", "APPROVE", `{"message":"API rate limit exceeded"}`, "gh: API rate limit exceeded (HTTP 429)", 429, false},
		{"wrong verdict", "APPROVE", `{"message":"Can not request changes on your own pull request"}`,
			"gh: invalid (HTTP 422)", 422, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []reviewGHStep{reviewTestSnapshot(reviewTestHead, reviewTestBase), reviewTestPost(tc.status, tc.response, tc.stderr)}
			if tc.fallback {
				steps = append(steps, reviewTestPost(200, reviewTestResponse(73, reviewTestHead, "COMMENTED", reviewTestMark), ""))
			}
			client, payloadAt := reviewTestClient(t, steps...)
			request := reviewTestRequest(tc.event)
			request.Findings = []PRReviewFinding{{Body: "Finding"}}
			result, err := client.PublishPRReview(t.Context(), config.Repo{Repo: "acme/project"}, 17, request)
			if first := payloadAt(2); first.Event != tc.event || first.Commit != reviewTestHead {
				t.Fatalf("initial review payload = %+v", first)
			}
			if !tc.fallback {
				if err == nil || result.ID != 0 || !strings.Contains(err.Error(), fmt.Sprintf("submit PR review (HTTP %d)", tc.status)) {
					t.Fatalf("review = %+v, %v", result, err)
				}
				return
			}
			if err != nil || result.ID != 73 || result.Note == nil ||
				!strings.Contains(result.Note.Error(), "your own pull request") {
				t.Fatalf("downgraded review = %+v, %v", result, err)
			}
			second := payloadAt(3)
			if second.Event != "COMMENT" || second.Commit != reviewTestHead ||
				!strings.Contains(second.Body, request.Body) || !strings.Contains(second.Body, "Finding") ||
				!strings.Contains(second.Body, prReviewRestricted) || !hasPRReviewMarker(second.Body, reviewTestMark) {
				t.Errorf("fallback payload = %+v", second)
			}
		})
	}
}

func TestPublishPRReviewRechecksAnchorsBeforeRestrictedFallback(t *testing.T) {
	snapshot := reviewTestSnapshot(reviewTestHead, reviewTestBase)
	patch := reviewTestPatch(`[{"filename":"file.go","status":"added","additions":1,"deletions":0,"patch":"@@ -0,0 +1 @@\n+new"}]`)
	for _, tc := range []struct {
		name, event string
		recheck     []reviewGHStep
		inline      bool
	}{
		{"stable revision and diff", "REQUEST_CHANGES", []reviewGHStep{snapshot, patch, snapshot}, true},
		{"head moved", "REQUEST_CHANGES", []reviewGHStep{reviewTestSnapshot(reviewTestOther, reviewTestBase)}, false},
		{"base moved during diff read", "APPROVE", []reviewGHStep{snapshot, patch, reviewTestSnapshot(reviewTestHead, reviewTestOther)}, false},
		{"latest diff unavailable", "APPROVE", []reviewGHStep{snapshot, {args: patch.args, stderr: "gh: Forbidden (HTTP 403)"}}, false},
		{"anchor absent in latest diff", "APPROVE", []reviewGHStep{snapshot, reviewTestPatch("[]"), snapshot}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := "Can not request changes on your own pull request"
			if tc.event == "APPROVE" {
				message = "Can not approve your own pull request"
			}
			denial := reviewTestPost(422, fmt.Sprintf(`{"message":%q}`, message), "gh: "+message+" (HTTP 422)")
			accepted := reviewTestPost(200, reviewTestResponse(73, reviewTestHead, "COMMENTED", reviewTestMark), "")
			steps := []reviewGHStep{snapshot, patch, snapshot, denial}
			steps = append(steps, tc.recheck...)
			steps = append(steps, accepted)
			client, payloadAt := reviewTestClient(t, steps...)
			request := reviewTestRequest(tc.event)
			request.Findings = []PRReviewFinding{{Path: "file.go", Line: 1, Body: "Fix this line."}, {Body: "Check the docs."}}
			result, err := client.PublishPRReview(t.Context(), config.Repo{Repo: "acme/project"}, 17, request)
			if err != nil || result.ID != 73 || result.Note == nil || !strings.Contains(result.Note.Error(), message) {
				t.Fatalf("downgraded review = %+v, %v", result, err)
			}
			comment := prReviewComment{Path: "file.go", Line: 1, Side: "RIGHT", Body: "Fix this line."}
			first := payloadAt(4)
			if first.Commit != request.Head || first.Event != tc.event || len(first.Comments) != 1 || first.Comments[0] != comment {
				t.Fatalf("initial review payload = %+v", first)
			}
			fallback := payloadAt(len(steps))
			if fallback.Commit != request.Head || fallback.Event != "COMMENT" ||
				!strings.Contains(fallback.Body, request.Body) || !strings.Contains(fallback.Body, prReviewRestricted) ||
				!strings.Contains(fallback.Body, "Check the docs.") || !hasPRReviewMarker(fallback.Body, request.Marker) {
				t.Fatalf("fallback review payload = %+v", fallback)
			}
			bodyCount := strings.Count(fallback.Body, comment.Body)
			if tc.inline {
				if bodyCount != 0 || len(fallback.Comments) != 1 || fallback.Comments[0] != comment {
					t.Fatalf("fallback should retain verified inline finding: %+v", fallback)
				}
			} else if bodyCount != 1 || len(fallback.Comments) != 0 {
				t.Fatalf("fallback should carry unverified finding in the body: %+v", fallback)
			}
		})
	}
}

func TestPublishPRReviewPatchReadFailures(t *testing.T) {
	snapshot := reviewTestSnapshot(reviewTestHead, reviewTestBase)
	request := reviewTestRequest("APPROVE")
	request.Findings = []PRReviewFinding{{Path: "file.go", Line: 1, Body: "Unmapped finding"}}
	repo := config.Repo{Repo: "acme/project"}

	t.Run("failed patch read falls back to body after recheck", func(t *testing.T) {
		patch := reviewTestPatch("")
		patch.stderr = "gh: connection reset (HTTP 503)\naccess_token=fixtureReviewCredential"
		client, payloadAt := reviewTestClient(t, snapshot, patch, patch, patch, snapshot,
			reviewTestPost(200, reviewTestResponse(74, reviewTestHead, "APPROVED", reviewTestMark), ""))
		result, err := client.PublishPRReview(t.Context(), repo, 17, request)
		if err != nil || result.ID != 74 || result.Note == nil ||
			!strings.Contains(result.Note.Error(), "read PR patch for review") ||
			!strings.Contains(result.Note.Error(), "[REDACTED]") ||
			strings.Contains(result.Note.Error(), "fixtureReviewCredential") {
			t.Fatalf("review = %+v, %v", result, err)
		}
		if payload := payloadAt(6); len(payload.Comments) != 0 || !strings.Contains(payload.Body, "Unmapped finding") {
			t.Errorf("unexpected payload: %+v", payload)
		}
	})

	t.Run("invalid final HEAD stops publication", func(t *testing.T) {
		client, _ := reviewTestClient(t, snapshot, reviewTestPatch("[]"), reviewTestSnapshot("", reviewTestBase))
		result, err := client.PublishPRReview(t.Context(), repo, 17, request)
		if result.ID != 0 || err == nil || !strings.Contains(err.Error(), "recheck PR revision before submission") {
			t.Fatalf("review = %+v, %v", result, err)
		}
	})

	t.Run("historical commit rejected", func(t *testing.T) {
		client, payloadAt := reviewTestClient(t, reviewTestSnapshot(reviewTestOther, reviewTestBase),
			reviewTestPost(422, `{"message":"Commit ID is invalid"}`, "gh: Commit ID is invalid (HTTP 422)"))
		result, err := client.PublishPRReview(t.Context(), repo, 17, request)
		if result.ID != 0 || err == nil || !strings.Contains(err.Error(), "Commit ID is invalid") {
			t.Fatalf("review = %+v, %v", result, err)
		}
		if payload := payloadAt(2); payload.Commit != reviewTestHead || payload.Event != "COMMENT" {
			t.Errorf("unexpected payload: %+v", payload)
		}
	})
}

// writeKillContext serves the uncertain-write scenarios: the caller context
// starts alive, is killed by fire (triggered from the fake gh's ready
// signal), and is revived from the killed write's egress diagnostic — which
// fires synchronously before command() returns — so the reconciliation
// read-back that follows an uncertain write runs against a usable context,
// the way a caller deadline reserves budget for those reads. The reported
// deadline is far beyond the trigger, so the write is still killed by the
// trigger alone (the fake process's spawn latency never competes with a
// fixed caller budget) while the caller-deadline budget split in
// createPRReview stays exercised.
type writeKillContext struct {
	context.Context // Background: no ambient values
	mu              sync.Mutex
	done            chan struct{}
	err             error
}

func newWriteKillContext() *writeKillContext {
	return &writeKillContext{Context: context.Background(), done: make(chan struct{})}
}

// Deadline reports a horizon far beyond the trigger so the write budget
// split runs, yet the trigger alone lands the kill.
func (c *writeKillContext) Deadline() (time.Time, bool) {
	return time.Now().Add(20 * time.Second), true
}

func (c *writeKillContext) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done
}

func (c *writeKillContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// fire lands the deadline with the given cause exactly once.
func (c *writeKillContext) fire(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = cause
		close(c.done)
	}
}

// revive returns the context to its alive state after a killed phase so the
// next phase runs against a usable context.
func (c *writeKillContext) revive() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		c.err = nil
		c.done = make(chan struct{})
	}
}

func TestPublishPRReviewReconcilesUncertainWrites(t *testing.T) {
	matches := reviewTestResponse(12345678901, reviewTestHead, "COMMENTED", "body\n\n"+reviewTestMark)
	wrongMarker := reviewTestResponse(2, reviewTestHead, "COMMENTED", "body\n"+reviewTestMark+" trailing")
	wrongLine := reviewTestResponse(8, reviewTestHead, "COMMENTED", reviewTestMark+"\nsubsequent text")
	pending := reviewTestResponse(3, reviewTestHead, "PENDING", reviewTestMark)
	wrongCommit := reviewTestResponse(4, reviewTestOther, "APPROVED", reviewTestMark)
	dupe := reviewTestResponse(5, reviewTestHead, "APPROVED", reviewTestMark)
	nonmatching := strings.Join([]string{wrongMarker, wrongLine, pending, wrongCommit}, ",")
	malformed := reviewTestPost(200, `{"id":123`, "")
	unknown := reviewTestPost(503, `{"message":"unavailable"}`, "gh: connection reset (HTTP 503)\nAuthorization: Bearer fixtureReviewCredential\n")
	network := reviewGHStep{args: malformed.args, stderr: "gh: connection reset with unknown write outcome"}
	longPage := "[" + strings.TrimSuffix(strings.Repeat(wrongMarker+",", prReviewPageSize), ",") + "]"
	fullScan := make([]reviewGHStep, prReviewMaxPages)
	for i := range fullScan {
		fullScan[i] = reviewTestList(i+1, longPage)
	}
	for _, tc := range []struct {
		name, cause string
		post        reviewGHStep
		reads       []reviewGHStep
		wantID      int64
	}{
		{"malformed success", "invalid response", malformed, []reviewGHStep{reviewTestList(1, "["+matches+"]")}, 12345678901},
		{"unknown network outcome", "connection reset", network, []reviewGHStep{reviewTestList(1, "["+matches+"]")}, 12345678901},
		{"ambiguous server response with next page", "connection reset", unknown,
			[]reviewGHStep{reviewTestList(1, longPage), reviewTestList(2, "["+nonmatching+","+matches+"]")}, 12345678901},
		{"missing", "no submitted review matched", network, []reviewGHStep{reviewTestList(1, "["+nonmatching+"]")}, 0},
		{"duplicate", "multiple submitted reviews", malformed, []reviewGHStep{reviewTestList(1, "["+matches+","+dupe+"]")}, 0},
		{"bad list response", "invalid review page", unknown, []reviewGHStep{reviewTestList(1, `{"secret":"fixtureReviewCredential"}`)}, 0},
		{"page limit", "review page limit reached", unknown, fullScan, 0},
		{"no time lost to post timeout", "deadline exceeded", reviewGHStep{args: malformed.args, timeout: true},
			[]reviewGHStep{reviewTestList(1, "["+matches+"]")}, 12345678901},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []reviewGHStep{reviewTestSnapshot(reviewTestHead, reviewTestBase), tc.post}
			client, payloadAt := reviewTestClient(t, append(steps, tc.reads...)...)
			ctx := t.Context()
			if tc.post.timeout {
				// Land the deadline only once the fake gh has written the POST
				// payload and is parked in exec sleep, and revive the context
				// from the killed write's egress diagnostic so the
				// reconciliation read-back runs against a usable context (the
				// way a caller deadline reserves budget for those reads). A
				// fixed 1s budget instead raced process spawn latency, which
				// on macOS regularly outlasted it and left no payload behind.
				wkc := newWriteKillContext()
				client.OnDiagnostic = func(_ context.Context, _ Diagnostic) { wkc.revive() }
				// The marker is written after the input file is complete, so a
				// kill that lands on it can never leave the input half written
				// and turn the payload cleanup check below into a vacuum.
				fireWhenFileAppears(t, filepath.Join(os.Getenv("REVIEW_TEST_DATA"), "2.ready"),
					func() { wkc.fire(context.DeadlineExceeded) })
				ctx = wkc
			}
			result, err := client.PublishPRReview(ctx, config.Repo{Repo: "acme/project"}, 17, reviewTestRequest("COMMENT"))
			payloadAt(2)
			var diagnostic error
			switch {
			case tc.wantID == 0 && err != nil && result.ID == 0 && strings.Contains(err.Error(), "outcome is uncertain"):
				diagnostic = err
			case tc.wantID != 0 && err == nil && result.ID == tc.wantID && result.Note != nil:
				diagnostic = result.Note
			default:
				t.Fatalf("review = %+v, %v", result, err)
			}
			msg := diagnostic.Error()
			if !strings.Contains(msg, tc.cause) || strings.ContainsAny(msg, "\r\n") || strings.Contains(msg, "fixtureReviewCredential") ||
				len(msg) > 300 {
				t.Errorf("unexpected diagnostic %q", msg)
			}
			if tc.post.timeout && !errors.Is(result.Note, context.DeadlineExceeded) {
				t.Errorf("timeout cause lost context identity: %v", result.Note)
			}
		})
	}
}
func TestPRReviewPatchLines(t *testing.T) {
	tests := []struct {
		name                 string
		patch                string
		additions, deletions int
		wanted               map[int]bool
		want                 map[int]bool
	}{
		{"added and context", "@@ -1,2 +1,3 @@\n context\n+added\n context\n", 1, 0,
			map[int]bool{1: true, 2: true, 4: true}, map[int]bool{1: true, 2: true}},
		{"truncated hunk", "@@ -1,3 +1,3 @@\n context\n", 0, 0,
			map[int]bool{1: true}, nil},
		{"overlapping hunks", "@@ -1,3 +1,3 @@\n-a\n+other\n b\n c\n@@ -2,2 +2 @@\n-b\n c\n", 1, 2,
			map[int]bool{1: true}, nil},
		{"removed whole hunk", "@@ -1 +1,2 @@\n context\n+added", 2, 0, map[int]bool{1: true}, nil},
		{"multiple hunks", "@@ -1 +1,2 @@\n context\n+added\n@@ -10 +11 @@\n-old\n+new\n\\ No newline at end of file", 2, 1,
			map[int]bool{1: true, 2: true, 10: true, 11: true}, map[int]bool{1: true, 2: true, 11: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := prReviewPatchLines(tc.patch, tc.additions, tc.deletions, tc.wanted)
			if len(got) != len(tc.want) {
				t.Fatalf("prReviewPatchLines() = %v, want %v", got, tc.want)
			}
			for line := range tc.want {
				if !got[line] {
					t.Errorf("prReviewPatchLines() missing line %d, got %v, want %v", line, got, tc.want)
				}
			}
		})
	}
}

// auditReviewFixture renders one review listing row with an explicit author,
// the ownership evidence the audit review lookup verifies.
func auditReviewFixture(id int64, commit, state, login, body string) string {
	return fmt.Sprintf(`{"id":%d,"commit_id":%q,"state":%q,"body":%q,"user":{"login":%q}}`, id, commit, state, body, login)
}

// auditReviewEvidence renders one review page from rows.
func auditReviewEvidence(rows ...string) string {
	return "[" + strings.Join(rows, ",") + "]"
}

func auditReviewUserStep() reviewGHStep {
	return reviewGHStep{args: "user --method GET --jq .login", response: auditFixtureActor + "\n"}
}

// auditReviewLookup runs the audit review lookup against the sequence fake.
// The fake's cleanup asserts gh ran exactly len(steps) times.
func auditReviewLookup(t *testing.T, steps ...reviewGHStep) (AuditReviewLookup, error) {
	t.Helper()
	client, _ := reviewTestClient(t, steps...)
	return client.FindAuditReviewForReconciliation(t.Context(),
		config.Repo{Repo: "acme/project"}, 17, reviewTestHead, auditReviewMarker)
}

func TestFindAuditReviewFindsExactOwnedReviewForTheReviewedCommit(t *testing.T) {
	page := auditReviewEvidence(
		auditReviewFixture(70, reviewTestHead, "COMMENTED", "collaborator", "an unrelated review without the marker"),
		auditReviewFixture(71, reviewTestHead, "COMMENTED", auditFixtureActor, "verdict\n\n"+auditReviewMarker),
	)
	got, err := auditReviewLookup(t, reviewTestList(1, page), auditReviewUserStep())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.ID != 71 || got.State != "COMMENTED" {
		t.Fatalf("unexpected lookup evidence: %+v", got)
	}
}

func TestFindAuditReviewFindsDismissedReview(t *testing.T) {
	page := auditReviewEvidence(auditReviewFixture(72, reviewTestHead, "DISMISSED", auditFixtureActor, auditReviewMarker))
	got, err := auditReviewLookup(t, reviewTestList(1, page), auditReviewUserStep())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.ID != 72 || got.State != "DISMISSED" {
		t.Fatalf("dismissed evidence is still a conclusive match: %+v, %v", got, err)
	}
}

func TestFindAuditReviewProvesAbsenceWithoutOwnershipRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []string
	}{
		{"no reviews at all", nil},
		{"only unrelated reviews", []string{
			auditReviewFixture(2, reviewTestHead, "COMMENTED", auditFixtureActor, "body\n"+auditReviewMarker+" trailing"),
			auditReviewFixture(8, reviewTestHead, "APPROVED", "collaborator", "a milestone body without the marker\n"),
			auditReviewFixture(9, reviewTestOther, "CHANGES_REQUESTED", "collaborator", "plain review"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := auditReviewLookup(t, reviewTestList(1, auditReviewEvidence(tc.rows...)))
			if err != nil || got.Found || got.ID != 0 || got.State != "" {
				t.Fatalf("got %+v, %v; want proven absence", got, err)
			}
		})
	}
}

func TestFindAuditReviewFailsClosedOnSameMarkerEvidence(t *testing.T) {
	marker := auditReviewMarker
	for _, tc := range []struct {
		name, row string
	}{
		{"same marker bound to a different commit", auditReviewFixture(5, reviewTestOther, "COMMENTED", auditFixtureActor, marker)},
		{"same marker still pending", auditReviewFixture(3, reviewTestHead, "PENDING", auditFixtureActor, marker)},
		{"same marker with an unknown state", auditReviewFixture(6, reviewTestHead, "SUBMITTED", auditFixtureActor, marker)},
		{"same marker with a missing ID", auditReviewFixture(0, reviewTestHead, "COMMENTED", auditFixtureActor, marker)},
		{"identity-less row cannot rule out a marker", auditReviewFixture(0, reviewTestHead, "COMMENTED", "collaborator", "a plain review")},
		{"same marker on a non-trailing standalone line", auditReviewFixture(13, reviewTestHead, "COMMENTED", "collaborator", "copied milestone\n"+marker+"\nmore prose")},
		{"two reviews carry one marker", auditReviewEvidence(
			auditReviewFixture(11, reviewTestHead, "COMMENTED", auditFixtureActor, marker),
			auditReviewFixture(12, reviewTestHead, "APPROVED", auditFixtureActor, marker))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := tc.row
			if !strings.HasPrefix(page, "[") {
				page = auditReviewEvidence(page)
			}
			got, err := auditReviewLookup(t, reviewTestList(1, page))
			if got.Found || got.ID != 0 || got.State != "" {
				t.Fatalf("got %+v; want a fail-closed lookup", got)
			}
			assertAuditLookupDiagnostic(t, "audit review lookup", err)
			assertAuditMarkerNeverLeaked(t, err.Error())
			assertDefinitiveAuditEvidence(t, err)
		})
	}
}

func TestFindAuditReviewFailsClosedOnForeignOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, login string
	}{
		{"copied marker by another author", "someone-else"},
		{"match without an author", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := auditReviewEvidence(auditReviewFixture(73, reviewTestHead, "COMMENTED", tc.login, auditReviewMarker))
			got, err := auditReviewLookup(t, reviewTestList(1, page), auditReviewUserStep())
			if got.Found || got.ID != 0 || got.State != "" {
				t.Fatalf("got %+v; want a fail-closed lookup", got)
			}
			assertAuditLookupDiagnostic(t, "audit review lookup", err)
			assertAuditMarkerNeverLeaked(t, err.Error())
		})
	}
}

func TestFindAuditReviewFailsClosedOnMalformedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, response string
	}{
		{"json null envelope", `null`},
		{"json null row cannot rule out a marker", `[null]`},
		{"object instead of array", `{"id":9}`},
		{"malformed json", `[{broken`},
		{"invalid utf-8 in the page", "[" + string([]byte{0xff, 0xfe}) + "]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := auditReviewLookup(t, reviewTestList(1, tc.response))
			if got.Found || got.ID != 0 || got.State != "" {
				t.Fatalf("got %+v; want a fail-closed lookup", got)
			}
			assertAuditLookupDiagnostic(t, "audit review lookup", err)
			assertDefinitiveAuditEvidence(t, err)
		})
	}
}

func TestFindAuditReviewPaginationProof(t *testing.T) {
	unrelated := reviewTestResponse(2, reviewTestHead, "COMMENTED", "body\n"+reviewTestMark+" trailing")
	longPage := auditReviewEvidence(strings.Split(strings.TrimSuffix(strings.Repeat(unrelated+",", prReviewPageSize), ","), ",")...)
	t.Run("short page completes the scan", func(t *testing.T) {
		got, err := auditReviewLookup(t, reviewTestList(1, longPage), reviewTestList(2, "[]"))
		if err != nil || got.Found {
			t.Fatalf("got %+v, %v; want proven absence after a complete scan", got, err)
		}
	})
	t.Run("page limit reached is inconclusive", func(t *testing.T) {
		fullScan := make([]reviewGHStep, prReviewMaxPages)
		for i := range fullScan {
			fullScan[i] = reviewTestList(i+1, longPage)
		}
		got, err := auditReviewLookup(t, fullScan...)
		if got.Found || got.ID != 0 || got.State != "" {
			t.Fatalf("got %+v; want a fail-closed lookup", got)
		}
		assertAuditLookupDiagnostic(t, "audit review lookup", err)
		if !strings.Contains(err.Error(), "page limit") {
			t.Fatalf("diagnostic lost the page-limit cause: %q", err.Error())
		}
	})
}

func TestFindAuditReviewBoundedReadRetriesThenFailsTyped(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		wantClass    gitexec.FailureClass
		wantAttempts int
	}{
		{"transient listing failure", "gh: HTTP 502\n", gitexec.FailureWaitable, 3},
		{"needs human listing failure", "gh: HTTP 401\n", gitexec.FailureNeedsHuman, 1},
		{"permanent listing failure", "gh: HTTP 404 Not Found\n", gitexec.FailureDeterministic, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := make([]reviewGHStep, tc.wantAttempts)
			for i := range steps {
				steps[i] = reviewGHStep{
					args:   fmt.Sprintf("%s/reviews?per_page=100&page=1 --method GET", reviewTestPath),
					stderr: tc.stderr,
				}
			}
			_, err := auditReviewLookup(t, steps...)
			var cli *commandError
			if !errors.As(err, &cli) {
				t.Fatalf("err lost the typed CLI cause: %v", err)
			}
			class, ok := gitexec.FailureClassOf(err)
			if !ok || class != tc.wantClass {
				t.Fatalf("FailureClassOf = %q, %v; want %q with evidence", class, ok, tc.wantClass)
			}
			assertAuditLookupDiagnostic(t, "audit review lookup", err)
			if !strings.Contains(err.Error(), "could not list reviews") {
				t.Fatalf("diagnostic lost the read cause: %q", err.Error())
			}
		})
	}
}

func TestFindAuditReviewValidatesInputsBeforeAnyCall(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	countingGH(t, counter, "exit 0")
	client := New(nil)
	for _, tc := range []struct {
		name          string
		pr, commit    int
		commit_, mark string
	}{
		{"zero PR", 0, 17, reviewTestHead, auditReviewMarker},
		{"short commit", 17, 39, reviewTestHead[:39], auditReviewMarker},
		{"uppercase commit", 17, 40, strings.ToUpper(reviewTestHead), auditReviewMarker},
		{"bare key marker", 17, 40, reviewTestHead, "review/run=7"},
		{"zero run marker", 17, 40, reviewTestHead, auditMarkerLine("review", "review/run=0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := client.FindAuditReviewForReconciliation(t.Context(),
				config.Repo{Repo: "acme/project"}, tc.pr, tc.commit_, tc.mark)
			if got.Found || got.ID != 0 || err == nil {
				t.Fatalf("got %+v, %v; want a rejected input", got, err)
			}
			assertAuditLookupDiagnostic(t, "audit review lookup", err)
		})
	}
	if calls := callCount(t, counter); calls != 0 {
		t.Fatalf("gh calls = %d, want zero calls for invalid inputs", calls)
	}
}
