package server

// Issue #1027 workstream B: the platform-verify environment projection and
// the verify-stage in-place re-verify settlement. The projection reads only
// the authoritative verifyRecord (platform_verify.go) — target platform,
// candidate heads, redacted command argv, the untested reason and the
// latest judgement. Which record is current is decided before any
// rendering: a record counts as current only when the origin Team's live
// lease still matches the binding and the binding still matches the
// origin's currently installed progress (candidate, baseline, requirement
// version), judged against one shared progress read per distinct origin
// claim — a list read never performs per-record external reads or
// per-record state side effects for filtered-out candidates. Among the
// current records an explicit operable order applies: a blocked (untested)
// record is rendered before an in-progress wait, and an in-progress wait
// before a settled one, so one platform's passed result can never hide
// another platform's blocked one. A record that no longer matches the
// current work is historical: it is rendered — when nothing current
// remains — only as an explicitly non-actionable historical note, never as
// the current blocking reason. The settlement reuses the original
// exact-replay reopen path (verifyReopenLocked), so it neither bypasses
// the existing authorization, replays any project script, nor re-runs a
// command that may already have started: a proven absence is reopened for
// a fresh bounded attempt dispatched only to an independent Runner, an
// active wait stays untouched, an unknown claimed run and any record
// carrying real execution evidence stays exactly as it is. Every reopen
// advances the record's wait generation, which the projected offer carries
// as the opaque ExpectedWaitID: a page rendered for an earlier generation
// can only learn the current conclusion, never start another attempt.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"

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

// envPrivatePathRe matches absolute filesystem paths under the well-known
// private roots (user homes, macOS per-user temp caches) so a projected
// command or cause can never carry a user's private directory structure.
var envPrivatePathRe = regexp.MustCompile(`(?:/home/|/Users/|/root/|/var/folders/|/private/var/)[^\s"']*`)

// envSafeText redacts credentials (the shared Diagnostic redactor) and
// private paths, then bounds the line: the projection's display form for
// any cause or command text that reached the Server from outside.
func envSafeText(s string) string {
	return envPrivatePathRe.ReplaceAllString(p.Diagnostic(s), "[path]")
}

// envSafeArgv redacts one argv vector element-wise. The element keeps its
// role in the command summary while credential patterns and private paths
// are replaced; the result is display text, never a replay script.
func envSafeArgv(argv []string) []string {
	out := make([]string, 0, len(argv))
	for _, a := range argv {
		out = append(out, envSafeText(a))
	}
	return out
}

// verifyWaitGeneration is the opaque generation token of a record's wait:
// it advances on every reopen, so an offer rendered for one waiting
// instance can never settle a later one.
func verifyWaitGeneration(rec *verifyRecord) string {
	return strconv.Itoa(rec.Generation)
}

// verifyEnvBlock projects the platform-verify environment block for one
// issue, or nil when the issue has no current verify record that blocks it
// (no record, a passed verification, a failed-but-launched result, or an
// original wait still in progress — those keep their existing rendering).
// The signature is the stable seam workstream A's envBlockForItem calls
// after its own claim/queue branches return nil.
func (s *Server) verifyEnvBlock(ctx context.Context, project, issue string) *p.EnvBlock {
	rec, stale, err := s.currentVerifyRecord(ctx, project, issue)
	if err != nil {
		if rec == nil {
			return nil
		}
		// A progress read that really failed is shown as a network/read
		// error, distinct from a proved gap; the cause stays a bounded
		// redacted single line.
		return &p.EnvBlock{
			Stage:     p.EnvBlockStageVerify,
			Kind:      p.EnvBlockNetwork,
			Detail:    clipRunes(envSafeText(err.Error()), envVerifyMaxDetailRunes),
			Verify:    verifyWireBlock(rec, "", p.EnvVerifyOutcomePending),
			UpdatedAt: rec.UpdatedAt,
		}
	}
	if rec == nil {
		return nil
	}
	return verifyEnvBlockFrom(rec, stale)
}

