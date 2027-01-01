package server

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1064: the Server-side real-time capability registry, handoff
// predicate and current user-facing wait explanation. All facts come from
// the same existing Runner heartbeat registry behind GET /api/status; no
// second capability table exists. Missing fields are unknown, never absent
// and never ready, so only an explicit ready fact satisfies a requirement
// and only an explicit unavailable fact counts as missing.

type onlineCapabilityEntry struct {
	ID           string
	Capabilities *p.RunnerCapabilities
	Platform     string // effective platform: reported capability platform, else observed claim platform
	// Active and Capacity are the runner's self-reported heartbeat load
	// (#1199): the same snapshot the heartbeat stored, read only for the
	// platform-handoff capacity queue. They are never a scheduling
	// admission fact — a runner that cannot take work does not claim.
	Active   int
	Capacity int
}

func cloneRunnerCapabilities(c *p.RunnerCapabilities) *p.RunnerCapabilities {
	if c == nil {
		return nil
	}
	out := &p.RunnerCapabilities{}
	if c.Platform != nil {
		plat := *c.Platform
		out.Platform = &plat
	}
	if c.ModelLogins != nil {
		out.ModelLogins = make([]p.ModelLoginCapability, len(c.ModelLogins))
		copy(out.ModelLogins, c.ModelLogins)
	}
	if c.Intake != nil {
		intake := *c.Intake
		out.Intake = &intake
	}
	if c.Entries != nil {
		out.Entries = make([]p.EntryCapability, len(c.Entries))
		copy(out.Entries, c.Entries)
	}
	// #1079 additive blocks: every nested slice and sub-observation pointer
	// is copied so the stored block shares no mutable memory with the
	// caller's snapshot. A nil stays nil and an explicitly present empty
	// slice stays non-nil empty, matching the #1064 slices and the existing
	// encoding (a non-nil empty list and nil both omit on the wire).
	if c.CLITools != nil {
		out.CLITools = make([]p.CLIToolObservation, len(c.CLITools))
		for i, o := range c.CLITools {
			o.Auth = cloneCLIToolAuth(o.Auth)
			o.Sandbox = cloneSandboxObservation(o.Sandbox)
			out.CLITools[i] = o
		}
	}
	if c.ModelCatalog != nil {
		out.ModelCatalog = make([]p.CLIModels, len(c.ModelCatalog))
		for i, m := range c.ModelCatalog {
			if m.Models != nil {
				m.Models = append(make([]string, 0, len(m.Models)), m.Models...)
			}
			out.ModelCatalog[i] = m
		}
	}
	if c.CustomPaths != nil {
		out.CustomPaths = make([]p.PathObservation, len(c.CustomPaths))
		for i, o := range c.CustomPaths {
			if o.Tools != nil {
				o.Tools = append(make([]p.PathTool, 0, len(o.Tools)), o.Tools...)
			}
			out.CustomPaths[i] = o
		}
	}
	return out
}

func cloneCLIToolAuth(a *p.CLIToolAuth) *p.CLIToolAuth {
	if a == nil {
		return nil
	}
	out := *a
	return &out
}

func cloneSandboxObservation(s *p.SandboxObservation) *p.SandboxObservation {
	if s == nil {
		return nil
	}
	out := *s
	return &out
}

