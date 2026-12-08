package runner

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var verificationPauseIssueBody = "## Verification\n- CI: build\n- Manual: latency | ./measure\n" +
	"- Manual: credentials | ./leak --token=secret-value\n" +
	"- Manual: oversized | ./too-long " + strings.Repeat("x", 2048) + "\n" +
	"- Manual: missing-command\n"

// wrongCandidateEvidence points the manual proof at another commit; the
// credential-bearing malformed-URL evidence keeps everything else valid. Both
// must leave the same manual deficit outstanding through the same
// missing-evidence pause, and the fake credential and URL host must never
// surface in the pause text.
var wrongCandidateEvidence = []review.ManualEvidence{
	{Name: "latency", CandidateSHA: "4444444444444444444444444444444444444444",
		Command: "./measure", Result: "pass", EvidenceURL: "https://bench.example/report"},
	{Name: "latency", CandidateSHA: reviewCandidateHEAD,
		Command: "./measure", Result: "pass", EvidenceURL: "http://user:secret-value@insecure.example/report"},
}

// assertVerificationPause checks the persisted needs_input attention for one
// deficit pause: structured detail keeps the candidate binding, and the user
// text names the phase and outstanding items with concrete reasons, points at
// the durable Web Console list, offers only the reply-to-Lead recovery, and
// never echoes commands, evidence URLs, foreign candidates or credentials.
func assertVerificationPause(t *testing.T, engine *Engine, task store.Task, phase string) store.Attention {
	t.Helper()
	ctx := t.Context()
	if task.State != store.NeedsInput || task.PendingEffect != "" {
		t.Fatalf("deficit pause state = %s effect = %q, want needs_input without pending effect", task.State, task.PendingEffect)
	}
	if task.ReviewedSHA != "" || task.ApprovedSHA != "" {
		t.Fatalf("incomplete verification must not persist an approval: ReviewedSHA=%q ApprovedSHA=%q",
			task.ReviewedSHA, task.ApprovedSHA)
	}
	attention, err := engine.Store.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatalf("open review verification attention: %v", err)
	}
	if attention.Kind != store.NeedsInput {
		t.Fatalf("attention kind = %s, want %s", attention.Kind, store.NeedsInput)
	}
	detail := attention.ReviewVerification()
	if detail == nil || detail.CandidateSHA != reviewCandidateHEAD || detail.PRNumber != task.PRNumber ||
		detail.BaseSHA != reviewFrozenBase {
		t.Fatalf("verification detail lost the candidate binding: %+v", detail)
	}
	if len(detail.Requirements) != 5 {
		t.Fatalf("expected five recorded requirements, got %d", len(detail.Requirements))
	}
	for i, item := range detail.Requirements[2:4] {
		if item.Complete || item.Name != "" || item.Command != "" || !strings.Contains(item.Deficit, "declaration was withheld") {
			t.Errorf("requirement %d should be blocked with a withholding deficit and without its name or command", i+2)
		}
	}
	if malformed := detail.Requirements[4]; malformed.Complete || !strings.Contains(malformed.Deficit, "malformed") {
		t.Errorf("missing command should still be reported as malformed: %+v", malformed)
	}
	outstanding := 0
	for _, item := range detail.Requirements {
		if !item.Complete {
			outstanding++
		}
		if item.Complete || item.Deficit == "" {
			continue
		}
		want := item.Deficit
		if summarized := github.SummarizeDiagnostic(want); summarized != "" {
			want = summarized
		}
		if !strings.Contains(attention.Prompt, want) {
			t.Errorf("pause text hides deficit %q: %q", want, attention.Prompt)
		}
	}
	if outstanding == 0 {
		t.Fatalf("no outstanding requirement recorded: %+v", detail.Requirements)
	}
	if !strings.Contains(attention.Prompt, "- `build`") || !strings.Contains(attention.Prompt, "`latency`") ||
		strings.Contains(attention.Prompt, "`credentials`") || strings.Contains(attention.Prompt, "`oversized`") {
		t.Errorf("pause text lost the requirement names or leaked the unusable one: %q", attention.Prompt)
	}
	for _, banned := range []string{"./measure", "./leak", "./too-long", "insecure.example", "user:", "secret-value",
		"https://bench.example/report", reviewCandidateHEAD,
		"4444444444444444444444444444444444444444", "/approve", "/cancel", "/resume", "报告"} {
		if strings.Contains(attention.Prompt, banned) {
			t.Errorf("pause text must not carry %q: %q", banned, attention.Prompt)
		}
	}
	for _, required := range []string{phase, "未完成的验收要求", "审查验收项", "Web Console", "回复", "Lead"} {
		if !strings.Contains(attention.Prompt, required) {
			t.Errorf("pause text misses %q: %q", required, attention.Prompt)
		}
	}
	if !strings.Contains(attention.Prompt, "#"+strconv.Itoa(task.PRNumber)) {
		t.Errorf("pause text misses the bound PR number: %q", attention.Prompt)
	}
	if utf8.RuneCountInString(attention.Prompt) >= 2600 {
		t.Errorf("pause text exceeds the Feishu core budget: %d runes", utf8.RuneCountInString(attention.Prompt))
	}
	return attention
}

