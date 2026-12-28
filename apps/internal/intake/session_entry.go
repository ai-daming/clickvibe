package intake

// Production session-entry wiring (#998). This file owns the per-round
// decision that binds a discussion round onto the conversation's durable
// native CLI session, and the per-scope round entry that serializes the
// session lookup/provision/CLI-switch with the round itself. It uses only
// the lifecycle contract of native_session.go (Conversation / Lock /
// roundArgv / recordOutput / classifyRunError / Seen / NoteSeen) and the
// shared dialog transport vocabulary; the lifecycle itself is not
// re-implemented here.
//
// Decision, per round, from facts on the ground only:
//   - no session manager, no native-capable caller (CapabilityNativeSession),
//     no trusted conversation scope, or a configured wrapper/unknown CLI:
//     legacy prompt transport, zero session side effects;
//   - otherwise the conversation's durable session record is resolved under
//     the per-scope serialization lock (Round below: the lock is acquired
//     BEFORE lookup/provision/switch, so a CLI switch can never run under a
//     concurrent round of the same scope). A live session resumes natively
//     (explicit identity); a new or rebuilt session takes the prompt
//     transport so this round's prompt carries the full archived bootstrap.
//
// Authorization stays unchanged: nothing inside a native session is write
// authorization. Isolated intent-qualification invokes never ride the
// session (isolatedIntentKind), so a security check cannot be swayed by the
// session's accumulated conversation memory.