// capabilitiesCarryCredential reports whether any field of a capability
// block carries cred. It is the scan the heartbeat runs before storing a
// report, and it follows the same fixed-token semantics the runner
// snapshot uses: a fixed enum or trusted identifier is compared by exact
// equality only (a short credential that merely appears inside one is not
// a leak), while a free-form value — a CLI or tool version, a model name,
// a logical tool name — is compared by substring, because a credential
// embedded inside such text would reach the wire verbatim. A credential
// equal to a fixed value (for example a short admin password that happens
// to be "available") is still refused: the report cannot be stored
// without echoing the credential.
func capabilitiesCarryCredential(c *p.RunnerCapabilities, cred string) bool {
	if c == nil || cred == "" {
		return false
	}
	eq := func(v string) bool { return v != "" && v == cred }
	has := func(v string) bool { return v != "" && strings.Contains(v, cred) }
	if c.Platform != nil && (eq(c.Platform.GOOS) || eq(c.Platform.GOARCH) || eq(c.Platform.String())) {
		return true
	}
	for _, m := range c.ModelLogins {
		if eq(m.ID) || eq(m.State) || eq(m.Reason) {
			return true
		}
	}
	for _, e := range c.Entries {
		if eq(e.ID) || eq(e.State) || eq(e.Reason) {
			return true
		}
	}
	if c.Intake != nil && (eq(c.Intake.State) || eq(c.Intake.Reason)) {
		return true
	}
	for _, o := range c.CLITools {
		if eq(o.Name) || eq(o.State) || eq(o.Reason) || has(o.Version) {
			return true
		}
		if o.Auth != nil && (eq(o.Auth.State) || eq(o.Auth.Reason)) {
			return true
		}
		if o.Sandbox != nil && (eq(o.Sandbox.State) || eq(o.Sandbox.Reason)) {
			return true
		}
	}
	for _, m := range c.ModelCatalog {
		if eq(m.CLI) {
			return true
		}
		for _, name := range m.Models {
			if has(name) {
				return true
			}
		}
	}
	for _, o := range c.CustomPaths {
		if eq(o.Kind) || eq(o.State) || eq(o.Reason) {
			return true
		}
		for _, t := range o.Tools {
			if has(t.Name) || has(t.Version) {
				return true
			}
		}
	}
	return false
}

func isRunnerOnline(rec runnerRecord, now time.Time) bool {
	return now.Before(rec.lastSeen.Add(runnerOfflineAfter))
}

func effectiveRunnerPlatform(rec runnerRecord, caps *p.RunnerCapabilities) string {
	if caps != nil && caps.Platform != nil {
		if plat, ok := p.ParseRunnerPlatform(caps.Platform.String()); ok {
			return plat.String()
		}
	}
	return rec.platform
}

