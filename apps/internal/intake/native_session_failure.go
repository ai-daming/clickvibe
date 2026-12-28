package intake

// Lifecycle failure classification and pre-spawn state verification for the
// durable native CLI session (#998). Everything here follows one rule: only
// a proven native-state condition may produce a rebuildable failure —
// missing state is proven by the state file's absence in the recorded
// generation's directory, corrupt state requires the file to be present
// AND the CLI's (redacted) diagnostic to name it. Wording alone never
// creates a rebuildable result: upstream, auth, timeout and unknown
// failures keep the session, the state directory and the user input, and
// are reported with a bounded redacted cause instead of being rerun
// blindly.

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// lifecycleModelChanged marks a round refused before spawn because the
// configured model no longer matches the session's established model
// (#998 invariant: never resume across a model change). The rebuild is
// already marked; the resolution is the minimal rebuild from archived
// history in a later critical section, so it counts as rebuildable.
const lifecycleModelChanged = lifecycleKind(lifecycleStartFailed + 1)

// boundedOneLine keeps the first line of s, trimmed and bounded, for a
// single-line redacted diagnostic.
func boundedOneLine(s string) string {
	line := strings.TrimSpace(s)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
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

// corruptMarkers name diagnostic wording that, together with a present
// state file, proves the recorded native state is unreadable. Wording is
// only ever a narrow qualifier on file presence; it never classifies alone.
func corruptMarkers() []string {
	return []string{"corrupt", "failed to parse", "invalid session", "unexpected error decoding", "invalid rollout"}
}

// classifyRunError maps a failed round onto the lifecycle failure contract.
// cause must already be the redacted, bounded, single-line diagnostic the
// caller composed (invoke redacts stderr with the round's tool-endpoint URL
// and configured secrets BEFORE calling this — raw CLI output never enters
// a returned failure). Classification is state-anchored:
//
//   - no recorded id            → start failure (next round starts fresh)
//   - state file proven absent  → missing state (rebuildable)
//   - state file present + corrupt wording → corrupt state (rebuildable)
//   - anything else (upstream, auth, timeout, unknown wording, uncertain
//     state-walk I/O) → plain resume failure: keep session and input,
//     report, never rerun blindly.
func (c *nativeConversation) classifyRunError(runErr error, cause string) *lifecycleFailure {
	if runErr == nil {
		return nil
	}
	c.mu.Lock()
	id := c.sessionID
	c.mu.Unlock()
	phase := "resume"
	if id == "" {
		return &lifecycleFailure{Phase: "start", Kind: lifecycleStartFailed, cause: boundedOneLine(cause)}
	}
	cause = boundedOneLine(cause)
	file, proven := provenStateFile(c.cli, c.stateDir, id)
	switch {
	case proven && file == "":
		return &lifecycleFailure{Phase: phase, Kind: lifecycleStateMissing, cause: cause}
	case file != "" && matchesAny(strings.ToLower(cause), corruptMarkers()):
		return &lifecycleFailure{Phase: phase, Kind: lifecycleStateCorrupt, cause: cause}
	default:
		// Unknown, upstream, auth or uncertain-state failures get no
		// rebuild basis: rerunning would repeat the same failure blindly.
		return &lifecycleFailure{Phase: phase, Kind: lifecycleResumeFailed, cause: cause}
	}
}

// provenStateFile locates the native state file backing an explicit session
// id inside the durable state directory and reports whether the absence of
// a result is proven. Uncertain walk I/O (a root that exists but cannot be
// read) returns proven=false, so the caller never classifies a rebuildable
// failure from inconclusive evidence. stateFileForCLI delegates here so
// resume selection and failure classification share one exact lookup rule.
func provenStateFile(cli, stateDir, id string) (path string, proven bool) {
	if id == "" {
		return "", true
	}
	var roots []string
	switch cli {
	case intakeNativeCodex, intakeNativePi:
		roots = []string{filepath.Join(stateDir, "sessions")}
	case intakeNativeClaude:
		roots = []string{filepath.Join(stateDir, "projects")}
	default:
		return "", true
	}
	var found string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err // unreadable root/entry: absence not proven
			}
			if d.IsDir() {
				return nil
			}
			if nativeStateFileMatches(cli, d.Name(), id) {
				found = p
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" {
			return found, true
		}
		if err != nil {
			return "", false
		}
	}
	return "", true
}

