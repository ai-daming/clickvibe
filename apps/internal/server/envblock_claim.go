package server

// Issue #1027, workstream A: the environment-block projection for the
// ordinary claim, the unclaimed issue and the merge-queue wait, consumed
// from Item.EnvBlock on the original issue page. The projection is read-
// only and additive: it derives its facts from the settled #1024/#1025
// records, the #1022 dispatch-gate refusals already recorded as display
// notes, and the queue lane — it never dispatches, never re-runs a check
// and never changes a lease. A nil result keeps the item's existing
// rendering byte-for-byte. Redaction and boundedness follow the shared
// contract: details come from the already-bounded wait reasons and gap
// causes; commands carry the configured check argv the page can already
// see plus the redacted cause, never environment values or credentials.

import (
	"context"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// envConditionNotePrefix is the head every #1022 dispatch-gate refusal
// note carries (platformDispatchBlock): only notes with this prefix are
// environment facts; dependency and admission notes are never projected.
const envConditionNotePrefix = "本次派发被环境条件阻止"

// envBlockForItem projects the environment block for one visible issue.
// The verify stage (workstream B) is consulted first; the claim/queue
// stages below cover ordinary dispatch, unclaimed issues and the queue.
func (s *Server) envBlockForItem(ctx context.Context, project string, i p.Issue, it *p.Item, d *decision, l *lease) *p.EnvBlock {
	if i.Closed {
		return nil
	}
	if b := s.verifyEnvBlock(ctx, project, i.ID); b != nil {
		return b
	}
	if d.Wait != nil && d.Wait.Kind == "env" {
		return s.envGapBlock(project, i, it, d)
	}
	if d.Hold == "queue" && d.Lane != nil {
		return s.queueEnvBlock(project, i, it, d)
	}
	// An unclaimed issue whose dispatch a proved environment condition
	// refused (#1022): the refusal survives only as the display note —
	// it counts no failure and arms no backoff — so the note is the
	// authoritative record that the issue has no suitable machine right
	// now. Live machine facts re-judge it: a machine that can satisfy the
	// proved conditions now yields no block at all.
	facts := s.claimEnvFacts()
	if it.Status == "blocked" && it.WaitKind == "" {
		if note := s.waitNote(project, i.ID); envConditionNote(note.text) {
			if len(facts) > 0 {
				return s.envNoteFactBlock(ctx, project, i, it, d, note.text, facts)
			}
			return s.envNoteBlock(project, i, it, d, note.text)
		}
	}
	// An unclaimed, dispatchable issue: judge from the live machine facts,
	// never from a stale refusal alone. No live poll at all is the honest
	// temporary-offline state — never a run failure.
	if it.Status == "available" && len(facts) == 0 {
		return &p.EnvBlock{
			Stage: p.EnvBlockStageClaim, Kind: p.EnvBlockOffline,
			Detail:      "当前没有在线的执行机器，机器上线并轮询后自动领取。",
			Recoverable: true,
			Reverify:    s.envReverifyOffer(project, i, d, it),
			UpdatedAt:   s.now().UTC(),
		}
	}
	return nil
}

// envConditionNote reports whether a display note is an environment
// dispatch refusal rather than any other blocked reason.
func envConditionNote(text string) bool {
	return strings.HasPrefix(text, envConditionNotePrefix)
}

// envRunnerFact is one authenticated claim poll's environment facts: the
// declared platform (empty when the poll declared none) and the poll's own
// admitted observation. Recorded only — it never gates a dispatch; the
// liveness window bounds it exactly like the heartbeat inventory.
type envRunnerFact struct {
	platform string
	declared bool
	obs      *p.EnvObservation
	seen     time.Time
}

// observeClaimEnv records the authenticated poll's environment facts under
// the request-local context values the claim entry attached.
func (s *Server) observeClaimEnv(ctx context.Context, runnerID string) {
	if runnerID == "" {
		return
	}
	plat, declared := claimPlatformOf(ctx)
	f := envRunnerFact{declared: declared, seen: s.now()}
	if declared {
		f.platform = plat.String()
	}
	if obs := claimObservationOf(ctx); obs != nil {
		c := *obs
		f.obs = &c
	}
	s.envMu.Lock()
	s.envRunners[runnerID] = f
	s.envMu.Unlock()
}

// claimEnvFacts returns the live poll facts, oldest last.
func (s *Server) claimEnvFacts() []envRunnerFact {
	now := s.now()
	s.envMu.Lock()
	defer s.envMu.Unlock()
	var out []envRunnerFact
	for _, f := range s.envRunners {
		if now.Before(f.seen.Add(runnerOfflineAfter)) {
			out = append(out, f)
		}
	}
	return out
}

// envRunnerGapMatch re-judges one proved gap against a machine's latest
// poll observation: true when the family positively changed.
func envRunnerGapMatch(cur, ref *p.EnvObservation, tool, stage string) bool {
	return envFamilyChanged(cur, ref, tool, stage)
}

// envNoteBlock projects a dispatch-gate refusal (#1022). The reason text
// already distinguishes a proved platform mismatch from a machine that
// declared no platform at all — the latter is an unknown condition, not a
// judged failure: the requirement cannot be checked against it yet.
func (s *Server) envNoteBlock(project string, i p.Issue, it *p.Item, d *decision, note string) *p.EnvBlock {
	kind := p.EnvBlockPlatform
	if strings.Contains(note, "机器未声明平台") {
		kind = p.EnvBlockUnknown
	}
	b := &p.EnvBlock{
		Stage:       p.EnvBlockStageClaim,
		Kind:        kind,
		Detail:      note,
		Recoverable: true,
		UpdatedAt:   s.now().UTC(),
	}
	b.Reverify = s.envReverifyOffer(project, i, d, it)
	b.Reverify.Condition = note
	return b
}

// envNoteFactBlock re-judges a refused dispatch against the live machine
// facts: every live machine is matched against the proved conditions of
// the fresh-work baseline — the exact tree the next dispatch would run
// on. Any machine that may proceed yields no block at all; a fleet that
// all fails keeps the mismatch, and any undeclared machine keeps it an
// unknown condition. A failed derivation or baseline read never grants a
// clearance: it falls back to the recorded refusal.
func (s *Server) envNoteFactBlock(ctx context.Context, project string, i p.Issue, it *p.Item, d *decision, note string, facts []envRunnerFact) *p.EnvBlock {
	pr := s.projects[project]
	ctx, cancel := context.WithTimeout(ctx, claimEnvBudget)
	defer cancel()
	base, err := s.projectBase(ctx, pr)
	if err != nil {
		return s.envNoteBlock(project, i, it, d, note)
	}
	snap := s.claimEnvironment(ctx, pr, i.ID, base, "", false)
	unknown, anyPass := false, false
	for _, f := range facts {
		plat, _ := p.ParseRunnerPlatform(f.platform)
		if platformDispatchBlock(snap, plat, f.declared) == "" {
			anyPass = true
			break
		}
		if !f.declared {
			unknown = true
		}
	}
	if anyPass {
		// A machine that can take the work exists: the refusal is stale.
		return nil
	}
	b := s.envNoteBlock(project, i, it, d, note)
	if unknown {
		b.Kind = p.EnvBlockUnknown
	}
	return b
}

// envGapBlock projects a settled ordinary-claim environment gap (#1024).
// The unconfirmed handoff and the budget-exhausted pause are human
// breakpoints: the existing resume entry is the only path that reopens
// them, so the projection marks them invariant and offers no in-place
// re-verify — a re-verify must not clear what only a human decision may.
func (s *Server) envGapBlock(project string, i p.Issue, it *p.Item, d *decision) *p.EnvBlock {
	g := d.EnvGap
	unconfirmed := g != nil && g.Unconfirmed
	paused := d.Hold == "paused"
	b := &p.EnvBlock{
		Stage:     p.EnvBlockStageClaim,
		Kind:      p.EnvBlockMissing,
		Detail:    d.Wait.Reason,
		UpdatedAt: d.Wait.First,
	}
	if b.UpdatedAt.IsZero() {
		b.UpdatedAt = d.Wait.Next
	}
	pr := s.projects[project]
	if g != nil {
		b.Conditions = envGapConditions(g)
		b.Commands = envGapCommands(pr, g.CheckIndex, g.ArgvDigest, g.Stage, g.Cause)
	}
	if unconfirmed || paused {
		// Invariant for the in-place re-verify: the original record, the
		// preserved scene question and the resume entry stay authoritative.
		return b
	}
	b.Recoverable = true
	b.Reverify = s.envReverifyOffer(project, i, d, it)
	if g != nil {
		b.Reverify.Condition = g.Cause
	}
	return b
}

// queueEnvBlock projects the queue's environment facts (#1025): the per-
// machine gap records bound to this exact candidate scope, or the queue
// dispatch the platform match refused — the head keeps its position in
// both cases, so the block never reads as a run failure.
func (s *Server) queueEnvBlock(project string, i p.Issue, it *p.Item, d *decision) *p.EnvBlock {
	var conds []p.EnvCondition
	var cmds []p.EnvCommand
	pr := s.projects[project]
	for _, g := range d.Lane.EnvGaps {
		conds = append(conds, queueGapCondition(g))
		cmds = append(cmds, envGapCommands(pr, g.CheckIndex, g.ArgvDigest, g.Stage, g.Cause)...)
		if len(conds) == 3 {
			break
		}
	}
	detail := queueEnvReason(s, project, d)
	kind := p.EnvBlockMissing
	switch {
	case len(conds) != 0:
		if detail == "" {
			detail = "队列重验环境缺项尚未恢复：等待环境恢复、其他机器领取或配置变化。"
		}
	case envConditionNote(detail):
		kind = p.EnvBlockPlatform
		if strings.Contains(detail, "机器未声明平台") {
			kind = p.EnvBlockUnknown
		}
	default:
		// A queue wait without environment facts keeps its existing
		// rendering: nil preserves history byte-for-byte.
		return nil
	}
	b := &p.EnvBlock{
		Stage:      p.EnvBlockStageQueue,
		Kind:       kind,
		Detail:     detail,
		Conditions: conds,
		Commands:   cmds,
		UpdatedAt:  s.now().UTC(),
	}
	b.Recoverable = true
	b.Reverify = s.envReverifyOffer(project, i, d, it)
	if detail != "" {
		// Bind the offer to the exact queue reason the page saw: a changed
		// note or a new gap generation refuses the stale click.
		b.Reverify.Condition = detail
	}
	return b
}

// queueEnvReason is the bounded queue reason the projection and the
// re-verify binding share: the display note when one stands, else the
// bounded summary of the gap causes, else empty (no environment facts).
func queueEnvReason(s *Server, project string, d *decision) string {
	if note := s.waitNote(project, d.Lane.Issue); envConditionNote(note.text) {
		return note.text
	}
	var causes []string
	for _, g := range d.Lane.EnvGaps {
		if g.Cause != "" {
			causes = append(causes, g.Cause)
		}
		if len(causes) == 2 {
			break
		}
	}
	return strings.Join(causes, "; ")
}

// envReverifyOffer builds the in-place re-verify affordance bound to the
// exact waiting instance the page saw: the expected status and, when one
// exists, the current wait identity. A stale page or a double click
// refuses on this binding before anything changes.
func (s *Server) envReverifyOffer(project string, i p.Issue, d *decision, it *p.Item) *p.EnvReverifyOffer {
	o := &p.EnvReverifyOffer{Action: p.ActionEnvReverify, ExpectedStatus: it.Status}
	if pr, ok := s.projects[project]; ok {
		if w := s.currentWaitID(pr, i.ID, d); w != "" {
			o.ExpectedWaitID = w
		}
	}
	return o
}

// envGapConditions renders one proved gap as a required-vs-actual fact.
// Managed families are auto-provisionable: the page must offer the
// machine's own preparation, never a manual configuration step.
func envGapConditions(g *taskEnvGap) []p.EnvCondition {
	c := p.EnvCondition{Tool: g.Tool, Origin: envGapOrigin(g)}
	switch {
	case p.ValidEnvTool(g.Tool):
		c.AutoProvisionable = true
		c.Required = "托管工具 " + g.Tool
		if g.Version != "" {
			c.Required += "（目标版本 " + g.Version + "）"
		}
	default:
		c.Required = envStageLabel(g.Stage)
	}
	if o := g.Observation; o != nil {
		for _, f := range o.Tools {
			if f.Tool == g.Tool && f.Version != "" {
				c.Actual = f.Version
			}
		}
		if c.Actual == "" {
			c.Actual = o.Platform.String()
		}
	}
	// The gap is proved: the required condition was not satisfied when
	// observed. A later observation re-judges; the projection never
	// upgrades the recorded fact on its own.
	return []p.EnvCondition{c}
}

// queueGapCondition renders one queue gap record the same way.
func queueGapCondition(g *laneEnvGap) p.EnvCondition {
	c := p.EnvCondition{Tool: g.Tool, Origin: envGapOrigin(&taskEnvGap{
		CheckIndex: g.CheckIndex, ArgvDigest: g.ArgvDigest, Tool: g.Tool,
		Stage: g.Stage, Platform: g.Platform,
	})}
	if p.ValidEnvTool(g.Tool) {
		c.AutoProvisionable = true
		c.Required = "托管工具 " + g.Tool
		if g.Version != "" {
			c.Required += "（目标版本 " + g.Version + "）"
		}
	} else {
		c.Required = envStageLabel(g.Stage)
	}
	return c
}

// envGapOrigin locates the interrupted check so the fact stays locatable.
func envGapOrigin(g *taskEnvGap) string {
	if g.ArgvDigest == "" {
		return ""
	}
	return "check=" + strconv.Itoa(g.CheckIndex)
}

// envGapCommands names the affected step. The argv is the project's own
// configured check — visible on the page already — and the note carries
// the bounded redacted cause; no environment value or credential travels.
func envGapCommands(pr p.Project, idx int, digest, stage, cause string) []p.EnvCommand {
	c := p.EnvCommand{Stage: stage, Note: cause}
	if digest != "" && idx < len(pr.Checks) {
		c.Argv = pr.Checks[idx]
	}
	if c.Argv == nil && c.Note == "" && c.Stage == "" {
		return nil
	}
	return []p.EnvCommand{c}
}

// envStageLabel renders the preparation phase a gap interrupted.
func envStageLabel(stage string) string {
	switch stage {
	case p.EnvStageSpec:
		return "工具发布版本不可用"
	case p.EnvStageHostEntry:
		return "宿主工具缺少所需入口"
	case p.EnvStageCache:
		return "托管工具缓存"
	case p.EnvStageReleasePath:
		return "发布目录不可读"
	case p.EnvStageWriteGuard:
		return "沙箱写保护拒绝发布目录"
	case p.EnvStageProvision:
		return "托管工具下载安装"
	case p.EnvStageValidate:
		return "下载后的发布校验"
	case p.EnvStageReleaseEntry:
		return "发布缺少所需可执行入口"
	case p.EnvStageNPM:
		return "npm 约束核对"
	case p.EnvStageGit:
		return "本机 Git 不可用"
	case p.EnvStageCLI:
		return "外部 CLI 无法启动"
	case p.EnvStageSandbox:
		return "Runner 隔离不可用"
	case p.EnvStageTmpDir:
		return "工作树临时目录不可写"
	}
	return "执行环境条件"
}
