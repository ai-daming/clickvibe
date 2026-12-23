package team

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Worker incremental progress sync (#803, interface skeleton — wave 1).
//
// Scope of this file: the minimal internal interface, shared fields and
// compilable placeholders for observing a Worker's own commits after tool
// returns (native shell and cv_exec, success and failure exits), for the
// lifecycle touch points (finish via cv_done / finishWorker, reclaim
// continuation, withdrawal), and for building and serially sending the
// per-worker progress snapshot. Actual tool wiring, lifecycle call sites
// and snapshot upload implementation land in later waves; tests and Node
// end-to-end work are out of scope here.
//
// Lock and timing conventions (binding for every later wave):
//
//   - Shared state lives in member.sync (workerSyncState) and is guarded
//     exclusively by t.mu. There is no second lock for these fields.
//   - Git inspection of the worker clone and the upload never run under
//     t.mu (same rule as captureCommits and devProgress.save). A hook
//     snapshots what it needs under t.mu, releases it, then inspects and
//     sends.
//   - Sends serialize per claim through the existing progress machinery:
//     t.progressMu guards request/finalize, and the actual upload goes
//     through the claim's devProgress serial saver with the same progress
//     reference and Git channel as integration candidates. There is no
//     separate worker upload path, no polling loop, and no per-worker
//     sender goroutine.
//   - A send callback (or the saver's confirmation) re-checks under t.mu
//     that the member still runs the same clone (same m.wt) and the same
//     delegation round (same m.deleg) it was launched for. A stale
//     callback after reclaim, re-dispatch or withdrawal is dropped: it
//     must never revive state cleared by resetWorkerProgress, and a
//     cleared last item must still be synced (the empty diff is a real
//     state, not a skip).
//   - "Local committed" (clone HEAD advanced past member.sync.head) and
//     "server confirmed" (member.sync.head equals that HEAD) are distinct
//     states; a failed upload keeps the previous confirmed version and the
//     original task error untouched, logs a bounded redacted phase+cause
//     diagnostic, and never blocks the heartbeat or crosses into another
//     claim.
//   - Only the latest reachable head of one observation round is sent
//     (consecutive commits collapse), and HEAD-and-status-unchanged is a
//     no-op resend guard keyed on member.sync.
//   - Only a member that is executing a dispatch (role "worker", live
//     worktree m.wt, own delegation round) is observed. Discussion
//     replies, verification copies, private experiments, Lead, Reviewer
//     and check copies never sync.

// workerSyncState is the per-member share of the incremental progress
// sync. All fields are guarded by t.mu and reset whenever the member
// starts a new delegation round or is withdrawn (resetWorkerProgress).
type workerSyncState struct {
	// head is the last server-confirmed full HEAD SHA of this member's
	// clone within the current delegation round; "" means nothing has
	// been confirmed yet. It marks the "server confirmed" boundary: a
	// clone HEAD beyond it is locally committed but not yet saved.
	head string
	// clean records whether the worktree was clean at the confirmed
	// head. A later observation skips the resend only when HEAD is
	// unchanged and the clean flag still matches.
	clean bool
	// inFlight marks an enqueued, not-yet-confirmed snapshot. The next
	// observation may coalesce into it but must not conclude from it;
	// only a confirmed callback advances head/clean.
	inFlight bool
}

// observeWorkerTool is the tool-return observation entry point. Native
// tool wrappers and cv_exec call it after a tool returns — on success and
// failure exits alike, before the next model turn, without awaiting the
// send. It must stay cheap on the unchanged path: read the clone's HEAD
// and status outside t.mu, compare against member.sync, and request a
// send only on a change.
//
// Wave-1 placeholder: it resolves the member's live state under t.mu and
// returns immediately when there is nothing eligible to observe. Later
// waves add the clone inspection and the send request.
func (t *team) observeWorkerTool(ctx context.Context, m *member) {
	if m == nil || ctx.Err() != nil {
		return
	}
	t.mu.Lock()
	eligible := m.role == "worker" && !m.stopped && m.wt != "" &&
		m.deleg > 0 && !m.sync.inFlight
	t.mu.Unlock()
	if !eligible {
		return
	}
	// TODO(#803 wave 2): inspect HEAD and status in m.wt (outside t.mu),
	// skip when HEAD and cleanliness both match m.sync, collapse a run of
	// consecutive commits to the latest reachable head, and call
	// t.requestWorkerProgress.
}

// requestWorkerProgress builds the per-worker snapshot for the member's
// confirmed-eligible state and enqueues it on the claim's serial progress
// saver. head is the observed full HEAD SHA; clean reports whether the
// worktree was clean at that head. An unchanged state (same head, same
// cleanliness) is a no-op.
//
// Wave-1 placeholder: it marks the send in flight under t.mu and returns
// without uploading; wave 3 constructs the protocol.ProgressCommitMeta
// (Base = the member's effective round base, Sources = the observed head,
// Digest = the job digest, parallel v2 Workers carried forward like
// recordProgress does) and hands it to the existing devProgress.request,
// confirming via confirmWorkerProgress.
func (t *team) requestWorkerProgress(m *member, head string, clean bool) {
	if m == nil {
		return
	}
	t.mu.Lock()
	if m.sync.head == head && m.sync.clean == clean {
		t.mu.Unlock()
		return
	}
	m.sync.inFlight = true
	t.mu.Unlock()
	// TODO(#803 wave 3): build the snapshot meta, request the serial save
	// on the claim's devProgress, and on completion call
	// t.confirmWorkerProgress with the observed round and head.
}

// confirmWorkerProgress is the asynchronous send callback. It verifies —
// under t.mu, after the upload finished — that the member still runs the
// clone and delegation round the send was launched for, then advances the
// confirmed boundary. A stale callback after reclaim, re-dispatch or
// withdrawal is dropped without reviving anything; a failed upload keeps
// the previous confirmed version and the original task error untouched.
func (t *team) confirmWorkerProgress(m *member, deleg int, wt, head string, clean bool, err error) {
	if m == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if m.deleg != deleg || m.wt != wt {
		return // stale callback: never revives a reset round
	}
	m.sync.inFlight = false
	if err != nil {
		// Keep member.sync.head/clean as the last server-confirmed version.
		// TODO(#803 wave 3): bounded redacted phase+cause diagnostic via
		// t.logBestEffort; never mask the task's own result.
		return
	}
	m.sync.head, m.sync.clean = head, clean
}

// resetWorkerProgress invalidates the member's sync state at the
// lifecycle boundaries: a new delegation round on dispatch or reclaim
// continuation (续派) and a withdrawal (撤回). It bumps nothing the
// callbacks could miss — every in-flight callback is dropped by the
// round/clone check in confirmWorkerProgress, so late writes can never
// resurrect a cleared state or cross into another claim.
func (t *team) resetWorkerProgress(m *member) {
	if m == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	m.sync = workerSyncState{}
}

// workerProgressFailure renders a bounded, redacted one-line cause for an
// upload failure, naming the phase it failed in. It reuses the run's
// existing redaction and diagnostic-tail helpers so a worker-progress
// failure reads like every other bounded failure diagnostic and never
// masks the original task error.
func workerProgressFailure(phase string, err error) string {
	return phase + ": " + oneLine(redactSecrets(protocol.DiagnosticTail(err.Error())))
}
