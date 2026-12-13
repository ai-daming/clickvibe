package runner

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Sentinel model text that must never surface in fixed validation reasons,
// nudges, mailbox payloads, persisted summaries, pause causes or public
// GitHub evidence.
const (
	rejectedQuestionSentinel   = "请提供部署令牌 sentinel-private-question"
	rejectedStatusSentinel     = "sentinel-unknown-status-value"
	rejectedScratchpadSentinel = "sentinel-private-scratchpad"
)

// nudgedLeadMailbox decodes the mailbox events carried by one Lead wake
// prompt so assertions run against the verbatim payload text.
func nudgedLeadMailbox(t *testing.T, prompt string) []mailboxInput {
	t.Helper()
	_, data, found := strings.Cut(prompt, "Daemon mailbox events in delivery order:")
	if !found {
		t.Fatalf("prompt carried no mailbox events: %s", prompt)
	}
	var messages []mailboxInput
	if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &messages); err != nil {
		t.Fatalf("decode mailbox events: %v: %s", err, prompt)
	}
	if len(messages) == 0 {
		t.Fatalf("empty mailbox delivery: %s", prompt)
	}
	return messages
}

// nudgedLeadMessage returns the verbatim message payload of the Lead's
// pending system_nudge mailbox event.
func nudgedLeadMessage(t *testing.T, prompt string) string {
	t.Helper()
	for _, input := range nudgedLeadMailbox(t, prompt) {
		if input.Kind != "system_nudge" {
			continue
		}
		var payload struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(input.Payload, &payload); err != nil {
			t.Fatalf("decode system_nudge payload: %v", err)
		}
		return payload.Message
	}
	t.Fatalf("no system_nudge in the delivery: %s", prompt)
	return ""
}

