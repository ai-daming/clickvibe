package server

// Issue #1085 wave 1: the capability matcher and diagnostic builders split
// out of runtime_capability.go so the contract facts and the CLI → model
// matching stay separate responsibilities in the same package. The matcher
// is shared with #1082's modelSatisfies; no second matching rule exists.

import (
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runtimeModelFailure is the structured form of one failed #1082 model
// match. State/Message reproduce the existing #1082 contract exactly so the
// config-time gate and this runtime predicate cannot drift in behavior.
type runtimeModelFailure struct {
	State   string
	Reason  RuntimeCapabilityReason
	Cause   string
	Message string
}

// modelCapabilityFailure is the one extracted CLI → model matcher behind
// both #1082's modelSatisfies and the #1085 runtime fact. It never treats an
// unknown fact as satisfied.
func modelCapabilityFailure(caps *p.RunnerCapabilities, m *p.IdentityModel) (bool, runtimeModelFailure) {
	if m == nil || m.CLI == "" {
		return true, runtimeModelFailure{}
	}
	var tool *p.CLIToolObservation
	if caps != nil {
		for i := range caps.CLITools {
			if caps.CLITools[i].Name == m.CLI {
				tool = &caps.CLITools[i]
				break
			}
		}
	}
	if tool == nil {
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonCLIUnknown,
			Message: "未上报 CLI " + m.CLI + " 的探测结果（旧 Runner 或探针未完成）",
		}
	}
	if tool.State != p.ObservationAvailable {
		fallback := ""
		if tool.State == p.ObservationUnavailable {
			fallback = p.CLIReasonNotFound
		}
		cause, reasonText := runtimeCapabilityReasonText(tool.Reason, fallback)
		code := RuntimeCapabilityReasonCLIUnknown
		if tool.State == p.ObservationUnavailable {
			code = RuntimeCapabilityReasonCLIUnavailable
		}
		return false, runtimeModelFailure{
			State:   tool.State,
			Reason:  code,
			Cause:   cause,
			Message: "CLI " + m.CLI + " 不可用（" + reasonText + "）",
		}
	}
	switch {
	case tool.Auth == nil:
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonAuthUnknown,
			Message: "CLI " + m.CLI + " 认证状态未知（未上报 auth 子观测）",
		}
	case tool.Auth.State != p.AuthConfigured:
		if tool.Auth.State == p.AuthUnknown {
			cause, reasonText := runtimeCapabilityReasonText(tool.Auth.Reason, p.CapabilityReasonProbeFailed)
			return false, runtimeModelFailure{
				State:   p.CapabilityUnknown,
				Reason:  RuntimeCapabilityReasonAuthUnknown,
				Cause:   cause,
				Message: "CLI " + m.CLI + " 认证状态未知（" + reasonText + "）",
			}
		}
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonAuthMissing,
			Message: "CLI " + m.CLI + " 缺少登录/认证配置",
		}
	}
	switch {
	case tool.Sandbox == nil:
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonSandboxUnknown,
			Message: "CLI " + m.CLI + " 沙箱自检状态未知（未上报 sandbox 子观测）",
		}
	case tool.Sandbox.State != p.ObservationAvailable:
		fallback := p.CLIReasonSandboxRefused
		if tool.Sandbox.State == p.ObservationUnknown {
			fallback = p.CapabilityReasonProbeFailed
		}
		cause, reasonText := runtimeCapabilityReasonText(tool.Sandbox.Reason, fallback)
		code := RuntimeCapabilityReasonSandboxUnknown
		if tool.Sandbox.State != p.ObservationUnknown {
			code = RuntimeCapabilityReasonSandboxUnavailable
		}
		return false, runtimeModelFailure{
			State:   tool.Sandbox.State,
			Reason:  code,
			Cause:   cause,
			Message: "CLI " + m.CLI + " 沙箱自检未通过（" + reasonText + "）",
		}
	}
	if m.Model == "" {
		return true, runtimeModelFailure{}
	}
	var catalog *p.CLIModels
	if caps != nil {
		for i := range caps.ModelCatalog {
			if caps.ModelCatalog[i].CLI == m.CLI {
				catalog = &caps.ModelCatalog[i]
				break
			}
		}
	}
	if catalog == nil {
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonModelCatalogUnknown,
			Message: "未上报 CLI " + m.CLI + " 的可用模型清单",
		}
	}
	for _, name := range catalog.Models {
		if name == m.Model {
			return true, runtimeModelFailure{}
		}
	}
	return false, runtimeModelFailure{
		State:   p.CapabilityUnavailable,
		Reason:  RuntimeCapabilityReasonModelMissing,
		Message: "缺少模型 " + m.Model,
	}
}

