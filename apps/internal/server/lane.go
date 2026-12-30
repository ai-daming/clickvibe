package server

// The merge lane serializes the merges of one project onto its target
// branch. Every reviewed candidate that becomes merge-eligible takes one
// lane position, persisted inside its own decision record: the decision's
// atomic git-ref save is the only write, so a restarted Server rebuilds the
// exact order and the exact head from the decisions alone. There is no
// second queue file and no duplicated state.
//
// Ordering rules (issue #569):
//   - A candidate may merge only when no older lane position is still
//     unresolved: merges follow the sequence the candidates became
//     merge-eligible in (strict FIFO per project and target branch).
//   - A candidate waiting for a human approval holds no lane position: a
//     human must never be able to starve the lane. Its approval is bound to
//     its exact head; if a later candidate merged meanwhile, the approval is
//     refused and the candidate re-verifies on the moved baseline.
//   - When the target moved past a candidate's reviewed baseline, the lane
//     synthesizes the candidate onto the current tip, re-runs the project
//     checks and re-enters the normal publish, CI, approval and merge chain
//     — no model runs and no approval carries over.
//   - Conflicts, failed re-verifications or CI, issue edits and affected
//     scopes (#557) return the candidate to the Lead and release the
//     position at once. Only consecutive queue failures on the same
//     baseline count toward the independent pause threshold.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxQueueDrifts bounds consecutive queue failures independently of
// review rounds and hosted CI fixes.
const maxQueueDrifts = 3

// maxLaneEnvGaps bounds the per-machine environment-gap records one lane
// slot carries (#1025): one record per machine, pruned when its scope
// moves on, and never grown past this cap — a further machine simply
// re-judges its environment on the next dispatch.
const maxLaneEnvGaps = 8

// Lane stages of one position.
const (
	laneWait    = "wait"    // parked: an older candidate or a drift holds it back
	laneVerify  = "verify"  // the mechanical re-verification job is dispatched
	laneChecks  = "checks"  // the PR is published and hosted CI is pending
	lanePublish = "publish" // accepted synthesis, the write chain is running
)