import (
	"context"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// scopeLock serializes the rounds of exactly one conversation scope.
type scopeLock struct {
	mu sync.Mutex
}

// Round resolves this round's conversation under same-scope serialization
// and returns it with a release func. The release func must be held until
// the round's output has been recorded (recordOutput/classifyRunError);
// holding it also excludes any legacy c.Lock() caller for the same
// conversation. A failed resolution (unsupported CLI, provisioning or
// metadata failure) releases the scope lock before returning, so a broken
// conversation never wedges its scope.
func (m *nativeSessionManager) Round(scope, cli string) (*nativeConversation, func(), error) {
	releaseScope := m.lockScope(scope)
	c, err := m.Conversation(scope, cli)
	if err != nil {
		releaseScope()
		return nil, nil, err
	}
	releaseConv := c.Lock()
	return c, func() {
		releaseConv()
		releaseScope()
	}, nil
}

// lockScope acquires the mutex of one conversation scope, creating it on
// first use. The manager mutex is only held for the map lookup, never
// while a round runs.
func (m *nativeSessionManager) lockScope(scope string) func() {
	key := sessionKey(scope)
	m.mu.Lock()
	l := m.scopes[key]
	if l == nil {
		l = &scopeLock{}
		m.scopes[key] = l
	}
	m.mu.Unlock()
	l.mu.Lock()
	return l.mu.Unlock
}

// isolatedIntentKind reports whether an invoke kind is an isolated
// intent-qualification call. These never ride the conversation's native
// session: they run once, with their own single-purpose prompt and tool.
func isolatedIntentKind(kind string) bool {
	return kind == "work_intent" || kind == "draft_authorize" || kind == "relay_intent" ||
		kind == "scope_disposition"
}

// sessionScopeKey is the stable conversation identity the durable session
// is keyed on: the trusted archive scope of the conversation (channel +
// conversation + project). The per-round registered scope is random and
// never keys anything durable.
func sessionScopeKey(q dialog.Request) string {
	// A shared group-topic boundary (#999) keys the durable session and the
	// per-scope round lock by the Connector-derived topic identity, not by
	// any single member's conversation scope. The prefix keeps the shared
	// keyspace disjoint from per-conversation keys so a topic and a member
	// conversation can never collide onto one session.
	if q.SessionKey != "" {
		return "topic\x00" + q.SessionKey
	}
	if q.IntakeScope == nil {
		return ""
	}
	return q.IntakeScope.Channel + "\x00" + q.IntakeScope.Conversation + "\x00" + q.IntakeScope.Project
}

// sharedSessionRound reports whether this round rides a shared group-topic
// session (#999). On such rounds the caller's private archive never feeds
// the session: a bootstrap takes the Connector-rendered SharedMemory
// transcript, and a resumed session skips the per-member catch-up read
// entirely, because archive records are private per member.
func sharedSessionRound(q dialog.Request) bool { return q.SessionKey != "" }

// Defensive bounds for the shared bootstrap transcript (#999): the
// Connector already bounds what it renders, but the intake never trusts
// wire input — only conversation kinds are kept, entries are text-clipped,
// and an oversized transcript keeps only its newest entries.
const (
	sharedMemoryMaxEntries = 200
	sharedMemoryEntryRunes = 2000
)

// sharedSessionRecovery prepares one round's history for a shared
// group-topic session (#999). A bootstrap round carries the Connector-
// rendered SharedMemory transcript — the provably disclosable same-topic
// speech — and never reads any member's private archive. A resumed round
// needs nothing: the shared session itself carries the topic memory, and
// the per-member catch-up read is skipped because archive records are
// private to each member and must never enter the shared session. Both
// report Complete unconditionally: an empty transcript is a valid empty
// topic history, and there is deliberately no private-archive fallback.
func sharedSessionRecovery(q dialog.Request, bootstrap bool) recoveredContext {
	if !bootstrap {
		return recoveredContext{Complete: true}
	}
	hist := make([]message, 0, len(q.SharedMemory))
	for _, m := range q.SharedMemory {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if m.Text == "" || len(m.Attachments) > 0 || m.Record != nil || m.SpokenFrom != nil {
			continue
		}
		c := m
		c.Attachments = nil
		c.Text = clipRunes(m.Text, sharedMemoryEntryRunes)
		hist = append(hist, c)
	}
	if len(hist) > sharedMemoryMaxEntries {
		hist = hist[len(hist)-sharedMemoryMaxEntries:]
	}
	return recoveredContext{Hist: hist, Complete: true}
}

// bootstrapRound reports whether this round must carry the full archived
// bootstrap in its prompt: the session is wired but this round does not
// resume (first round of a new session, or a rebuilt one).
func bootstrapRound(plan dialog.RoundSessionPlan, session *nativeConversation) bool {
	return session != nil && plan.Transport == dialog.HistoryTransportPrompt
}

// sessionSeen exposes the session's last seen archived sequence for the
// round's catch-up read (0 when no session is wired).
func (m *modelRunner) sessionSeen() int64 {
	if m.session == nil {
		return 0
	}
	return m.session.Seen()
}

// beginDiscussionSession starts this round's discussion session (#998).
// It returns the round context, the per-round transport plan and the
// per-scope release func (Round's release: holds the conversation's
// serialization lock through the round's model and tool work, including
// the session lookup/provision/CLI-switch inside the same critical
// section). Fail closed: any error aborts the round before the CLI is
// spawned, keeping the user input; there is no silent stateless fallback.
func (m *modelRunner) beginDiscussionSession(ctx context.Context, q dialog.Request) (context.Context, dialog.RoundSessionPlan, func(), error) {
	noop := func() {}
	promptPlan := dialog.RoundSessionPlan{Transport: dialog.HistoryTransportPrompt}
	if m.sessionManager == nil || !q.SupportsNativeSession() || q.IntakeScope == nil {
		return ctx, promptPlan, noop, nil
	}
	argv, _ := sanitizeSessionlessArgs(m.argv)
	cli := nativeCLIFor(argv)
	if cli == "" {
		// A configured wrapper or custom CLI has no explicit-resume contract;
		// the round keeps the legacy prompt transport unchanged.
		return ctx, promptPlan, noop, nil
	}
	c, release, err := m.sessionManager.Round(sessionScopeKey(q), cli)
	if err != nil {
		return ctx, promptPlan, noop, err
	}
	plan := dialog.RoundSessionPlan{Transport: dialog.HistoryTransportPrompt}
	// A committed native session resumes explicitly. A nonempty id alone is
	// never proof of committed memory: Pi's id is preassigned before the
	// first run, so only a session that has actually completed a round
	// (seen > 0) with intact state resumes; everything else takes the
	// prompt-transport bootstrap, and its seen boundary only advances after
	// a round whose required context was fully recovered.
	id := c.SessionID()
	seen := c.Seen()
	pending := c.PendingRebuild()
	// A one-shot shared-topic invalidation (#999): the Connector recorded
	// that a prior shared round's model output was never provably disclosed
	// (failed, unconfirmed, replaced, truncated, or recorded by an older /
	// ambiguous source), so the current generation may carry withheld
	// output. Rebuild before this round and re-bootstrap from the
	// ledger-only SharedMemory transcript; this applies even before the
	// seen cursor advanced, because a failed/replaced first round may
	// already have written raw model output into the CLI-owned state file.
	if pending == "" && q.SharedRebuild && sharedSessionRound(q) {
		// The Connector flags a shared round unless its model output was
		// provably disclosed. Invalidate the current generation even when
		// the seen cursor never advanced: a failed or replaced first round
		// may already have written raw model output into the CLI-owned
		// native state file before failing (or before the response was
		// replaced), and the next member must never resume it. The fresh
		// generation is bootstrapped only from confirmed public SharedMemory.
		pending = "共享话题上一轮回复未确认送达，按台账重建"
	}
	if pending != "" && id == "" {
		// No recorded identity yet (for example an uncommitted Codex first
		// round), but a shared invalidation still requires a fresh
		// generation directory: provision and publish it before the round.
		if err := c.rebuild(pending); err != nil {
			release()
			return ctx, promptPlan, noop, &lifecycleFailure{
				Phase: "resume",
				Kind:  lifecycleResumeFailed,
				cause: boundedOneLine(redact(err.Error(), m.secrets)),
			}
		}
	}
	if id != "" && (seen > 0 || pending != "") {
		// Proven-state inspection only: an inconclusive walk (unreadable
		// state root) proves nothing about the identity or input. Stop
		// before spawn with the recorded identity, cursor and input intact;
		// the next round inspects again instead of guessing a rebuild or
		// resuming an unverified state.
		file, proven := provenStateFile(cli, c.StateDir(), id)
		if !proven {
			release()
			return ctx, promptPlan, noop, &lifecycleFailure{
				Phase: "resume",
				Kind:  lifecycleResumeFailed,
				cause: "会话状态无法确认（" + cli + "），未启动模型；本轮输入已保留",
			}
		}
		switch {
		case file != "" && pending == "":
			// A committed session with intact state resumes explicitly. A
			// previously rebuilt generation becomes resumable only after its
			// successful full-history bootstrap advanced the seen cursor.
			if seen > 0 {
				plan = dialog.RoundSessionPlan{
					Transport: dialog.HistoryTransportNative,
					Identity:  &dialog.SessionIdentity{CLI: cli, SessionID: id, CwdKey: c.Cwd()},
				}
			}
		default:
			// Confirmed missing state (proven absence) or a proven-corruption
			// pending rebuild recorded by a prior round: provision the fresh
			// generation's private config first and publish its identity and
			// zero cursor in the same single metadata write, then bootstrap
			// from the complete archived history. A provisioning or publish
			// failure fails the round closed with the old identity, cursor
			// and user input intact; there is no second publish here.
			reason := pending
			if reason == "" {
				reason = "Native session state file lost"
			}
			if err := c.rebuild(reason); err != nil {
				release()
				return ctx, promptPlan, noop, &lifecycleFailure{
					Phase: "resume",
					Kind:  lifecycleResumeFailed,
					cause: boundedOneLine(redact(err.Error(), m.secrets)),
				}
			}
		}
	}
	if err := plan.Valid(); err != nil {
		release()
		return ctx, promptPlan, noop, err
	}
	// The round's CLI invocation rides this conversation's durable session.
	m.session = c
	return ctx, plan, release, nil
}