// nativeStateFileMatches is the single exact-ID filename rule shared by
// state lookup, resume selection and failure classification.
//   - Codex: rollout-*-<thread_id>.jsonl[.zst]
//   - Claude Code: <session_id>.jsonl
//   - Pi: either the test/legacy `<session_id>.jsonl` or the real Pi
//     filename `<ISO-timestamp with : and . replaced by ->_<session_id>.jsonl`
//     (e.g. 2026-12-27T22-59-10-246Z_cv0123456789abcdef0123.jsonl).
func nativeStateFileMatches(cli, base, id string) bool {
	switch cli {
	case intakeNativeCodex:
		return strings.HasPrefix(base, "rollout-") && strings.Contains(base, "-"+id+".")
	case intakeNativeClaude:
		return base == id+".jsonl"
	case intakeNativePi:
		if base == id+".jsonl" {
			return true
		}
		suffix := "_" + id + ".jsonl"
		if !strings.HasSuffix(base, suffix) {
			return false
		}
		return validPiFileTimestamp(strings.TrimSuffix(base, suffix))
	}
	return false
}

// validPiFileTimestamp reports whether s is exactly the timestamp prefix Pi
// builds from `new Date().toISOString().replace(/[:.]/g, "-")`, i.e.
// YYYY-MM-DDTHH-MM-SS-mmmZ. A real date is validated so an arbitrary
// underscore-suffixed filename is not mistaken for an exact Pi session.
func validPiFileTimestamp(s string) bool {
	if len(s) != 24 || s[4] != '-' || s[7] != '-' || s[10] != 'T' ||
		s[13] != '-' || s[16] != '-' || s[19] != '-' || s[23] != 'Z' {
		return false
	}
	for i, c := range []byte(s) {
		switch i {
		case 4, 7, 10, 13, 16, 19, 23:
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	_, err := time.Parse("2006-01-02T15-04-05.000Z", s[:19]+"."+s[20:])
	return err == nil
}

// checkState verifies, before spawning the CLI, that an established session
// id still has its native state file. A proven absence fails the round
// BEFORE invoke with a rebuildable missing-state diagnostic: the session is
// not advanced, the user input is preserved, and the caller's next critical
// section performs the minimal rebuild from archived history. Unestablished
// ids (Pi's fresh prefill) and unproven (unreadable) state are not failures
// here — the round proceeds and the run-error classification handles what
// actually happens.
func (c *nativeConversation) checkState() *lifecycleFailure {
	c.mu.Lock()
	id, cli, stateDir, established := c.sessionID, c.cli, c.stateDir, c.established
	c.mu.Unlock()
	if id == "" || (cli == intakeNativePi && !established) {
		return nil
	}
	file, proven := provenStateFile(cli, stateDir, id)
	if !proven || file != "" {
		return nil
	}
	return &lifecycleFailure{
		Phase: "resume",
		Kind:  lifecycleStateMissing,
		cause: "已记录会话的本地状态文件缺失（" + cli + "）",
	}
}

// confirmEstablished matches a successful round's recorded id to its native
// state file. Pi's prefilled id only becomes established — eligible for a
// later `--session-id` resume — when the round actually created that exact
// file; a round that produced no matching file returns an error so the
// first run and a real resume never conflate. Codex/Claude ids are
// extracted from the round's own output, so their file must exist too.
func (c *nativeConversation) confirmEstablished() error {
	c.mu.Lock()
	id, cli, stateDir := c.sessionID, c.cli, c.stateDir
	c.mu.Unlock()
	if id == "" {
		return nil
	}
	file, proven := provenStateFile(cli, stateDir, id)
	if !proven {
		return fmt.Errorf("会话状态核对不确定，本轮不确认为已建立")
	}
	if file == "" {
		return fmt.Errorf("会话 %s… 的本地状态文件未出现，本轮不确认为已建立", shortID(id))
	}
	c.mu.Lock()
	c.established = true
	c.mu.Unlock()
	return nil
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ModelMismatch decides the model-change rebuild BEFORE the old session is
// used (#998: never resume across a model change). When both the session's
// established model and this round's configured model are known and differ,
// the rebuild is marked immediately (bounded reason, fresh generation, id
// cleared) and the caller must refuse this round before spawn; the next
// critical section bootstraps the fresh session from archived history.
func (c *nativeConversation) ModelMismatch(model string) bool {
	if model == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.model == "" || c.model == model {
		return false
	}
	_ = c.rebuild("模型从 " + c.model + " 变为 " + model)
	return true
}
