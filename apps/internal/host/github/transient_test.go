package github

// The transient classification lives at the source: h.run builds it from
// the real gh/git stderr and HTTP-status wordings, and the write paths
// mark the errors raised after the write command was issued. The Server's
// delivery chain keys on these types alone, so a 429 seen while *reading*
// the merge state must never look like a merge that was called.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestMergeReadRateLimitIsTransientWithoutWrite(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[2] = fakeRule{"pr view 12 --repo acme/demo --json number,headRefName,baseRefName,headRefOid,state,mergeStateStatus,mergeable,isDraft,statusCheckRollup,baseRefOid,isCrossRepository*", "1", "", "gh: HTTP 429: API rate limit exceeded for installation\\n"}
	fakeBin(t, rules...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil {
		t.Fatal("expected the rate-limited read to fail")
	}
	if !protocol.IsTransient(err) {
		t.Fatalf("a 429 while reading the merge state is transient: %v", err)
	}
	if protocol.WriteWasAttempted(err) {
		t.Fatalf("no write was issued: the read failed before any merge command: %v", err)
	}
	if hasCall(t, "pr merge") {
		t.Fatal("the merge command must not have run")
	}
}

func TestMergeWriteFailureMarksTheAttempt(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[3] = fakeRule{"pr merge 12 --repo acme/demo --merge --match-head-commit aaa111*", "1", "", "gh: HTTP 502: Server Error\\n"}
	fakeBin(t, rules...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil {
		t.Fatal("expected the failed merge command to fail")
	}
	if !protocol.WriteWasAttempted(err) {
		t.Fatalf("the merge command was issued; the outcome is unknown: %v", err)
	}
	if !protocol.IsTransient(err) {
		t.Fatalf("a 502 from the merge command is transient: %v", err)
	}
}

func TestMergeReadBackLossMarksTheAttempt(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[4] = fakeRule{"pr view 12 --repo acme/demo --json state*", "1", "", "dial tcp: lookup api.github.com: no such host\\n"}
	fakeBin(t, rules...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the merge ran; a lost read-back is an attempted write: %v", err)
	}
}

func TestMergePermanentRefusalIsNotTransient(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[2] = fakeRule{"pr view 12 --repo acme/demo --json number,headRefName,baseRefName,headRefOid,state,mergeStateStatus,mergeable,isDraft,statusCheckRollup,baseRefOid,isCrossRepository*", "1", "", "gh: HTTP 401: Bad credentials\\n"}
	fakeBin(t, rules...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil || protocol.IsTransient(err) {
		t.Fatalf("an authentication failure must surface, never blind-wait: %v", err)
	}
}

func TestGitNetworkFailureIsTransient(t *testing.T) {
	rules := authRules()
	rules = append(rules,
		fakeRule{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "128", "", "fatal: unable to access 'https://github.com/acme/demo.git/': Could not resolve host: github.com\\n"},
	)
	fakeBin(t, rules...)
	h, err := Open(testProject(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Base(t.Context()); err == nil || !protocol.IsTransient(err) {
		t.Fatalf("a DNS failure while fetching the base is transient: %v", err)
	}
}

// The Ubuntu production host's git (libcurl-gnutls) prints its transient
// TLS disconnect wordings from the same `git fetch base` step that failed
// in issue #678. The typed marker must wrap at this source, with the
// redacted, bounded cause preserved for the wait card.
func TestGitFetchBaseGnuTLSDisconnectIsTransient(t *testing.T) {
	for _, stderr := range []string{
		"fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated.\\n",
		"fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS recv error (-54): Error in the pull function.\\n",
	} {
		rules := authRules()
		rules = append(rules, fakeRule{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "128", "", stderr})
		fakeBin(t, rules...)
		h, err := Open(testProject(t))
		if err != nil {
			t.Fatal(err)
		}
		err = nil
		_, err = h.Base(t.Context())
		if err == nil || !protocol.IsTransient(err) {
			t.Fatalf("a GnuTLS disconnect while fetching the base waits out the backoff: %v", err)
		}
		if !strings.Contains(err.Error(), "GnuTLS") || !strings.Contains(err.Error(), "non-properly terminated") && !strings.Contains(err.Error(), "pull function") {
			t.Fatalf("the kept cause names the real failure for the wait card: %q", err.Error())
		}
		if protocol.WriteWasAttempted(err) {
			t.Fatalf("a failed fetch base proves no write: %v", err)
		}
	}
}

// A GnuTLS line that carries a permanent refusal — a certificate the host
// cannot trust — stops immediately: the classification keys on the
// refusal, never on the bare handshake/receive prefix.
func TestGitFetchBaseGnuTLSCertRefusalIsNotTransient(t *testing.T) {
	rules := authRules()
	rules = append(rules,
		fakeRule{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "128", "", "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The certificate is not trusted.\\n"},
	)
	fakeBin(t, rules...)
	h, err := Open(testProject(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Base(t.Context()); err == nil || protocol.IsTransient(err) {
		t.Fatalf("an untrusted certificate is a permanent refusal, never a wait: %v", err)
	}
}

func TestCommandTimeoutIsTransient(t *testing.T) {
	rules := authRules()
	rules = append(rules, fakeRule{"issue view 5 --repo acme/demo*", "1", "", "gh: timed out\\n"})
	fakeBin(t, rules...)
	h, err := Open(testProject(t))
	if err != nil {
		t.Fatal(err)
	}
	saved := commandTimeout
	commandTimeout = 80 * time.Millisecond
	t.Cleanup(func() { commandTimeout = saved })
	if _, err = h.Get(t.Context(), "5"); err == nil || !protocol.IsTransient(err) {
		t.Fatalf("a command that outlives its bound may clear on retry: %v", err)
	}
}

func TestPublishReadFailureIsTransientWithoutWrite(t *testing.T) {
	rules := authRules()
	rules = append(rules,
		fakeRule{"ls-remote origin refs/heads/main*", "128", "", "fatal: unable to access 'https://github.com/acme/demo.git/': Failed to connect to github.com port 443: Connection refused\\n"},
	)
	fakeBin(t, rules...)
	h, err := Open(testProject(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Publish(t.Context(), protocol.Issue{ID: "5"}, "clickvibe/5-a", "aaa111", "bbb000", "summary")
	if err == nil || !protocol.IsTransient(err) || protocol.WriteWasAttempted(err) {
		t.Fatalf("the base read failed before any write: %v", err)
	}
	if hasCall(t, "push branch") || hasCall(t, "pr create") {
		t.Fatal("no write may run after the failed read")
	}
}

// Issue #1115: GitHub GraphQL's "rate limit already exceeded" wording is
// an explicit rate-limit statement: a read-only Get that receives it must
// carry the typed transient marker (no write was attempted) with the
// redacted, bounded single-line cause — alone and riding an HTTP 403 frame.
func TestGetGraphQLRateLimitAlreadyExceededIsTransientWithoutWrite(t *testing.T) {
	for _, stderr := range []string{
		"gh: GraphQL: API rate limit already exceeded for user ID 287653203.\\n",
		"gh: HTTP 403: GraphQL: API rate limit already exceeded for user ID 287653203.\\n",
	} {
		rules := authRules()
		rules = append(rules, fakeRule{"issue view 5 --repo acme/demo*", "1", "", stderr})
		fakeBin(t, rules...)
		h, err := Open(testProject(t))
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Get(t.Context(), "5")
		if err == nil || !protocol.IsTransient(err) {
			t.Fatalf("a GraphQL rate limit already exceeded while reading the issue waits out the backoff: %v", err)
		}
		if protocol.WriteWasAttempted(err) {
			t.Fatalf("a failed read proves no write was attempted: %v", err)
		}
		if strings.Contains(err.Error(), "\\n") {
			t.Fatalf("the cause stays a single line: %q", err.Error())
		}
		if len([]rune(err.Error())) > 400 {
			t.Fatalf("the cause stays bounded: %q", err.Error())
		}
	}
}

// The GraphQL "already exceeded" wording never outranks a deterministic
// refusal in the same stderr, and a bare HTTP 403 without an explicit
// limit statement stays the refusal.
func TestGetGraphQLRateLimitWithPermanentRefusalIsNotTransient(t *testing.T) {
	for _, stderr := range []string{
		"gh: HTTP 401: Bad credentials\\nGraphQL: API rate limit already exceeded for user ID 287653203.\\n",
		"gh: HTTP 404: Not Found\\nGraphQL: API rate limit already exceeded for user ID 287653203.\\n",
		"gh: HTTP 422: Validation Failed\\nGraphQL: API rate limit already exceeded for user ID 287653203.\\n",
		"gh: GraphQL: API rate limit already exceeded for user ID 287653203. (bad credentials)\\n",
		"gh: GraphQL: API rate limit already exceeded for user ID 287653203. (billing)\\n",
		"gh: HTTP 403: Forbidden\\n",
	} {
		rules := authRules()
		rules = append(rules, fakeRule{"issue view 5 --repo acme/demo*", "1", "", stderr})
		fakeBin(t, rules...)
		h, err := Open(testProject(t))
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Get(t.Context(), "5")
		if err == nil || protocol.IsTransient(err) {
			t.Fatalf("a deterministic refusal must surface, never blind-wait: %v", err)
		}
	}
}

func TestTransientCauseStaysBoundedAndRedacted(t *testing.T) {
	failure := newFailure("list issues", errors.New("x"), "gh: HTTP 429: rate limit exceeded for token ghp_ABCDEFGHIJKLMNOPQRSTUVWX\n")
	if !protocol.IsTransient(failure) {
		t.Fatalf("the classifier wraps at the source: %v", failure)
	}
	msg := failure.Error()
	if strings.Contains(msg, "ghp_") || !strings.Contains(msg, "[redacted]") {
		t.Fatalf("the transient cause stays redacted: %s", msg)
	}
}

// The stderr and the error text are judged once, together: a permanent
// fragment in either outranks a retryable-looking fragment in the other.
// Judging the two fragments separately and merging with || would let a
// 503 note revive a refusal printed by the exit path.
func TestNewFailureJudgesStderrAndErrorTogether(t *testing.T) {
	fromErr := newFailure("list issues", errors.New("invalid api key"),
		"gh: HTTP 503: Service Unavailable\n")
	if protocol.IsTransient(fromErr) {
		t.Fatalf("a 503 in the stderr must not revive the auth refusal in the error: %v", fromErr)
	}
	fromStderr := newFailure("list issues", errors.New("Get \"https://api.github.com\": dial tcp: lookup api.github.com: no such host"),
		"gh: HTTP 401: Bad credentials\n")
	if protocol.IsTransient(fromStderr) {
		t.Fatalf("a DNS wording in the error must not revive the auth refusal in the stderr: %v", fromStderr)
	}
}

// Classification reads the whole stderr before any redaction or bounding:
// a retryable status printed above the last line still counts, and the
// kept cause stays the bounded last meaningful line.
func TestTransientClassificationReadsTheWholeStderr(t *testing.T) {
	failure := newFailure("list issues", errors.New("exit status 1"),
		"gh: warning: HTTP 503 Service Unavailable, retrying\ngh: giving up after 3 attempts\nexit status 1\n")
	if !protocol.IsTransient(failure) {
		t.Fatalf("the retryable status above the last line must classify: %v", failure)
	}
	if strings.Contains(failure.Error(), "\n") || len(failure.Error()) > 300 {
		t.Fatalf("the cause stays bounded to one line: %q", failure.Error())
	}
	refusal := newFailure("merge pr", errors.New("exit status 1"),
		"gh: note: a earlier request timed out and was retried\ngh: HTTP 403: Forbidden\n")
	if protocol.IsTransient(refusal) {
		t.Fatalf("a concrete refusal must not be waited out by an older line: %v", refusal)
	}
}

// ---- write-attempted marking: every error raised after the write command
// was issued carries the marker, whatever its cause reads.----

func TestPublishPostWriteReadFailureMarksTheAttempt(t *testing.T) {
	rules := publishCreateRules()
	rules[len(rules)-1] = fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "1", "", "gh: HTTP 429: API rate limit exceeded\\n"}
	fakeBin(t, rules...)
	_, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err == nil || !protocol.IsTransient(err) || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the PR exists; a lost read-back is an attempted write: %v", err)
	}
}

func TestPublishLostReceiptMarksTheAttempt(t *testing.T) {
	rules := publishCreateRules()
	rules[4] = fakeRule{"pr create --repo acme/demo --head fix-1 --base main*", "0", "", ""}
	fakeBin(t, rules...)
	_, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err == nil || !strings.Contains(err.Error(), "did not return a PR URL") || !protocol.WriteWasAttempted(err) {
		t.Fatalf("a created PR without a receipt is an attempted write: %v", err)
	}
}

func TestPublishPostPushLookupFailureMarksTheAttempt(t *testing.T) {
	rules := publishCreateRules()
	rules[3] = fakeRule{"pr list --repo acme/demo --state all --head fix-1*", "1", "", "gh: HTTP 502: Server Error\\n"}
	fakeBin(t, rules...)
	_, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err == nil || !protocol.IsTransient(err) || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the push landed; the PR lookup after it is an attempted write: %v", err)
	}
}

func TestPublishExistingPRReadFailureWithoutWrite(t *testing.T) {
	rules := publishCreateRules()
	rules[1] = fakeRule{"ls-remote origin refs/heads/fix-1*", "0", "aaa111\\trefs/heads/fix-1\\n", ""}
	rules[3] = fakeRule{"pr list --repo acme/demo --state all --head fix-1*", "0", "[" + prJSON + "]\\n", ""}
	rules[5] = fakeRule{"pr view 12 --repo acme/demo --json number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository*", "1", "", "gh: HTTP 429: API rate limit exceeded\\n"}
	fakeBin(t, rules...)
	_, err := testHost(t).Publish(t.Context(), protocol.Issue{ID: "7", Title: "t"}, "fix-1", "aaa111", "bbb000", "s")
	if err == nil || !protocol.IsTransient(err) {
		t.Fatalf("a rate-limited read stays transient: %v", err)
	}
	if protocol.WriteWasAttempted(err) {
		t.Fatalf("no write ran for an existing branch and PR: %v", err)
	}
	if hasCall(t, "push origin") || hasCall(t, "pr create") {
		t.Fatal("no write may run here at all")
	}
}

func TestRecordReviewLostConfirmationMarksTheAttempt(t *testing.T) {
	const list = "api --paginate repos/acme/demo/issues/12/comments*"
	fakeBin(t,
		fakeRule{"@1:" + list, "0", "", ""},
		fakeRule{"pr comment 12 --repo acme/demo*", "1", "", "gh: HTTP 502: Server Error\\n"},
		fakeRule{list, "1", "", "gh: HTTP 429: API rate limit exceeded\\n"})
	err := testHost(t).RecordReview(t.Context(), protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err == nil || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the comment write ran; its unconfirmed outcome is an attempted write: %v", err)
	}
}

func TestRecordReviewReadBackFailureAfterWriteMarksTheAttempt(t *testing.T) {
	const list = "api --paginate repos/acme/demo/issues/12/comments*"
	fakeBin(t,
		fakeRule{"@1:" + list, "0", "", ""},
		fakeRule{"pr comment 12 --repo acme/demo*", "0", "", ""},
		fakeRule{list, "1", "", "gh: HTTP 429: API rate limit exceeded\\n"})
	err := testHost(t).RecordReview(t.Context(), protocol.PR{ID: "12", Head: "aaa111", Base: "bbb000"},
		protocol.Review{Decision: "approve", Message: "looks good", Head: "aaa111", Base: "bbb000", Digest: "d4ig3st"})
	if err == nil || !protocol.IsTransient(err) || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the comment landed; the failed confirmation read is an attempted write: %v", err)
	}
}

func TestMergeUnparsableReadBackMarksTheAttempt(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[4] = fakeRule{"pr view 12 --repo acme/demo --json state*", "0", `{"state":`, ""}
	fakeBin(t, rules...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil || !strings.Contains(err.Error(), "unparsable") || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the merge ran; an unreadable read-back is an attempted write: %v", err)
	}
}

func TestMergeUnconfirmedOutcomeStillMarksTheAttempt(t *testing.T) {
	rules := mergeRules("OPEN", "CLEAN", "MERGEABLE", false, okRollup())
	rules[4] = fakeRule{"pr view 12 --repo acme/demo --json state*", "0", `{"state":"OPEN"}`, ""}
	fakeBin(t, rules...)
	err := testHost(t).Merge(t.Context(), protocol.PR{ID: "12", Branch: "fix-1", Head: "aaa111", Base: "bbb000"})
	if err == nil || !protocol.WriteWasAttempted(err) {
		t.Fatalf("the merge command ran; the unconfirmed state is an attempted write: %v", err)
	}
}

// The close receipt is parsed as state JSON, never substring-matched: a
// payload that merely mentions "CLOSED" in another field must not read as
// a closed issue, and an unparsable receipt keeps the write-attempted
// marking for reconciliation.
func TestCloseMarksEveryPostWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rules   []fakeRule
		wantErr string
	}{
		{"rejected close", []fakeRule{
			fakeRule{"issue close 9 --repo acme/demo*", "1", "", "dial tcp 140.82.112.5:443: connect: connection refused\\n"},
		}, ""},
		{"lost verify read", []fakeRule{
			fakeRule{"issue close 9 --repo acme/demo*", "0", "", ""},
			fakeRule{"issue view 9 --repo acme/demo --json state*", "1", "", "gh: HTTP 429: API rate limit exceeded\\n"},
		}, ""},
		{"not closed after write", []fakeRule{
			fakeRule{"issue close 9 --repo acme/demo*", "0", "", ""},
			fakeRule{"issue view 9 --repo acme/demo --json state*", "0", `{"state":"OPEN"}`, ""},
		}, "not closed"},
		{"CLOSED mentioned in another field", []fakeRule{
			fakeRule{"issue close 9 --repo acme/demo*", "0", "", ""},
			fakeRule{"issue view 9 --repo acme/demo --json state*", "0", `{"state":"OPEN","labels":["CLOSED"]}`, ""},
		}, "not closed"},
		{"unparsable state receipt", []fakeRule{
			fakeRule{"issue close 9 --repo acme/demo*", "0", "", ""},
			fakeRule{"issue view 9 --repo acme/demo --json state*", "0", `{"state":`, ""},
		}, "unparsable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeBin(t, tc.rules...)
			err := testHost(t).Close(t.Context(), "9")
			if err == nil || !protocol.WriteWasAttempted(err) {
				t.Fatalf("%s: the close write ran; the outcome is an attempted write: %v", tc.name, err)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: the failure names its cause (%q): %v", tc.name, tc.wantErr, err)
			}
		})
	}
	// Before any write: an invalid id is a plain refusal, never a claim.
	fakeBin(t)
	if err := testHost(t).Close(t.Context(), "x"); err == nil || protocol.WriteWasAttempted(err) {
		t.Fatalf("a pre-write refusal never claims a write: %v", err)
	}
}
