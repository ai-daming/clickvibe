package server

// Read-only delivery/runtime evidence projection for Intake's post-filing
// discussion (#952).
//
// This is not a new persisted fact: every field is projected from records
// the Server already holds (the decision/delivery record, the project's
// configured checks and the archived Team runtime facts). It follows the
// same visibility as Server.Item: one configured project and one issue ID,
// including a closed or merged issue. It never returns raw logs, team
// messages, implementation plans, raw check commands or credentials;
// reviewer-stated text goes through the same display redaction the console
// uses. Missing facts stay explicit gaps so Intake can say what is unknown
// instead of inferring "merged means tested" or "tested means deployed".

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// intakeEvidenceMaxFindings bounds one delivered review's rendered
	// findings; the full record stays on the Server.
	intakeEvidenceMaxFindings = 20
	// intakeEvidenceMaxModels bounds the distinct observed-model facts one
	// issue read may return.
	intakeEvidenceMaxModels = 16
	// intakeEvidenceMaxGaps bounds the gap list so a deeply damaged archive
	// cannot grow the tool result without limit.
	intakeEvidenceMaxGaps = 24
)

// intakeIssueEvidence is the narrow sidecar returned with one authenticated
// Intake item read. Its JSON shape is mirrored by intakeapi.IssueEvidence.
type intakeIssueEvidence struct {
	Issue            string                   `json:"issue"`
	ConfiguredChecks int                      `json:"configured_checks"`
	Delivery         *intakeDeliveryEvidence  `json:"delivery,omitempty"`
	Models           []intakeModelObservation `json:"models,omitempty"`
	Gaps             []p.LogGap               `json:"gaps,omitempty"`
}

type intakeDeliveryEvidence struct {
	Pending    string                `json:"pending,omitempty"`
	Summary    string                `json:"summary,omitempty"`
	Evidence   string                `json:"evidence,omitempty"`
	GatePassed bool                  `json:"gate_passed,omitempty"`
	Manual     bool                  `json:"manual,omitempty"`
	Review     *intakeReviewEvidence `json:"review,omitempty"`
	// #958 version anchor: the delivered round's own PR identity. A later
	// follow-up compares these against the issue's current PR and evidence
	// to tell whether an answer still describes this delivered version;
	// the anchor never follows a moved current PR.
	PRURL    string `json:"pr_url,omitempty"`
	PRHead   string `json:"pr_head,omitempty"`
	PRBase   string `json:"pr_base,omitempty"`
	PRMerged bool   `json:"pr_merged,omitempty"`
}

type intakeReviewEvidence struct {
	Decision             string      `json:"decision,omitempty"`
	Message              string      `json:"message,omitempty"`
	Round                int         `json:"round,omitempty"`
	Reviewer             string      `json:"reviewer,omitempty"`
	Member               string      `json:"member,omitempty"`
	Kind                 string      `json:"kind,omitempty"`
	Scope                string      `json:"scope,omitempty"`
	Head                 string      `json:"head,omitempty"`
	Base                 string      `json:"base,omitempty"`
	Digest               string      `json:"digest,omitempty"`
	Acceptance           string      `json:"acceptance,omitempty"`
	Evidence             string      `json:"evidence,omitempty"`
	Architecture         string      `json:"architecture,omitempty"`
	Findings             []p.Finding `json:"findings,omitempty"`
	ChecksFingerprint    string      `json:"checks_fingerprint,omitempty"`
	PendingEvidenceKnown bool        `json:"pending_evidence_known,omitempty"`
	PendingEvidenceItems int         `json:"pending_evidence_items,omitempty"`
}

type intakeModelObservation struct {
	Model      string `json:"model"`
	Provider   string `json:"provider,omitempty"`
	Source     string `json:"source"`
	Role       string `json:"role,omitempty"`
	Agent      string `json:"agent,omitempty"`
	CLI        string `json:"cli,omitempty"`
	Session    string `json:"session,omitempty"`
	Instance   string `json:"instance,omitempty"`
	OccurredAt string `json:"occurred_at,omitempty"`
}

