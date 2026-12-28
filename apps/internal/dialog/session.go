package dialog

import (
	"errors"
	"fmt"
)

// Native CLI session contract (issue #998, wave-1 shared contract) -------
//
// One requirement conversation reuses exactly one native CLI session inside
// its isolation boundary, so multi-round discussion, verification and issue
// creation continue with full context instead of the Connector's 20/60
// message window plus archive recovery. This file is the shared transport
// vocabulary only: it names the additive capability, the per-round history
// transport decision, the session identity shape, and the main-discussion
// selection rule. Session lifecycle, CLI arguments, prompt rendering and
// guard behaviour are owned by their own implementation sites and never
// inferred here.
//
// Identity rule: the conversation's existing trusted protocol.IntakeScope
// (already carried on Request.IntakeScope) is the single key for native
// session reuse, durable CLI state and archived session evidence. The one
// #999 exception is the shared Feishu group-topic boundary: a round may
// carry Request.SessionKey (Connector-derived from the persisted,
// bot-attributed topic) to ride one topic-level session across members,
// bootstrapped only from Request.SharedMemory — the disclosable shared
// transcript; archive reads always stay bound to the caller's own scope.
// The one shared-topic exception besides the key itself is the one-shot
// Request.SharedRebuild invalidation flag, which discards an unproven
// session generation; no other wire field is introduced, and session
// ownership is never guessed with `--continue` / `--last` style flags: a
// session id is used only when it was recorded from the conversation's own
// archived call evidence.
//
// Authorization rule: a native session carries conversation and verification
// memory only. Nothing inside the session — history, assistant replies, tool
// output or quoted text — is write authorization; per-round intent checks and
// Server-side authorization stay exactly as they are. Isolated intent checks
// never ride the main session.

// CapabilityNativeSession is the additive transport capability a caller
// declares when it can key rounds on the conversation's IntakeScope and
// tolerate responses whose context came from a resumed native CLI session
// instead of the carried message window. An empty capability list keeps the
// legacy behaviour unchanged: full history rides the prompt every round.
const CapabilityNativeSession = "native_session_v1"

// SupportsNativeSession reports whether this caller participates in native
// session reuse. Intake must fail closed: without the capability it keeps
// the legacy prompt-carried history and never resumes a native session.
func (q Request) SupportsNativeSession() bool {
	return q.Supports(CapabilityNativeSession)
}

// History transport values. They describe how this round's conversation
// history reaches the model, decided per round from facts on the ground
// (session present and usable, or rebuilt) — never from text classification.
const (
	// HistoryTransportPrompt is the normal round: the request window plus
	// recovered context is rendered into the prompt as before, and the
	// native session only adds cross-process memory on top.
	HistoryTransportPrompt = "prompt"
	// HistoryTransportNative is a resumed round: the native session already
	// carries the earlier context, so the prompt carries only the current
	// event; the full archived history is supplied lazily as a one-time
	// bootstrap when the session is newly created or rebuilt, not re-sent
	// every round.
	HistoryTransportNative = "native"
)

// SessionIdentity is the durable native session reference of one
// conversation, recorded from the conversation's own call evidence (never
// guessed). CwdKey is the stable working-directory identity the CLI keys its
// native store on (Claude Code: projects/<encoded-cwd>/<uuid>.jsonl; Pi:
// sessions/<encoded-cwd>/; Codex: thread_id from `--json` output), so a
// session reference without a matching cwd must not be resumed blindly.
// Rebuilt is empty for a live session; non-empty records, in one bounded
// line, why this session was recreated from archived conversation history
// (native state lost, corrupted, or the CLI/model changed) — the marker that
// identifies a recovery round and its one-time full-history bootstrap.
type SessionIdentity struct {
	CLI       string `json:"cli"`
	SessionID string `json:"session_id"`
	CwdKey    string `json:"cwd_key,omitempty"`
	Rebuilt   string `json:"rebuilt,omitempty"`
}

// Valid reports whether the identity carries the minimum facts a resume
// needs: a known CLI and an explicit session id. A rebuilt marker without a
// session id is still invalid — a rebuilt session gets a fresh explicit id
// from its first call's evidence, never a guessed continuation.
func (s SessionIdentity) Valid() error {
	switch s.CLI {
	case "codex", "claude", "pi":
	default:
		return fmt.Errorf("不支持或未知的 CLI %q", s.CLI)
	}
	if s.SessionID == "" {
		return errors.New("缺少显式会话标识")
	}
	if s.Rebuilt != "" && len(s.Rebuilt) > 200 {
		return errors.New("重建原因超长")
	}
	return nil
}

// Rebuilt reports whether this identity marks a recovery round: the native
// state was lost or unusable and the session was recreated from the
// conversation's own archived history.
func (s SessionIdentity) IsRebuilt() bool {
	return s.Rebuilt != ""
}

// RoundSessionPlan is the explicit per-round contract between the
// conversation/turn layer and the native CLI invocation layer: which history
// transport this round uses, and which session identity it rides on.
// Identity is nil on a conversation's first round: a new session is started
// and its id is recorded from that call's evidence before any later round
// resumes it. Transport must always be set explicitly; there is no default
// inference from request shape.
type RoundSessionPlan struct {
	Transport string           `json:"transport"`
	Identity  *SessionIdentity `json:"identity,omitempty"`
}

// Valid reports whether the plan names a known transport and, when present,
// a usable identity. A native-transport round must name a session: native
// memory without an explicit id would silently fall back to guessing.
func (p RoundSessionPlan) Valid() error {
	switch p.Transport {
	case HistoryTransportPrompt:
	case HistoryTransportNative:
		if p.Identity == nil {
			return errors.New("native 传输必须携带显式会话标识")
		}
	default:
		return errors.New("未知的历史传输方式")
	}
	if p.Identity != nil {
		return p.Identity.Valid()
	}
	return nil
}

// MainDiscussion reports whether a conversation message belongs to the main
// discussion of the conversation. Only main-discussion messages feed a
// native session bootstrap or rebuild; private Server notifications and
// other non-discussion roles stay in the archive but never enter the
// session's memory. The rule lives here so the Connector's persisted history
// and Intake's archived history select identically.
func (m Message) MainDiscussion() bool {
	return m.Role == "user" || m.Role == "assistant"
}
