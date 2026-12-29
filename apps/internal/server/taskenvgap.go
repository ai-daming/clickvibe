package server

// Issue #1024, server side: settlement of an environment report on an
// ordinary claim. A proved task-scope EnvMissing report — bound to the
// lease's exact dispatch baseline and carried head, naming a real
// configured check when the gap interrupted one — is a bounded diagnostic
// fact, never a failure: it arms the existing environment backoff (a
// dedicated "env" kind of the same persisted wait record), records the gap
// on the reporting machine so the dispatch gate can skip one unchanged
// incompatible machine, and releases the claim. The confirmed development
// progress already lives in the Server's own progress ref — the report's
// head proves a handoff only as the lease's carried head or the issue's
// current confirmed candidate; an old Start, a retired Version or any
// other historical ref proves nothing. The typed unconfirmed handoff —
// every fact bound but a head that proves nothing about the round's
// state, typically the empty head of an interrupted live workspace —
// pins the scene to the reporting machine by the existing human pause:
// the issue settles paused, no machine — not even the named one on its
// backoff schedule, and no restart, moved base, changed configuration or
// moved candidate — receives it automatically, and only the existing
// resume entry, the authoritative recovery path that re-verifies before
// continuing, hands the work back out. Whether the Runner actually
// preserved the local scene is not reported to the Server, so the reason
// never promises a preserved scene; a re-dispatch is never presented as
// lossless recovery. An unproved or unbound report keeps
// the conservative settlement: the ordinary "wait" handling with its
// model-failure backoff, exactly as before. Ordinary Git, network and
// disk errors never enter this channel.

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// taskEnvGap is one machine's proved, settled environment gap on an
// ordinary claim. It lives inside the decision, so a restarted Server
// keeps the same dispatch gate from this record alone. It carries no
// claim and no credential: the machine identity is the lease's
// authenticated RunnerID, and the observation is the machine's own
// admitted poll evidence.
type taskEnvGap struct {
	// RunnerID is the authenticated machine the gap was settled against.
	RunnerID string `json:"runner_id,omitempty"`
	// Base and Head are the lease's dispatch baseline and carried saved
	// head the report was bound to: a later round on another base or head
	// re-judges the environment normally.
	Base string `json:"base,omitempty"`
	Head string `json:"head,omitempty"`
	// CheckIndex and ArgvDigest name the configured check the gap
	// interrupted; an empty digest is a pre-start gap.
	CheckIndex int    `json:"check_index,omitempty"`
	ArgvDigest string `json:"argv_digest,omitempty"`
	// Tool, Version, Stage, Platform and Cause are the bounded, redacted
	// gap facts exactly as proved on the wire.
	Tool     string `json:"tool,omitempty"`
	Version  string `json:"version,omitempty"`
	Stage    string `json:"stage,omitempty"`
	Platform string `json:"platform,omitempty"`
	Cause    string `json:"cause,omitempty"`
	// Observation is the machine's own admitted poll observation at the
	// gap: the reference the dispatch gate compares a later poll against.
	Observation *p.EnvObservation `json:"observation,omitempty"`
	// Unconfirmed marks the unconfirmed-handoff form: the report's typed
	// facts all bind, but its head proves nothing about what the
	// interrupted run already produced, so the settlement pauses the issue
	// for a human — no machine takes it automatically, and only the
	// existing resume entry reopens it. The dispatch gates below still
	// honour the flag should a record ever be found live, so no upgrade or
	// stale path silently reopens automatic claiming.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// taskEnvGapStages judges how the report's stage, tool and check binding
// fit the actual command the gap interrupted (#1024): a gap that
// interrupted a configured check — a non-empty argv digest — can only
// come from the managed-family execution stages, and it names that
// family; a pre-start gap (empty digest) either names one of the
// task-only preparation stages, whose tool is never a managed family, or
// a managed-family stage with its family named. Anything else is a
// mis-bound report and proves nothing.
func taskEnvGapStages(pr p.Project, m *p.EnvMissing) bool {
	if m.ArgvDigest != "" {
		if m.CheckIndex >= len(pr.Checks) || p.EnvMissingArgvDigest(pr.Checks[m.CheckIndex]) != m.ArgvDigest {
			return false
		}
		switch m.Stage {
		case p.EnvStageHostEntry, p.EnvStageReleaseEntry:
			return p.ValidEnvTool(m.Tool) && m.Tool != ""
		}
		return false
	}
	switch m.Stage {
	case p.EnvStageGit, p.EnvStageCLI, p.EnvStageSandbox, p.EnvStageTmpDir:
		return !p.ValidEnvTool(m.Tool) || m.Tool == ""
	case p.EnvStageHostEntry, p.EnvStageReleaseEntry:
		return p.ValidEnvTool(m.Tool) && m.Tool != ""
	}
	return false
}

// taskEnvGapBound reports whether everything but the head binds the
// report to this exact lease (#1024): the dispatch baseline, the named
// check's current argv digest and the stage/tool fit to the actual
// command. The head proof and the actual managed-family proof are
// separate: provedTaskEnvGap and unconfirmedTaskHandoff judge them.
func taskEnvGapBound(pr p.Project, j p.Job, m *p.EnvMissing) bool {
	return m.Base == j.Base && taskEnvGapStages(pr, m)
}

// missingTaskEnvReader serves a proof tree that is unavailable (an empty
// or unverified head): every declared file is absent, so only a family
// provable from the configured argv itself (a direct managed command or a
// parsed `sh -c` command string) can still be derived statically. A
// wrapper script needs a readable tree and can never be proved from a
// report's own declaration.
type missingTaskEnvReader struct{}

func (missingTaskEnvReader) Read(context.Context, string) (checkenv.File, error) {
	return checkenv.File{}, checkenv.ErrNotFound
}

// taskEnvFamilyProof is the three-way result of binding a running-check
// report's family to the configured command (#1024 F3):
//   - Fits: the command provably invokes the reported managed family;
//   - Mismatch: the command's provable family set is non-empty and excludes
//     the reported family (for example a bare Go check naming Node);
//   - Unknown: no family can be proved yet because the wrapper or tree is
//     unavailable — it grants no environment exemption for any family.
type taskEnvFamilyProof int

const (
	taskEnvFamilyUnknown taskEnvFamilyProof = iota
	taskEnvFamilyFits
	taskEnvFamilyMismatch
)

// taskEnvGapCheckFamilyProof binds the report's managed family against the
// configured check entry it names (#1024 F3): the zero-based index and
// argv digest bind the exact configured command, and the reported family
// must be one the command actually invokes — directly (platform-aware
// command names) or through a provable wrapper trace over the exact proof
// tree. The tree is the carried head or the Server-confirmed progress
// candidate, so a wrapper newly introduced by the confirmed candidate is
// read from that candidate; with no verified tree (an empty or
// unverifiable head) only argv-level proof is possible, never a wrapper
// claimed by the report. A check named with no digest never reaches this
// path.
func (s *Server) taskEnvGapCheckFamilyProof(ctx context.Context, pr p.Project, m *p.EnvMissing, tree string) taskEnvFamilyProof {
	if m == nil || m.Tool == "" || m.CheckIndex < 0 || m.CheckIndex >= len(pr.Checks) {
		return taskEnvFamilyMismatch
	}
	argv := pr.Checks[m.CheckIndex]
	if p.EnvMissingArgvDigest(argv) != m.ArgvDigest {
		return taskEnvFamilyMismatch
	}
	families := map[string]bool{}
	for _, fam := range execprep.FamiliesForOS(argv, m.Platform.GOOS) {
		families[string(fam)] = true
	}
	rctx, cancel := context.WithTimeout(ctx, claimEnvBudget)
	defer cancel()
	var reader checkenv.Reader = missingTaskEnvReader{}
	if tree != "" {
		if snap, err := s.fixedCommitSnapshot(rctx, pr, tree); err == nil {
			reader = claimEnvReader{snap: snap}
		}
	}
	entry := checkenv.Entry{Index: m.CheckIndex, Argv: append([]string(nil), argv...), Dir: "."}
	snap := checkenv.Resolve(rctx, reader, []checkenv.Entry{entry})
	for _, fam := range snap.InvokedFamilies(m.CheckIndex) {
		families[fam] = true
	}
	if families[m.Tool] {
		return taskEnvFamilyFits
	}
	if len(families) > 0 {
		return taskEnvFamilyMismatch
	}
	return taskEnvFamilyUnknown
}

// provedTaskEnvGap reports whether a non-ready ordinary result carries a
// proved task-scope environment gap bound to this exact lease (#1024).
// The allowlist is conservative and fail-closed:
//
//   - the result is exactly the dedicated disposition — status "wait"
//     with no interruption payload and no ready payload mixed in;
//   - the report is structurally valid on the task scope and binds to
//     the lease (base, check digest, stage/tool fit — taskEnvGapBound);
//   - its head proves the round's exact state: it equals the lease's
//     carried head (the report affirms that nothing exists beyond the
//     dispatched state — the not-started proof; a lease that carried no
//     head proves it through the pre-start stage alone), or it is the
//     issue's current confirmed candidate — the progress ref's Candidate
//     and nothing else. A stale Start, a retired Version or any other
//     historical ref never proves the latest state; a read failure fails
//     closed. An empty head on a lease that carried one, and every other
//     unverifiable head, is the unconfirmed form: unconfirmedTaskHandoff
//     settles it, never this path;
//   - the stage and tool fit the actual command (taskEnvGapStages).
//
// Any failed binding leaves the result unproved here. A queue lease
// never reaches here: the queue settles through its own path, and a
// task-scoped report can never park a queue head.
func (s *Server) provedTaskEnvGap(ctx context.Context, pr p.Project, key string, j p.Job, r p.Result) *p.EnvMissing {
	m := s.bindTaskEnvGap(ctx, pr, key, j, r)
	if m == nil {
		return nil
	}
	// A running-check gap interrupted a live workspace: an empty head
	// proves nothing about what the run already produced, so it never
	// proves the not-started form even on a head-less lease.
	if m.Head == "" && m.ArgvDigest != "" {
		return nil
	}
	if m.Head != j.Head && !confirmedProgressHead(ctx, pr, j, m.Head) {
		return nil
	}
	if m.ArgvDigest != "" && s.taskEnvGapCheckFamilyProof(ctx, pr, m, m.Head) != taskEnvFamilyFits {
		return nil
	}
	return m
}

// unconfirmedTaskHandoff reports whether a non-ready ordinary result is
// the typed unconfirmed-handoff form (#1024): every typed fact binds —
// scope, structure, baseline, check digest, stage/tool fit, allowed
// stage — but the head proves nothing about the round's state. The head
// is neither the lease's carried head nor the issue's current confirmed
// candidate: an empty head on an interrupted live workspace — even on a
// lease that carried no head, where the digest proves a run started — a
// stale historical ref, or any head the Server cannot verify. The
// settlement pins the scene to the reporting machine and never claims a
// lossless recovery; it invents no fact and parses no cause text.
// The returned bool reports whether the report's managed family was
// actually proved (environment exemption). A typed unconfirmed handoff
// whose wrapper cannot be proved is still safely paused without one.
func (s *Server) unconfirmedTaskHandoff(ctx context.Context, pr p.Project, key string, j p.Job, r p.Result) (*p.EnvMissing, bool) {
	m := s.bindTaskEnvGap(ctx, pr, key, j, r)
	if m == nil {
		return nil, false
	}
	if m.Head == j.Head && m.Head != "" {
		return nil, false
	}
	if m.Head == "" && j.Head == "" && m.ArgvDigest == "" {
		return nil, false
	}
	if confirmedProgressHead(ctx, pr, j, m.Head) {
		return nil, false
	}
	// The head proves nothing about the round, so no tree is verified:
	// a managed family can be proved only from the configured argv itself,
	// never from a wrapper the report merely declares. A wrapper provable
	// only at the dispatched head or an older saved snapshot is also not
	// reused here, because the unuploaded current round may have changed it
	// — that would assume an unchanged wrapper. A probed mismatch (a bare
	// Go check naming Node) stays on the ordinary model wait; an unknown
	// wrapper still safe-pauses the unconfirmed handoff for a human but
	// receives no environment exemption and no machine record.
	if m.ArgvDigest != "" {
		switch s.taskEnvGapCheckFamilyProof(ctx, pr, m, "") {
		case taskEnvFamilyFits:
			return m, true
		case taskEnvFamilyUnknown:
			return m, false
		default:
			return nil, false
		}
	}
	return m, true
}

// bindTaskEnvGap runs the head-independent bindings one task-scope
// environment report must pass before either settlement form applies
// (#1024): the exact dedicated disposition, structural validity, the
// lease's baseline, and the stage/tool/check fit. Anything else proves
// nothing and stays with the ordinary conservative settlement.
func (s *Server) bindTaskEnvGap(ctx context.Context, pr p.Project, key string, j p.Job, r p.Result) *p.EnvMissing {
	m := r.EnvMissing
	if j.Queue != nil || m == nil || m.Scope != p.EnvScopeTask || !m.Valid() {
		return nil
	}
	if r.Status != "wait" || r.Wait != nil || r.Head != "" {
		return nil
	}
	if !taskEnvGapBound(pr, j, m) {
		return nil
	}
	// The report's platform is evidence about the machine, not an identity:
	// when the lease carries the machine's own admitted poll observation,
	// a differing report platform is refused exactly as queue settlement
	// refuses it, so a Windows command vocabulary can never be borrowed
	// for a Linux-observed lease (#1024).
	l, lerr := s.currentLease(key, false)
	if lerr != nil {
		return nil
	}
	if l.Observation != nil && l.Observation.Platform.String() != m.Platform.String() {
		return nil
	}
	switch m.Stage {
	case p.EnvStageGit, p.EnvStageCLI, p.EnvStageSandbox, p.EnvStageTmpDir,
		p.EnvStageHostEntry, p.EnvStageReleaseEntry:
		return m
	}
	return nil
}

// confirmedProgressHead reports whether head is the issue's current
// confirmed candidate — the progress ref's Candidate and nothing else
// (#1024). A stale Start, an old Version or any other historical ref
// never proves the latest state: only the candidate the Server itself
// confirmed covers the round's results. A read or validation failure
// returns false: the binding then fails closed.
func confirmedProgressHead(ctx context.Context, pr p.Project, j p.Job, head string) bool {
	if head == "" {
		return false
	}
	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil {
		return false
	}
	return head == jp.Candidate
}

// taskEnvGapReason renders the bounded user-facing wait reason from the
// proved gap's typed facts. The cause line is the report's own bounded,
// redacted text; no diagnostic is ever parsed or extended.
func taskEnvGapReason(pr p.Project, m *p.EnvMissing) string {
	var b strings.Builder
	b.WriteString("已核实的执行环境缺项")
	if m.ArgvDigest != "" && m.CheckIndex < len(pr.Checks) {
		// The reason names the check by its position only: the configured
		// argv never enters the user-facing line.
		b.WriteString("，第 ")
		b.WriteString(strconv.Itoa(m.CheckIndex + 1))
		b.WriteString(" 项检查无法启动")
	}
	if m.Tool != "" {
		b.WriteString("，涉及 ")
		b.WriteString(m.Tool)
	}
	b.WriteString("：")
	b.WriteString(m.Cause)
	return b.String()
}

// taskEnvGapHandoffReason renders the bounded user-facing wait reason of
// an unconfirmed handoff (#1024): the interruption is real, but nothing
// proves what the run produced, so the scene stays with the reporting
// machine and nothing automatic continues. The Server never receives a
// receipt of the Runner's scene preservation, so the line never claims
// the scene is preserved — it names the original machine and asks the
// human to verify retention there through the existing resume entry. The
// named check is the position only; the cause is the report's own
// bounded text.
func taskEnvGapHandoffReason(pr p.Project, m *p.EnvMissing) string {
	var b strings.Builder
	b.WriteString("运行中断但交接未确认：执行现场在原机，系统不会自动恢复或改派，现场是否留存需原机核实，续作不视为无损恢复，请人工通过恢复入口处理")
	if m.ArgvDigest != "" && m.CheckIndex < len(pr.Checks) {
		b.WriteString("，第 ")
		b.WriteString(strconv.Itoa(m.CheckIndex + 1))
		b.WriteString(" 项检查中断")
	}
	if m.Tool != "" {
		b.WriteString("，涉及 ")
		b.WriteString(m.Tool)
	}
	b.WriteString("：")
	b.WriteString(m.Cause)
	return b.String()
}

// taskEnvGapSafePauseReason is the user-facing line for an unconfirmed
// handoff whose wrapper cannot be proved: it stops the round for a human
// exactly like a confirmed unconfirmed handoff, but never claims a verified
// environment gap or names a tool family as an exemption.
func taskEnvGapSafePauseReason(pr p.Project, m *p.EnvMissing) string {
	var b strings.Builder
	b.WriteString("运行中断但交接未确认（报告所述工具缺项未能由服务端核实）：执行现场在原机，系统不会自动恢复或改派，现场是否留存需原机核实，续作不视为无损恢复，请人工通过恢复入口处理")
	if m.ArgvDigest != "" && m.CheckIndex < len(pr.Checks) {
		b.WriteString("，第 ")
		b.WriteString(strconv.Itoa(m.CheckIndex + 1))
		b.WriteString(" 项检查中断")
	}
	b.WriteString("：")
	b.WriteString(m.Cause)
	return b.String()
}

// taskEnvGapSettle settles one environment report on an ordinary claim,
// called from the finish wait branch under the issue's keyed lock. A
// proved gap (#1024) arms the environment backoff — its own chain, never
// a failure count of the work — records the machine-scoped gap for the
// dispatch gate, and releases. An unconfirmed handoff settles into the
// existing human pause in one persisted transition: the armed env record
// and Hold=paused are written together by the first decision save, so a
// failed save never arms a live wait and never releases the lease; a
// crash after that save leaves a paused record, and the lease residue is
// settled by the replay guard rather than accepted again. The reason
// states that nothing automatic continues and that scene retention must
// be verified on the original machine; only a human reopens it through
// the existing resume entry. The confirmed progress already lives in the
// Server's progress ref; the report itself is never adopted as state.
func (s *Server) taskEnvGapSettle(ctx context.Context, pr p.Project, key string, i p.Issue, d *decision, j p.Job, m *p.EnvMissing, unconfirmed bool, envExempt bool) error {
	// The machine-scoped record needs the lease's authenticated RunnerID
	// and its admitted observation. A lease without an authenticated
	// RunnerID records no machine reference: the next dispatch simply
	// re-judges the environment, and the backoff alone guards repetition.
	d.EnvGap = nil
	if envExempt {
		if l, lerr := s.currentLease(key, false); lerr == nil && l.RunnerID != "" {
			d.EnvGap = &taskEnvGap{
				RunnerID: l.RunnerID, Base: j.Base, Head: j.Head,
				CheckIndex: m.CheckIndex, ArgvDigest: m.ArgvDigest,
				Tool: m.Tool, Version: m.Version, Stage: m.Stage,
				Platform: m.Platform.String(), Cause: m.Cause,
				Observation: l.Observation, Unconfirmed: unconfirmed,
			}
		}
	}
	if unconfirmed {
		if !envExempt {
			// Safe pause without an environment exemption: the unconfirmed
			// handoff still stops automatic re-dispatch for a human, but no
			// machine/environment record is written and the wait is not an
			// env wait — an arbitrary valid family cannot buy env standing.
			reason := taskEnvGapSafePauseReason(pr, m)
			base := *d
			base.Wait = nil
			w, _, _ := computedWait(&base, "claim", p.WaitFailure{Reason: reason}, proofUnknown, time.Time{}, false, false, s.now().UTC())
			if e := s.pauseWait(ctx, pr, i, d, w); e != nil {
				return e
			}
			return s.release(ctx, key, i, d)
		}
		reason := taskEnvGapHandoffReason(pr, m)
		// Compute the same environment record in memory, then let the
		// existing pause save it once with Hold=paused. No prior save may
		// ever persist an automatically claimable wait for an unconfirmed
		// handoff; a save failure returns before release and leaves the
		// lease intact for a safe retry.
		w, _, _ := computedWait(d, "env", p.WaitFailure{Reason: reason}, proofUnknown, time.Time{}, false, false, s.now().UTC())
		if e := s.pauseWait(ctx, pr, i, d, w); e != nil {
			return e
		}
		return s.release(ctx, key, i, d)
	}
	reason := taskEnvGapReason(pr, m)
	if e := s.armWaitUntil(ctx, pr, i, d, "env", p.WaitFailure{Reason: reason}, proofUnknown, time.Time{}, false, false); e != nil {
		return e
	}
	return s.release(ctx, key, i, d)
}

// taskEnvGapSkip reports whether the settled environment record (#1024)
// skips this polling machine outright. A proved gap skips only the
// machine the fresh record names — by its own affirming observation, or,
// without a positively observed change, by the environment chain pacing
// its repetitions; a machine whose poll positively observes a changed
// environment re-judges immediately. An unconfirmed handoff is settled
// paused, so a live record reaches here only defensively (an older live
// record from a two-save version): a conservative gate blocks every
// machine regardless of freshness, base, configuration or candidate until
// an explicit human decision clears the record. Any stale proved record,
// any changed configuration, any moved baseline or candidate dispatches
// normally.
func (s *Server) taskEnvGapSkip(ctx context.Context, pr p.Project, issue string, d *decision, base string) bool {
	if d.EnvGap == nil || d.Wait == nil || d.Wait.Kind != "env" {
		return false
	}
	if d.EnvGap.Unconfirmed {
		// A paused unconfirmed record is already invisible to dispatch;
		// an older live one must never be auto-claimed by any machine.
		return true
	}
	if !s.taskEnvGapFresh(ctx, pr, issue, d, base) {
		return false
	}
	runner := claimRunnerOf(ctx)
	named := runner.id != "" && runner.id == d.EnvGap.RunnerID
	// A positively observed change ends the record's hold for the named
	// machine: the environment evidence is fresher than the backoff
	// schedule.
	if named && envFamilyChanged(claimObservationOf(ctx), d.EnvGap.Observation, d.EnvGap.Tool, d.EnvGap.Stage) {
		return false
	}
	if taskEnvGapBlock(pr, d, runner, claimObservationOf(ctx)) != "" {
		return true
	}
	return named && waiting(d, s.now())
}

// taskEnvGapFrees reports whether the settled environment record (#1024)
// releases a prepared admission from the ordinary wait check. A proved
// gap on a fresh record holds only the machine it names, and that
// machine reaches admission once its observation positively shows the
// environment changed. An unconfirmed handoff frees no machine — a
// settled unconfirmed record is paused, and a defensively live older
// record stays conservatively blocked until a human decision.
func (s *Server) taskEnvGapFrees(ctx context.Context, pr p.Project, issue string, d *decision, base string) bool {
	if d.Wait == nil || d.Wait.Kind != "env" {
		return false
	}
	if d.EnvGap != nil && d.EnvGap.Unconfirmed {
		return false
	}
	if d.EnvGap == nil || !s.taskEnvGapFresh(ctx, pr, issue, d, base) {
		return true
	}
	runner := claimRunnerOf(ctx).id
	if runner != d.EnvGap.RunnerID {
		return true
	}
	return envFamilyChanged(claimObservationOf(ctx), d.EnvGap.Observation, d.EnvGap.Tool, d.EnvGap.Stage)
}

// taskEnvGapFresh reports whether the recorded gap still binds the live
// round (#1024): the configured check the record names still carries the
// recorded argv digest, the project base still sits on the recorded one,
// and the applicable candidate is unchanged — the issue branch's head
// (a local Git read, never a second host fetch) must still equal the
// head the gap settled against. A moved base, a moved candidate, a
// changed check configuration, or a failed read all read as stale: the
// record is then inert and the issue re-judges normally — a failed read
// is a stale gate, never a granted block.
func (s *Server) taskEnvGapFresh(ctx context.Context, pr p.Project, issue string, d *decision, base string) bool {
	g := d.EnvGap
	if g == nil {
		return false
	}
	if g.ArgvDigest != "" && (g.CheckIndex >= len(pr.Checks) || p.EnvMissingArgvDigest(pr.Checks[g.CheckIndex]) != g.ArgvDigest) {
		return false
	}
	if base != g.Base {
		return false
	}
	head, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch(issue))
	return err == nil && head == g.Head
}

