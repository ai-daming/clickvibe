package server

// Issue #1025, server side: settlement of a proved pre-start environment
// gap on a queue re-verification. A proved gap keeps the queue head and
// its re-verification counters unchanged and records the gap on the
// reporting machine so the dispatch gate can skip one unchanged
// incompatible machine. It never charges a drift, never pauses the head
// and never returns the round — whatever machine or baseline the report
// came from. Unproved reports, real interruptions and ordinary failures
// keep the conservative settlement; external receipts that already
// happened are reconciled before anything parks.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// provedQueueEnvGap reports whether a non-ready queue result carries a
// proved pre-start environment gap bound to this exact lease round
// (#1025). The allowlist is conservative and fail-closed:
//
//   - the result is exactly the dedicated disposition — status "wait"
//     with no interruption payload and no ready payload mixed in;
//   - the lane position is the active head in its current review, and
//     the report binds to the lease's exact dispatch baseline, carried
//     candidate and candidate baseline;
//   - it names a real configured check whose current argv digest matches;
//   - its synthesis tree reproduces independently from the Server's own
//     base+head comparison (#1022);
//   - the stage names one of the shared positive categories — a host
//     entry gap, a release entry gap, or a cache gap whose unconfigured
//     form the machine's own admitted poll observation positively
//     affirms (the gap's typed unconfigured-cache marker backed by the
//     machine's own admitted host fact). No diagnostic text is ever parsed; a spec,
//     provision, release-path, write-guard, validate or npm stage is
//     structurally valid wire vocabulary but never a qualifying gap.
//
// Any failed identity leaves the result unproved and keeps the
// conservative settlement.
func (s *Server) provedQueueEnvGap(ctx context.Context, pr p.Project, key string, slot *laneSlot, j p.Job, r p.Result) (*p.EnvMissing, bool) {
	m := r.EnvMissing
	if slot == nil || slot.Stage != laneVerify || slot.Head != j.Head || slot.Claim != key {
		return nil, false
	}
	if m == nil || r.Status != "wait" || r.Wait != nil || r.Head != "" || !m.Valid() {
		return nil, false
	}
	// A task-scoped report (#1024) describes an ordinary claim, never a
	// queue synthesis: it can never prove a queue gap even when its
	// incidental fields collide with this lease's.
	if m.Scope == p.EnvScopeTask {
		return nil, false
	}
	qv := j.Queue
	if qv == nil || m.Base != qv.Base || m.Head != j.Head || m.CandidateBase != qv.CandidateBase {
		return nil, false
	}
	// The lease must be the re-verification of this exact lane round: its
	// carried review binding is the slot's own, byte for byte. A lease
	// dispatched against a rewritten review never proves a gap for it.
	if !sameReview(qv.Review, slot.Review) {
		return nil, false
	}
	if m.CheckIndex >= len(pr.Checks) || p.EnvMissingArgvDigest(pr.Checks[m.CheckIndex]) != m.ArgvDigest {
		return nil, false
	}
	// The report must describe the queue's own synthesis, reproduced
	// here without executing anything. A read failure is a failed proof,
	// never a granted exemption.
	tree, err := synthTreeSHA(ctx, pr.Path, qv.Base, j.Head)
	if err != nil || tree != m.SynthTree {
		return nil, false
	}
	switch m.Stage {
	case p.EnvStageHostEntry, p.EnvStageReleaseEntry:
		l, lerr := s.currentLease(key, false)
		if lerr != nil {
			return nil, false
		}
		// The report's declared platform must match the machine's own
		// admitted observation. Without an admitted observation the gap's
		// own facts stand alone: the gate can never affirm an unchanged
		// environment later, so nothing is suppressed by it either.
		if l.Observation != nil && l.Observation.Platform.String() != m.Platform.String() {
			return nil, false
		}
		return m, true
	case p.EnvStageCache:
		// The wire stage alone cannot tell an unconfigured cache from a
		// refused, unreadable or unprobed one: an empty cache token also
		// happens when the probe simply failed, and a blank config is a
		// managed default — so "version set, token empty" is never
		// unconfigured. The positive proof is the typed EnvMissing
		// CacheUnconfigured marker, which Valid() admits only at the cache
		// stage; the machine's own admitted observation must still name the
		// host family (an absent host fact stays unproved) without a cache
		// digest contradicting the marker, and its platform must match the
		// report's. The host version may be absent and never blocks the
		// proof; the cause text is never parsed.
		if !m.CacheUnconfigured {
			return nil, false
		}
		l, lerr := s.currentLease(key, false)
		if lerr != nil || l.Observation == nil {
			return nil, false
		}
		if l.Observation.Platform.String() != m.Platform.String() {
			return nil, false
		}
		for _, f := range l.Observation.Tools {
			if f.Tool == m.Tool {
				if f.Cache == "" {
					return m, true
				}
				return nil, false
			}
		}
		return nil, false
	}
	return nil, false
}

