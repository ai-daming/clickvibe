package team

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Worker tool-return observation and the bounded upload failure diagnostic
// (#803). Committed objects only are imported from the private clone into
// the claim repository; uncommitted files never enter a snapshot.

type workerProgressRound struct {
	wt    string
	deleg int
}

type workerSyncState struct {
	head      string // last server-confirmed HEAD for the current delegation round
	clean     bool   // cleanliness observed at that confirmed HEAD
	seenHead  string // latest locally observed/requested HEAD
	seenClean bool
	seenValid bool
}

// observeWorkerTool is the tool-return observation entry point. Native tool
// wrappers and cv_exec call it after a tool returns, on success and failure
// exits alike, before the next model turn. It is cheap on the unchanged
// path: read HEAD and status outside t.mu, then request a snapshot only when
// the copy is eligible and the observed state changed.
func (t *team) observeWorkerTool(ctx context.Context, m *member, snaps ...*nativeCheckoutSnapshot) {
	if m == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	t.mu.Lock()
	if t.job.Queue != nil || t.progressSaver == nil || !t.progressV2EnabledLocked() ||
		m.role != "worker" || m.stopped || m.wt == "" || m.deleg <= 0 {
		t.mu.Unlock()
		return
	}
	wt, deleg := m.wt, m.deleg
	source := protocol.WorkerSource{Session: t.session, Member: m.id, Delegation: deleg}
	seenHead, seenClean, seenValid := m.sync.seenHead, m.sync.seenClean, m.sync.seenValid
	start := m.start
	t.ensureProgressWorkersLocked()
	idx := progressWorkerIndex(t.progressWorkers, source)
	entryExists := idx >= 0
	entryHead := ""
	if entryExists {
		entryHead = t.progressWorkers[idx].Head
		if t.progressWorkers[idx].Start != "" {
			start = t.progressWorkers[idx].Start
		}
	}
	t.mu.Unlock()

	var head string
	var clean bool
	var err error
	if len(snaps) > 0 && snaps[0] != nil {
		snap := snaps[0]
		if strings.TrimSpace(snap.HeadErr) != "" {
			return
		}
		head = strings.TrimSpace(snap.Head)
		// An unreadable status does not prove the tree clean; it also is not
		// reported as dirty. HEAD observation can still sync committed code.
		clean = strings.TrimSpace(snap.StatusErr) == "" && strings.TrimSpace(snap.Status) == ""
	} else {
		head, clean, err = inspectWorkerCheckout(ctx, wt)
		if err != nil {
			t.logWorkerProgressFailure("observe", err)
			return
		}
	}
	if !fullGitSHA(head) {
		return
	}

	t.mu.Lock()
	if m.stopped || m.wt != wt || m.deleg != deleg {
		t.mu.Unlock()
		return // stale observation after stop/re-dispatch
	}
	if seenValid && seenHead == head && seenClean == clean {
		t.mu.Unlock()
		return
	}
	// No committed work yet in this round: nothing to import or save.
	if !entryExists && (start == "" || head == start) {
		m.sync.seenHead, m.sync.seenClean, m.sync.seenValid = head, clean, true
		t.mu.Unlock()
		return
	}
	if !fullGitSHA(head) || !fullGitSHA(start) {
		t.mu.Unlock()
		return
	}
	needImport := !entryExists || entryHead != head
	from := start
	if entryExists && entryHead != "" {
		from = entryHead
	}
	if !fullGitSHA(from) || from == head {
		needImport = false
	}
	t.mu.Unlock()

	if needImport {
		// The private clone must still contain the previously observed
		// head on the way to the new head: a rewrite can never move the
		// confirmed boundary backwards.
		ok, err := privateGitIsAncestor(ctx, wt, from, head)
		if err != nil {
			t.logWorkerProgressFailure("ancestry check", err)
			return
		}
		if !ok {
			t.logWorkerProgressFailure("ancestry", fmt.Errorf("HEAD %s does not preserve %s", short(head), short(from)))
			return
		}
		if err := importPrivateCommits(ctx, t.repo, wt, from, head); err != nil {
			t.logWorkerProgressFailure("import", err)
			return
		}
		if ok, err := gitIsAncestor(ctx, t.repo, from, head); err != nil {
			t.logWorkerProgressFailure("import verify", err)
			return
		} else if !ok {
			t.logWorkerProgressFailure("import verify", fmt.Errorf("imported HEAD %s does not preserve %s", short(head), short(from)))
			return
		}
	}

	full, queued := func() (full, queued bool) {
		// Serialize the final apply with cv_done handback, withdrawal and
		// adoption sync; Git ancestry checks stay outside t.mu.
		t.workerProgressMu.Lock()
		defer t.workerProgressMu.Unlock()
		apply := func() bool {
			_, full := t.upsertProgressWorkerLocked(source, start, head, false)
			m.sync.seenHead, m.sync.seenClean, m.sync.seenValid = head, clean, true
			return full
		}
		t.mu.Lock()
		if m.stopped || m.wt != wt || m.deleg != deleg {
			t.mu.Unlock()
			return false, false
		}
		idx2 := progressWorkerIndex(t.progressWorkers, source)
		if idx2 < 0 {
			if entryExists {
				t.mu.Unlock()
				return false, false // removed concurrently by a stop
			}
			full := apply()
			t.mu.Unlock()
			return full, true
		}
		curHead := t.progressWorkers[idx2].Head
		if t.progressWorkers[idx2].Start != start {
			t.mu.Unlock()
			return false, false
		}
		if curHead == head || (entryExists && curHead == entryHead) {
			full := apply()
			t.mu.Unlock()
			return full, true
		}
		t.mu.Unlock()
		// Another observation/commit already moved this round's head. Only
		// advance when our imported head strictly contains the current one;
		// an older concurrent observation must never overwrite a newer HEAD.
		ok, err := gitIsAncestor(ctx, t.repo, curHead, head)
		if err != nil || !ok {
			return false, false
		}
		t.mu.Lock()
		if m.stopped || m.wt != wt || m.deleg != deleg {
			t.mu.Unlock()
			return false, false
		}
		idx2 = progressWorkerIndex(t.progressWorkers, source)
		if idx2 < 0 || t.progressWorkers[idx2].Head != curHead || t.progressWorkers[idx2].Start != start {
			t.mu.Unlock()
			return false, false // state moved while checking; preserve the newer observation
		}
		full = apply()
		t.mu.Unlock()
		return full, true
	}()
	if full {
		t.noteWorkerProgressFull(m.id, deleg, head)
	}
	if queued {
		t.queueV2Progress(ctx)
	}
}