// currentVerifyRecord selects the issue's current verify record and reports
// its binding staleness. Selection filters first: a record is current only
// when the origin Team's live lease still matches its binding and the
// binding still matches the origin's currently installed progress. The
// progress is read once per distinct origin claim behind the issue's
// matching records — never once per old candidate — and the candidate
// records are judged in memory against that shared read; filtered-out
// candidates receive no state side effects and no external reads. Among
// the current records an explicit operable order applies (blocked untested
// first, then an in-progress wait, then a settled one; ties in the stable
// RequestID order), so one platform's passed result never hides another
// platform's blocked one. The selected current record's wait state is
// advanced through the same normalization every other reader uses — the
// only state side effect, bounded to the one record about to be rendered.
// When no record is current, the first historical record in the stable
// RequestID order is returned with its stale reason, so the page can
// present it explicitly as history — never as the current blocking reason.
func (s *Server) currentVerifyRecord(ctx context.Context, project, issue string) (*verifyRecord, string, error) {
	pr, ok := s.projects[project]
	if !ok {
		return nil, "", nil
	}
	s.verify.mu.Lock()
	var ids []string
	for id, r := range s.verify.records[project] {
		if r.Request.Binding.Issue == issue {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	frozen := make(map[string]verifyRecord, len(ids))
	for _, id := range ids {
		frozen[id] = *s.verify.records[project][id]
	}
	s.verify.mu.Unlock()

	type originKey string // origin claim: identifies the live lease and its Team
	seen := make(map[originKey]bool, len(ids))
	originProgress := make(map[originKey]*p.JobProgress, len(ids))
	staleOf := make(map[string]string, len(ids))
	var current, historical []string
	var readErr error
	for _, id := range ids {
		f := frozen[id]
		j := s.verifyOriginJob(&f)
		if j == nil {
			// No live lease matches the binding's origin any more: the
			// record cannot be current evidence for the present work.
			historical = append(historical, id)
			staleOf[id] = p.PlatformVerifyStaleClaim
			continue
		}
		k := originKey(j.Claim)
		if !seen[k] {
			seen[k] = true
			cur, err := readJobProgress(ctx, pr.Path, issue)
			if err != nil {
				readErr = err
				break
			}
			originProgress[k] = cur
		}
		if stale := f.Request.Binding.StaleReason(*j, originProgress[k]); stale != "" {
			historical = append(historical, id)
			staleOf[id] = stale
		} else {
			current = append(current, id)
		}
	}
	if readErr != nil {
		// The staleness of every record behind this issue is unknown; the
		// read failure itself is the rendered fact, against the first
		// origin-matching record in the stable order.
		if len(ids) == 0 {
			return nil, "", nil
		}
		f := frozen[ids[0]]
		return &f, "", readErr
	}
	if len(current) == 0 {
		if len(historical) == 0 {
			return nil, "", nil
		}
		id := historical[0]
		f := frozen[id]
		return &f, staleOf[id], nil
	}
	// Explicit operable order among the current records: a blocked record
	// renders before an in-progress wait, an in-progress wait before a
	// settled one; ties keep the stable RequestID order.
	sort.SliceStable(current, func(i, j int) bool {
		a, b := frozen[current[i]], frozen[current[j]]
		ra, rb := verifyBlockRank(&a), verifyBlockRank(&b)
		if ra != rb {
			return ra < rb
		}
		return a.Request.RequestID < b.Request.RequestID
	})
	id := current[0]
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	rec := s.verify.records[project][id]
	if err := s.verifyStep(rec); err != nil {
		return nil, "", err
	}
	f := *rec
	return &f, "", nil
}

// verifyBlockRank orders current records by operability: a blocked untested
// record first, an in-progress wait second, a settled record last.
func verifyBlockRank(rec *verifyRecord) int {
	switch {
	case rec.State == p.PlatformVerifyUntested:
		return 0
	case rec.State == p.PlatformVerifyPending || rec.State == p.PlatformVerifyClaimed:
		return 1
	}
	return 2
}

// verifyEnvBlockFrom projects one record snapshot with its already-decided
// binding staleness — no external reads, no state changes.
func verifyEnvBlockFrom(rec *verifyRecord, stale string) *p.EnvBlock {
	if stale != "" {
		// The record's result belongs to an earlier claim, candidate,
		// baseline or requirement: it is historical only and never presents
		// as current evidence for the issue's present work.
		return &p.EnvBlock{
			Stage: p.EnvBlockStageVerify,
			Kind:  p.EnvBlockUnknown,
			Detail: clipRunes(fmt.Sprintf("补验记录已不匹配当前工作（%s），结果仅为历史记录", stale),
				envVerifyMaxDetailRunes),
			Verify:    verifyWireBlock(rec, stale, p.EnvVerifyOutcomeUnavailable),
			UpdatedAt: rec.UpdatedAt,
		}
	}
	if rec.State == p.PlatformVerifyPending || rec.State == p.PlatformVerifyClaimed {
		// An original request's bounded wait keeps its existing rendering;
		// a re-verify's fresh attempt (generation beyond the first) shows
		// itself so the user sees the复查 is running and where it stands.
		if rec.Generation <= 1 {
			return nil
		}
		return &p.EnvBlock{
			Stage:     p.EnvBlockStageVerify,
			Kind:      p.EnvBlockUnknown,
			Detail:    "补验复查等待进行中，独立 Runner 可领取",
			Verify:    verifyWireBlock(rec, "", p.EnvVerifyOutcomePending),
			UpdatedAt: rec.UpdatedAt,
		}
	}
	if rec.State != p.PlatformVerifyUntested {
		// passed: the verify recovered — no block, the stale reason is gone
		// with the block itself. failed: the commands launched and really
		// failed, which the existing result surfaces show.
		return nil
	}
	block := &p.EnvBlock{
		Stage:     p.EnvBlockStageVerify,
		Kind:      p.EnvBlockUnknown,
		Detail:    verifyUntestedDetail(rec),
		Verify:    verifyWireBlock(rec, "", p.EnvVerifyOutcomeUnavailable),
		UpdatedAt: rec.UpdatedAt,
	}
	switch {
	case rec.Receipt == nil && rec.Reason == p.PlatformVerifyReasonNoMatchingRunner:
		// No matching Runner ever appeared: the condition may change when a
		// suitable machine joins, and the proven absence may reopen.
		block.Kind = p.EnvBlockOffline
		block.Recoverable = true
		block.Reverify = verifyReverifyOffer(rec)
		block.Verify.Outcome = p.EnvVerifyOutcomeAvailable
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
			block.Verify.Outcome = p.EnvVerifyOutcomeAvailable
		}
	}
	return block
}

// verifyUntestedDetail is the bounded redacted one-line reason a verify
// record ended untested. Receipt causes are protocol-validated bounded
// text that still travels through the shared credential/private-path
// redactor before display; the no-receipt reasons are the protocol's own
// tokens.
func verifyUntestedDetail(rec *verifyRecord) string {
	if rec.Receipt != nil {
		return clipRunes(envSafeText(rec.Receipt.Cause), envVerifyMaxDetailRunes)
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
		v.Commands = append(v.Commands, p.EnvCommand{Stage: "verify", Argv: envSafeArgv(c.Argv)})
	}
	switch {
	case stale != "":
		v.UntestedReason = stale
	case rec.State == p.PlatformVerifyUntested:
		if rec.Receipt != nil {
			v.UntestedReason = clipRunes(envSafeText(rec.Receipt.Cause), p.PlatformVerifyMaxCauseRunes)
		} else {
			v.UntestedReason = rec.Reason
		}
	}
	return v
}

// verifyReverifyOffer attaches the in-place affordance bound to the exact
// record, state and wait generation the user saw, so a stale page or a
// double click cannot disturb a newer lease, a newer record or a later
// attempt of the same record.
func verifyReverifyOffer(rec *verifyRecord) *p.EnvReverifyOffer {
	return &p.EnvReverifyOffer{
		Action:          p.ActionEnvReverify,
		ExpectedStatus:  rec.State,
		ExpectedWaitID:  verifyWaitGeneration(rec),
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
// A click whose ExpectedWaitID names an earlier wait generation — the
// untested→pending→untested cycle a reopen produces — is a true duplicate:
// it only reports the newer state and never starts another attempt. A
// binding that no longer matches the origin Team's current work is never
// reopened; the stale reason is reported instead.
func (s *Server) envReverifyVerify(ctx context.Context, req p.EnvReverifyRequest) (p.EnvReverifyResult, bool, error) {
	scope := envReverifyScope(req)
	if scope == "" {
		return p.EnvReverifyResult{}, false, nil
	}
	s.verify.mu.Lock()
	rec := s.verify.records[req.Project][scope]
	if rec == nil || rec.Request.Binding.Issue != req.Issue {
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{}, true, errEnvReverifyNoRecord
	}
	if err := s.verifyStep(rec); err != nil {
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{}, true, err
	}
	if req.ExpectedWaitID != "" && req.ExpectedWaitID != verifyWaitGeneration(rec) {
		// The click was rendered for an earlier waiting instance of this
		// record (the untested→pending→untested cycle a reopen produces).
		// It is a true duplicate: it only learns the newer state — the
		// active wait or the newer attempt's conclusion — and never starts
		// another attempt, even when its ExpectedStatus happens to match
		// the record's state again.
		frozen := *rec
		s.verify.mu.Unlock()
		switch {
		case frozen.State == p.PlatformVerifyPending || frozen.State == p.PlatformVerifyClaimed:
			return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyUnchanged,
				Detail: "补验等待仍在进行中"}, true, nil
		case frozen.State == p.PlatformVerifyPassed:
			return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
				Detail: "补验已通过（新一轮复查已完成），请刷新页面"}, true, nil
		}
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "补验已进入新的等待或已有新的结论，请刷新页面"}, true, nil
	}
	if req.ExpectedStatus != "" && req.ExpectedStatus != rec.State {
		// The record moved since the page rendered — same generation, a
		// receipt landed or the conclusion settled: the user acted on a
		// stale page and must refresh. A moved-to-pending state is the
		// action's own settled reopen: the wait is active, nothing
		// re-dispatches.
		if rec.State != p.PlatformVerifyPending {
			s.verify.mu.Unlock()
			return p.EnvReverifyResult{}, true, errEnvReverifyStalePage
		}
	}
	stale, err := s.verifyClaimStale(ctx, rec)
	if err != nil {
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyUnchanged,
			Detail: clipRunes(envSafeText(err.Error()), envVerifyMaxDetailRunes)}, true, nil
	}
	if stale != "" {
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: clipRunes(fmt.Sprintf("补验记录已不匹配当前工作（%s），不能就地复查", stale),
				envVerifyMaxDetailRunes)}, true, nil
	}
	switch {
	case rec.State == p.PlatformVerifyPending || rec.State == p.PlatformVerifyClaimed:
		// An active bounded wait: nothing to re-dispatch, no repeated
		// download, no lease disturbed.
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyUnchanged,
			Detail: "补验等待仍在进行中"}, true, nil
	case rec.State != p.PlatformVerifyUntested:
		// passed or failed: the record carries a real conclusion; the block
		// itself is gone or the result surfaces own it.
		s.verify.mu.Unlock()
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
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "补验结果未知（原命令可能已启动），请通过原补验流程发起新请求"}, true, nil
	default:
		reopenable = platformVerifyNeverLaunched(rec.Receipt)
		prior = rec.Receipt.Cause
	}
	if !reopenable {
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "补验记录已有执行证据，不能就地重放"}, true, nil
	}
	if err := s.verifyReopenLocked(rec, prior); err != nil {
		s.verify.mu.Unlock()
		return p.EnvReverifyResult{}, true, err
	}
	generation := verifyWaitGeneration(rec)
	s.verify.mu.Unlock()
	return p.EnvReverifyResult{Accepted: true, State: p.EnvReverifyDispatched,
		Detail: "已重新发起补验等待（第 " + generation + " 轮），独立 Runner 可领取"}, true, nil
}
