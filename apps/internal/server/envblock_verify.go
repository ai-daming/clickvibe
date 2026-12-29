package server

// Issue #1027 workstream B: the platform-verify environment projection and
// the verify-stage in-place re-verify settlement. The projection reads only
// the authoritative verifyRecord (platform_verify.go) — target platform,
// candidate heads, redacted command argv, the untested reason and the
// latest judgement — and an old candidate's record never covers the current
// one: the block is projected from the single most recently updated record
// bound to the issue, with its binding revalidated against the origin
// Team's live claim and installed progress. A record whose binding went
// stale is shown as historical, never as current evidence. The settlement
// reuses the original exact-replay reopen path (verifyReopenLocked), so it
// neither bypasses the existing authorization, replays any project script,
// nor re-runs a command that may already have started: a proven absence is
// reopened for a fresh bounded attempt dispatched only to an independent
// Runner, an active wait stays untouched, an unknown claimed run and any
// record carrying real execution evidence stays exactly as it is.

import (
	"context"
	"errors"
	"fmt"
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// errEnvReverifyStalePage is returned when the re-verify click no longer
// matches the record state the user saw: the page is stale and must be
// refreshed before acting. It maps through the existing action pipeline's
// conflict status; no state changes.
var errEnvReverifyStalePage = errors.New("env reverify: 页面状态已变化，请刷新后重试")

// errEnvReverifyNoRecord is returned for a scope identifier that no longer
// names a verify record bound to the issue: a bounded client error that
// never echoes the raw identifier beyond the record's own validated id.
var errEnvReverifyNoRecord = errors.New("env reverify: no such platform-verify request for this issue")

// envVerifyMaxDetailRunes bounds every projected detail line.
const envVerifyMaxDetailRunes = 200

// verifyEnvBlock projects the platform-verify environment block for one
// issue, or nil when the issue has no verify record that currently blocks
// it (no record, a passed verification, a failed-but-launched result, or a
// wait still in progress — those keep their existing rendering). The
// signature is the stable seam workstream A's envBlockForItem calls after
// its own claim/queue branches return nil.
func (s *Server) verifyEnvBlock(ctx context.Context, project, issue string) *p.EnvBlock {
	rec := s.currentVerifyRecord(project, issue)
	if rec == nil {
		return nil
	}
	return s.verifyEnvBlockFrom(ctx, rec)
}

// currentVerifyRecord returns the issue's authoritative verify record: the
// most recently updated one bound to the issue. Older records for the same
// issue (an earlier candidate's supplementary request) are never merged
// into the projection — their results cannot cover the current record.
func (s *Server) currentVerifyRecord(project, issue string) *verifyRecord {
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	var ids []string
	for id, r := range s.verify.records[project] {
		if r.Request.Binding.Issue == issue {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	var rec *verifyRecord
	for _, id := range ids {
		r := s.verify.records[project][id]
		if rec == nil || r.UpdatedAt.After(rec.UpdatedAt) {
			rec = r
		}
	}
	// Advance the wait state through the same normalization every other
	// reader uses, so a deadline the status read observes ends the wait
	// exactly once, on the durable record.
	if err := s.verifyStep(rec); err != nil {
		return nil
	}
	frozen := *rec
	return &frozen
}

// verifyEnvBlockFrom projects one normalized record snapshot. The binding
// staleness reuses the exact check the request, query and dispatch paths
// perform, so the page shows the same judgement the protocol itself makes.
func (s *Server) verifyEnvBlockFrom(ctx context.Context, rec *verifyRecord) *p.EnvBlock {
	stale, err := s.verifyClaimStale(ctx, rec)
	if err != nil {
		// A progress read that really failed is shown as a network/read
		// error, distinct from a proved gap; the cause stays a bounded
		// redacted single line.
		return &p.EnvBlock{
			Stage:     p.EnvBlockStageVerify,
			Kind:      p.EnvBlockNetwork,
			Detail:    clipRunes(Safe(err), envVerifyMaxDetailRunes),
			Verify:    verifyWireBlock(rec, "", p.EnvReverifyUnchanged),
			UpdatedAt: rec.UpdatedAt,
		}
	}
	if stale != "" {
		// The record's result belongs to an earlier candidate, baseline or
		// requirement: it is historical only and never presents as current
		// evidence for the issue's present work.
		return &p.EnvBlock{
			Stage: p.EnvBlockStageVerify,
			Kind:  p.EnvBlockUnknown,
			Detail: clipRunes(fmt.Sprintf("补验记录已不匹配当前工作（%s），结果仅为历史记录", stale),
				envVerifyMaxDetailRunes),
			Verify:    verifyWireBlock(rec, stale, p.EnvReverifyUnchanged),
			UpdatedAt: rec.UpdatedAt,
		}
	}
	if rec.State != p.PlatformVerifyUntested {
		// passed: the verify recovered — no block, the stale reason is gone
		// with the block itself. failed: the commands launched and really
		// failed, which the existing result surfaces show. pending/claimed:
		// the bounded wait is still running.
		return nil
	}
	block := &p.EnvBlock{
		Stage:     p.EnvBlockStageVerify,
		Kind:      p.EnvBlockUnknown,
		Detail:    verifyUntestedDetail(rec),
		Verify:    verifyWireBlock(rec, "", p.EnvReverifyUnchanged),
		UpdatedAt: rec.UpdatedAt,
	}
	switch {
	case rec.Receipt == nil && rec.Reason == p.PlatformVerifyReasonNoMatchingRunner:
		// No matching Runner ever appeared: the condition may change when a
		// suitable machine joins, and the proven absence may reopen.
		block.Kind = p.EnvBlockOffline
		block.Recoverable = true
		block.Reverify = verifyReverifyOffer(rec)
	case rec.Receipt == nil && rec.Reason == p.PlatformVerifyReasonNoResult:
		// A claimed attempt whose result never arrived: the outcome is
		// unknown, the commands may have started, and no in-place re-verify
		// may silently re-run them — recovery is an explicit new request
		// through the original flow.
		block.Recoverable = false
	default:
		// A receipt-recorded untested conclusion. Only the verifiable
		// never-launched case reopens; anything else keeps its evidence.
		if platformVerifyNeverLaunched(rec.Receipt) {
			block.Recoverable = true
			block.Reverify = verifyReverifyOffer(rec)
		}
	}
	return block
}

// verifyUntestedDetail is the bounded redacted one-line reason a verify
// record ended untested. Receipt causes are protocol-validated bounded
// text already; the no-receipt reasons are the protocol's own tokens.
func verifyUntestedDetail(rec *verifyRecord) string {
	if rec.Receipt != nil {
		return clipRunes(rec.Receipt.Cause, envVerifyMaxDetailRunes)
	}
	switch rec.Reason {
	case p.PlatformVerifyReasonNoMatchingRunner:
		return "限定等待内没有匹配目标平台的 Runner 领取补验"
	case p.PlatformVerifyReasonNoResult:
		return "补验等待结束且未收到有效回执，结果未知"
	}
	return clipRunes(rec.Reason, envVerifyMaxDetailRunes)
}

// verifyWireBlock fills the verify-specific sub-block: target platform,
// bounded candidate heads (never lease credentials), redacted command argv
// and the latest judgement. The outcome derives only from this record; an
// older candidate's result can never overwrite it.
func verifyWireBlock(rec *verifyRecord, stale, outcome string) *p.EnvVerifyBlock {
	v := &p.EnvVerifyBlock{
		Platform:   rec.Request.Target.HostOS + "/" + rec.Request.Target.HostArch,
		Candidates: []string{rec.Request.Binding.Head},
		Outcome:    outcome,
	}
	for _, c := range rec.Request.Commands {
		v.Commands = append(v.Commands, p.EnvCommand{Stage: "verify", Argv: c.Argv})
	}
	switch {
	case stale != "":
		v.UntestedReason = stale
	case rec.State == p.PlatformVerifyUntested:
		if rec.Receipt != nil {
			v.UntestedReason = clipRunes(rec.Receipt.Cause, p.PlatformVerifyMaxCauseRunes)
		} else {
			v.UntestedReason = rec.Reason
		}
	}
	return v
}

// verifyReverifyOffer attaches the in-place affordance bound to the exact
// record and state the user saw, so a stale page or a double click cannot
// disturb a newer lease or a newer record.
func verifyReverifyOffer(rec *verifyRecord) *p.EnvReverifyOffer {
	return &p.EnvReverifyOffer{
		Action:          p.ActionEnvReverify,
		ExpectedStatus:  rec.State,
		VerifyRequestID: rec.Request.RequestID,
	}
}

// envReverifyScope returns the verify-stage scope identifier of a
// re-verify request: empty means the request belongs to workstream A's
// claim/queue stages.
func envReverifyScope(req p.EnvReverifyRequest) string {
	return req.VerifyRequestID
}

// envReverifyVerify settles one verify-stage in-place re-verify. handled is
// false when the request carries no verify scope, leaving the settlement to
// workstream A's branch; accepted results name dispatched, unchanged or
// invariant exactly like the wire contract. The judgement reuses the
// original reopen rules: a proven absence (no Runner ever matched, or an
// accepted receipt proving no command launched and no preparation ran)
// opens a fresh bounded attempt — the same exact-replay path
// platformVerifyRequest performs — an active wait reports unchanged without
// re-dispatching, and unknown or evidence-bearing records stay invariant.
// A binding that no longer matches the origin Team's current work is never
// reopened; the stale reason is reported instead.
func (s *Server) envReverifyVerify(ctx context.Context, req p.EnvReverifyRequest) (p.EnvReverifyResult, bool, error) {
	scope := envReverifyScope(req)
	if scope == "" {
		return p.EnvReverifyResult{}, false, nil
	}
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	rec := s.verify.records[req.Project][scope]
	if rec == nil || rec.Request.Binding.Issue != req.Issue {
		return p.EnvReverifyResult{}, true, errEnvReverifyNoRecord
	}
	if req.ExpectedStatus != "" && req.ExpectedStatus != rec.State {
		// The record moved since the page rendered. A moved-to-pending state
		// is the action's own settled reopen (a duplicate click lands here):
		// the wait is active, nothing re-dispatches. Any other change — a
		// receipt landed, the conclusion settled — means the user acted on a
		// stale page and must refresh.
		if rec.State != p.PlatformVerifyPending {
			return p.EnvReverifyResult{}, true, errEnvReverifyStalePage
		}
	}
	if err := s.verifyStep(rec); err != nil {
		return p.EnvReverifyResult{}, true, err
	}
	stale, err := s.verifyClaimStale(ctx, rec)
	if err != nil {
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyUnchanged,
			Detail: clipRunes(Safe(err), envVerifyMaxDetailRunes)}, true, nil
	}
	if stale != "" {
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: clipRunes(fmt.Sprintf("补验记录已不匹配当前工作（%s），不能就地复查", stale),
				envVerifyMaxDetailRunes)}, true, nil
	}
	switch {
	case rec.State == p.PlatformVerifyPending || rec.State == p.PlatformVerifyClaimed:
		// An active bounded wait: nothing to re-dispatch, no repeated
		// download, no lease disturbed.
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyUnchanged,
			Detail: "补验等待仍在进行中"}, true, nil
	case rec.State != p.PlatformVerifyUntested:
		// passed or failed: the record carries a real conclusion; the block
		// itself is gone or the result surfaces own it.
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "补验已有结论，无需复查"}, true, nil
	}
	reopenable := false
	prior := rec.Reason
	switch {
	case rec.Receipt == nil && rec.Reason == p.PlatformVerifyReasonNoMatchingRunner:
		reopenable = true
	case rec.Receipt == nil && rec.Reason == p.PlatformVerifyReasonNoResult:
		// Unknown claimed run: the commands may have started; the original
		// flow keeps this an explicit unknown and so does the in-place path.
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "补验结果未知（原命令可能已启动），请通过原补验流程发起新请求"}, true, nil
	default:
		reopenable = platformVerifyNeverLaunched(rec.Receipt)
		prior = rec.Receipt.Cause
	}
	if !reopenable {
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "补验记录已有执行证据，不能就地重放"}, true, nil
	}
	if err := s.verifyReopenLocked(rec, prior); err != nil {
		return p.EnvReverifyResult{}, true, err
	}
	return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyDispatched,
		Detail: "已重新发起补验等待，独立 Runner 可领取"}, true, nil
}
