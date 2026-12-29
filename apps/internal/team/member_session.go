package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/google/uuid"
)

var errMemberGenerationExists = errors.New("member generation already exists")

// The member owns the generation for the lifetime of this claim. Working
// turns for one member are serialized by the dispatch path; reset and stop
// only detach the generation under team.mu, so in-flight evidence can finish.
type memberSession struct {
	cli, key, cwd string
	envKey, dir   string
	number        int
	id, file      string
	established   bool
	rebuild       bool
	model         string
	facts         memberSessionFacts
	hostConfig    [32]byte
	hostAuth      string
	pendingRotate string
	contextBytes  int64
	contextTurns  int
}

func (s *toolSession) prepareMemberSession(argv []string, cwd string) (*memberSession, error) {
	if (s.me.role != "worker" && s.me.role != "lead") || s.idleBoard || s.reviewReply {
		return nil, nil
	}
	t, m := s.team, s.me
	cli := nativeCLIFor(argv)
	if cli == nativeCLICodex && !memberCodexExec(argv) {
		cli = ""
	}
	t.mu.Lock()
	current := m.nativeSession
	if cli == "" && !m.stopped && m.nativeEpoch == s.nativeEpoch {
		m.nativeHandoff.clear()
		m.nativeHandoff = nil
		m.nativeSession = nil
	}
	changed := m.stopped || m.nativeEpoch != s.nativeEpoch
	t.mu.Unlock()
	if changed {
		return nil, fmt.Errorf("%s session changed during launch preparation", m.role)
	}
	if cli == "" {
		return nil, nil
	}

	if note := prepareCodexOAuth(s.ctx, argv, filepath.Dir(t.dir)); note != "" && t.sink != nil {
		_ = t.logf(s.logContext(), m.id, m.role, "note", "", note)
	}
	key := modelKey(argv)
	hostConfig := memberModelConfig(cli)
	if current != nil && !current.rebuild && current.key == key && current.cwd == cwd && current.hostConfig == hostConfig {
		file, err := current.findFile(current.id)
		switch {
		case err != nil:
			current.rebuild = true
			s.memberSessionNote(current, "native state verification failed; rebuilding: "+err.Error())
		case file != "" && (current.file == "" || current.file == file):
			current.file = file
			if current.pendingRotate == "" {
				return current, nil
			}
			s.rotateMemberSession(current, argv, true)
		default:
			if current.file == "" {
				// A transient first-round failure can precede file creation.
				// Reuse the prepared directory unless it too disappeared.
				if info, err := os.Lstat(current.dir); err == nil && info.IsDir() {
					return current, nil
				} else if err != nil && !os.IsNotExist(err) {
					return nil, err
				}
			}
			s.memberSessionNote(current, "native state file is missing; rebuilding")
		}
	}
	s.rotateMemberSession(current, argv, false)

	// Hex encoding keeps distinct IDs distinct even on case-insensitive
	// filesystems, including reserved Windows names and trailing periods.
	root := filepath.Join(t.dir, "sessions", fmt.Sprintf("%x", m.id))
	t.sessMu.Lock()
	err := protocol.MigrateSessionLog(t.dir)
	if err == nil {
		err = os.MkdirAll(root, 0700)
	}
	t.sessMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("prepare member native session root: %s", t.modelCallCause(err))
	}
	g := &memberSession{cli: cli, key: key, cwd: cwd, hostConfig: hostConfig}
	if cli != nativeCLICodex {
		id, err := uuid.NewRandom()
		if err != nil {
			return nil, err
		}
		g.id = id.String()
	}
	for {
		t.mu.Lock()
		m.nativeGeneration++
		g.number = m.nativeGeneration
		t.mu.Unlock()
		dir := filepath.Join(root, "g"+strconv.Itoa(g.number))
		envKey, state, loginNote, err := provisionCLI(cli, argv, func() (string, error) {
			if err := os.Mkdir(dir, 0700); os.IsExist(err) {
				return "", errMemberGenerationExists
			} else if err != nil {
				return "", err
			}
			return dir, nil
		})
		if errors.Is(err, errMemberGenerationExists) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("provision member native session g%d (%s): %s", g.number, cli, t.modelCallCause(err))
		}
		g.envKey, g.dir = envKey, state
		if loginNote != "" {
			s.memberSessionNote(g, "env-backed CLI login not mapped: "+loginNote)
		}
		break
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// A reset or withdrawal may have landed while the directory was being
	// assembled. Leave its files available for evidence and refuse that launch.
	if m.nativeSession != current || m.stopped || m.nativeEpoch != s.nativeEpoch {
		return nil, fmt.Errorf("%s session changed during launch preparation", m.role)
	}
	m.nativeSession = g
	return g, nil
}

func (s *toolSession) memberSessionNote(g *memberSession, cause string) {
	s.team.memberSessionNote(s.logContext(), s.me, g, cause)
}

