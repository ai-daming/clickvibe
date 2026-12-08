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
	fx := newReviewFixture(t, false)
	fx.policyFailure = true
	seed := fx.seedTask(t, store.Reviewing, false)
	startReviewDaemon(t, fx)
	waitFile(t, fx.startedMarker, reviewWaitLimit)
	if err := os.WriteFile(fx.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	awaitTaskState(t, fx, seed.ID, store.NeedsInput)
	detail, err := getTaskOverHTTP(fx, seed.ID)
	if err != nil || detail.Attention == nil || detail.Attention.Takeover == nil ||
		!strings.Contains(detail.Attention.Takeover.Reason, "cyberPolicy") {
		t.Fatalf("provider failure attention = %+v (%v)", detail.Attention, err)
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
		AttentionID: detail.Attention.ID, Revision: detail.Attention.Revision, Verdict: "pass"}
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
	submission.AttentionID, submission.Revision = detail.Attention.ID, detail.Attention.Revision
	submission.Evidence = []review.ManualEvidence{{Name: "latency", Command: "./measure", CandidateSHA: fx.candidate,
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
}
