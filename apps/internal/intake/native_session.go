package intake

// Native CLI session lifecycle for Intake conversations (#998, checkpoint 1).
//
// One requirement conversation reuses exactly one native CLI session inside
// its isolation boundary (Codex / Claude Code / Pi), keyed on the
// conversation's own scope — never on `--continue` / `--last` style
// guessing. The manager owns, per conversation scope:
//
//   - a durable private CLI state directory (the same env key the per-call
//     capture uses, but persistent across rounds and process restarts),
//   - a stable working directory (Claude Code keys its native store on the
//     cwd; Pi stores sessions per cwd; Codex runs from one cwd),
//   - the explicit session identity, persisted in a small meta file and
//     recorded only from the conversation's own call output/evidence,
//   - same-scope serialization, so rounds of one conversation never run the
//     CLI against its state directory concurrently,
//   - lifecycle error classification: missing or corrupt native state is
//     rebuildable (rebuild from archived history), every other resume
//     failure is reported without rerunning blindly.
//
// The per-call capture path is preserved unchanged: after each round the
// allowlisted native bytes are copied into that call's spool exactly as the
// per-call ephemeral state was, so call evidence keeps every original.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

const (
	// sessionMetaName persists the explicit session identity of one
	// conversation across process restarts.
	sessionMetaName = "session.json"
	// per-call state directories created by intakePrivateCLI start with
	// this prefix; the durable lifecycle directory never collides with it.
	nativeSessionDirPrefix = "native-session-"
)

// Lifecycle failure kinds (#998 failure contract). Missing and corrupt
// native state are rebuildable from the conversation's archived history;
// every other failure keeps the session and the user input and is reported,
// never rerun blindly.
type lifecycleKind int

const (
	lifecycleNone lifecycleKind = iota
	// lifecycleStateMissing: the recorded session's native state file is
	// gone (state directory lost, cleaned, or the CLI reports an unknown
	// session id). Rebuildable.
	lifecycleStateMissing
	// lifecycleStateCorrupt: the state file exists but the CLI reports it
	// unreadable or unparsable. Rebuildable.
	lifecycleStateCorrupt
	// lifecycleResumeFailed: the resume call itself failed for another
	// reason (upstream error, timeout, launch failure). Not rebuildable
	// by guessing: keep the session, keep the input, report.
	lifecycleResumeFailed
	// lifecycleStartFailed: the very first round of a new session failed;
	// no session id was recorded, so the next round simply starts again.
	lifecycleStartFailed
)

// lifecycleFailure is a bounded, single-line lifecycle diagnostic. Cause is
// redacted by the caller (invoke already redacts before persisting).
//
// Failure contract: every returned failure keeps the conversation's durable
// state directory, the recorded identity (except a rebuild) and the user's
// original input; nothing is silently dropped or rerun blindly. Only a
// Rebuildable failure may trigger the minimal rebuild path, once, and that
// rebuild never re-executes issue writes — write results stay recorded from
// their own call evidence, and an unknown write result is verified against
// the recorded facts before anything is retried.
type lifecycleFailure struct {
	Phase string        // "start" or "resume"
	Kind  lifecycleKind // never lifecycleNone on a returned value
	cause string
}

func (e *lifecycleFailure) Error() string {
	if e.cause == "" {
		return "CLI " + e.Phase + " 失败"
	}
	return "CLI " + e.Phase + " 失败: " + e.cause
}

// Rebuildable reports whether this failure allows the minimal rebuild path
// (a new session bootstrapped from the conversation's own archived history).
// Missing and corrupt native state are rebuildable; every other resume
// failure is not: rerunning it would repeat the same failure blindly.
func (e *lifecycleFailure) Rebuildable() bool {
	return e.Kind == lifecycleStateMissing || e.Kind == lifecycleStateCorrupt
}

// nativeStateEnvKey returns the environment variable that isolates the CLI's
// private state directory; it is the same key intakePrivateCLI uses per call.
func nativeStateEnvKey(cli string) string {
	switch cli {
	case intakeNativeCodex:
		return "CODEX_HOME"
	case intakeNativeClaude:
		return "CLAUDE_CONFIG_DIR"
	case intakeNativePi:
		return "PI_CODING_AGENT_DIR"
	}
	return ""
}