// safeRuntimeCapabilityCause accepts only the protocol's fixed probe reason
// tokens; any other text is never copied into the structured diagnostic.
func safeRuntimeCapabilityCause(s string) string {
	if s == "" {
		return ""
	}
	for _, known := range p.CLIProbeReasons() {
		if s == known {
			return s
		}
	}
	return ""
}

// runtimeCapabilityReasonText returns the redacted structured cause and the
// display token for an observation reason. Wire validation already keeps
// stored reasons to the fixed enum; this second boundary keeps a malformed
// or legacy in-memory block from leaking free text into either field.
func runtimeCapabilityReasonText(reason, fallback string) (cause, text string) {
	if cause := safeRuntimeCapabilityCause(reason); cause != "" {
		return cause, cause
	}
	if reason == "" {
		return "", fallback
	}
	return "", "[redacted]"
}

func runtimeCapabilityWaitDiagnostic(runnerID string, caps *p.RunnerCapabilities, req p.CapabilityRequirement) *RuntimeCapabilityDiagnostic {
	if err := req.Validate(); err != nil {
		return &RuntimeCapabilityDiagnostic{
			Runner:  runnerID,
			Reason:  RuntimeCapabilityReasonWaitCapabilityInvalid,
			Message: p.Diagnostic("所需等待能力要求无效"),
		}
	}
	state, why := capabilityObservation(caps, req)
	if state == p.CapabilityReady {
		return nil
	}
	code := RuntimeCapabilityReasonWaitCapabilityUnknown
	if state == p.CapabilityUnavailable {
		code = RuntimeCapabilityReasonWaitCapabilityUnavailable
	}
	msg := "所需能力 " + capabilityRequirementText(req)
	if why != "" {
		msg += " 未就绪（" + why + "）"
	} else {
		msg += " 不可用"
	}
	return &RuntimeCapabilityDiagnostic{
		Runner:  runnerID,
		State:   state,
		Reason:  code,
		Cause:   capabilityObservationCause(caps, req),
		Message: p.Diagnostic(msg),
	}
}

func capabilityObservationCause(c *p.RunnerCapabilities, req p.CapabilityRequirement) string {
	if c == nil {
		return ""
	}
	switch req.Kind {
	case p.CapabilityKindModelLogin:
		for _, m := range c.ModelLogins {
			if m.ID == req.ID {
				return safeRuntimeCapabilityCause(m.Reason)
			}
		}
	case p.CapabilityKindEntry:
		if req.ID == "intake" {
			if c.Intake != nil {
				return safeRuntimeCapabilityCause(c.Intake.Reason)
			}
			return ""
		}
		for _, e := range c.Entries {
			if e.ID == req.ID {
				return safeRuntimeCapabilityCause(e.Reason)
			}
		}
	}
	return ""
}

func runtimePlatformScopeDiagnostic(runnerID, runnerPlatform, required string) *RuntimeCapabilityDiagnostic {
	if runnerPlatform == "" {
		return &RuntimeCapabilityDiagnostic{
			Runner:  runnerID,
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonPlatformUnknown,
			Message: p.Diagnostic("Runner 平台未知，无法确认满足所需平台 " + required),
		}
	}
	return &RuntimeCapabilityDiagnostic{
		Runner:  runnerID,
		Reason:  RuntimeCapabilityReasonPlatformMismatch,
		Message: p.Diagnostic("Runner 平台 " + runnerPlatform + " 不满足所需平台 " + required),
	}
}