// queueEnvGapPark settles one proved environment gap: the queue head keeps
// its position and its re-verification counters — no drift is charged and
// the head is never paused for a proved gap, whatever machine or baseline
// reported it — and the gap is recorded per machine so the dispatch gate
// can skip one unchanged incompatible machine. The already-happened
// external truth is reconciled before anything parks: a delivery, an
// external closure or an external PR change outranks the environment and
// settles exactly like the ready path would. Real interruptions and
// ordinary failures never reach here.
// Called from queueFinish with the head issue's keyed lock held.
func (s *Server) queueEnvGapPark(ctx context.Context, pr p.Project, key string, i p.Issue, d *decision, base string, m *p.EnvMissing, qv *p.QueueVerify) error {
	slot := d.Lane
	if slot == nil || qv == nil {
		return fmt.Errorf("queue finish: environment gap without a lane position")
	}
	h := s.hosts[pr.Name]
	// 结果不明先对账: the external receipt that already exists is read
	// before the environment parks the head. A transient read waits like
	// every other transient read; it never counts as a failure.
	old, err := h.Lookup(ctx, i.ID, slot.Branch)
	if err != nil {
		if p.IsTransient(err) {
			return errors.Join(s.queueWait(ctx, pr, i, d, err), s.release(ctx, key, i, d))
		}
		return err
	}
	if old.Merged {
		// A claimed merge is a delivery only over the project's exact
		// nonempty target and the exact parked candidate — the queueTurn
		// rule: a PR with no recorded target never proves this project's
		// delivery, and neither does any other head.
		inTarget := false
		if old.Base != "" {
			if old.Base == base {
				inTarget = true
			} else if ok, aerr := isAncestorSHA(ctx, pr, old.Base, base); aerr != nil {
				return aerr
			} else {
				inTarget = ok
			}
		}
		if !inTarget {
			return errors.Join(s.queueWithdraw(ctx, pr, i, d, "候选 PR 的合入记录不指向当前目标分支，无法确认交付，退回独立核对。"), s.release(ctx, key, i, d))
		}
		if old.Head != slot.Head {
			return errors.Join(s.queueWithdraw(ctx, pr, i, d, "候选 PR 在重验期间被外部以其他提交合入，退回独立核对。"), s.release(ctx, key, i, d))
		}
		// The exact remote identity held: the delivery resolves and the
		// live lease settles with it.
		return errors.Join(s.laneResolveDelivered(ctx, pr, i, d, old), s.release(ctx, key, i, d))
	}
	if old.Closed {
		return errors.Join(s.queueWithdraw(ctx, pr, i, d, "候选 PR 在重验期间被外部关闭，退回独立核对。"), s.release(ctx, key, i, d))
	}
	if queuePRChanged(old, slot.PriorPR) {
		reason := "候选 PR 在重验期间被外部改动，退回独立核对。"
		if old.ID != "" && slot.PriorPR.ID == "" {
			reason = "候选 PR 在重验期间被外部建立，退回独立核对。"
		}
		return errors.Join(s.queueWithdraw(ctx, pr, i, d, reason), s.release(ctx, key, i, d))
	}
	if err := currentHead(ctx, pr, slot.Branch, slot.Head); err != nil {
		// The branch moved externally while the job ran; nothing parks
		// over an unknown state.
		return errors.Join(s.queueWithdraw(ctx, pr, i, d, "任务分支在重验期间被外部改动，退回独立处理："+Safe(err)), s.release(ctx, key, i, d))
	}
	// Record the gap on the machine that reported it, grounded in its own
	// admitted observation. A lease without an authenticated RunnerID
	// records no machine-scoped reference; the next dispatch simply
	// re-judges the environment.
	l, lerr := s.currentLease(key, false)
	if lerr == nil && l.RunnerID != "" {
		if slot.EnvGaps == nil {
			slot.EnvGaps = map[string]*laneEnvGap{}
		}
		// Records are bounded two ways: one record per machine (keyed by
		// the authenticated RunnerID), and records whose scope has moved
		// on — another baseline, another candidate, a changed check — are
		// pruned here, so a map never grows over old scopes and two
		// machines can never clear each other's current-scope record by
		// alternating claims. A full map simply stops recording: the next
		// dispatch re-judges the environment normally instead of
		// fabricating an eviction or entering a retry loop.
		if _, known := slot.EnvGaps[l.RunnerID]; !known && len(slot.EnvGaps) >= maxLaneEnvGaps {
			// skip recording
		} else {
			slot.EnvGaps[l.RunnerID] = &laneEnvGap{
				RunnerID: l.RunnerID, CheckIndex: m.CheckIndex, ArgvDigest: m.ArgvDigest,
				Base: qv.Base, Head: slot.Head,
				SynthTree: m.SynthTree,
				Tool:      m.Tool, Version: m.Version, Stage: m.Stage,
				Platform: m.Platform.String(), Cause: m.Cause,
				Observation: l.Observation,
			}
		}
		for id, g := range slot.EnvGaps {
			if g.Base != qv.Base || g.Head != slot.Head || g.CheckIndex >= len(pr.Checks) ||
				p.EnvMissingArgvDigest(pr.Checks[g.CheckIndex]) != g.ArgvDigest {
				delete(slot.EnvGaps, id)
			}
		}
	}
	// Keep the head and its counters exactly as they were: a proved gap
	// charges no drift and never pauses, so the park below is all that
	// changes. The user-facing detail names the check index and the
	// executable the machine lacked, with the cause kept bounded and
	// redacted — never a raw credential.
	check := ""
	if m.CheckIndex < len(pr.Checks) {
		check = strings.Join(pr.Checks[m.CheckIndex], " ")
	}
	detail := fmt.Sprintf("（第 %d 项检查", m.CheckIndex)
	if check != "" {
		detail += "（" + check + "）"
	}
	detail += "因缺少可执行文件 " + m.Tool + " 未能启动：" + p.Diagnostic(m.Cause)
	slot.Stage, slot.Claim = laneWait, ""
	s.applyLeaseRunToDecision(d, key, s.now())
	d.Hold = "queue"
	d.clearResult()
	d.Detail = "已进入合并队列：" + d.Lane.Note + detail + "已保留队首与重验计数；环境恢复、配置变化或其他机器将重新派发正式重验。）"
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	return s.release(ctx, key, i, d)
}