// nativeSessionManager owns the durable lifecycle records of one Intake
// process. The base directory must live outside any per-call spool.
type nativeSessionManager struct {
	base   string
	mu     sync.Mutex
	convs  map[string]*nativeConversation
	scopes map[string]*scopeLock
}

func newNativeSessionManager(base string) *nativeSessionManager {
	return &nativeSessionManager{base: base, convs: map[string]*nativeConversation{}, scopes: map[string]*scopeLock{}}
}

// sessionKey derives a filesystem-safe directory name from the conversation
// scope. The scope itself never appears in a path.
func sessionKey(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:])[:24]
}

// Conversation returns the durable session record for one conversation scope
// and CLI, creating it on first use. A stored record for a different CLI is
// not resumed: the lifecycle records a rebuild (new session bootstrapped
// from the conversation's archived history), never a cross-CLI guess.
//
// The switch is fail closed across retries: provisioning and metadata
// persistence both happen BEFORE any in-memory mutation of the cached
// conversation, and a metadata failure restores the old identity — a failed
// switch never leaves the cached conversation pointing at an unprovisioned
// directory or having lost its old session id. The same-CLI path re-verifies
// the cached state directory each call and re-provisions it when it was
// externally lost; provisioning failure fails the call closed and keeps the
// cached record untouched.
func (m *nativeSessionManager) Conversation(scope, cli string) (*nativeConversation, error) {
	if nativeCLIFor([]string{cli}) == "" {
		return nil, fmt.Errorf("CLI %q 不支持显式会话恢复，不能作为 Intake 会话使用", cli)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sessionKey(scope)
	if c, ok := m.convs[key]; ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.cli == cli {
			// The cached current state may have been externally lost; a
			// missing directory is provisioned here (the proven rebuild
			// path relies on this), a provisioning failure fails closed.
			if err := ensureStateDir(cli, c.stateDir, filepath.Dir(c.stateDir)); err != nil {
				return nil, err
			}
			return c, nil
		}
		// CLI switch: provision the new generation first, then persist the
		// switched identity before any in-memory mutation (rebuildCLI does
		// all I/O before touching the cached record), so a failure at any
		// step leaves the cached conversation and the durable meta file
		// pointing at the old CLI's generation together.
		newStateDir := filepath.Join(m.base, key, genDirName(cli, c.gen+1))
		if err := ensureStateDir(cli, newStateDir, filepath.Dir(newStateDir)); err != nil {
			return nil, err
		}
		if err := c.rebuildCLI(cli, "CLI 从 "+c.cli+" 更换为 "+cli); err != nil {
			return nil, err
		}
		return c, nil
	}
	root := filepath.Join(m.base, key)
	stateDir := filepath.Join(root, nativeSessionDirPrefix+cli)
	cwd := filepath.Join(root, "cwd")
	for _, dir := range []string{root, cwd} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("会话目录不可用: %w", err)
		}
	}
	if err := ensureStateDir(cli, stateDir, root); err != nil {
		return nil, err
	}
	c := &nativeConversation{key: key, cli: cli, stateDir: stateDir, cwd: cwd, base: m.base}
	// Load a persisted identity from a previous process if one matches.
	if raw, err := os.ReadFile(filepath.Join(root, sessionMetaName)); err == nil {
		var meta sessionMeta
		if json.Unmarshal(raw, &meta) == nil && meta.CLI == cli {
			c.sessionID = meta.SessionID
			c.rebuilt = meta.Rebuilt
			c.model = meta.Model
			c.modelSelector = meta.ModelSelector
			c.gen = meta.Generation
			// A restart restores the exact generation the last rebuild
			// allocated; re-derive its directory and make it usable.
			c.stateDir = filepath.Join(root, genDirName(cli, c.gen))
			if err := ensureStateDir(cli, c.stateDir, root); err != nil {
				return nil, err
			}
			c.seen = meta.LastSeenSeq
			// A conversation that already completed a round (seen > 0) has
			// established its native file; keep older meta without the
			// explicit flag compatible.
			c.established = meta.Established || meta.LastSeenSeq > 0
			c.pendingRebuild = meta.PendingRebuild
		} else if json.Unmarshal(raw, &meta) == nil && meta.CLI != "" && meta.CLI != cli {
			// Continue the durable generation counter across the restart so
			// the switch allocates a genuinely fresh generation.
			c.gen = meta.Generation
			// Provision the fresh generation BEFORE rebuildCLI publishes the
			// switched identity: a provisioning failure here must leave the
			// on-disk meta on the old CLI's identity, so the original session
			// stays resumable.
			newStateDir := filepath.Join(root, genDirName(cli, c.gen+1))
			if err := ensureStateDir(cli, newStateDir, root); err != nil {
				return nil, err
			}
			if err := c.rebuildCLI(cli, "CLI 从 "+meta.CLI+" 更换为 "+cli); err != nil {
				return nil, err
			}
		}
	}
	if c.sessionID == "" {
		switch c.cli {
		case intakeNativePi:
			// Pi keys sessions by an explicit id (`--session-id <id>` opens or
			// creates that exact id). The id is fixed up front and only used by
			// later rounds after its session file was recorded in call evidence.
			c.sessionID = "cv" + sessionKey(scope)[:20]
		case intakeNativeClaude:
			// Claude Code accepts `--session-id <uuid>` (must be a valid UUID)
			// for the first round and `--resume <uuid>` afterwards. Fixing the
			// identity up front makes plain `claude -p` (which prints only the
			// assistant text) resume explicitly without parsing its stdout.
			// A newly allocated id has no native state yet, even if an older
			// anonymous record carried a cursor: never treat that as established.
			c.sessionID = claudePrefillID(c.key, c.gen)
			c.established = false
		}
	}
	if err := c.saveMetaLocked(); err != nil {
		return nil, err
	}
	m.convs[key] = c
	return c, nil
}

