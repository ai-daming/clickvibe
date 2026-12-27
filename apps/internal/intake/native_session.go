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
	base  string
	mu    sync.Mutex
	convs map[string]*nativeConversation
}

func newNativeSessionManager(base string) *nativeSessionManager {
	return &nativeSessionManager{base: base, convs: map[string]*nativeConversation{}}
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
			if err := m.ensureStateDir(cli, c.stateDir, filepath.Dir(c.stateDir)); err != nil {
				return nil, err
			}
			return c, nil
		}
		// CLI switch: provision the new generation first — c is not
		// touched until provisioning and metadata persistence succeed.
		newStateDir := filepath.Join(m.base, key, nativeSessionDirPrefix+cli)
		if err := m.ensureStateDir(cli, newStateDir, filepath.Dir(newStateDir)); err != nil {
			return nil, err
		}
		oldCLI, oldStateDir, oldCwd, oldSessionID, oldRebuilt := c.cli, c.stateDir, c.cwd, c.sessionID, c.rebuilt
		c.rebuild("CLI 从 " + oldCLI + " 更换为 " + cli)
		c.cli, c.stateDir, c.cwd = cli, newStateDir, oldCwd
		if err := c.saveMetaLocked(); err != nil {
			// Keep the old identity: the durable meta file is still the
			// old CLI's, so the in-memory record must match it.
			c.cli, c.stateDir = oldCLI, oldStateDir
			c.sessionID, c.rebuilt = oldSessionID, oldRebuilt
			_ = os.Remove(c.metaPath() + ".tmp")
			return nil, fmt.Errorf("会话元数据持久化失败: %w", err)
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
	if err := m.ensureStateDir(cli, stateDir, root); err != nil {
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
		} else if json.Unmarshal(raw, &meta) == nil && meta.CLI != "" && meta.CLI != cli {
			c.rebuild("CLI 从 " + meta.CLI + " 更换为 " + cli)
		}
	}
	if c.sessionID == "" && c.cli == intakeNativePi {
		// Pi keys sessions by an explicit id (`--session-id <id>` opens or
		// creates that exact id). The id is fixed up front and only used by
		// later rounds after its session file was recorded in call evidence.
		c.sessionID = "cv" + sessionKey(scope)[:20]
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
// and any recorded native session bytes across restarts.
func (m *nativeSessionManager) ensureStateDir(cli, stateDir, root string) error {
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
	CLI       string `json:"cli"`
	Model     string `json:"model,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Rebuilt   string `json:"rebuilt,omitempty"`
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
	// mu serializes rounds of this conversation: one CLI process touches
	// the state directory at a time.
	mu      sync.Mutex
	lockMu  sync.Mutex
	model   string
	rebuilt string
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
	meta := sessionMeta{CLI: c.cli, Model: c.model, SessionID: c.sessionID, Rebuilt: c.rebuilt}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	path := c.metaPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// rebuild marks the conversation for the minimal rebuild path: the recorded
// identity is dropped and the next round starts a fresh session from the
// conversation's own archived history. The durable state directory is left
// untouched here; rebuilding never destroys original bytes.
func (c *nativeConversation) rebuild(reason string) {
	if len(reason) > 200 {
		reason = reason[:200]
	}
	c.rebuilt = reason
	c.sessionID = ""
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
// once and the caller decides the rebuild once.
func (c *nativeConversation) NoteModel(model string) (changed bool) {
	if model == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.model
	c.model = model
	_ = c.saveMetaLocked()
	return prev != "" && prev != model
}

// SessionID returns the explicit session id recorded from call evidence.
func (c *nativeConversation) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// StateDir and Cwd expose the stable isolation boundary (tests and callers).
func (c *nativeConversation) StateDir() string { return c.stateDir }
func (c *nativeConversation) Cwd() string      { return c.cwd }

// roundArgv returns the argv for this round: the configured argv with the
// explicit session flags this CLI needs. The first round of Codex/Claude
// runs plain (the id is only known after that call's evidence); Pi always
// carries `--session-id <id>` because Pi opens or creates that exact id.
// A resume round requires a recorded id: native memory without an explicit
// id would silently fall back to guessing, which the contract forbids.
func (c *nativeConversation) roundArgv(argv []string) ([]string, error) {
	c.mu.Lock()
	id := c.sessionID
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
		out := make([]string, 0, len(argv)+2)
		out = append(out, argv[0], "exec", "resume", id)
		return append(out, argv[2:]...), nil
	case intakeNativeClaude:
		if id == "" {
			return append([]string(nil), argv...), nil
		}
		return append([]string{argv[0], "--resume", id}, argv[1:]...), nil
	}
	return nil, fmt.Errorf("CLI %q 不支持显式会话恢复", c.cli)
}

// recordOutput records the explicit session identity from this round's own
// output/evidence and persists it. It must be called after every round.
// Pi's id is fixed up front; before any later round resumes it, its session
// file must exist in the durable state — an absent file after a failed
// round classifies as missing state (rebuildable).
func (c *nativeConversation) recordOutput(rawOut string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id := sessionIDForCLI(c.cli, rawOut); id != "" {
		c.sessionID = id
	}
	if c.sessionID == "" {
		return nil
	}
	if err := c.saveMetaLocked(); err != nil {
		return fmt.Errorf("会话标识持久化失败: %w", err)
	}
	return nil
}

// classifyRunError maps a failed round onto the lifecycle failure contract.
// runErr is the exec result, stderr the CLI's bounded diagnostic. A resume
// failure whose state file is absent is missing (rebuildable); corrupt
// markers with the file present are corrupt (rebuildable); everything else
// failed without a rebuild basis — the caller keeps the session and input
// and does not rerun blindly. A nil result means the failure is not a
// lifecycle failure (e.g. output-limit rejection).
func (c *nativeConversation) classifyRunError(runErr error, stderr string) *lifecycleFailure {
	if runErr == nil {
		return nil
	}
	c.mu.Lock()
	id := c.sessionID
	c.mu.Unlock()
	phase := "resume"
	if id == "" {
		phase = "start"
		return &lifecycleFailure{Phase: phase, Kind: lifecycleStartFailed, cause: boundedLine(stderr, runErr)}
	}
	file := stateFileForCLI(c.cli, c.stateDir, id)
	cause := boundedLine(stderr, runErr)
	lower := strings.ToLower(cause)
	if file == "" {
		return &lifecycleFailure{Phase: phase, Kind: lifecycleStateMissing, cause: cause}
	}
	if matchesAny(lower, corruptMarkers(c.cli)) {
		return &lifecycleFailure{Phase: phase, Kind: lifecycleStateCorrupt, cause: cause}
	}
	if matchesAny(lower, missingMarkers(c.cli)) {
		return &lifecycleFailure{Phase: phase, Kind: lifecycleStateMissing, cause: cause}
	}
	return &lifecycleFailure{Phase: phase, Kind: lifecycleResumeFailed, cause: cause}
}

func boundedLine(stderr string, runErr error) string {
	line := strings.TrimSpace(stderr)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	if line == "" && runErr != nil {
		line = runErr.Error()
	}
	if len(line) > 300 {
		line = line[:300]
	}
	return line
}

func matchesAny(lower string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// Markers documented from each CLI's resume-failure wording. They only ever
// narrow a state-file-backed decision; an absent state file is missing
// regardless of wording, and unknown wording stays a plain resume failure.
func missingMarkers(cli string) []string {
	switch cli {
	case intakeNativeCodex:
		return []string{"no session found", "no such thread", "thread not found", "conversation not found", "not found"}
	case intakeNativeClaude:
		return []string{"no conversation found", "session not found", "not found"}
	case intakeNativePi:
		return []string{"no session", "no such session", "session not found", "not found"}
	}
	return nil
}

func corruptMarkers(cli string) []string {
	switch cli {
	case intakeNativeCodex, intakeNativeClaude, intakeNativePi:
		return []string{"corrupt", "failed to parse", "invalid session", "unexpected error decoding", "invalid rollout"}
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
// session id inside the durable state directory, or "" when absent.
//   - Codex: sessions/**/rollout-*-<thread_id>.jsonl[.zst]
//   - Claude Code: projects/<encoded-cwd>/<session_id>.jsonl
//   - Pi: sessions/<encoded-cwd>/<session_id>.jsonl
func stateFileForCLI(cli, stateDir, id string) string {
	if id == "" {
		return ""
	}
	var roots []string
	switch cli {
	case intakeNativeCodex, intakeNativePi:
		roots = []string{filepath.Join(stateDir, "sessions")}
	case intakeNativeClaude:
		roots = []string{filepath.Join(stateDir, "projects")}
	}
	var found string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			base := d.Name()
			switch cli {
			case intakeNativeCodex:
				if strings.HasPrefix(base, "rollout-") && strings.Contains(base, "-"+id+".") {
					found = path
					return filepath.SkipAll
				}
			case intakeNativeClaude, intakeNativePi:
				if base == id+".jsonl" {
					found = path
					return filepath.SkipAll
				}
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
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
