package bridge

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

// boundQueueDeadline bounds the shared read-only NodeInfo / Snapshot probes
// behind one short deadline: the summary is a best-effort enrichment of an
// acknowledgement (or a pre-model read-only context), never a reason to
// delay the reply it decorates.
const boundQueueDeadline = 500 * time.Millisecond

// Output bounds for the summary. Identities are bounded per key and in
// count, and the whole text is bounded once more at the end, so the result
// stays safe to embed in Feishu texts and model context.
const (
	maxQueueSummaryRunes = 600
	maxQueueIdentities   = 5
	maxQueueKeyRunes     = 48
)

// boundQueueSummary probes the node that owns task with concurrent, bounded
// GET NodeInfo / Snapshot reads and returns a short Chinese summary of the
// slot and queue state around task. It is pure enrichment for (a) read-only
// pre-model context and (b) post-action queued confirmations: it performs no
// writes, never names other tasks beyond their bounded repo#N identity, and
// never requires any other task's title or content.
//
// Degradation contract: each probe is optional. A failed, unsupported or
// timed-out read silently drops its clauses; when nothing observable remains
// the helper returns "" and the caller keeps its base acknowledgement
// unchanged. The helper therefore never fails the caller and never blocks
// past the shared ~500ms deadline (or an earlier caller deadline).
//
// Position claims are deliberately conservative:
//   - the Snapshot is same-node only and never grounds an exact global
//     position (the scheduler fairs across repos and admits parked merges
//     first, neither of which is fully observable on the wire);
//   - a same-repo "约 N 个排在前面" estimate is reported only when a snapshot
//     at least as fresh as the caller's view itself places the target in its
//     queued set, FIFO by (created_at, issue_number), and only in approximate
//     terms;
//   - a snapshot older than the caller's view (its revision is below the
//     action result's revision) never downgrades the caller's newer state nor
//     claims a stale queue position: a queued task may have advanced before
//     the slot query, and contradicting the action result is worse than
//     omitting the estimate;
//   - needs_input tasks may hold worker slots that are not observable from
//     the snapshot, so they are counted as "占用不可见" rather than guessed;
//   - waiting_deps is reported distinctly and no dependency identities are
//     guessed.
func boundQueueSummary(ctx context.Context, client *daemonclient.Client, task daemonclient.Task) string {
	if client == nil {
		return ""
	}
	// Shared short deadline: effective deadline is min(remaining ctx, 500ms).
	ctx, cancel := context.WithTimeout(ctx, boundQueueDeadline)
	defer cancel()

	var (
		mu   sync.Mutex
		info *daemonclient.NodeInfo
		snap *daemonclient.Snapshot
	)
	probes := sync.WaitGroup{}
	probes.Add(2)
	go func() {
		defer probes.Done()
		n, err := client.NodeInfo(ctx)
		if err == nil {
			mu.Lock()
			info = &n
			mu.Unlock()
		}
	}()
	go func() {
		defer probes.Done()
		s, err := client.Snapshot(ctx)
		if err == nil {
			mu.Lock()
			snap = &s
			mu.Unlock()
		}
	}()
	done := make(chan struct{})
	go func() {
		probes.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		// Degrade with whatever landed before the deadline; the remaining
		// probe goroutines observe the cancelled ctx and wind down.
	}

	mu.Lock()
	defer mu.Unlock()
	return composeQueueSummary(info, snap, task)
}