// laneSlot is one issue's lane position inside its decision record. While
// Delivery is nil (a candidate parked before its first publish) the slot
// also carries the candidate facts the re-verification needs; a published
// candidate keeps its facts in Delivery alone. The slot persists the issue
// ID and the candidate's branch, so the lane is rebuilt from the decision
// refs alone — no issue list, no host I/O.
type laneSlot struct {
	Stage string `json:"stage"`
	Claim string `json:"claim,omitempty"` // the dispatched verify job's claim
	Note  string `json:"note,omitempty"`  // why the candidate waits

	// Issue is the issue this position belongs to. The decision ref is
	// keyed by a one-way hash, so the scan can only map a record back to
	// its issue through this field.
	Issue    string   `json:"issue,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	Head     string   `json:"head,omitempty"`
	Base     string   `json:"base,omitempty"`
	Digest   string   `json:"digest,omitempty"`
	Review   p.Review `json:"review,omitempty"`
	Evidence string   `json:"evidence,omitempty"`
	Summary  string   `json:"summary,omitempty"`
	// Policy is the delivery-policy snapshot taken when the candidate
	// parked; the single fact that decides whether the candidate may still
	// be carried. Any delivery-rule change — the checks, the spec
	// requirement, the target, the manual gate, the protected branches and
	// paths — changes the policy hash and returns the candidate to a real
	// team round before any dispatch or publish.
	Policy string `json:"policy,omitempty"`
	// PriorPR is the exact PR truth the candidate parked with: the remote
	// identity the queue turn judges every later lookup against. A standing
	// PR whose head predates the local candidate — a normal rework's remote
	// state — stays legitimate through this snapshot; anything else that
	// appeared or moved is external and returns the round.
	PriorPR p.PR `json:"prior_pr,omitempty"`
	// Dispatched makes PriorPR binding across retries of a re-verification.
	// Before the first dispatch the parked candidate can already be on the PR.
	Dispatched bool `json:"dispatched,omitempty"`
	// FeedbackDigest identifies the human feedback the round had verified
	// as read when it parked: a queue dispatch never silently marks later
	// human comments as read.
	FeedbackDigest string `json:"feedback_digest,omitempty"`
	// Queue is the derivation chain the carried candidate stands on when
	// it is itself a synthesis of the recorded review.
	Queue *queueTrace `json:"queue,omitempty"`
	// Approval carries the original trace for whole-change approval on a
	// pure synthesis. Protected-path approval evidence lives on the issue
	// decision and survives withdrawal, rework and re-entry into the lane.
	Approval *approvalTrace `json:"approval,omitempty"`
	// The exact issue version the review judged, kept so a lane return can
	// hand the round's facts to the next Lead.
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	// EnvGaps records, per machine, the latest proved pre-start environment
	// gap a queue re-verification reported for this exact candidate/base
	// scope (#1025 wave 2). Keyed by the authenticated lease RunnerID, each
	// record names its own scope (dispatch base, candidate head, check
	// argv digest), so a moved target, a changed candidate or a changed
	// check configuration leaves a stale record inert — nothing here is
	// cleared by another machine's settlement, and two incompatible
	// machines cannot clear each other's record by alternating claims.
	// A record never changes approval or ordering; it only lets the
	// dispatch gate skip one unchanged incompatible machine.
	EnvGaps map[string]*laneEnvGap `json:"env_gaps,omitempty"`
}

// laneEnvGap is one machine's proved, settled environment gap bound to one
// dispatch scope. Every identity field is re-checked against the current
// lane and configuration before the record gates a dispatch; a record can
// only ever postpone one machine's re-claim, never exempt a result.
type laneEnvGap struct {
	RunnerID   string `json:"runner_id"`
	CheckIndex int    `json:"check_index"`
	ArgvDigest string `json:"argv_digest"`
	// Scope: the exact dispatch baseline and carried candidate head the
	// failed lease synthesized on. A different current scope never matches.
	// (The configured check set is not recorded here: any check or delivery
	// rule change already changes the parked policy hash, which returns the
	// candidate to a real team round before any dispatch.)
	Base string `json:"base"`
	Head string `json:"head"`
	// SynthTree is the independently reproduced synthesis tree the failed
	// run reported; kept as scope evidence, re-derived at settlement.
	SynthTree string `json:"synth_tree,omitempty"`
	// Tool/Version/Stage/Platform/Cause are the bounded diagnostic facts
	// the proved gap carried; they never exempt or identify by themselves.
	Tool     string `json:"tool,omitempty"`
	Version  string `json:"version,omitempty"`
	Stage    string `json:"stage"`
	Platform string `json:"platform"`
	Cause    string `json:"cause,omitempty"`
	// Observation is the environment observation the machine's own claim
	// poll carried when the failed lease was admitted. It is the reference
	// the dispatch gate compares the current poll against; without it the
	// gate can never affirm an unchanged environment.
	Observation *p.EnvObservation `json:"observation,omitempty"`
}

// laneRef is one scanned lane position.
type laneRef struct {
	id  string
	seq int64
	d   decision
}

// scanDecisions reads every decision record: one for-each-ref over the
// decision namespace and one cat-file --batch over the blobs replace the
// issue list entirely — a capped, filtered or stale host list can never
// hide a position or a receipt, reorder the lane or hand one candidate
// another's turn. Each record is mapped back to its revision, so a save
// against it stays exact. A record that cannot be read or parsed may be a
// position or a receipt nobody can see, so the scan fails closed — the
// caller names the pass in its errors. Display readers can read immutable
// blobs without the project lock. Writers hold it across scan and update.
func scanDecisions(ctx context.Context, pr p.Project, what string) (map[string]decision, error) {
	out, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/clickvibe/decisions/")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if out == "" {
		return nil, nil
	}
	// Identical decisions share one blob but still belong to distinct issues.
	refs := map[string][]string{}
	var shas []string
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		if !ok || len(sha) < 8 {
			return nil, fmt.Errorf("%s: malformed decision ref", what)
		}
		if refs[sha] == nil {
			shas = append(shas, sha)
		}
		refs[sha] = append(refs[sha], ref)
	}
	blobs, err := readBlobs(ctx, pr.Path, shas)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if len(blobs) != len(shas) {
		return nil, fmt.Errorf("%s: a decision record could not be read; the scan refuses to advance over an unreadable position", what)
	}
	records := make(map[string]decision, len(shas))
	for sha, blob := range blobs {
		for _, ref := range refs[sha] {
			var d decision
			if err := json.Unmarshal([]byte(blob), &d); err != nil {
				return nil, fmt.Errorf("%s: decision record %s is unreadable: %w", what, sha[:8], err)
			}
			d.revision = sha
			records[ref] = d
		}
	}
	return records, nil
}

// laneEntries rebuilds the project's lane from the decision refs alone. A
// record without a lane slot, or with a slot that names no issue, holds no
// position.
func laneEntries(ctx context.Context, pr p.Project) ([]laneRef, error) {
	records, err := scanDecisions(ctx, pr, "merge queue")
	if err != nil {
		return nil, err
	}
	var lane []laneRef
	for _, d := range records {
		if d.Lane == nil || d.Lane.Issue == "" {
			continue
		}
		lane = append(lane, laneRef{id: d.Lane.Issue, seq: d.Seq, d: d})
	}
	sort.SliceStable(lane, func(a, b int) bool { return lane[a].seq < lane[b].seq })
	return lane, nil
}

// readBlobs reads every named blob with one cat-file --batch process and
// returns the contents keyed by the object name they answered as.
func readBlobs(ctx context.Context, dir string, shas []string) (map[string]string, error) {
	input := strings.Join(shas, "\n") + "\n"
	out, err := git(ctx, dir, []byte(input), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	blobs := map[string]string{}
	for rest := out; ; {
		line, body, tail, ok := cutBatchObject(rest)
		if !ok {
			break
		}
		rest = tail
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[1] == "blob" {
			blobs[fields[0]] = body
		}
	}
	return blobs, nil
}

// cutBatchObject splits the next cat-file --batch record: the header line,
// the content truncated to its declared size, and the tail after the blank
// line that closes the record. The captured output may have its final
// newline trimmed, so the closing blank line is optional on the last
// record. A malformed or missing object ends the stream.
func cutBatchObject(out string) (header, body, tail string, ok bool) {
	header, rest, found := strings.Cut(out, "\n")
	if !found {
		return "", "", "", false
	}
	fields := strings.Fields(header)
	if len(fields) != 3 {
		return "", "", "", false
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil || size < 0 || len(rest) < size {
		return "", "", "", false
	}
	body = rest[:size]
	tail = strings.TrimPrefix(rest[size:], "\n")
	return header, body, tail, true
}

// laneScan returns the project's lane in merge order.
func (s *Server) laneScan(ctx context.Context, pr p.Project) ([]laneRef, error) {
	return laneEntries(ctx, pr)
}

// receiptEntry is one decision record with an unresolved delivery write
// receipt, mapped back to its issue through the record's own issue field.
type receiptEntry struct {
	id string
	d  decision
}

// deliverySettled reports whether a decision carries nothing the receipt
// pass still owes, so a scan or a reloaded eligibility check may skip it.
// Anything pending, an owed completion notice, an owed approval notice or
// the #1106 TerminalReceipt marker keeps the record in. A closed record
// carrying only the pre-#1106 approval-message residue — its approval
// notice and completion notice already settled and nothing pending — also
// stays in: the terminal pass in resolvePending converges that residue
// silently, with zero emits and zero remote reads, and a single scan
// settles it for good. A nonterminal record with only the residue is
// settled here: converging it would mean a remote read, and the recovery
// that legitimately drives it re-reads the field itself.
func deliverySettled(d *decision) bool {
	x := d.Delivery
	if x.Pending != "" || d.FinishNotice != "" || d.ApprovalNotice != "" || x.TerminalReceipt {
		return false
	}
	if x.ApprovalMessage != "" {
		return d.Hold != "closed"
	}
	return true
}

// receiptEntries includes off-list receipts. The caller uses the same
// decision snapshot as claim selection and excludes already resolved IDs.
func receiptEntries(records map[string]decision) []receiptEntry {
	var entries []receiptEntry
	for _, d := range records {
		x := d.Delivery
		if x == nil || x.Issue == "" || deliverySettled(&d) || d.Hold == "paused" || d.Hold == "cancelled" || preMergeHold(&d) {
			// A pre-merge breakpoint (#688) is excluded too: the claim pass's
			// receipt scan must never Get or arm a wait over a human-held
			// breakpoint — a transient lookup failure there would convert the
			// pause into an automatic backoff whose due pass re-drives land.
			continue
		}
		entries = append(entries, receiptEntry{id: x.Issue, d: d})
	}
	return entries
}

// laneEnsureSeq assigns the merge-order number when a candidate actually
// enters the queue: the counter starts above every position the decision
// records still hold, so the order extends instead of reordering across a
// restart, and a returned candidate's fresh entry can never reuse its
// expired number. Called with the issue's keyed write authority held and
// the project merge guard held (every position-entry path takes it), so
// positions cannot be assigned concurrently for one issue or across
// issues of one project.
func (s *Server) laneEnsureSeq(ctx context.Context, pr p.Project, d *decision) error {
	if d.Seq != 0 {
		return nil
	}
	lane, err := laneEntries(ctx, pr)
	if err != nil {
		return err
	}
	var max int64
	for _, e := range lane {
		if e.seq > max {
			max = e.seq
		}
	}
	d.Seq = max + 1
	return nil
}

// laneAhead lists the unresolved positions that must merge before the
// candidate. A candidate that has not taken a position yet waits behind
// every live one; a position holder waits behind the strictly older ones.
// A legacy round without a sequence is blocked only by real holders, which
// keeps the single-candidate flow of older records unchanged.
func (s *Server) laneAhead(ctx context.Context, pr p.Project, d *decision, id string) ([]laneRef, error) {
	lane, err := s.laneScan(ctx, pr)
	if err != nil {
		return nil, err
	}
	var ahead []laneRef
	for _, e := range lane {
		if e.id == id {
			continue
		}
		if d.Seq <= 0 || (e.seq > 0 && e.seq < d.Seq) {
			ahead = append(ahead, e)
		}
	}
	return ahead, nil
}

// laneClear releases the position and its sequence inside the caller's
// decision — a number belongs to a live position, never to a returned,
// paused, approved-out or merged candidate. The surrounding decision save
// persists it — a dropped position can never swallow an error of its own
// write.
func laneClear(d *decision) { d.Lane, d.Seq = nil, 0 }

// laneHandoff keeps a lane round's verifiable facts for the next Lead —
// from the delivery record when the candidate already published, otherwise
// from the parked slot itself. The decision is presented over the review's
// own binding — the candidate the reviewer actually judged — never over a
// synthesized head; a derivation chain the round stands on travels in the
// handoff's queue trace, so the machine evidence never masquerades as
// facts of the reviewed commit. A handoff never authorizes anything.
func laneHandoff(d *decision, reason string) {
	if d.Delivery != nil {
		keepRound(d, reason)
		return
	}
	slot := d.Lane
	if slot == nil {
		return
	}
	h := &p.Handoff{Reason: reason, Digest: slot.Digest, Title: slot.Title, Body: slot.Body,
		Head: slot.Review.Head, Base: slot.Review.Base, Decision: slot.Review.Decision, Message: slot.Review.Message,
		Evidence: slot.Evidence, Summary: slot.Summary}
	if slot.Queue != nil {
		h.Queue = slot.Queue.derivation()
	}
	d.Handoff = h
}

func (d *decision) resetQueueFailures() {
	d.Drifts, d.DriftBase = 0, ""
}

// queueCharge counts each failed verification, interrupted Runner or
// explicit merge refusal. An interruption has no causeBase and preserves
// the last known baseline. A different known baseline starts a new streak.
func (s *Server) queueCharge(ctx context.Context, pr p.Project, i p.Issue, d *decision, cause, causeBase string) (bool, error) {
	if causeBase != "" {
		if d.DriftBase != "" && d.DriftBase != causeBase {
			d.Drifts = 0
		}
		d.DriftBase = causeBase
	}
	d.Drifts++
	if d.Drifts < maxQueueDrifts {
		return false, nil
	}
	reason := "合并队列连续失败已达上限（" + strconv.Itoa(d.Drifts) + "），已暂停等待人工协调：" + cause
	laneHandoff(d, reason)
	d.Delivery = nil
	d.Wait = nil
	laneClear(d)
	d.Hold = "paused"
	d.clearResult()
	d.Detail = reason + " 请排查失败原因后通过恢复入口继续（将按交接上下文重新组织审查），或取消任务。本暂停不消耗审查轮次。"
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	return true, d.save(ctx, pr, i.ID)
}

// withMergeGuard runs fn while holding the project merge guard — the one
// serialization of the shared merge lane and target branch. It is the
// only acquisition form the lane helpers use: the keyLock is not
// reentrant, so a caller that needs the guard deeper in the chain uses
// the *Locked forms below instead of nesting.
func (s *Server) withMergeGuard(ctx context.Context, project string, fn func() error) error {
	ml := s.pl(project)
	if err := ml.lockMerge(ctx); err != nil {
		return err
	}
	defer ml.unlockMerge()
	return fn()
}

// parkCandidate parks a reviewed candidate whose target moved past the
// reviewed baseline before any publish: the candidate facts move into the
// lane slot, no PR exists yet, and the position waits for its mechanical
// re-verification turn. The sequence is assigned here — the moment the
// candidate actually enters the queue. It takes the project merge guard
// itself: two issues parking at once must leave with distinct sequences,
// and a direct merge in flight must see either both positions or a
// strictly larger maximum, never a tie.
func (s *Server) parkCandidate(ctx context.Context, pr p.Project, i p.Issue, d *decision, j p.Job, r p.Result, feedbackDigest string, acceptCandidate func() error) error {
	if _, err := bindDeliveredSpec(d, digest(i), r); err != nil {
		return err
	}
	if err := acceptCandidate(); err != nil {
		return err
	}
	return s.withMergeGuard(ctx, pr.Name, func() error {
		return s.parkCandidateLocked(ctx, pr, i, d, j, r, feedbackDigest)
	})
}

// parkCandidateLocked records a verified task ref with the merge guard held.
func (s *Server) parkCandidateLocked(ctx context.Context, pr p.Project, i p.Issue, d *decision, j p.Job, r p.Result, feedbackDigest string) error {
	if err := s.laneEnsureSeq(ctx, pr, d); err != nil {
		return err
	}
	d.resetQueueFailures()
	d.Lane = &laneSlot{
		Stage: laneWait, Issue: i.ID,
		Note:   "目标分支已推进：等待按序合成重验。",
		Branch: j.Branch, Head: r.Head, Base: r.Review.Base, Digest: r.Review.Digest,
		Review: r.Review, Evidence: r.Evidence, Summary: r.Summary,
		Policy: policy(pr), PriorPR: j.PriorPR, FeedbackDigest: feedbackDigest,
		Title: freshTitle(i, r), Body: freshBody(i, r),
	}
	s.auditDelivery(pr, i, d, "lane", attemptNoted, "候选 "+r.Head+" 进入合并队列（序位重验）："+d.Lane.Note)
	d.Delivery = nil
	d.Hold = "queue"
	d.clearResult()
	d.Detail = "已进入合并队列：" + d.Lane.Note
	// The park is a queue position, not a failure wait: any armed wait
	// described an interrupted step that no longer exists, and a stale one
	// would mask the queue state or gate the turn on an old schedule.
	d.Wait = nil
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	return d.save(ctx, pr, i.ID)
}

// parkDelivery parks a published candidate that may not merge yet. Either
// way the candidate now actually enters the queue, so the position — and
// its sequence — is taken here. When verifyNext is set, the target moved
// past the candidate's own baseline: the candidate must be re-verified, so
// the facts move into the slot and the old failure streak ends. Waiting
// for an older position alone leaves the delivery and streak intact.
// Like parkCandidate, it takes the project merge guard itself; land's
// guarded FIFO section calls parkDeliveryLocked.
func (s *Server) parkDelivery(ctx context.Context, pr p.Project, i p.Issue, d *decision, note string, verifyNext bool) error {
	return s.withMergeGuard(ctx, pr.Name, func() error {
		return s.parkDeliveryLocked(ctx, pr, i, d, note, verifyNext)
	})
}

// parkDeliveryLocked is parkDelivery with the merge guard already held.
func (s *Server) parkDeliveryLocked(ctx context.Context, pr p.Project, i p.Issue, d *decision, note string, verifyNext bool) error {
	if err := s.laneEnsureSeq(ctx, pr, d); err != nil {
		return err
	}
	x := d.Delivery
	slot := &laneSlot{Stage: laneWait, Issue: i.ID, Note: note,
		PriorPR: x.PR, Dispatched: x.Queue != nil, FeedbackDigest: x.FeedbackDigest}
	if x.PR.ID == "" && x.PriorPR != nil {
		slot.PriorPR = *x.PriorPR
	}
	s.auditDelivery(pr, i, d, "lane", attemptNoted, "候选 "+x.PR.Head+" 进入合并队列："+note)
	if verifyNext {
		d.resetQueueFailures()
		// The carried candidate is the accepted head with its exact
		// baseline and its exact policy snapshot: a delivery rule adopted
		// since the publish still surfaces at the queue turn, which judges
		// policy(pr) against this slot. The recorded review keeps its
		// original binding, and the derivation chain the carried candidate
		// stands on travels with it.
		slot.Policy = x.Policy
		slot.Branch, slot.Head, slot.Base = x.PR.Branch, x.PR.Head, x.PR.Base
		slot.Digest, slot.Review = x.Review.Digest, x.Review
		slot.Evidence, slot.Summary = x.Evidence, x.Summary
		slot.Queue = x.Queue
		slot.Title, slot.Body = x.IssueTitle, x.IssueBody
		// The original human approval's evidence travels with the carried
		// candidate: only a slot whose candidate actually holds an approval
		// carries a trace, and only the queue turn may act on it. An
		// unauthorized candidate carries none — nothing to inherit.
		if x.Authorized {
			slot.Approval = x.Approval
		}
		d.Delivery = nil
	} else {
		// The PR stands and no write is in flight; the position only waits
		// for its merge turn, and the delivery record keeps the candidate
		// facts. The distinct pending marker lets the recovery re-drive
		// land — which re-validates everything — while an unknown merge
		// receipt (pending "merge") is never re-written blind. The parked
		// record is no longer a pre-write breakpoint: the marker goes with
		// the transition into the queue.
		x.Pending = "lane"
		x.PreMerge = false
	}
	d.Lane = slot
	d.Hold = "queue"
	d.clearResult()
	d.Detail = "已进入合并队列：" + note
	// The park is a queue position, not a failure wait: any armed wait
	// described an interrupted step that no longer exists, and a stale one
	// would mask the queue state or gate the turn on an old schedule.
	d.Wait = nil
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	return d.save(ctx, pr, i.ID)
}

// queueWithdraw returns a lane candidate to the Lead with its round facts
// kept in the handoff and releases the position and its wait. The next
// team round can still judge the issue-specific protected-path approvals
// against its own verified candidate.
func (s *Server) queueWithdraw(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	laneHandoff(d, reason)
	d.Delivery = nil
	d.Wait = nil
	laneClear(d)
	d.Hold = ""
	d.clearResult()
	d.Detail = reason
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	return d.save(ctx, pr, i.ID)
}

// laneResolveDelivered settles a lane candidate whose PR the remote already
// merged. The caller verified the remote PR identity (exact ID, branch and
// head) first: a local branch tip inside the base alone never proves a
// delivery, and neither does an external PR head that merely equals the
// parked candidate without the merged flag.
func (s *Server) laneResolveDelivered(ctx context.Context, pr p.Project, i p.Issue, d *decision, merged p.PR) error {
	x := d.Delivery
	if x == nil {
		slot := d.Lane
		if slot == nil || slot.Review.Decision != "approve" {
			laneClear(d)
			d.Hold = "needs_input"
			d.clearResult()
			d.Detail = "候选已在外部合入目标分支，但本地没有可核对的交付记录，请人工确认后恢复。"
			return d.save(ctx, pr, i.ID)
		}
		// The remote PR identity was verified against the parked candidate;
		// the recorded round rebuilds the delivery the merge completed — with
		// the exact candidate facts, policy and derivation chain the lane held.
		replacement := &delivery{Issue: i.ID, Policy: slot.Policy, Review: slot.Review, Summary: slot.Summary, IssueTitle: slot.Title, IssueBody: slot.Body, Queue: slot.Queue}
		replacement.PR = p.PR{Branch: slot.Branch, Head: slot.Head, Base: slot.Base}
		if replacement.Policy == "" {
			replacement.Policy = policy(pr)
		}
		x = replacement
		d.Delivery = x
	}
	if merged.ID != "" && x.PR.ID != "" && merged.ID != x.PR.ID {
		return s.queueWithdraw(ctx, pr, i, d, "候选 PR 在队列等待期间被外部以其他 PR 合入，退回独立核对。")
	}
	if merged.Head != "" && merged.Head != x.PR.Head {
		return s.queueWithdraw(ctx, pr, i, d, "外部合入的提交与候选不一致，退回独立核对。")
	}
	id, branch, base := x.PR.ID, x.PR.Branch, x.PR.Base
	if id == "" {
		id = merged.ID
	}
	if branch == "" {
		branch = merged.Branch
	}
	if base == "" {
		base = merged.Base
	}
	x.PR = p.PR{ID: id, Branch: branch, Head: x.PR.Head, Base: base, Merged: true}
	x.Pending = ""
	if !x.Authorized {
		x.Summary = "External merge: " + x.Summary
	}
	laneClear(d)
	d.Hold = "needs_input"
	d.clearResult()
	d.Detail = "Checking merge"
	return s.afterMerge(ctx, pr, i, d)
}

// laneAffectedScope reports the overlap between the carried candidate's
// own patch and everything the target gained since the original review —
// the range a mechanical re-verification must not judge by itself (#557).
// The range is rooted at the exact baseline the review judged (never an
// arbitrary merge-base), and the carried baseline must descend from it and
// from the current tip's history; anything else is a rewritten state the
// lane refuses. Bounded to a handful of paths per diagnostic.
func laneAffectedScope(ctx context.Context, pr p.Project, reviewBase, carriedBase, cand, base string) ([]string, error) {
	patch, err := lanePaths(ctx, pr, carriedBase, cand)
	if err != nil {
		return nil, err
	}
	adv, err := lanePaths(ctx, pr, reviewBase, base)
	if err != nil {
		return nil, err
	}
	var hit []string
	for path := range patch {
		if adv[path] {
			hit = append(hit, path)
		}
	}
	sort.Strings(hit)
	const maxListed = 5
	if len(hit) > maxListed {
		return append(hit[:maxListed:maxListed], fmt.Sprintf("…共 %d 个路径", len(hit))), nil
	}
	return hit, nil
}

// rawTreeDelta is the rename-free, full-hash raw delta between two
// commits. Equal deltas mean identical paths, modes and objects on both sides.
// Ignore repository display settings that can hide or reorder entries.
func rawTreeDelta(ctx context.Context, pr p.Project, from, to string) (string, error) {
	out, err := git(ctx, pr.Path, nil, "diff", "--no-renames", "--raw", "-z", "--no-abbrev",
		"--no-ext-diff", "--no-relative", "--ignore-submodules=none", "-O"+os.DevNull, from, to, "--")
	if err != nil {
		return "", fmt.Errorf("compare candidate tree: %w", err)
	}
	return out, nil
}

// commitParents returns the exact parent list of a commit.
func commitParents(ctx context.Context, pr p.Project, sha string) ([]string, error) {
	out, err := git(ctx, pr.Path, nil, "rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		return nil, fmt.Errorf("merge queue: %w", err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 || fields[0] != sha {
		return nil, fmt.Errorf("merge queue: commit %s did not read back", sha)
	}
	return fields[1:], nil
}

func lanePaths(ctx context.Context, pr p.Project, from, to string) (map[string]bool, error) {
	out, err := git(ctx, pr.Path, nil, "diff", "--no-renames", "--name-only", "-z", from, to, "--")
	if err != nil {
		return nil, fmt.Errorf("merge queue: %w", err)
	}
	paths := map[string]bool{}
	for _, name := range strings.Split(out, "\x00") {
		if name != "" {
			paths[name] = true
		}
	}
	return paths, nil
}

// isAncestorSHA reports whether commit a is an ancestor of commit b in the
// project repository. Exit code 1 is a definitive no; anything else is a
// failed read the caller treats as transient.
func isAncestorSHA(ctx context.Context, pr p.Project, a, b string) (bool, error) {
	if a == b {
		return true, nil
	}
	if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", a, b); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("merge queue: %w", err)
	}
	return true, nil
}