// envGapDispatchBlock reports why the polling machine must not receive
// this dispatch yet. A record only matches when every scoping fact still
// holds: the same authenticated RunnerID, the same dispatch baseline and
// carried candidate (a moved target or a changed candidate re-judges), a
// check configuration whose argv still digests to the recorded value, and
// a current observation that the machine's own admitted reference can
// positively affirm as unchanged in the gap-named family and platform
// (version and sibling equal, plus the stage's own cache judgement: a
// host-entry gap never proved anything about the cache, a release-entry
// gap needs the release listing known on both sides, and the typed
// unconfigured-cache gap is affirmed by the token staying equally
// absent — anything that appeared, disappeared, moved or is unknown
// where the stage proved facts re-runs the normal formal verification).
// Anything else — no record, another machine, no observation on either
// side, a changed or absent family fact — re-runs the normal formal
// verification: another machine, a recovered environment or a changed
// configuration is the only way forward, and none of them is ever
// charged or paused away.
func envGapDispatchBlock(gaps map[string]*laneEnvGap, pr p.Project, base, tip, runnerID string, obs *p.EnvObservation) string {
	if runnerID == "" {
		return ""
	}
	g := gaps[runnerID]
	if g == nil || g.Base != base || g.Head != tip {
		return ""
	}
	if g.CheckIndex >= len(pr.Checks) || p.EnvMissingArgvDigest(pr.Checks[g.CheckIndex]) != g.ArgvDigest {
		// The named check no longer exists or changed argv: re-judge.
		return ""
	}
	if obs == nil || g.Observation == nil {
		// Without both observations the gate cannot affirm an unchanged
		// environment; it never guesses in either direction.
		return ""
	}
	if obs.Platform.String() != g.Observation.Platform.String() {
		return ""
	}
	if g.Tool == "" || !envFamilyEqual(obs, g.Observation, g.Tool, g.Stage) {
		return ""
	}
	return "队列重验环境缺项尚未恢复：机器 " + g.Platform + " 的相关环境与上次缺项一致，等待环境恢复、其他机器领取或配置变化。"
}

// envFamilyEqual compares one managed family's observed facts between
// the current poll and the admitted reference, per the gap's stage.
// Version and sibling must be equal, and the family must be present on
// both sides: a family absent on either side is never equal — a known
// family that went missing is a change, and silence on both sides is
// still no evidence that anything stayed unchanged — and an unknown
// family is simply never compared, so nothing is suppressed on it.
// The cache token is judged by what the stage actually proved: a
// host-entry gap never proved anything about the cache, so its token is
// not compared at all; a release-entry gap needs the release listing
// known on both sides (the empty token — an unreadable or overflowed
// listing — proves nothing and never affirms equality); the typed
// unconfigured-cache gap is affirmed by the token staying equally
// absent, its normal use.
func envFamilyEqual(cur, ref *p.EnvObservation, tool, stage string) bool {
	if tool == "" {
		return false
	}
	fact := func(o *p.EnvObservation) (f p.EnvToolFact, ok bool) {
		for _, t := range o.Tools {
			if t.Tool == tool {
				return t, true
			}
		}
		return p.EnvToolFact{}, false
	}
	cf, cok := fact(cur)
	rf, rok := fact(ref)
	if !cok || !rok {
		return false
	}
	if cf.Version != rf.Version || cf.Sibling != rf.Sibling {
		return false
	}
	switch stage {
	case p.EnvStageCache:
		return cf.Cache == rf.Cache
	case p.EnvStageHostEntry:
		return true
	default:
		return cf.Cache != "" && cf.Cache == rf.Cache
	}
}