func TestReviewVerificationPauseGuidesIndependentApproval(t *testing.T) {
	engine, task, repo, _, dir := newReviewerFixture(t)
	bindContractGate(t, engine, verificationPauseIssueBody)
	verdict := approvingVerdict(t)
	verdict.ManualEvidence = wrongCandidateEvidence
	ctx := t.Context()
	if err := engine.completeReviewBound(ctx, &task, repo, Workspace{Dir: dir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, issueReviewDigest(verificationPauseIssueBody),
		verdict, approveVerdictText()); err != nil {
		t.Fatalf("approval with outstanding machine verification: %v", err)
	}
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertVerificationPause(t, engine, current, reviewPhaseLabel)
	// The persisted structured pending reason must still resolve through the
	// normal HITL reply action: the task queues back toward Running with the
	// human reply riding the Lead mailbox.
	if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(ctx, tx, task.ID, "reply", hitl.ChannelControlAPI, []byte(`{"text":"continue"}`))
		return err
	}); err != nil {
		t.Fatalf("reply to the verification pause: %v", err)
	}
	current, err = engine.Store.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.ResumeState != store.Running || (current.State != store.Running && current.State != store.Queued) {
		t.Fatalf("after reply, state = %s resume = %s, want the task queued back toward Running", current.State, current.ResumeState)
	}
}

func TestReviewVerificationPauseGuidesLandingAndQueue(t *testing.T) {
	for _, mode := range []string{"hosted landing", "queue", "queue replay"} {
		t.Run(mode, func(t *testing.T) {
			engine, task, repo, _, _ := newReviewerFixture(t)
			bindContractGate(t, engine, verificationPauseIssueBody)
			ctx := t.Context()
			current, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(t *store.Task) error {
				t.State = store.Merging
				t.ReviewedSHA, t.ApprovedSHA = reviewCandidateHEAD, reviewCandidateHEAD
				t.ReviewedBaseSHA = reviewFrozenBase
				t.ReviewedIssueDigest = issueReviewDigest(verificationPauseIssueBody)
				t.ReviewReport = approveVerdictText()
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "hosted landing":
				snapshot := engine.GitHub.(*contractGateGitHub).pr
				proceed, err := engine.validateLandingReview(ctx, &current, repo, &snapshot, "", false)
				if err != nil || proceed {
					t.Fatalf("landing without machine evidence: proceed=%v err=%v", proceed, err)
				}
			default:
				entry := store.MergeQueueEntry{TaskID: task.ID, Head: reviewCandidateHEAD, Base: reviewFrozenBase,
					State: store.MergeQueued}
				if mode == "queue replay" {
					entry.State = store.MergePublishing
				}
				err := engine.CheckQueuedReviewIssue(ctx, entry)
				if mode == "queue replay" {
					// The uncertain publish stays untouched: no attention is
					// written and the task keeps its recorded merge intent.
					if err == nil || errors.Is(err, store.ErrConflict) {
						t.Fatalf("queue replay must retain the uncertain publish: %v", err)
					}
					if !strings.Contains(err.Error(), "verification is incomplete for the recorded merge intent") {
						t.Errorf("replay error lost the uncertain-write cause: %v", err)
					}
					current, err = engine.Store.Task(ctx, task.ID)
					if err != nil || current.State != store.Merging || current.ApprovedSHA != reviewCandidateHEAD {
						t.Fatalf("queue replay changed authorization: %+v (%v)", current, err)
					}
					if _, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("queue replay must not create an attention: %+v (%v)", current, err)
					}
					return
				}
				if !errors.Is(err, store.ErrConflict) {
					t.Fatalf("fresh queue landing without machine evidence: %v", err)
				}
			}
			current, err = engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			assertVerificationPause(t, engine, current, landingPhaseLabel)
		})
	}
}

func TestReviewVerificationPauseKeepsLandingDriftReason(t *testing.T) {
	engine, task, repo, _, _ := newReviewerFixture(t)
	bindContractGate(t, engine, verificationPauseIssueBody)
	ctx := t.Context()
	current, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(t *store.Task) error {
		t.State = store.Merging
		t.ReviewedSHA, t.ApprovedSHA = reviewCandidateHEAD, reviewCandidateHEAD
		t.ReviewedBaseSHA = reviewFrozenBase
		t.ReviewedIssueDigest = issueReviewDigest(verificationPauseIssueBody)
		t.ReviewReport = approveVerdictText()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := engine.GitHub.(*contractGateGitHub).pr
	snapshot.HeadSHA = "3333333333333333333333333333333333333333"
	proceed, err := engine.validateLandingReview(ctx, &current, repo, &snapshot, "", false)
	if err != nil || proceed {
		t.Fatalf("landing on a changed PR: proceed=%v err=%v", proceed, err)
	}
	attention, err := engine.Store.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	const driftReason = "Merge review evidence: the live PR changed. Reply to the Lead to verify the current candidate."
	if attention.Prompt != driftReason {
		t.Fatalf("drift reason was clobbered: %q", attention.Prompt)
	}
	if strings.Contains(attention.Prompt, "未完成的验收要求") {
		t.Errorf("drift pause must not borrow the deficit guidance: %q", attention.Prompt)
	}
}
