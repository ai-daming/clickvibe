package server

// Issue #1024, server side: settlement of a proved environment gap on an
// ordinary claim. A proved task-scope EnvMissing report — bound to the
// lease's exact dispatch baseline and carried head, naming a real
// configured check when the gap interrupted one — is a bounded diagnostic
// fact, never a failure: it arms the existing environment backoff (a
// dedicated "env" kind of the same persisted wait record), records the gap
// on the reporting machine so the dispatch gate can skip one unchanged
// incompatible machine, and releases the claim. The confirmed development
// progress already lives in the Server's own progress ref: the report is
// never the source of any commit, and an unconfirmed handoff claims no
// lossless recovery — the local scene simply stays with the Runner. An
// unproved or unbound report keeps the conservative settlement: the
// ordinary "wait" handling with its model-failure backoff, exactly as
// before. Ordinary Git, network and disk errors never enter this channel.

import (
	"context"
	"strconv"
	"strings"
	"time"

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
}

// provedTaskEnvGap reports whether a non-ready ordinary result carries a
// proved task-scope environment gap bound to this exact lease (#1024).
// The allowlist is conservative and fail-closed:
//
//   - the result is exactly the dedicated disposition — status "wait"
//     with no interruption payload and no ready payload mixed in;
//   - the report is structurally valid on the task scope and binds to the
//     lease's exact dispatch baseline; its head is the lease's carried
//     head or a head the Server's own progress ref has already confirmed;
//   - when it names a check, that check exists and its current argv
//     digest matches;
//   - the stage is one of the positively provable categories: the four
//     task-only pre-start stages, or the managed-family host-entry and
//     release-entry stages the queue settlement also admits. A cache
//     stage without its typed unconfigured proof, and every other stage,
//     stays unproved here exactly as on the queue.
//
// Any failed binding leaves the result unproved and keeps the
// conservative settlement. A queue lease never reaches here: the queue
// settles through its own path, and a task-scoped report can never park a
// queue head.
func (s *Server) provedTaskEnvGap(ctx context.Context, pr p.Project, j p.Job, r p.Result) *p.EnvMissing {
	m := r.EnvMissing
	if j.Queue != nil || m == nil || m.Scope != p.EnvScopeTask || !m.Valid() {
		return nil
	}
	if r.Status != "wait" || r.Wait != nil || r.Head != "" {
		return nil
	}
	if m.Base != j.Base {
		return nil
	}
	// The head binding accepts only heads the Server can verify from its
	// own records: the lease's carried head, or a commit its own progress
	// ref has already confirmed. A progress read failure is a failed
	// proof, never a granted exemption. An empty head is the unconfirmed
	// form: the report claims no lossless recovery and the settlement
	// adopts nothing from it.
	if m.Head != "" && m.Head != j.Head && !confirmedProgressHead(ctx, pr, j, m.Head) {
		return nil
	}
	if m.ArgvDigest != "" {
		if m.CheckIndex >= len(pr.Checks) || p.EnvMissingArgvDigest(pr.Checks[m.CheckIndex]) != m.ArgvDigest {
			return nil
		}
	}
	switch m.Stage {
	case p.EnvStageGit, p.EnvStageCLI, p.EnvStageSandbox, p.EnvStageTmpDir,
		p.EnvStageHostEntry, p.EnvStageReleaseEntry:
		return m
	}
	return nil
}

// confirmedProgressHead reports whether head is one of the issue's own
// confirmed progress commits. A read or validation failure returns false:
// the binding then fails closed.
func confirmedProgressHead(ctx context.Context, pr p.Project, j p.Job, head string) bool {
	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil {
		return false
	}
	return head == jp.Version || head == jp.Candidate || (jp.Start != "" && head == jp.Start)
}

// taskEnvGapReason renders the bounded user-facing wait reason from the
// proved gap's typed facts. The cause line is the report's own bounded,
// redacted text; no diagnostic is ever parsed or extended.
func taskEnvGapReason(pr p.Project, m *p.EnvMissing) string {
	var b strings.Builder
	b.WriteString("已核实的执行环境缺项")
	if m.ArgvDigest != "" && m.CheckIndex < len(pr.Checks) {
		b.WriteString("，第 ")
		b.WriteString(strconv.Itoa(m.CheckIndex + 1))
		b.WriteString(" 项检查（")
		b.WriteString(strings.Join(pr.Checks[m.CheckIndex], " "))
		b.WriteString("）无法启动")
	}
	if m.Tool != "" {
		b.WriteString("，涉及 ")
		b.WriteString(m.Tool)
	}
	b.WriteString("：")
	b.WriteString(m.Cause)
	return b.String()
}

// taskEnvGapSettle settles one proved environment gap on an ordinary
// claim, called from the finish wait branch under the issue's keyed lock:
// the gap arms the environment backoff (its own chain, never a failure
// count of the work), records the machine-scoped gap for the dispatch
// gate, and releases the claim. The confirmed progress already lives in
// the Server's progress ref; the report itself is never adopted as state.
func (s *Server) taskEnvGapSettle(ctx context.Context, pr p.Project, key string, i p.Issue, d *decision, j p.Job, m *p.EnvMissing) error {
	// The machine-scoped record needs the lease's authenticated RunnerID
	// and its admitted observation. A lease without an authenticated
	// RunnerID records no machine reference: the next dispatch simply
	// re-judges the environment, and the backoff alone guards repetition.
	d.EnvGap = nil
	if l, lerr := s.currentLease(key, false); lerr == nil && l.RunnerID != "" {
		d.EnvGap = &taskEnvGap{
			RunnerID: l.RunnerID, Base: j.Base, Head: j.Head,
			CheckIndex: m.CheckIndex, ArgvDigest: m.ArgvDigest,
			Tool: m.Tool, Version: m.Version, Stage: m.Stage,
			Platform: m.Platform.String(), Cause: m.Cause,
			Observation: l.Observation,
		}
	}
	if e := s.armWaitUntil(ctx, pr, i, d, "env", p.WaitFailure{Reason: taskEnvGapReason(pr, m)}, proofUnknown, time.Time{}, false, false); e != nil {
		return e
	}
	return s.release(ctx, key, i, d)
}

// taskEnvGapBlock reports why the polling machine must not receive this
// issue right now (#1024): it is the machine whose proved gap is still
// the live environment backoff, and its current poll observation
// positively affirms the environment unchanged in the gap-named family.
// Without both observations, without an affirmable family (a task-only
// tool such as git names a Runner-local fact no observation carries), or
// with any changed fact, the gate never blocks: another machine, a
// recovered environment or a changed configuration is the only way
// forward, and the persisted backoff alone keeps the repetition paced.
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