// TestParseLeadResultRejectsAttemptedVerdictsWithFixedReasons pins the
// rejected-output classification: one attempted object or fenced JSON verdict
// that fails the strict parser is a typed rejection carrying a fixed
// daemon-owned reason and shape guidance — never the raw unknown status or
// the JSON syntax/type detail echoing model text. Ordinary prose and empty
// output stay plain parse failures so the controller keeps its unchanged
// branch E path.
func TestParseLeadResultRejectsAttemptedVerdictsWithFixedReasons(t *testing.T) {
	for _, tc := range []struct {
		name, raw, wantReason string
		wantShape             string // "" means the full supported-shape guide
		forbidden             []string
	}{
		{"needs_input legacy field", `{"status":"needs_input","required_input":"Need the deploy token"}`,
			`lead status "needs_input" requires a non-empty question`, leadShapeNeedsInput,
			[]string{"Need the deploy token"}},
		{"needs_input empty question", `{"status":"needs_input","question":"   "}`,
			`lead status "needs_input" requires a non-empty question`, leadShapeNeedsInput, nil},
		{"done missing summary", `{"status":"done"}`,
			"Lead status done requires a summary and no open question", leadShapeDone, nil},
		{"no_changes missing summary", `{"status":"no_changes"}`,
			`lead status "no_changes" requires a non-empty summary`, leadShapeNoChanges, nil},
		{"review missing summary", `{"status":"review"}`,
			`lead status "review" requires a non-empty summary`, leadShapeReview, nil},
		{"answer missing summary", `{"status":"answer"}`,
			`lead status "answer" requires a non-empty summary`, leadShapeAnswer, nil},
		{"github edits outside done", `{"status":"answer","summary":"s","github_edits":{}}`,
			"GitHub edits require a done verdict", leadShapeDone, nil},
		{"take_over outside answer", `{"status":"done","summary":"s","take_over":true}`,
			"take_over requires an answer verdict", leadShapeAnswer, nil},
		{"unknown status", `{"status":"` + rejectedStatusSentinel + `","summary":"s"}`,
			"lead returned an unknown status", "", []string{rejectedStatusSentinel}},
		{"empty status", `{}`,
			"lead returned an unknown status", "", nil},
		{"broken JSON syntax", `{"status":"done","summary":`,
			"Lead result is not a single JSON object", "", []string{"invalid character"}},
		{"type error", `{"status":123}`,
			"Lead result is not a single JSON object", "", []string{"cannot unmarshal"}},
		{"array is not an object", `["status","done"]`,
			"Lead result is not a single JSON object", "", nil},
		{"trailing object", `{"status":"done","summary":"s"} {}`,
			"Lead result is not a single JSON object", "", nil},
		{"trailing prose after JSON", `{"status":"done","summary":"s"}` + "\n\n请确认后继续。",
			"Lead result is not a single JSON object", "", []string{"请确认后继续"}},
		{"fenced prose", "```\nnot an object at all\n```",
			"Lead result is not a single JSON object", "", []string{"not an object at all"}},
		{"invalid fence missing closer", "```json\n" + `{"status":"done","summary":"s"}`,
			"Lead result has an invalid JSON code fence", "", nil},
		{"invalid fence info string", "```text summary\n" + `{"status":"done","summary":"s"}` + "\n```",
			"Lead result has an invalid JSON code fence", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := parseLeadResult(tc.raw)
			var rejected *leadVerdictRejectionError
			if !errors.As(err, &rejected) {
				t.Fatalf("parseLeadResult(%q) = %+v, %v; want a typed verdict rejection", tc.raw, res, err)
			}
			if res.Status != "" {
				t.Fatalf("rejected verdict leaked a status: %+v", res)
			}
			if rejected.Error() != leadVerdictRejectedPrefix+tc.wantReason {
				t.Fatalf("rejection = %q, want fixed reason %q", rejected.Error(), leadVerdictRejectedPrefix+tc.wantReason)
			}
			if !strings.Contains(rejected.nudge(), tc.wantReason) {
				t.Fatalf("nudge lost the fixed reason: %s", rejected.nudge())
			}
			if tc.wantShape != "" && !strings.Contains(rejected.nudge(), tc.wantShape) {
				t.Fatalf("nudge lost the applicable shape %q: %s", tc.wantShape, rejected.nudge())
			}
			if tc.wantShape == "" && !strings.Contains(rejected.nudge(), leadShapeNeedsInput) {
				t.Fatalf("unknown/malformed verdict nudge lost the supported shapes: %s", rejected.nudge())
			}
			for _, forbidden := range tc.forbidden {
				if strings.Contains(rejected.Error(), forbidden) || strings.Contains(rejected.nudge(), forbidden) {
					t.Fatalf("rejection echoed model text %q: %s", forbidden, rejected.Error())
				}
			}
		})
	}
	for _, raw := range []string{
		"",
		"   ",
		"No verdict yet, still integrating the worker result with " + rejectedScratchpadSentinel,
		"[TODO] revisit the parser edge case before reporting",
	} {
		res, err := parseLeadResult(raw)
		var rejected *leadVerdictRejectionError
		if err == nil || errors.As(err, &rejected) {
			t.Fatalf("ordinary prose %q = (%+v, %v); want a plain non-rejection parse failure", raw, res, err)
		}
	}
}

// TestParseLeadResultValidVerdictsUnchanged keeps every valid verdict intact.
func TestParseLeadResultValidVerdictsUnchanged(t *testing.T) {
	for _, raw := range []string{
		`{"status":"done","summary":"done","pr_body":"body"}`,
		`{"status":"needs_input","question":"Which plan?","options":["a","b"]}`,
		"```json\n" + `{"status":"done","summary":"verified"}` + "\n```",
		`{"status":"answer","summary":"s"}`,
		`{"status":"answer","summary":"s","continue_work":true}`,
		`{"status":"review","summary":"s"}`,
		`{"status":"no_changes","summary":"s"}`,
	} {
		if _, err := parseLeadResult(raw); err != nil {
			t.Errorf("valid result rejected: %q: %v", raw, err)
		}
	}
}