// composeQueueSummary renders the summary text from whatever probes landed.
// It is pure and offline-testable.
func composeQueueSummary(info *daemonclient.NodeInfo, snap *daemonclient.Snapshot, task daemonclient.Task) string {
	// The caller's view may be newer than the snapshot: an action result
	// carries the task's post-mutation revision while the snapshot probe
	// may have raced that mutation. The snapshot copy therefore grounds the
	// reported state and the queue position only when it is at least as
	// fresh as the caller's view (revision compare; a zero caller revision
	// means freshness is unknown, so the snapshot copy is trusted).
	current := task
	var snapTarget *daemonclient.Task // the snapshot's own copy of the target
	if st := findTask(snap, task.ID); st != nil {
		snapTarget = st
		if task.Revision == 0 || st.Revision >= task.Revision {
			current = *st
		}
	}
	// snapQueued: a fresh-enough snapshot itself places the target in its
	// queued set — the only grounding for the position estimate below.
	snapQueued := snapTarget != nil &&
		snapTarget.State == stateQueued &&
		(task.Revision == 0 || snapTarget.Revision >= task.Revision)

	var parts []string

	// Target state clause: label only states actually observed (the
	// snapshot's when it is fresh enough, otherwise the caller's view).
	switch current.State {
	case stateWaitingDeps:
		parts = append(parts, "它正在等待前置依赖完成，暂不占用执行槽位")
	case stateQueued:
		// Slot / queue clauses are appended below.
	case "":
		// No state known on either side: say nothing about the state.
	default:
		if current.State != task.State {
			// Only a fresh-enough snapshot can contradict the caller's
			// view; phrase the observed advance without internal jargon.
			if task.State == stateQueued {
				parts = append(parts, fmt.Sprintf("节点快照显示它最新状态已是「%s」，不再是排队等待", queueStateLabel(current.State)))
			} else {
				parts = append(parts, fmt.Sprintf("节点快照显示它当前状态是「%s」", queueStateLabel(current.State)))
			}
		} else {
			parts = append(parts, fmt.Sprintf("它当前状态是「%s」", queueStateLabel(current.State)))
		}
	}

	if info != nil {
		if info.Draining != nil && *info.Draining {
			parts = append(parts, "节点正在排空升级，暂停接收新任务")
		}
		if info.Slots != nil && info.Slots.Used != nil && info.Slots.Capacity != nil {
			parts = append(parts, fmt.Sprintf("节点并发槽位 %d/%d 已占用", *info.Slots.Used, *info.Slots.Capacity))
		}
	}

	if snap != nil {
		var actives []daemonclient.Task
		opaque := 0 // needs_input: slot hold is not observable from the snapshot
		queuedTotal := 0
		for _, t := range snap.Tasks {
			switch t.State {
			case stateRunning, stateReviewing, stateMerging:
				if t.ID != task.ID {
					actives = append(actives, t)
				}
			case stateNeedsInput:
				if t.ID != task.ID {
					opaque++
				}
			case stateQueued:
				queuedTotal++
			}
		}
		if len(actives) > 0 {
			clause := "正在执行：" + strings.Join(boundedIdentities(actives), "、")
			if hidden := len(actives) - min(len(actives), maxQueueIdentities); hidden > 0 {
				clause += fmt.Sprintf("（等 %d 个）", len(actives))
			}
			parts = append(parts, clause)
		}
		if opaque > 0 {
			parts = append(parts, fmt.Sprintf("另有 %d 个等待输入任务的槽位占用暂不可见", opaque))
		}
		if queuedTotal > 0 {
			parts = append(parts, fmt.Sprintf("节点当前排队任务共 %d 个", queuedTotal))
		} else {
			parts = append(parts, "节点当前没有排队任务")
		}
		// Approximate same-repo position, only when a fresh-enough snapshot
		// itself places the target in its queued set; a snapshot older than
		// the action result must not claim a stale position, because the
		// task may have advanced before the slot query. The estimate follows
		// the observable same-repo FIFO order (created_at, then
		// issue_number) — resume_state is not on the wire and the daemon's
		// merge priority is not observable, so it stays approximate. The
		// ordering uses the snapshot's own copy of the target.
		if snapQueued {
			if ahead := sameRepoAhead(snap, current); ahead > 0 {
				parts = append(parts, fmt.Sprintf("本仓库内约 %d 个排队任务排在它前面", ahead))
			}
		}
	}

	if len(parts) == 0 {
		return ""
	}
	return truncateRunes(strings.Join(parts, "；")+"。", maxQueueSummaryRunes)
}

// findTask returns the snapshot entry with the given id, or nil.
func findTask(snap *daemonclient.Snapshot, id string) *daemonclient.Task {
	if snap == nil || id == "" {
		return nil
	}
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == id {
			return &snap.Tasks[i]
		}
	}
	return nil
}

// queueStateLabel renders a daemon task state in plain Chinese. It is the
// queue-summary label set; the fuller acknowledgement labels live in
// stateLabel (text.go).
func queueStateLabel(state string) string {
	switch state {
	case stateWaitingDeps:
		return "等待依赖"
	case stateQueued:
		return "排队中"
	case stateRunning:
		return "运行中"
	case stateNeedsInput:
		return "等待输入"
	case stateReviewing:
		return "审查中"
	case stateReadyMerge:
		return "待合并"
	case stateMerging:
		return "合并中"
	case stateMerged:
		return "已合并"
	case stateReconcile:
		return "对账中"
	case stateCancelled:
		return "已取消"
	default:
		return truncateRunes(state, 24)
	}
}

// boundedIdentities renders up to maxQueueIdentities task identities as
// bounded repo#N keys, ordered deterministically by (repo, issue number,
// id). Titles and other contents are never included.
func boundedIdentities(tasks []daemonclient.Task) []string {
	sorted := append([]daemonclient.Task(nil), tasks...)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.IssueNumber != b.IssueNumber {
			return a.IssueNumber < b.IssueNumber
		}
		return a.ID < b.ID
	})
	keys := make([]string, 0, min(len(sorted), maxQueueIdentities))
	for _, t := range sorted[:min(len(sorted), maxQueueIdentities)] {
		keys = append(keys, boundedIdentity(t))
	}
	return keys
}

// boundedIdentity renders one task as its bounded repo#N issue key.
func boundedIdentity(t daemonclient.Task) string {
	key := t.IssueKey
	if key == "" {
		key = t.Repo + "#" + strconv.Itoa(t.IssueNumber)
	}
	return truncateRunes(key, maxQueueKeyRunes)
}

// sameRepoAhead counts the target's same-repo queued competitors ahead of it
// under the observable in-repo FIFO order (created_at, then issue_number).
func sameRepoAhead(snap *daemonclient.Snapshot, task daemonclient.Task) int {
	ahead := 0
	repo := strings.ToLower(strings.TrimSpace(task.Repo))
	for _, t := range snap.Tasks {
		if t.ID == task.ID || t.State != stateQueued {
			continue
		}
		if strings.ToLower(strings.TrimSpace(t.Repo)) != repo {
			continue
		}
		if queueOrderBefore(t, task) {
			ahead++
		}
	}
	return ahead
}

// queueOrderBefore reports whether a precedes b under the in-repo FIFO rule
// (created_at, then issue_number).
func queueOrderBefore(a, b daemonclient.Task) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	return a.IssueNumber < b.IssueNumber
}