// IntakeIssueEvidence returns the bounded delivery/runtime projection for
// one issue of one configured project. It is an optional Server capability
// consumed by intakeapi's authenticated per-round session; project and
// issue visibility are checked here again so a caller can never widen the
// session's scope by supplying another project or issue ID.
func (s *Server) IntakeIssueEvidence(ctx context.Context, name, id string) (json.RawMessage, error) {
	if name == "" || id == "" {
		return nil, errors.New("project and issue required")
	}
	h := s.hosts[name]
	if h == nil {
		return nil, errors.New("unknown project")
	}
	if _, err := h.Get(ctx, id); err != nil {
		return nil, err
	}
	pr := s.projects[name]
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		return nil, err
	}
	ev := intakeIssueEvidence{
		Issue:            id,
		ConfiguredChecks: len(pr.Checks),
	}
	gaps := []p.LogGap{}

	// Delivery / review / test facts recorded for this issue.
	if d.Delivery == nil {
		gaps = append(gaps, p.LogGap{
			Scope:  "delivery",
			Reason: "没有本地交付记录（可能是旧工单、外部关闭或尚未交付）；无法据此证明合并、测试或上线。",
		})
	} else {
		x := d.Delivery
		dv := &intakeDeliveryEvidence{
			Pending:    p.Diagnostic(x.Pending),
			Summary:    p.Diagnostic(x.Summary),
			Evidence:   p.Diagnostic(x.Evidence),
			GatePassed: x.GatePassed,
			Manual:     x.Manual,
			PRURL:      x.PR.URL,
			PRHead:     x.PR.Head,
			PRBase:     x.PR.Base,
			PRMerged:   x.PR.Merged,
		}
		if r := x.Review; r.Decision != "" {
			dr := displayReview(r)
			rv := &intakeReviewEvidence{
				Decision:     dr.Decision,
				Message:      dr.Message,
				Round:        dr.Round,
				Reviewer:     dr.Reviewer,
				Member:       dr.Member,
				Kind:         dr.Kind,
				Scope:        dr.Scope,
				Head:         dr.Head,
				Base:         dr.Base,
				Digest:       dr.Digest,
				Acceptance:   dr.Acceptance,
				Evidence:     dr.Evidence,
				Architecture: dr.Architecture,
			}
			if len(dr.Findings) > 0 {
				rv.Findings = dr.Findings
				if len(rv.Findings) > intakeEvidenceMaxFindings {
					rv.Findings = rv.Findings[:intakeEvidenceMaxFindings]
				}
			}
			if r.Basis != nil {
				rv.ChecksFingerprint = p.Diagnostic(r.Basis.Checks)
				rv.PendingEvidenceKnown = r.Basis.Pending != nil
				rv.PendingEvidenceItems = len(r.Basis.Pending)
			}
			dv.Review = rv
		}
		ev.Delivery = dv
		if !x.GatePassed && dv.Evidence == "" && (dv.Review == nil || dv.Review.Evidence == "") {
			gaps = append(gaps, p.LogGap{
				Scope:  "delivery.tests",
				Reason: "交付记录没有可引用的测试或检查依据；配置了检查不等于实际执行或通过。",
			})
		}
	}

	// Actual runtime model observations from records already archived for
	// this issue. A closed issue has no live snapshot, so only reported
	// usage facts can prove a model; absent facts stay absent.
	l, running := s.activeLease(name, id)
	var snapshot *p.TeamSnapshot
	active := ""
	if running {
		snapshot = l.snapshot
		active = p.RunSession(l.Job.Claim)
	}
	if es, err := s.Logs(ctx, name, id); err != nil {
		gaps = append(gaps, p.LogGap{
			Scope:  "runtime.events",
			Reason: "该工单的执行记录暂时无法读取，实际模型与运行历史未知。",
		})
	} else {
		entries, launches, readGaps := s.teamUsageFromEvents(ctx, es, name, id)
		for _, g := range readGaps {
			if len(gaps) >= intakeEvidenceMaxGaps-4 {
				break
			}
			g.Scope = p.Diagnostic(g.Scope)
			g.Reason = p.Diagnostic(g.Reason)
			gaps = append(gaps, g)
		}
		models, truncated := intakeModelObservations(entries, launches, snapshot, active)
		ev.Models = models
		if truncated > 0 {
			gaps = append(gaps, p.LogGap{
				Scope:  "runtime.models",
				Reason: "实际模型观测记录超过返回上限，另有 " + itoa(truncated) + " 条未展开；这里只列最近/当前的观测。",
			})
		}
	}

	// Facts Intake must never infer from something else.
	gaps = append(gaps,
		p.LogGap{
			Scope:  "config.default_model",
			Reason: "未提供执行侧配置的默认模型；启动命令中的 CLI/模型标签不能证明实际执行的模型，也不能把默认配置当成实际结果。",
		},
		p.LogGap{
			Scope:  "deployment",
			Reason: "没有上线/部署记录证据；合并 PR 或测试记录不能证明已上线。",
		},
	)
	if len(ev.Models) == 0 {
		gaps = append(gaps, p.LogGap{
			Scope:  "runtime.model",
			Reason: "没有可证明实际执行模型的上报或实时快照记录。",
		})
	}
	if len(gaps) > intakeEvidenceMaxGaps {
		gaps = gaps[:intakeEvidenceMaxGaps]
	}
	ev.Gaps = gaps
	raw, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

