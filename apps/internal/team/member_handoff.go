package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

const (
	memberHandoffLimit   = 4096
	memberHandoffTimeout = 30 * time.Second
	memberHandoffPrompt  = `This is a read-only session rotation handoff. From your working memory, leave a concise pointer note for the next session with file:line references, key artifact paths, one-line verified conclusions, unfinished items, and known pitfalls. Omit code and log dumps, secrets, and facts you did not verify. Call cv_handoff with the note (up to 4 KiB), or return the note as your final text if the tool is unavailable. Do not continue the assignment, edit files, or commit.`
	leadHandoffPrompt    = `This is a read-only session rotation handoff for the Lead. From your working memory, leave a concise coordination pointer note for the next Lead session: delegation plan and reasoning, checked artifact paths or file:line references, remaining open items, and known pitfalls. Record coordination and reasoning pointers only — never replace or restate system ledgers, approval bindings, or formal review state. Omit code and log dumps, secrets, and facts you did not verify. Call cv_handoff with the note (up to 4 KiB), or return the note as your final text if the tool is unavailable. Do not assign work, integrate, review, edit files, or commit.`
)

// A pending bootstrap survives failed first turns. An empty path means the
// old session could not leave a usable note and bootstrap uses the
// persisted system facts alone. Access is serialized under team.mu.
type memberHandoff struct{ path string }

type memberHandoffCapture struct {
	mu   sync.Mutex
	note string
}

func (c *memberHandoffCapture) handler() modeltools.Handler {
	return modeltools.Handler{
		Definitions: []modeltools.Definition{{
			Name: "cv_handoff", Description: "Save the pointer note for the next session.",
			Schema: json.RawMessage(`{"type":"object","properties":{"note":{"type":"string"}},"required":["note"],"additionalProperties":false}`),
		}},
		Call: func(_, name string, raw json.RawMessage) modeltools.Result {
			var args struct{ Note string }
			if name != "cv_handoff" || json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Note) == "" {
				return modeltools.Reply("", errors.New("only cv_handoff with a nonempty note is available"))
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.note == "" {
				c.note = boundedHandoffText(args.Note, memberHandoffLimit)
			}
			return modeltools.Reply("Pointer note accepted.", nil)
		},
	}
}

func (c *memberHandoffCapture) text(cli, stdout string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.note != "" {
		return c.note
	}
	if strings.HasPrefix(strings.TrimSpace(stdout), "{") {
		// Machine-readable event streams aren't themselves a pointer note.
		var ev nativeEvidence
		parseNativeStdout(&ev, cli, []byte(stdout))
		return ev.FinalText
	}
	return stdout
}

func boundedHandoffText(text string, limit int) string {
	text = strings.TrimSpace(sanitizeUTF8(text))
	if len(text) > limit {
		return headCut(text, limit)
	}
	return text
}

func (t *team) handoffPath(m *member, create bool) (string, error) {
	dir := filepath.Join(t.dir, "handoff")
	// Check the parent before creating anything, and reject redirects to
	// another directory, including a symlink to the Git checkout.
	root, err := normalizeSandboxDir(t.dir)
	if err != nil {
		return "", err
	}
	worktree, err := normalizeSandboxDir(m.wt)
	if err != nil {
		return "", err
	}
	if containsPath(worktree, root) {
		return "", errors.New("claim is inside the member checkout")
	}
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	dir, err = normalizeSandboxDir(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("%x.md", m.id)), nil
}

func (s *toolSession) writeMemberHandoff(g *memberSession, head, note string) (string, error) {
	t, m := s.team, s.me
	anchors := fmt.Sprintf("Source generation: g%d\nBase: %s\nCheckout HEAD: %s\nIssue digest: %s\n\n",
		g.number, t.base, strings.TrimSpace(head), t.job.Digest)
	remaining := memberHandoffLimit - len(anchors)
	if remaining <= 0 {
		return "", errors.New("handoff anchors exceed size limit")
	}
	note = boundedHandoffText(t.failureCauseText(note), remaining)
	if strings.TrimSpace(note) == "" {
		return "", errors.New("empty pointer note")
	}
	path, err := t.handoffPath(m, true)
	if err != nil {
		return "", err
	}
	if err := writePrivateFileAtomic(path, ".handoff.tmp-*", []byte(anchors+note)); err != nil {
		return "", err
	}
	return path, nil
}

func readMemberHandoff(path string) (string, error) {
	f, err := openNativeFile(nativeFile{path: path, Size: -1})
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, memberHandoffLimit+1))
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) || len(data) == 0 || len(data) > memberHandoffLimit {
		return "", errors.New("invalid pointer note size or encoding")
	}
	return string(data), nil
}

func (s *toolSession) memberHandoffInput(g *memberSession) (bootstrap bool, note string) {
	t, m := s.team, s.me
	t.mu.Lock()
	h := m.nativeHandoff
	if h == nil || g.established || m.nativeEpoch != s.nativeEpoch || m.nativeSession != g {
		t.mu.Unlock()
		return false, ""
	}
	if h.path == "" {
		t.mu.Unlock()
		return true, ""
	}
	path, err := t.handoffPath(m, false)
	if err == nil && path != h.path {
		err = errors.New("private handoff path changed")
	}
	if err == nil {
		note, err = readMemberHandoff(path)
	}
	if err != nil {
		h.clear()
	}
	t.mu.Unlock()
	if err != nil {
		s.memberSessionNote(g, "read pointer handoff: "+err.Error())
	}
	return true, note
}