// envFamilyChanged reports whether the current poll positively observes
// a changed environment in the gap-named family or platform (#1024):
// only affirmative evidence — both observations present, and either a
// different platform or a comparable family whose facts differ — counts.
// Absent observations or an unknown family never affirm anything in
// either direction.
func envFamilyChanged(cur, ref *p.EnvObservation, tool, stage string) bool {
	if cur == nil || ref == nil {
		return false
	}
	if cur.Platform.String() != ref.Platform.String() {
		return true
	}
	return tool != "" && envFamilyPresent(cur, ref, tool) && !envFamilyEqual(cur, ref, tool, stage)
}

// envFamilyPresent reports whether both observations carry the named
// managed family's fact.
func envFamilyPresent(cur, ref *p.EnvObservation, tool string) bool {
	has := func(o *p.EnvObservation) bool {
		for _, t := range o.Tools {
			if t.Tool == tool {
				return true
			}
		}
		return false
	}
	return has(cur) && has(ref)
}

// taskEnvGapBlock reports why the polling machine must not receive this
// issue right now (#1024): it is the machine whose proved gap is still
// the live environment backoff, and its current poll observation
// positively affirms the environment unchanged in the gap-named family.
// Without both observations, without an affirmable family (a task-only
// tool such as git names a Runner-local fact no observation carries), or
// with any changed fact, the gate never blocks: another machine, a
// recovered environment or a changed configuration is the only way
// forward. The record's binding freshness is taskEnvGapFresh's own
// judgment; the gate runs only on a fresh record.
func taskEnvGapBlock(pr p.Project, d *decision, runner runnerIdentity, obs *p.EnvObservation) string {
	g := d.EnvGap
	if g == nil || runner.id == "" || g.RunnerID != runner.id {
		return ""
	}
	// The gate only ever strengthens the live environment backoff; any
	// other wait, or no wait, means the issue has moved on and the record
	// is inert.
	if d.Wait == nil || d.Wait.Kind != "env" {
		return ""
	}
	if g.Tool == "" || obs == nil || g.Observation == nil {
		return ""
	}
	if obs.Platform.String() != g.Platform {
		return ""
	}
	if !envFamilyEqual(obs, g.Observation, g.Tool, g.Stage) {
		return ""
	}
	return "已核实的执行环境缺项尚未恢复：该机器的相关环境与上次缺项一致，等待环境恢复、其他机器领取或配置变化。"
}