// itoa avoids importing strconv only for one bounded counter.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	if n < 0 {
		return "-" + itoa(-n)
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// intakeModelObservations projects actual model facts only: a live snapshot
// observation is "current" for its active run, while archived usage facts
// are historical "last-reported" facts. A launch summary's configured model
// label is not projected as an executed model. Duplicate observations of
// the same member/model collapse to the newest reported occurrence.
func intakeModelObservations(entries []usageEntry, launches []launchRef, snapshot *p.TeamSnapshot, active string) ([]intakeModelObservation, int) {
	type key struct{ session, agent string }
	roles := map[key]string{}
	clis := map[key]string{}
	instances := map[string]string{} // journal event ID -> run instance
	for _, l := range launches {
		k := key{l.sum.Session, l.sum.Member}
		if l.sum.Role != "" {
			roles[k] = l.sum.Role
		}
		if l.sum.CLI != "" {
			clis[k] = l.sum.CLI
		}
		if l.eventID != "" && l.sum.Instance != "" {
			instances[l.eventID] = l.sum.Instance
		}
	}
	for _, e := range entries {
		k := key{e.RecordKey, e.Agent}
		if _, ok := roles[k]; !ok && e.Role != "" {
			roles[k] = e.Role
		}
		if _, ok := clis[k]; !ok && e.CLI != "" {
			clis[k] = e.CLI
		}
	}

	type seenKey struct {
		source, session, agent, model, provider string
	}
	type timed struct {
		obs intakeModelObservation
		at  time.Time
	}
	seen := map[seenKey]int{}
	var out []timed
	add := func(obs intakeModelObservation, at time.Time) {
		obs.Model = p.Diagnostic(obs.Model)
		obs.Provider = p.Diagnostic(obs.Provider)
		if obs.Model == "" {
			return
		}
		k := seenKey{obs.Source, obs.Session, obs.Agent, obs.Model, obs.Provider}
		if idx, ok := seen[k]; ok {
			if at.After(out[idx].at) {
				out[idx] = timed{obs: obs, at: at}
			}
			return
		}
		seen[k] = len(out)
		out = append(out, timed{obs: obs, at: at})
	}

	// Only a live snapshot bound to the active run and to this member's own
	// non-idle state can read as the current model.
	if snapshot != nil && active != "" && snapshot.Session == active {
		for _, m := range snapshot.Members {
			if m.Model == "" {
				continue
			}
			switch m.State {
			case "idle", "stopped", "queued":
				continue
			}
			agent := p.Diagnostic(m.ID)
			add(intakeModelObservation{
				Model:    m.Model,
				Provider: m.Provider,
				Source:   p.ModelSourceSnapshot,
				Role:     p.Diagnostic(m.Role),
				Agent:    agent,
				CLI:      p.Diagnostic(clis[key{snapshot.Session, m.ID}]),
				Session:  p.Diagnostic(snapshot.Session),
				Instance: p.Diagnostic(snapshot.Instance),
			}, time.Time{})
		}
	}

	for _, e := range entries {
		if e.RecordChannel != "team" || e.Fact.Model == "" {
			continue
		}
		session := p.Diagnostic(e.RecordKey)
		agent := p.Diagnostic(e.Agent)
		k := key{e.RecordKey, e.Agent}
		at, _ := time.Parse(time.RFC3339, e.Fact.OccurredAt)
		add(intakeModelObservation{
			Model:      e.Fact.Model,
			Provider:   e.Fact.Provider,
			Source:     p.ModelSourceReported,
			Role:       p.Diagnostic(roles[k]),
			Agent:      agent,
			CLI:        p.Diagnostic(clis[k]),
			Session:    session,
			Instance:   p.Diagnostic(instances[e.RecordEventID]),
			OccurredAt: p.Diagnostic(e.Fact.OccurredAt),
		}, at)
	}
	// Newest snapshot observations first, then newest reported observations;
	// equal instants keep a deterministic model/member order.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		as, bs := a.obs.Source == p.ModelSourceSnapshot, b.obs.Source == p.ModelSourceSnapshot
		if as != bs {
			return as
		}
		if !a.at.Equal(b.at) {
			return a.at.After(b.at)
		}
		if a.obs.Session != b.obs.Session {
			return a.obs.Session < b.obs.Session
		}
		if a.obs.Agent != b.obs.Agent {
			return a.obs.Agent < b.obs.Agent
		}
		if a.obs.Model != b.obs.Model {
			return a.obs.Model < b.obs.Model
		}
		return strings.Compare(a.obs.Provider, b.obs.Provider) < 0
	})
	truncated := 0
	if len(out) > intakeEvidenceMaxModels {
		truncated = len(out) - intakeEvidenceMaxModels
		out = out[:intakeEvidenceMaxModels]
	}
	models := make([]intakeModelObservation, len(out))
	for i := range out {
		models[i] = out[i].obs
	}
	return models, truncated
}
