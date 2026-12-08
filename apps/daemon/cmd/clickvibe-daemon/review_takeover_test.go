package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDaemonReviewerPolicyFailureThroughAuthorizedTakeover(t *testing.T) {
	t.Run("declared command", func(t *testing.T) { testDaemonReviewerTakeover(t, false) })
	t.Run("free-text verification", func(t *testing.T) { testDaemonReviewerTakeover(t, true) })
}

func testDaemonReviewerTakeover(t *testing.T, freeText bool) {
	t.Helper()
	fx := newReviewFixture(t, false)
	fx.policyFailure = true
	fx.freeTextVerification = freeText
	seed := fx.seedTask(t, store.Reviewing, false)
	startReviewDaemon(t, fx)
	waitFile(t, fx.startedMarker, reviewWaitLimit)
	if err := os.WriteFile(fx.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	awaitTaskState(t, fx, seed.ID, store.NeedsInput)
	detail, err := getTaskOverHTTP(fx, seed.ID)
	if err != nil || detail.Attention == nil || detail.Attention.Takeover == nil ||
		!strings.Contains(detail.Attention.Takeover.Reason, "cyberPolicy") ||
		strings.ContainsAny(detail.Attention.Takeover.Reason, "\r\n") ||
		strings.Contains(detail.Attention.Takeover.Reason, "reviewer-fixture-secret") {
		t.Fatalf("provider failure attention = %+v (%v)", detail.Attention, err)
	}

	if len(detail.Runs) != 1 || detail.Runs[0].ID != detail.Attention.Takeover.RunID ||
		detail.Runs[0].Status != "failed" || detail.ReviewedSHA != "" {
		t.Fatalf("terminal Reviewer disposition: runs=%+v reviewed=%q", detail.Runs, detail.ReviewedSHA)
	}
	log, err := os.ReadFile(detail.Runs[0].LogPath)
	if err != nil || !bytes.Contains(log, []byte("I have started reviewing the diff.")) ||
		!bytes.Contains(log, []byte("reviewer_takeover")) || bytes.Contains(log, []byte("reviewer-fixture-secret")) {
		t.Fatalf("retained Reviewer log missing activity or contains unredacted cause (read error %v)", err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fx.baseURL+"/api/v1/node/info", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+reviewToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var node struct{ Slots map[string]int }
	err = json.NewDecoder(res.Body).Decode(&node)
	res.Body.Close()
	if used, ok := node.Slots["used"]; err != nil || res.StatusCode != http.StatusOK || !ok || used != 0 {
		t.Fatalf("Reviewer slot remained claimed: slots=%+v err=%v", node.Slots, err)
	}
	var cookie *http.Cookie
	post := func(path, key string, raw []byte, want int) http.Header {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fx.baseURL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Origin", fx.baseURL)
		request.Header.Set("Content-Type", "application/json")
		if key != "" {
			request.Header.Set("Idempotency-Key", key)
		}
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			body, _ := io.ReadAll(response.Body)
			t.Fatalf("status = %d, want %d: %s", response.StatusCode, want, body)
		}
		if path == "/api/v1/auth/setup" {
			cookies := response.Cookies()
			if len(cookies) != 1 {
				t.Fatal("no verified admin session")
			}
			cookie = cookies[0]
		}
		return response.Header
	}
	post("/api/v1/auth/setup", "", []byte(`{"username":"admin","password":"fixture password 123"}`), http.StatusCreated)
	path := "/api/v1/tasks/" + seed.ID + "/actions/review_takeover"
	submission := store.ReviewSubmission{ReviewBinding: detail.Attention.Takeover.ReviewBinding,
		AttentionID: detail.Attention.ID, Revision: detail.Attention.Revision, Verdict: "pass", Summary: "./measure passed"}
	first, err := json.Marshal(submission)
	if err != nil {
		t.Fatal(err)
	}
	post(path, "incomplete", first, http.StatusOK)
	detail, err = getTaskOverHTTP(fx, seed.ID)
	if err != nil || detail.State != store.NeedsInput || detail.Attention == nil || detail.Attention.Takeover == nil ||
		len(detail.Attention.Takeover.Requirements) != 1 || detail.Attention.Takeover.Requirements[0].Complete {
		t.Fatalf("missing evidence disposition = %+v (%v)", detail, err)
	}
	requirement := detail.Attention.Takeover.Requirements[0]
	if freeText {
		if !requirement.CommandFromEvidence || requirement.Command != "" ||
			requirement.Description != "- 运行 ./measure 并保留报告" || requirement.Deficit == "" {
			t.Fatalf("free-text evidence requirement = %+v", requirement)
		}
	} else if requirement.CommandFromEvidence || requirement.Command != "./measure" {
		t.Fatalf("declared evidence requirement = %+v", requirement)
	}
	submission.AttentionID, submission.Revision = detail.Attention.ID, detail.Attention.Revision
	submission.Evidence = []review.ManualEvidence{{Name: requirement.Name, Command: "./measure", CandidateSHA: fx.candidate,
		Result: "pass", EvidenceURL: "https://example.org/fixture/measurement"}}
	second, err := json.Marshal(submission)
	if err != nil {
		t.Fatal(err)
	}
	post(path, "complete", second, http.StatusOK)
	awaitTaskState(t, fx, seed.ID, store.ReadyToMerge)
	if replay := post(path, "complete", second, http.StatusOK).Get("Idempotent-Replay"); replay != "true" {
		t.Fatalf("missing replay header: %q", replay)
	}
	detail, err = getTaskOverHTTP(fx, seed.ID)
	if err != nil || detail.HumanReview == nil || !detail.HumanReview.Accepted ||
		detail.HumanReview.SubmitterID != 1 || detail.ReviewedSHA != fx.candidate {
		t.Fatalf("refreshed verdict = %+v (%v)", detail.HumanReview, err)
	}
	if _, err := os.Stat(fx.mergeEntered); !os.IsNotExist(err) {
		t.Fatalf("merge attempted before ordinary approval: %v", err)
	}
	if freeText {
		if err := os.WriteFile(fx.mergeRelease, nil, 0600); err != nil {
			t.Fatal(err)
		}
		post("/api/v1/tasks/"+seed.ID+"/actions/approve_merge", "merge", []byte("{}"), http.StatusOK)
		awaitTaskState(t, fx, seed.ID, store.Merged)
	}
}