// TestTaskControllerRejectedNeedsInputNudgesReasonAndShapeThenAcceptsCorrected
// reproduces the issue #472 baseline: a Lead answer written into the legacy
// required_input field is rejected with a fixed reason, the next system_nudge
// names the rejection reason and the valid needs_input shape without echoing
// the model text, the rejected answer stays out of the persisted turn summary,
// and the corrected verdict enters needs_input without ever reconciling.
func TestTaskControllerRejectedNeedsInputNudgesReasonAndShapeThenAcceptsCorrected(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, `{"status":"needs_input","required_input":"`+rejectedQuestionSentinel+`"}`)

	nudge := nudgedLeadMessage(t, nextValue(t, h.ctx, lead.initial))
	for _, want := range []string{
		"Your previous answer was rejected",
		`lead status "needs_input" requires a non-empty question`,
		leadShapeNeedsInput,
	} {
		if !strings.Contains(nudge, want) {
			t.Fatalf("rejection nudge missing %q: %s", want, nudge)
		}
	}
	if strings.Contains(nudge, rejectedQuestionSentinel) || strings.Contains(nudge, "required_input") {
		t.Fatalf("rejection nudge echoed the rejected model text: %s", nudge)
	}

	// The rejected answer never reaches a persisted summary surface. The
	// first turn is the rejected one; the nudge turn may already be running.
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(turns) < 1 || turns[0].Status != store.TurnDone || turns[0].Summary != "" {
		t.Fatalf("rejected turn persisted a summary: %+v (%v)", turns, err)
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || actor.LastSummary != "" {
		t.Fatalf("lead actor after rejection: %+v (%v)", actor, err)
	}

	lead.finish(t, `{"status":"needs_input","question":"`+rejectedQuestionSentinel+`","options":[]}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	task, _, attention, err := h.db.TaskDetails(h.ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != store.NeedsInput || task.ReconcileReason != "" || task.ReconcileAction != "" {
		t.Fatalf("corrected verdict reconciled the task: %+v", task)
	}
	if attention == nil || attention.Kind != "needs_input" || !strings.Contains(attention.Prompt, rejectedQuestionSentinel) {
		t.Fatalf("needs_input attention = %+v, want the Lead question", attention)
	}
	if err != nil || len(turns) != 2 || turns[0].TriggerKind != "initial" || turns[1].TriggerKind != "system_nudge" {
		t.Fatalf("turn history: %+v (%v)", turns, err)
	}
	for _, turn := range turns {
		if strings.Contains(turn.Summary, rejectedQuestionSentinel) {
			t.Fatalf("turn summary retained the rejected model text: %+v", turn)
		}
	}
	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel after corrected needs_input: %+v", exit)
	}
}

// TestTaskControllerThirdRejectionPausesWithLastRejectionOnly keeps the
// three-turn bound over mixed branch-E turns and reports only the last
// rejection: no earlier model text is retained in the controller error.
func TestTaskControllerThirdRejectionPausesWithLastRejectionOnly(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, `{"status":"needs_input","required_input":"first `+rejectedQuestionSentinel+`"}`)
	if nudge := nudgedLeadMessage(t, nextValue(t, h.ctx, lead.initial)); !strings.Contains(nudge, "Your previous answer was rejected") {
		t.Fatalf("first rejection did not nudge: %s", nudge)
	}
	lead.finish(t, "still integrating in prose with "+rejectedScratchpadSentinel)
	plain := nudgedLeadMessage(t, nextValue(t, h.ctx, lead.initial))
	if !strings.Contains(plain, "No Worker is running") || strings.Contains(plain, "Your previous answer was rejected") {
		t.Fatalf("ordinary prose nudge changed: %s", plain)
	}
	if strings.Contains(plain, rejectedScratchpadSentinel) {
		t.Fatalf("prose nudge echoed model text: %s", plain)
	}
	lead.finish(t, `{"status":"done"}`)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err == nil {
		t.Fatal("third branch-E turn did not stop the controller")
	}
	want := leadVerdictRejectedPrefix + "Lead status done requires a summary and no open question"
	if exit.err.Error() != want {
		t.Fatalf("third-turn error = %q, want the last rejection %q", exit.err.Error(), want)
	}
	if strings.Contains(exit.err.Error(), rejectedQuestionSentinel) || strings.Contains(exit.err.Error(), rejectedScratchpadSentinel) {
		t.Fatalf("controller error retained earlier model text: %v", exit.err)
	}
	var rejected *leadVerdictRejectionError
	if !errors.As(exit.err, &rejected) {
		t.Fatalf("third-turn error is not a typed rejection: %v", exit.err)
	}
	if rejected.request != "" {
		t.Fatalf("controller error retained a request excerpt: %q", rejected.request)
	}
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(turns) != 3 || turns[2].TriggerKind != "system_nudge" {
		t.Fatalf("turn history: %+v (%v)", turns, err)
	}
	for _, turn := range turns {
		if strings.Contains(turn.Summary, rejectedQuestionSentinel) || strings.Contains(turn.Summary, rejectedScratchpadSentinel) {
			t.Fatalf("turn summary retained model text: %+v", turn)
		}
	}
}

// TestTaskControllerOrdinaryProseErrorUnchanged pins the existing plain
// three-turn wording for prose-only branch E turns.
func TestTaskControllerOrdinaryProseErrorUnchanged(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, "No verdict")
	for range 2 {
		plain := nudgedLeadMessage(t, nextValue(t, h.ctx, lead.initial))
		if !strings.Contains(plain, "No Worker is running") || strings.Contains(plain, "Your previous answer was rejected") {
			t.Fatalf("plain nudge changed: %s", plain)
		}
		lead.finish(t, "Still no verdict")
	}
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err == nil || exit.err.Error() != "Lead ended three turns without a verdict or active work" {
		t.Fatalf("plain three-turn error changed: %+v", exit)
	}
	var rejected *leadVerdictRejectionError
	if errors.As(exit.err, &rejected) {
		t.Fatalf("plain three-turn error became a typed rejection: %v", exit.err)
	}
}

// TestTaskControllerUndeliveredMailboxHoldsRejection keeps the
// worker-running/undelivered mailbox guard: pending mailbox content wins over
// both the progress count and the rejection nudge — the pending event is
// delivered instead, and the rejected verdict is never reported anywhere.
func TestTaskControllerUndeliveredMailboxHoldsRejection(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.mu.Lock()
	lead.blockSteer = true // keep the worker event pending for the Lead
	lead.mu.Unlock()
	worker, driver := h.startWorker(t, "worker", "a")
	driver.finish(t, "worker finished the fix")
	// The Worker is idle now, so the rejected verdict hits branch E while its
	// mailbox still holds the undelivered worker_finished event.
	lead.finish(t, `{"status":"needs_input","required_input":"`+rejectedQuestionSentinel+`"}`)
	wake := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(wake, "worker_finished") || strings.Contains(wake, "Your previous answer was rejected") {
		t.Fatalf("undelivered mailbox did not hold the rejection: %s", wake)
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.Running || task.ReconcileReason != "" {
		t.Fatalf("undelivered mailbox paused or counted the task: %+v (%v)", task, err)
	}
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(turns) != 2 || turns[1].TriggerKind != "worker_event" {
		t.Fatalf("turn history: %+v (%v)", turns, err)
	}
	_ = worker
	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
}

// TestTaskControllerRejectedVerdictWithRunningWorkerStaysDormant pins branch
// D: a rejected verdict while a Worker runs stays the normal dormant path —
// no nudge, no progress count — and the Lead still wakes on the worker event.
func TestTaskControllerRejectedVerdictWithRunningWorkerStaysDormant(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, driver := h.startWorker(t, "worker", "a")
	lead.finish(t, `{"status":"needs_input","required_input":"`+rejectedQuestionSentinel+`"}`)
	h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	h.awaitLeadMailboxEmpty(t)
	select {
	case prompt := <-lead.initial:
		t.Fatalf("rejected verdict woke the Lead with no worker event: %s", prompt)
	case <-time.After(25 * time.Millisecond):
	}
	driver.finish(t, "worker finished the fix")
	wake := nextValue(t, h.ctx, lead.initial)
	if !strings.Contains(wake, "worker_finished") {
		t.Fatalf("worker event lost after a dormant rejection: %s", wake)
	}
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"done","summary":"Integrated the fix"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("completion after dormant rejection: %+v", exit)
	}
}

// rejectionPauseFixture seeds one Running task owned by a bare Engine so a
// controller rejection error can be paused through the real fail() path.
func rejectionPauseFixture(t *testing.T) (*Engine, store.Task) {
	t.Helper()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	now := time.Now().UTC()
	const repoName = "testorg/project"
	if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{IssueKey: repoName + "#47",
		Repo: repoName, IssueNumber: 47, Title: "fixture", State: store.Running, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoName, State: store.Running})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded running task: %v (%d)", err, len(seeded))
	}
	engine := &Engine{Store: db, ResolveRepo: func(context.Context, string) (config.Repo, error) {
		return config.Repo{Repo: repoName}, nil
	}}
	return engine, seeded[0]
}

// TestFailRejectedVerdictKeepsFixedCausePublicAndAppendixPrivate proves the
// pause persistence split: the attention prompt and every public evidence
// surface carry only the fixed phase/cause wording, while the audit-judged
// request excerpt rides exclusively in task.ReconcileReason for the private
// Feishu channel.
func TestFailRejectedVerdictKeepsFixedCausePublicAndAppendixPrivate(t *testing.T) {
	const secret = "sk-lead-c0ffee0123456789abcdef"
	engine, task := rejectionPauseFixture(t)
	cause := &leadVerdictRejectionError{
		reason:  `lead status "needs_input" requires a non-empty question`,
		request: rejectedQuestionSentinel + " token=" + secret,
	}
	if err := engine.fail(t.Context(), task, cause); err != nil {
		t.Fatal(err)
	}
	stored, _, attention, err := engine.Store.TaskDetails(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Reconcile || stored.ResumeState != store.Running || stored.ReconcileAction != "" {
		t.Fatalf("pause state: %+v", stored)
	}
	wantPrompt := "开发执行阶段暂停，需要核对：" + leadVerdictRejectedPrefix + cause.reason
	if attention == nil || attention.Kind != store.AttentionReconcile || attention.Prompt != wantPrompt {
		t.Fatalf("attention prompt = %+v, want the fixed phase/cause only %q", attention, wantPrompt)
	}
	if strings.Contains(attention.Prompt, rejectedQuestionSentinel) || strings.Contains(attention.Prompt, secret) {
		t.Fatalf("attention prompt leaked the private excerpt: %s", attention.Prompt)
	}
	wantReason := wantPrompt + "\n\n" + leadRequestAppendixHeading + "\n\n" + leadRequestLabel +
		rejectedQuestionSentinel + " token=[REDACTED]"
	if stored.ReconcileReason != wantReason {
		t.Fatalf("reconcile reason = %q, want %q", stored.ReconcileReason, wantReason)
	}

	// Public GitHub evidence reads only the provenance of the fixed cause.
	phase, bound, ok := audit.PauseEvidence(*attention)
	if !ok || phase != store.Running {
		t.Fatalf("PauseEvidence ok=%v phase=%q", ok, phase)
	}
	if bound.String() != leadVerdictRejectedPrefix+cause.reason {
		t.Fatalf("bound pause cause = %q, want the fixed cause only", bound.String())
	}
	comment := audit.RenderReconcile(phase, bound)
	if !strings.Contains(comment, "Cause: "+leadVerdictRejectedPrefix+cause.reason) {
		t.Fatalf("GitHub comment lost the fixed cause: %s", comment)
	}
	if strings.Contains(comment, rejectedQuestionSentinel) || strings.Contains(comment, secret) ||
		strings.Contains(comment, leadRequestLabel) {
		t.Fatalf("GitHub comment leaked the private excerpt: %s", comment)
	}
	if evidencePhase, evidence := audit.AttentionReconcileEvidence(stored, *attention); evidencePhase != store.Running ||
		evidence.String() != leadVerdictRejectedPrefix+cause.reason {
		t.Fatalf("centralized evidence = %q %q", evidencePhase, evidence.String())
	}
}

// TestFailRejectedVerdictAppendixWithheldAndBounded covers the private
// appendix safeguards: an unprovable secret boundary renders the existing
// audit withheld label, an oversized request is judged intact before it is
// folded into one bounded line, and neither keeps raw model text.
func TestFailRejectedVerdictAppendixWithheldAndBounded(t *testing.T) {
	engine, task := rejectionPauseFixture(t)
	const fragment = "SYNTH_WITHHELD_BODY"
	cause := &leadVerdictRejectionError{
		reason:  "lead returned an unknown status",
		request: "pause password: |\n\t" + fragment,
	}
	if err := engine.fail(t.Context(), task, cause); err != nil {
		t.Fatal(err)
	}
	stored, _, _, err := engine.Store.TaskDetails(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored.ReconcileReason, "[withheld: text could not be proven safe]") {
		t.Fatalf("withheld excerpt kept the fixed label out: %q", stored.ReconcileReason)
	}
	if strings.Contains(stored.ReconcileReason, fragment) {
		t.Fatalf("reconcile reason leaked the withheld content: %q", stored.ReconcileReason)
	}

	oversize := rejectedQuestionSentinel + " " + strings.Repeat("说明 ", 600)
	oversizeCause := &leadVerdictRejectionError{
		reason:  "Lead result is not a single JSON object",
		request: oversize,
	}
	if err := engine.fail(t.Context(), stored, oversizeCause); err != nil {
		t.Fatal(err)
	}
	stored, _, _, err = engine.Store.TaskDetails(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, appendix, found := strings.Cut(stored.ReconcileReason, leadRequestAppendixHeading)
	if !found {
		t.Fatalf("oversize pause lost the appendix: %q", stored.ReconcileReason)
	}
	line := strings.TrimSpace(appendix)
	if !strings.HasPrefix(line, leadRequestLabel) || strings.ContainsAny(line, "\n\r") {
		t.Fatalf("appendix is not one Lead-request line: %q", line)
	}
	if runes := len([]rune(line)); runes > leadRequestLineRunes+len([]rune(leadRequestLabel))+3 {
		t.Fatalf("appendix line exceeded its bound: %d runes: %q", runes, line)
	}
	if !strings.HasSuffix(line, "...") {
		t.Fatalf("oversize appendix line did not mark the cut: %q", line)
	}
	if strings.Contains(stored.ReconcileReason, "token=") {
		t.Fatalf("oversize appendix carried an unredacted assignment shape: %q", stored.ReconcileReason)
	}
}

// TestRejectedLeadRequestExtraction pins the diagnostic request context: only
// a single decodable needs_input object contributes its question or the
// legacy required_input field, never the full payload or unrelated fields.
func TestRejectedLeadRequestExtraction(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"question preferred", `{"status":"needs_input","question":"q1","required_input":"legacy"}`, "q1"},
		{"legacy field", `{"status":"needs_input","required_input":"legacy request"}`, "legacy request"},
		{"question trimmed", `{"status":"needs_input","question":"  spaced  "}`, "spaced"},
		{"other status ignored", `{"status":"done","summary":"s","question":"not a request"}`, ""},
		{"no request fields", `{"status":"needs_input","options":["a"]}`, ""},
		{"undecodable", `{"status":"needs_input","question":`, ""},
		{"fenced object", "```json\n" + `{"status":"needs_input","question":"fenced q"}` + "\n```", "fenced q"},
		{"fenced prose", "```\nprose\n```", ""},
		{"plain prose", "ordinary prose", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rejectedLeadRequest(tc.raw); got != tc.want {
				t.Fatalf("rejectedLeadRequest(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