func (h *memberHandoff) clear() {
	if h != nil && h.path != "" {
		if _, err := normalizeSandboxDir(filepath.Dir(h.path)); err == nil {
			_ = os.Remove(h.path)
		}
		h.path = ""
	}
}

func (s *toolSession) rotateMemberSession(g *memberSession, argv []string, resume bool) {
	t, m := s.team, s.me
	if g == nil || g.pendingRotate == "" {
		return
	}
	note, err := "", errors.New("current native session cannot be resumed for handoff")
	var head string
	if resume {
		timeout := memberHandoffTimeout
		if seconds := t.models.TimeoutSeconds; seconds > 0 && seconds < int(timeout/time.Second) {
			timeout = time.Duration(seconds) * time.Second
		}
		note, err = s.runMemberHandoff(g, argv, timeout)
		if err == nil {
			ctx, cancel := context.WithTimeout(s.ctx, timeout)
			head, err = privateGit(ctx, m.wt, "", "rev-parse", "--verify", "HEAD^{commit}")
			cancel()
			if err != nil {
				err = fmt.Errorf("read handoff checkout HEAD: %w", err)
			}
		}
	}

	t.mu.Lock()
	if m.nativeEpoch != s.nativeEpoch || m.stopped || m.nativeSession != g || s.ctx.Err() != nil {
		t.mu.Unlock()
		return
	}
	m.nativeHandoff = &memberHandoff{}
	// This wake owns the fresh prompt and mailbox. Older chat lines no
	// longer belong in subsequent bootstraps of the rotated session.
	m.hist = nil
	m.histGen++
	s.gen = m.histGen
	g.rebuild = true
	if err == nil {
		m.nativeHandoff.path, err = s.writeMemberHandoff(g, head, note)
		if err != nil {
			err = fmt.Errorf("write pointer handoff: %w", err)
		}
	}
	reason := g.pendingRotate
	g.pendingRotate = ""
	t.mu.Unlock()
	if err != nil {
		s.memberSessionNote(g, err.Error())
	}
	if t.sink != nil {
		t.logBestEffort(s.logContext(), m.id, m.role, "context_rotation", "", fmt.Sprintf("Native session g%d: %s", g.number, reason))
	}
}

func (s *toolSession) runMemberHandoff(g *memberSession, argv []string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	h := &toolSession{
		ctx: ctx, team: s.team, me: s.me, prog: newProgressTracker(), reply: true,
		readOnlyDir: true, native: g, handoff: &memberHandoffCapture{}, attempt: s.attempt,
	}
	prompt := memberHandoffPrompt
	if s.me.role == "lead" {
		prompt = leadHandoffPrompt
	}
	_, stdout, err := h.run(readOnlyBoardArgv(argv), g.cwd, prompt, launchSwitch{})
	timedOut := ctx.Err() == context.DeadlineExceeded
	outcome, cause := classifyLaunchOutcome(err, timedOut, "", false, s.ctx.Err() != nil)
	if cause != "" {
		cause = s.team.modelCallCause(errors.New(cause))
	}
	s.team.finishLaunch(h.launch, outcome, cause, stdout, false)
	switch {
	case timedOut:
		return "", fmt.Errorf("pointer handoff timed out after %s", timeout)
	case err != nil:
		return "", fmt.Errorf("generate pointer handoff: %w", err)
	}
	note := h.handoff.text(g.cli, stdout)
	if strings.TrimSpace(note) == "" {
		return "", errors.New("generate pointer handoff: empty pointer note")
	}
	return note, nil
}

// The CLI may write its existing native state and private temporary files.
// Worktree, artifacts, and shared build caches receive no writable grant.
func (s *toolSession) memberHandoffEnv() ([]string, error) {
	tmp := filepath.Join(s.native.dir, "handoff-tmp")
	// The handoff relaunch runs under the same managed identity home as any
	// other model invocation; the native CLI state itself stays in its own
	// explicit directory, so the session lifecycle is untouched (#1015).
	// procenv.Prepare carries the shared JVM user.home pin, so JVM-based
	// CLI children stay inside the handoff identity home too.
	home := filepath.Join(s.team.dir, "home", s.me.id+"-handoff")
	managed, err := procenv.Prepare(home, tmp)
	if err != nil {
		return nil, fmt.Errorf("prepare pointer handoff env: %s", redactSecrets(oneLine(err.Error())))
	}
	return managed, nil
}

func writeHandoffInput(b *strings.Builder, note string) {
	fmt.Fprint(b, "\n# Handoff pointer note (non-authoritative)\n\n"+
		"This note is bound to old anchors and is for navigation only. Whenever it conflicts with the current HEAD, real files, or authoritative facts above, you must verify the real files and follow the latest authoritative facts.\n\n", note, "\n")
}