// onlineCapabilityEntries snapshots every online Runner and its live
// capability block. The snapshot is read from the one heartbeat registry
// under its lock, so GET /api/status, POST /exec/runner-capabilities and
// dispatch preference all see the same records at the same instant.
func (s *Server) onlineCapabilityEntriesAt(now time.Time) []onlineCapabilityEntry {
	s.runnersMu.Lock()
	out := make([]onlineCapabilityEntry, 0, len(s.runners))
	for id, rec := range s.runners {
		if !isRunnerOnline(rec, now) {
			continue
		}
		caps := cloneRunnerCapabilities(rec.snap.Capabilities)
		out = append(out, onlineCapabilityEntry{
			ID:           id,
			Capabilities: caps,
			Platform:     effectiveRunnerPlatform(rec, caps),
			Active:       rec.snap.Active,
			Capacity:     rec.snap.Capacity,
		})
	}
	s.runnersMu.Unlock()
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

func (s *Server) onlineCapabilityEntries() []onlineCapabilityEntry {
	return s.onlineCapabilityEntriesAt(s.now())
}

// platformRunnerLoad snapshots one platform's online Runner load from the
// one heartbeat registry (#1199). runners counts the platform's online
// Runners; full reports that every one of them fills its self-reported
// execution slots. Zero runners is never full — an absent platform is
// offline, a distinct cause with its own pause line — and a runner without
// a heartbeat load fact (Active below Capacity is the only freeing
// observation) keeps the platform not full, so a missing report can never
// invent a full fleet.
func (s *Server) platformRunnerLoad(platform string) (runners int, full bool) {
	full = true
	for _, e := range s.onlineCapabilityEntries() {
		if e.Platform != platform {
			continue
		}
		runners++
		if e.Capacity <= 0 || e.Active < e.Capacity {
			full = false
		}
	}
	if runners == 0 {
		full = false
	}
	return runners, full
}

func (s *Server) onlineCapabilityFacts() p.OnlineCapabilityFacts {
	entries := s.onlineCapabilityEntries()
	runners := make([]p.OnlineRunnerCapabilities, 0, len(entries))
	for _, e := range entries {
		caps := e.Capabilities
		// Pass the same platform fact status and dispatch already use: when
		// the Runner's capability block omits its platform but the claim
		// recorded an effective one, fill it in. No protocol field is added;
		// a Runner with no capability block at all stays unknown.
		if caps != nil && caps.Platform == nil && e.Platform != "" {
			if plat, ok := p.ParseRunnerPlatform(e.Platform); ok {
				caps = cloneRunnerCapabilities(caps)
				caps.Platform = &plat
			}
		}
		runners = append(runners, p.OnlineRunnerCapabilities{ID: e.ID, Capabilities: caps})
	}
	return p.OnlineCapabilityFacts{Runners: runners}
}

func capabilityUnknownReason(reason string) string {
	switch reason {
	case p.CapabilityReasonProbeFailed:
		return "探测失败(probe-failed)"
	case p.CapabilityReasonProbeUnsupported:
		return "探测不支持(probe-unsupported)"
	default:
		return "能力状态未知"
	}
}

// capabilityObservation uses the shared protocol matcher for the state and
// only inspects the observed entry to name a bounded unknown reason. A
// missing block, missing field or untrusted/missing requirement is unknown.
func capabilityObservation(c *p.RunnerCapabilities, req p.CapabilityRequirement) (state, reason string) {
	state = p.CapabilityState(c, &req)
	if state != p.CapabilityUnknown {
		return state, ""
	}
	if c == nil {
		return state, "未上报能力"
	}
	switch req.Kind {
	case p.CapabilityKindModelLogin:
		for _, m := range c.ModelLogins {
			if m.ID == req.ID {
				return state, capabilityUnknownReason(m.Reason)
			}
		}
		return state, "缺少所需能力字段"
	case p.CapabilityKindEntry:
		if req.ID == "intake" {
			if c.Intake != nil {
				return state, capabilityUnknownReason(c.Intake.Reason)
			}
			return state, "缺少所需能力字段"
		}
		for _, e := range c.Entries {
			if e.ID == req.ID {
				return state, capabilityUnknownReason(e.Reason)
			}
		}
		return state, "缺少所需能力字段"
	default:
		return state, "能力要求未知"
	}
}

func capabilityRequirementState(c *p.RunnerCapabilities, req p.CapabilityRequirement) string {
	state, _ := capabilityObservation(c, req)
	return state
}

// claimerMeetsCapability decides whether the Runner issuing this claim is
// itself an online record with a ready capability and, when the wait names
// a platform, an actually matching platform. Same-platform Runners are
// distinguished only by their existing Runner ID; a missing/offline/unknown
// record never satisfies the requirement.
func (s *Server) claimerMeetsCapability(ctx context.Context, req p.CapabilityRequirement, platform string) bool {
	r, _ := ctx.Value(claimRunnerKey{}).(runnerIdentity)
	if r.id == "" {
		return false
	}
	now := s.now()
	s.runnersMu.Lock()
	rec, ok := s.runners[r.id]
	online := ok && isRunnerOnline(rec, now)
	var caps *p.RunnerCapabilities
	var eff string
	if online {
		caps = rec.snap.Capabilities
		eff = effectiveRunnerPlatform(rec, caps)
	}
	s.runnersMu.Unlock()
	if !online {
		return false
	}
	if platform != "" {
		if claimPlat, declared := claimPlatformOf(ctx); declared && claimPlat.String() != platform {
			return false
		}
		if eff != "" {
			if eff != platform {
				return false
			}
		} else if claimPlat, declared := claimPlatformOf(ctx); !declared || claimPlat.String() != platform {
			return false
		}
	}
	return capabilityRequirementState(caps, req) == p.CapabilityReady
}

func capabilityRequirementText(req p.CapabilityRequirement) string {
	switch req.Kind {
	case p.CapabilityKindModelLogin:
		return "模型登录 " + req.ID
	case p.CapabilityKindEntry:
		return "入口 " + req.ID
	default:
		return "能力 " + req.Kind + "/" + req.ID
	}
}

func capabilityReasonsText(reasons []string) string {
	if len(reasons) == 0 {
		return "能力状态未知"
	}
	sort.Strings(reasons)
	reasons = slices.Compact(reasons)
	return capabilityJoin(reasons)
}

func capabilityJoin(items []string) string {
	out := ""
	for i, item := range items {
		if i > 0 {
			out += "、"
		}
		out += item
	}
	return out
}

// capabilityWaitStatus renders the current fact set for one requirement.
// It never turns unknown or missing fields into an absent claim, and a
// platform-limited view only names the explicit platform filter and any
// capable Runner excluded by it.
func capabilityWaitStatus(entries []onlineCapabilityEntry, req p.CapabilityRequirement, platform string) string {
	// Target-platform unknowns and platform-unknown Runners are kept in
	// separate lists: a Runner whose platform is unknown never informs the
	// target platform's conclusion, and its reason must not be attributed
	// to target-platform Runners.
	var ready, otherReady, unknownReasons, platformUnknownReasons []string
	targetOnline := 0
	unknownPlatform := 0
	for _, e := range entries {
		state, why := capabilityObservation(e.Capabilities, req)
		if platform == "" {
			targetOnline++
			switch state {
			case p.CapabilityReady:
				ready = append(ready, e.ID)
			case p.CapabilityUnavailable:
			default:
				unknownReasons = append(unknownReasons, why)
			}
			continue
		}
		switch {
		case e.Platform == platform:
			targetOnline++
			switch state {
			case p.CapabilityReady:
				ready = append(ready, e.ID)
			case p.CapabilityUnavailable:
			default:
				unknownReasons = append(unknownReasons, why)
			}
		case e.Platform == "":
			unknownPlatform++
			if state == p.CapabilityReady || state == p.CapabilityUnavailable {
				platformUnknownReasons = append(platformUnknownReasons, "平台未知")
			} else {
				platformUnknownReasons = append(platformUnknownReasons, "平台未知且"+why)
			}
		default:
			if state == p.CapabilityReady {
				otherReady = append(otherReady, e.ID)
			}
		}
	}
	if len(ready) > 0 {
		return fmt.Sprintf("当前 %d 台在线 Runner 已就绪所需能力；接手仍取决于工单领取条件与实际领取结果，不保证由其领取，其他 Runner 的资格以实际领取结果为准", len(ready))
	}
	if platform != "" && len(otherReady) > 0 {
		return fmt.Sprintf("另有 %d 台其他平台的在线 Runner 已具备所需能力，但不在指定平台 %s；当前限定该平台，等待目标平台符合条件的在线 Runner，以实际领取结果为准", len(otherReady), platform)
	}
	if platform == "" {
		if targetOnline == 0 {
			return "当前没有在线 Runner，无法确认所需能力是否可用；等待在线 Runner 上线并上报能力"
		}
		if len(unknownReasons) > 0 {
			return "当前在线 Runner 的能力状态未知（" + capabilityReasonsText(unknownReasons) + "），无法确认是否具备所需能力；不判定为全网缺失，等待在线事实变化"
		}
		return "当前所有在线 Runner 均明确不具备所需能力，流转无法解决；等待在线 Runner 能力变化"
	}
	if targetOnline > 0 {
		if len(unknownReasons) > 0 {
			return "目标平台 " + platform + " 的在线 Runner 能力状态未知（" + capabilityReasonsText(unknownReasons) + "），无法确认是否具备所需能力；不判定为缺失，等待在线事实变化"
		}
		if unknownPlatform > 0 {
			return fmt.Sprintf("目标平台 %s 的在线 Runner 均明确不具备所需能力；另有 %d 台平台未知的在线 Runner（%s）无法排除，不判定为缺失，等待在线事实变化", platform, unknownPlatform, capabilityReasonsText(platformUnknownReasons))
		}
		return "目标平台 " + platform + " 的在线 Runner 均明确不具备所需能力，当前限定平台内流转无法解决；等待目标平台在线 Runner 能力变化"
	}
	if unknownPlatform > 0 {
		return "存在平台未知的在线 Runner（" + capabilityReasonsText(platformUnknownReasons) + "），无法确认目标平台 " + platform + " 是否在线或具备所需能力；不判定为缺失，等待在线事实变化"
	}
	return "目标平台 " + platform + " 当前没有在线 Runner；等待该平台具备所需能力的 Runner 上线"
}

func composeCapabilityWaitWithStatus(w *extWait, status string, showNext bool, now time.Time) string {
	head := "等待具备所需能力的在线 Runner 接手，已保留已保存的工作进度："
	if w.Count > 0 {
		head = fmt.Sprintf("等待具备所需能力的在线 Runner 接手，已保留已保存的工作进度（第 %d 次）：", w.Count)
	}
	req := "所需能力：" + capabilityRequirementText(*w.Capability)
	if w.Platform != "" {
		req += "；限定平台 " + w.Platform
	} else {
		req += "；平台不限"
	}
	line := tailWithin(head+req+"；"+status, waitBudget)
	if showNext && !w.Next.IsZero() {
		if !now.IsZero() && now.Before(w.Next) {
			line += "\n将于 " + w.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00") + " 重新核对在线能力并流转，以实际领取结果为准。"
		} else {
			// The retry point has passed (or no clock is available): never
			// present a past instant as a future retry; state the fact-based
			// path instead (#1064).
			line += "\n等待在线能力事实变化，在下一次符合条件的领取时流转，以实际领取结果为准。"
		}
	}
	return line
}

func staticCapabilityWaitLine(w *extWait, showNext bool) string {
	status := "当前在线 Runner 能力状态未知，无法确认是否具备所需能力；不判定为缺失，等待在线事实变化"
	return composeCapabilityWaitWithStatus(w, status, showNext, time.Time{})
}

func (s *Server) capabilityWaitDetail(w *extWait) string {
	if w == nil || w.Capability == nil {
		return ""
	}
	status := capabilityWaitStatus(s.onlineCapabilityEntries(), *w.Capability, w.Platform)
	return composeCapabilityWaitWithStatus(w, status, false, s.now())
}

func (s *Server) capabilityWaitText(w *extWait) string {
	if w == nil || w.Capability == nil {
		return ""
	}
	status := capabilityWaitStatus(s.onlineCapabilityEntries(), *w.Capability, w.Platform)
	return composeCapabilityWaitWithStatus(w, status, true, s.now())
}

func (s *Server) capabilityWaitSummary(w *extWait) string {
	if w == nil || w.Capability == nil {
		return ""
	}
	req := "所需能力：" + capabilityRequirementText(*w.Capability)
	if w.Platform != "" {
		req += "；限定平台 " + w.Platform
	} else {
		req += "；平台不限"
	}
	status := capabilityWaitStatus(s.onlineCapabilityEntries(), *w.Capability, w.Platform)
	return req + "；" + status
}

func (s *Server) waitDetailFor(w *extWait) string {
	if w != nil && w.Capability != nil {
		return s.capabilityWaitDetail(w)
	}
	return waitLine(w)
}

func (s *Server) waitAuditCauseFor(w *extWait, reason string) string {
	if w != nil && w.Capability != nil {
		return s.capabilityWaitSummary(w)
	}
	return reason
}