func (t *team) memberSessionNote(ctx context.Context, m *member, g *memberSession, cause string) {
	if t.sink != nil {
		label := "Worker"
		if m.role == "lead" {
			label = "Lead"
		}
		t.logBestEffort(ctx, m.id, m.role, "note", "",
			fmt.Sprintf("%s native session g%d (%s): %s", label, g.number, g.cli,
				t.modelCallCause(errors.New(cause))))
	}
}

func (t *team) rebuildIdleLeadSession(ctx context.Context, lead *member) {
	t.mu.Lock()
	g := lead.nativeSession
	if g != nil {
		g.rebuild = true
		// The bootstrap prompt would otherwise replay the same idle output.
		lead.hist = nil
		lead.histGen++
	}
	t.mu.Unlock()
	if g != nil {
		t.memberSessionNote(ctx, lead, g, "two consecutive idle turns; rebuilding on the next turn")
	}
}

// Complete only after the process has exited. A round that failed may have
// written its first session file, but remains on the bootstrap prompt until
// a successful round has established the session.
func (s *toolSession) completeMemberSession(id, stdout string, runErr error) memberContext {
	g := s.native
	if g == nil || s.handoff != nil {
		return memberContext{}
	}
	if runErr != nil && g.file != "" && s.ctx.Err() == nil && !protocol.IsTransient(runErr) && memberSessionStateError(runErr.Error()) {
		g.rebuild = true
		s.memberSessionNote(g, "resume failed; rebuilding on the next turn: "+runErr.Error())
		return memberContext{}
	}
	if g.cli == nativeCLICodex && id == "" && g.id == "" {
		id = codexOutputThread(stdout)
		if id == "" {
			id = g.newCodexThread(s.codexBeforeExec)
		}
	}
	if g.id != "" {
		if id != "" && g.id != id {
			g.rebuild = true
			s.memberSessionNote(g, "CLI returned a different session identity; rebuilding")
			return memberContext{}
		}
		id = g.id
	}
	file, err := g.findFile(id)
	if err != nil {
		g.rebuild = true
		s.memberSessionNote(g, "native state verification failed; rebuilding: "+err.Error())
		return memberContext{}
	}
	if file == "" {
		if runErr == nil {
			s.memberSessionNote(g, "native session was not established; no matching state file")
			g.rebuild = true
		}
		return memberContext{}
	}
	g.id, g.file = id, file
	observed := g.readContext(s.contextLaunch)
	if model := observed.model; model != "" {
		if g.model != "" && g.model != model {
			g.rebuild = true
			s.memberSessionNote(g, "effective model changed; rebuilding on the next turn")
		}
		g.model = model
	}
	if runErr == nil {
		g.established = true
		g.facts = s.nativeFacts
		t, m := s.team, s.me
		t.mu.Lock()
		if m.nativeHandoff != nil && m.nativeSession == g && m.nativeEpoch == s.nativeEpoch {
			m.nativeHandoff.clear()
			m.nativeHandoff = nil
		}
		t.mu.Unlock()
	}
	return observed
}

func memberSessionStateError(cause string) bool {
	cause = strings.ToLower(cause)
	for _, marker := range []string{
		"no conversation found", "no session found", "no rollout found", "no rollout path",
		"session not found", "thread not found", "rollout not found", "unknown session",
		"unknown thread", "no session with", "no thread with", "missing rollout",
		"invalid session file", "invalid rollout", "invalid transcript", "session file not found",
	} {
		if strings.Contains(cause, marker) {
			return true
		}
	}
	for _, subject := range []string{"session", "transcript", "rollout"} {
		for _, failure := range []string{"corrupt", "failed to parse", "failed to decode", "error decoding", "failed to deserialize", "malformed", "no such file", "does not exist"} {
			if strings.Contains(cause, subject) && strings.Contains(cause, failure) {
				return true
			}
		}
	}
	return false
}

// invalidateNativeSession is called under team.mu at the stop/reset boundary.
func (m *member) invalidateNativeSession() {
	m.nativeEpoch++
	m.nativeSession = nil
	m.nativeHandoff.clear()
	m.nativeHandoff = nil
}

// invalidateLeadNativeSession forces the Lead onto a fresh native session
// generation with a full bootstrap at major phase boundaries (such as a
// returned delivery review), so stale working memory cannot pollute the new
// delivery round.
func (t *team) invalidateLeadNativeSession(ctx context.Context, reason string) {
	t.mu.Lock()
	lead := t.members["lead"]
	rotated := false
	if lead != nil && (lead.nativeSession != nil || lead.nativeHandoff != nil) {
		lead.invalidateNativeSession()
		rotated = true
	}
	t.mu.Unlock()
	if rotated && t.sink != nil {
		_ = t.logf(ctx, "lead", "lead", "context_rotation", "", reason)
	}
}