// ensureStateDir makes one conversation's durable private CLI state
// directory usable: an absent directory is provisioned as a fresh
// generation from the same config/auth allowlist the per-call capture uses
// (staged and atomically published, so a failure publishes nothing and the
// caller fails closed); an existing directory keeps its provisioned entries
// and any recorded native session bytes across restarts. Shared by the
// manager's per-call paths and rebuildCLI, so a rebuild provisions the
// fresh generation's private config before publishing its identity.
func ensureStateDir(cli, stateDir, root string) error {
	_, err := os.Stat(stateDir)
	switch {
	case err == nil:
		return os.MkdirAll(stateDir, 0o700)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("会话目录不可用: %w", err)
	}
	if err := provisionNativeStateDir(cli, stateDir, root); err != nil {
		return fmt.Errorf("会话私有配置不可用: %w", err)
	}
	return nil
}

// sessionMeta is the durable identity record of one conversation.
type sessionMeta struct {
	CLI   string `json:"cli"`
	Model string `json:"model,omitempty"`
	// ModelSelector is the configured CLI model selector (e.g. an alias
	// such as "sonnet" or a provider-qualified name) used for pre-spawn
	// change decisions; Model is the independently observed effective model
	// reported by call evidence. Keeping them separate prevents a stable
	// alias whose observed name differs from rebuilding every second round,
	// while a real selector or observed-model change still triggers rebuild.
	ModelSelector string `json:"model_selector,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	Rebuilt       string `json:"rebuilt,omitempty"`
	// Generation counts rebuilds and CLI switches; the active state
	// directory and (for Pi) the prefilled session id derive from it, so a
	// restart restores the exact fresh generation a rebuild allocated
	// instead of silently reopening the pre-rebuild session.
	Generation int `json:"generation,omitempty"`
	// LastSeenSeq is the highest archived message sequence this session was
	// fed (bootstrap or catch-up plus its own round's trigger). It lets the
	// caller account for accepted messages the session has never seen.
	LastSeenSeq int64 `json:"last_seen_seq,omitempty"`
	// PendingRebuild carries a proven native-state corruption observed in a
	// prior round's own (redacted) diagnostic: the current identity and
	// cursor are kept (no blind rerun), and the conversation's next round
	// rebuilds from the complete archived history. A successful rebuild
	// consumes it (a fresh generation's meta has none).
	PendingRebuild string `json:"pending_rebuild,omitempty"`
	// Established records that the identity was matched to its native state
	// file (Pi's prefilled id starts unestablished); persisted so a restart
	// never conflates a proven corruption/missing-state resume with a first
	// spawn.
	Established bool `json:"established,omitempty"`
}

// nativeConversation is the durable lifecycle record of one conversation
// scope: stable state directory, stable cwd and the explicit session id.
type nativeConversation struct {
	key       string
	base      string
	cli       string
	stateDir  string
	cwd       string
	sessionID string
	// rebuilt is empty for a live session; a bounded line naming why the
	// session was recreated (state lost, corrupt, CLI changed).
	// gen counts rebuilds and CLI switches; each rebuild names a fresh
	// state directory (and a fresh Pi id) from it, so a rebuilt session
	// never reuses — or reopens — possibly corrupt prior state.
	// established records that the recorded id was matched to its native
	// state file in call evidence; Pi's prefilled id starts unestablished
	// (see confirmEstablished).
	// mu serializes rounds of this conversation: one CLI process touches
	// the state directory at a time.
	mu             sync.Mutex
	lockMu         sync.Mutex
	model          string
	modelSelector  string
	rebuilt        string
	gen            int
	established    bool
	pendingRebuild string
	// seen is the highest archived message sequence fed into this session.
	seen int64
}

// Lock serializes rounds of this conversation. The returned func releases.
//
// Caller contract (one round = one Lock critical section):
//
//  1. Hold the lock while evaluating this round's bounded history bootstrap
//     for the same conversation scope, BEFORE spawning the CLI. When the
//     native session is new or rebuilt, the one-time full-history bootstrap
//     is part of the same critical section; if the bootstrap cannot be
//     prepared completely, preserve the user input and fail the round before
//     invoke — the session is not advanced and the input is never dropped.
//  2. Inside the same critical section, call roundArgv, run the model once
//     (invoke), then recordOutput/classifyRunError. Same-scope rounds never
//     run the CLI against the state directory concurrently.
//  3. A start/NoteModel mismatch (Rebuilt(), CLI or model change) is
//     resolved by starting a fresh session from the conversation's own
//     archived history inside a later critical section — never by resuming
//     a guessed identity.
func (c *nativeConversation) Lock() func() {
	c.lockMu.Lock()
	return c.lockMu.Unlock
}

func (c *nativeConversation) metaPath() string {
	return filepath.Join(c.base, c.key, sessionMetaName)
}

func (c *nativeConversation) saveMetaLocked() error {
	return writeSessionMeta(c.metaPath(), sessionMeta{CLI: c.cli, Model: c.model, ModelSelector: c.modelSelector, SessionID: c.sessionID, Rebuilt: c.rebuilt, Generation: c.gen, LastSeenSeq: c.seen, PendingRebuild: c.pendingRebuild, Established: c.established})
}

// writeSessionMeta atomically publishes one meta file. Shared by
// saveMetaLocked and rebuildCLI so a rebuild can persist the prospective
// identity BEFORE the cached record is mutated (single publish).
func writeSessionMeta(path string, meta sessionMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// rebuild marks the conversation for the minimal rebuild path: the recorded
// identity is dropped and the next round starts a fresh session from the
// conversation's own archived history. The rebuild allocates a fresh state
// directory generation and, for Pi, a fresh prefilled session id — a
// rebuilt session never reuses or reopens the prior state (which stays on
// disk untouched as archived evidence).
func (c *nativeConversation) rebuild(reason string) error {
	return c.rebuildState(c.cli, c.modelSelector, c.model, reason)
}

// rebuildCLI is rebuild with an explicit target CLI (a CLI switch rebuilds
// into the new CLI's generation). The configured selector is preserved; an
// observed model from the previous CLI is cleared because the new CLI has
// not observed its effective model yet.
func (c *nativeConversation) rebuildCLI(cli, reason string) error {
	observed := c.model
	if cli != c.cli {
		observed = ""
	}
	return c.rebuildState(cli, c.modelSelector, observed, reason)
}

// rebuildState publishes one fresh generation. Every I/O step — full
// provisioning of the fresh generation's private config/state directory and
// the single metadata publish — happens BEFORE the cached record is mutated,
// so a provisioning or publication failure leaves memory and the durable
// meta file consistent on the old identity, cursor and model identity. On
// success the new identity, reason, generation, configured selector and
// observed model are published together with a zero last-seen cursor; the
// in-memory cursor is reset in the same step so a subsequent restart
// observes the same position as the live process. The cursor only advances
// again after the new generation's full-history bootstrap succeeds (NoteSeen
// by the round caller).
func (c *nativeConversation) rebuildState(cli, selector, observed, reason string) error {
	if len(reason) > 200 {
		reason = reason[:200]
	}
	newGen := c.gen + 1
	newStateDir := filepath.Join(c.base, c.key, genDirName(cli, newGen))
	if err := ensureStateDir(cli, newStateDir, filepath.Dir(newStateDir)); err != nil {
		return fmt.Errorf("重建会话私有目录不可用: %w", err)
	}
	newID := ""
	switch cli {
	case intakeNativePi:
		newID = piPrefillID(c.key, newGen)
	case intakeNativeClaude:
		newID = claudePrefillID(c.key, newGen)
	}
	// The fresh identity and zero position are durable immediately: a crash
	// after the rebuild must not bring back the pre-rebuild session id or
	// cursor from the meta file.
	meta := sessionMeta{CLI: cli, Model: observed, ModelSelector: selector, SessionID: newID, Rebuilt: reason, Generation: newGen, LastSeenSeq: 0}
	if err := writeSessionMeta(c.metaPath(), meta); err != nil {
		return fmt.Errorf("重建会话元数据持久化失败: %w", err)
	}
	c.cli = cli
	c.model = observed
	c.modelSelector = selector
	c.stateDir = newStateDir
	c.sessionID = newID
	c.rebuilt = reason
	c.established = false
	c.gen = newGen
	c.pendingRebuild = ""
	c.seen = 0
	return nil
}

// genDirName names the state directory of one generation: generation 0
// keeps the original layout, later generations get a numbered sibling so
// the prior generation's recorded native bytes stay intact as evidence.
func genDirName(cli string, gen int) string {
	if gen <= 0 {
		return nativeSessionDirPrefix + cli
	}
	return fmt.Sprintf("%s%s.%d", nativeSessionDirPrefix, cli, gen)
}

// piPrefillID derives Pi's prefilled session id from the conversation key
// and generation. Including the generation makes every rebuild and CLI
// switch open a genuinely fresh Pi session: the pre-rebuild file (a
// different id) is never reopened.
func piPrefillID(key string, gen int) string {
	return fmt.Sprintf("cv%s-g%d", key[:16], gen)
}

// claudePrefillID derives a valid UUID (version 4 variant bits set) from the
// conversation key and generation. Claude Code requires `--session-id` to be
// a UUID; deriving it deterministically keeps the identity stable across
// restarts and allocates a genuinely fresh one on every rebuild/CLI switch.
func claudePrefillID(key string, gen int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("claude-session\x00%s\x00%d", key, gen)))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Rebuilt reports whether the current identity came from a rebuild.
func (c *nativeConversation) Rebuilt() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rebuilt
}

// NoteModel records the model this round actually ran (from call evidence)
// and reports whether it changed since the previously established session.
// A model change is a rebuild trigger per the #998 invariant: the caller
// marks the rebuild and the next round starts a fresh session from archived
// history; the current round's result still stands. The latest observation
// is recorded, so repeated calls with the same new model report the change
// once and the caller decides the rebuild once. A metadata persistence
// failure surfaces as an error and rolls the in-memory model back so memory
// and the durable record never disagree.
func (c *nativeConversation) NoteModel(model string) (changed bool, err error) {
	if model == "" {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.model
	if prev == model {
		return false, nil
	}
	c.model = model
	if serr := c.saveMetaLocked(); serr != nil {
		c.model = prev
		return prev != "" && prev != model, fmt.Errorf("会话元数据持久化失败: %w", serr)
	}
	return prev != "" && prev != model, nil
}

// NoteRoundModel records one successful round's configured model selector
// and independently observed effective model in a single metadata publish.
// It separates the stable selector (pre-spawn change decision) from the
// observed name (which may be unqualified/versioned), so a stable alias with
// a distinct observed name never rebuilds every second round. A changed
// observed model for the same selector is published together with its
// pending-rebuild mark in the same write: either memory and the durable
// record both advance, or both roll back, so no save failure can leave an
// observed model without its required rebuild decision (or vice versa).
func (c *nativeConversation) NoteRoundModel(selector, observed string) (observedChanged bool, err error) {
	if selector == "" && observed == "" {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prevSelector, prevModel, prevPending := c.modelSelector, c.model, c.pendingRebuild
	nextSelector := prevSelector
	if selector != "" {
		nextSelector = selector
	}
	changed := prevModel != "" && observed != "" && prevModel != observed
	nextPending := prevPending
	if changed && nextPending == "" {
		nextPending = "会话模型发生变更，需从对话历史重建"
	}
	if nextSelector == prevSelector && (observed == "" || observed == prevModel) && nextPending == prevPending {
		return false, nil
	}
	c.modelSelector = nextSelector
	if observed != "" {
		c.model = observed
	}
	c.pendingRebuild = nextPending
	if serr := c.saveMetaLocked(); serr != nil {
		c.modelSelector, c.model, c.pendingRebuild = prevSelector, prevModel, prevPending
		return changed, fmt.Errorf("会话元数据持久化失败: %w", serr)
	}
	return changed, nil
}

// PendingRebuild reports the recorded proven-corruption rebuild reason, if
// any. An uncertain failure never sets it.
func (c *nativeConversation) PendingRebuild() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pendingRebuild
}

// NotePendingRebuild records a proven native-state corruption (or another
// proven condition requiring a fresh generation) for the conversation's
// next round: the identity, the cursor and the user input all stay as they
// are (the failed attempt is never rerun automatically); only the recorded
// rebuild decision is persisted. A persistence failure rolls back the
// in-memory mark and returns the error so the caller surfaces it instead of
// silently losing the rebuild decision.
func (c *nativeConversation) NotePendingRebuild(reason string) error {
	if len(reason) > 200 {
		reason = reason[:200]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingRebuild != "" {
		return nil
	}
	prev := c.pendingRebuild
	c.pendingRebuild = reason
	if err := c.saveMetaLocked(); err != nil {
		c.pendingRebuild = prev
		return fmt.Errorf("重建标记持久化失败: %w", err)
	}
	return nil
}

// SessionID returns the explicit session id recorded from call evidence.
func (c *nativeConversation) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// Seen returns the highest archived message sequence this session was fed.
func (c *nativeConversation) Seen() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

// NoteSeen advances and persists the highest archived message sequence fed
// into this session. It never moves backwards, and the in-memory boundary
// only moves after the durable record persisted: a failed persist leaves
// the old boundary, so the next round re-reads the same range instead of
// advancing past an unpersisted one.
func (c *nativeConversation) NoteSeen(seq int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq <= c.seen {
		return nil
	}
	prev := c.seen
	c.seen = seq
	if err := c.saveMetaLocked(); err != nil {
		c.seen = prev
		return fmt.Errorf("会话进度持久化失败: %w", err)
	}
	return nil
}

// StateDir and Cwd expose the stable isolation boundary (tests and callers).
func (c *nativeConversation) StateDir() string { return c.stateDir }
func (c *nativeConversation) Cwd() string      { return c.cwd }

// roundArgv returns the argv for this round: the configured argv with the
// explicit session flags this CLI needs. The first round of Codex runs plain
// (the id is only known after that call's evidence); Pi and Claude carry
// `--session-id <id>` on a fresh generation because both CLI open or create
// exactly that id, and resume with the explicit flag afterwards. A resume
// round requires a recorded id: native memory without an explicit id would
// silently fall back to guessing, which the contract forbids.
func (c *nativeConversation) roundArgv(argv []string) ([]string, error) {
	c.mu.Lock()
	id, established := c.sessionID, c.established
	c.mu.Unlock()
	switch c.cli {
	case intakeNativePi:
		if id == "" {
			return nil, &lifecycleFailure{Phase: "start", Kind: lifecycleStartFailed, cause: "Pi 会话标识未就绪"}
		}
		return append([]string{argv[0], "--session-id", id}, argv[1:]...), nil
	case intakeNativeCodex:
		if len(argv) < 2 || argv[1] != "exec" {
			return nil, fmt.Errorf("Codex 会话 argv 必须以 %q exec 开头", argv[0])
		}
		if id == "" {
			return append([]string(nil), argv...), nil
		}
		// The configured exec options (sandbox, config overrides, --json…)
		// must stay before the `resume` subcommand — Codex rejects options
		// placed after it (real Codex 0.178.0: exit 2, "unexpected argument
		// '--sandbox'"). `resume <id>` goes after the configured options
		// and before the trailing stdin placeholder, which keeps the
		// per-round `-c mcp_servers...` injection intact.
		out := make([]string, 0, len(argv)+3)
		out = append(out, argv[:2]...)
		flags := argv[2:]
		if len(flags) > 0 && flags[len(flags)-1] == "-" {
			out = append(out, flags[:len(flags)-1]...)
			out = append(out, "resume", id, "-")
		} else {
			out = append(out, flags...)
			out = append(out, "resume", id)
		}
		return out, nil
	case intakeNativeClaude:
		if id == "" {
			return append([]string(nil), argv...), nil
		}
		if established {
			return append([]string{argv[0], "--resume", id}, argv[1:]...), nil
		}
		// A failed first round may already have left this session's file;
		// continue it explicitly rather than asking Claude to create an id
		// that already exists. Otherwise pin the preassigned id up front.
		if file, proven := provenStateFile(intakeNativeClaude, c.stateDir, id); proven && file != "" {
			return append([]string{argv[0], "--resume", id}, argv[1:]...), nil
		}
		return append([]string{argv[0], "--session-id", id}, argv[1:]...), nil
	}
	return nil, fmt.Errorf("CLI %q 不支持显式会话恢复", c.cli)
}

// recordOutput records the explicit session identity from this round's own
// output/evidence and persists it. It must be called after every round.
// Pi's id is fixed up front; before any later round resumes it, its session
// file must have been confirmed in call evidence (confirmEstablished).
func (c *nativeConversation) recordOutput(rawOut string) error {
	return c.recordSessionIdentity(sessionIDForCLI(c.cli, rawOut))
}

// recordSessionIdentity persists the session identity decided by the round's
// own structured output or preassigned upfront ("" keeps the current one).
// A persistence failure rolls the cached identity back so memory and the
// durable record never disagree about the active session.
func (c *nativeConversation) recordSessionIdentity(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.sessionID
	if id != "" {
		c.sessionID = id
	}
	if c.sessionID == "" {
		return nil
	}
	if err := c.saveMetaLocked(); err != nil {
		c.sessionID = prev
		return fmt.Errorf("会话标识持久化失败: %w", err)
	}
	return nil
}

// commitCodexRound validates and publishes one successful Codex round's
// identity, establishment and model metadata in a single atomic metadata
// write. It is called only after the round's call evidence has persisted and
// its native state has been captured. A state/file validation or metadata
// write failure leaves the cached and durable identity, cursor, establishment,
// configured selector, observed model and pending-rebuild mark untouched.
func (c *nativeConversation) commitCodexRound(identity, selector, observed string) error {
	if c.cli != intakeNativeCodex {
		return fmt.Errorf("commitCodexRound only applies to codex")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	nextID := c.sessionID
	if identity != "" {
		if nextID != "" && nextID != identity {
			return fmt.Errorf("Codex 输出会话标识与会话不一致")
		}
		nextID = identity
	}
	if nextID != "" {
		file, proven := provenStateFile(c.cli, c.stateDir, nextID)
		if !proven {
			return fmt.Errorf("会话状态核对不确定，本轮不确认为已建立")
		}
		if file == "" {
			return fmt.Errorf("会话 %s… 的本地状态文件未出现，本轮不确认为已建立", shortID(nextID))
		}
	}
	prevID, prevEstablished := c.sessionID, c.established
	prevSelector, prevModel, prevPending := c.modelSelector, c.model, c.pendingRebuild
	nextSelector := prevSelector
	if selector != "" {
		nextSelector = selector
	}
	nextModel := prevModel
	if observed != "" {
		nextModel = observed
	}
	changed := prevModel != "" && observed != "" && prevModel != observed
	nextPending := prevPending
	if changed && nextPending == "" {
		nextPending = "会话模型发生变更，需从对话历史重建"
	}
	c.sessionID = nextID
	c.established = prevEstablished || nextID != ""
	c.modelSelector, c.model, c.pendingRebuild = nextSelector, nextModel, nextPending
	if err := c.saveMetaLocked(); err != nil {
		c.sessionID, c.established = prevID, prevEstablished
		c.modelSelector, c.model, c.pendingRebuild = prevSelector, prevModel, prevPending
		return fmt.Errorf("会话元数据持久化失败: %w", err)
	}
	return nil
}

// sessionIDForCLI extracts the explicit session id from one round's own
// output. Codex: the `thread.started` event of `--json` output. Claude: the
// `session_id` field of the JSON result line. Pi: its id is fixed up front
// (see Conversation) and verified against state, so no parsing happens here.
func sessionIDForCLI(cli, rawOut string) string {
	for _, line := range strings.Split(rawOut, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			continue
		}
		switch cli {
		case intakeNativeCodex:
			if t, _ := obj["type"].(string); t == "thread.started" {
				if id, _ := obj["thread_id"].(string); id != "" {
					return id
				}
			}
		case intakeNativeClaude:
			if id, _ := obj["session_id"].(string); id != "" {
				return id
			}
		}
	}
	return ""
}

// stateFileForCLI returns the native state file path backing an explicit
// session id inside the durable state directory, or "" when absent or when
// the lookup is inconclusive. It shares the exact lookup rule with
// provenStateFile (including Pi's real `<timestamp>_<id>.jsonl` files);
// callers that must distinguish proven absence from uncertain I/O use
// provenStateFile directly.
func stateFileForCLI(cli, stateDir, id string) string {
	path, _ := provenStateFile(cli, stateDir, id)
	return path
}

// captureDurableNative preserves the call-capture contract for a durable
// session: the allowlisted native bytes of the conversation's state
// directory are copied byte-exactly into this call's spool and merged into
// the call record, exactly like salvageCLIState does for a per-call state
// directory. The durable directory itself is never removed.
func captureDurableNative(call *captureCall, cli, stateDir string) error {
	if call == nil {
		return nil
	}
	files, gaps, err := scanNativeFiles(cli, stateDir)
	if err != nil {
		return err
	}
	archived, copyGaps := copyNativeFiles(call.dir, cli, files)
	if len(copyGaps) > 0 {
		return fmt.Errorf("native session copy incomplete: %s", joinNativeGaps(copyGaps))
	}
	call.mu.Lock()
	c := call.env.Record.Call
	if c == nil {
		call.mu.Unlock()
		return errors.New("call record not claimed")
	}
	byRel := map[string]protocol.JournalEntry{}
	for _, en := range c.Native {
		byRel[en.Rel] = en
	}
	for _, a := range archived {
		byRel[a.Entry.Rel] = a.Entry
	}
	c.Native = c.Native[:0]
	for _, en := range byRel {
		c.Native = append(c.Native, en)
	}
	sort.Slice(c.Native, func(i, j int) bool { return c.Native[i].Rel < c.Native[j].Rel })
	localFiles := make([]archivedNative, 0, len(c.Native))
	for _, en := range c.Native {
		local := filepath.Join(call.dir, "files", filepath.FromSlash(en.Rel))
		if _, err := os.Stat(local); err == nil {
			localFiles = append(localFiles, archivedNative{Entry: en, LocalPath: local, OriginalRel: strings.TrimPrefix(en.Rel, "native/")})
		}
	}
	session, model, agg := extractNativeFacts(cli, localFiles)
	if session != "" {
		c.NativeSession = session
	}
	if model != "" {
		c.Model = model
	}
	c.Usage = agg
	callFacts := extractNativeUsageFacts(cli, localFiles)
	if len(localFiles) == len(c.Native) {
		c.Facts = callFacts
	} else {
		c.Facts, _ = usage.Merge(c.Facts, callFacts)
	}
	// #1194: the call's observed request facts just changed — recompute the
	// credential selection's outcome and launch totals from them while the
	// record is still under the caller's lock.
	refreshCallCredentialSelection(c)
	call.env.Record.Call = c
	call.mu.Unlock()
	var allGaps []string
	allGaps = append(allGaps, gaps...)
	if len(files) == 0 {
		allGaps = append(allGaps, "the CLI produced no native session files")
	}
	if len(allGaps) > 0 {
		if g := joinNativeGaps(allGaps); g != "" {
			call.addMissing(g)
		}
	}
	return nil
}