func privateGitIsAncestor(ctx context.Context, wt, ancestor, descendant string) (bool, error) {
	return isolatedCommand(sandboxCommand).privateGitIsAncestor(ctx, wt, ancestor, descendant)
}

func (build isolatedCommand) privateGitIsAncestor(ctx context.Context, wt, ancestor, descendant string) (bool, error) {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, waitStarted, err := build.gitCommand(dctx, []string{"merge-base", "--is-ancestor", ancestor, descendant}, wt)
	if err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	if err := waitStarted(); err != nil {
		// The isolated inner git never launched: cancel and reap the outer
		// process, then fail explicitly. The error is not an ExitError, so
		// git's own "not an ancestor" exit code 1 stays distinguishable
		// from an isolation launch failure (issue #904 C).
		cancel()
		_ = cmd.Wait()
		return false, innerLaunchFailure(err)
	}
	err = cmd.Wait()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func inspectWorkerCheckout(ctx context.Context, wt string) (string, bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := privateGit(cctx, wt, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", false, fmt.Errorf("phase head: %w", err)
	}
	head := strings.TrimSpace(raw)
	if !fullGitSHA(head) {
		return "", false, errors.New("phase head: invalid full commit SHA")
	}
	st, err := privateGit(cctx, wt, "", "status", "--porcelain")
	if err != nil {
		return "", false, fmt.Errorf("phase status: %w", err)
	}
	return head, strings.TrimSpace(st) == "", nil
}

// logWorkerAnswerBestEffort marks a validated answer-only round whose
// assign event already exists. The Server excludes that delegation from
// newerRound/continued so the previous confirmed handback stays applicable.
// A failed marker write is best-effort and never changes the task result.
func (t *team) logWorkerAnswerBestEffort(ctx context.Context, m *member, deleg int) {
	if m == nil || deleg <= 0 || t.sink == nil {
		return
	}
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	ev := t.outboundEvent(protocol.Event{
		ID: t.newEventID(), Agent: m.id, Role: m.role, Kind: "worker_answer",
		To: "lead", Delegation: deleg, Text: "answer only: no work handback",
	})
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ev = t.stampEvent(ev)
	_ = t.sink.Log(wctx, ev)
}

func (t *team) logWorkerProgressFailure(phase string, err error) {
	if err == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cause := workerProgressFailure(phase, errors.New(t.failureCauseText(err.Error())))
	t.logBestEffort(ctx, "team", "system", "note", "", "worker progress failed: "+cause)
}

// workerProgressFailure renders a bounded, redacted one-line cause for an
// upload/observation failure, naming the phase it failed in.
func workerProgressFailure(phase string, err error) string {
	if err == nil {
		return phase
	}
	return phase + ": " + oneLine(redactSecrets(protocol.DiagnosticTail(err.Error())))
}
