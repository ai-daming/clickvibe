package team

import (
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
)

func (s *toolSession) handler() modeltools.Handler {
	return modeltools.Handler{Definitions: s.defs, Call: s.call}
}

func (s *toolSession) run(dir, input string) (operation, string, error) {
	ep, err := s.handler().Start(s.team.dir, s.me.argv)
	if err != nil {
		return operation{}, "", err
	}
	stdout, err := runCommand(s.ctx, ep.Args, dir, input, ep.Env)
	ep.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if err != nil {
		return operation{}, stdout, fmt.Errorf("%s", strings.ReplaceAll(err.Error(), ep.URL, "[tool endpoint]"))
	}
	if !s.used && !s.reply {
		s.team.note(s.me.id, "Your comment was logged. Use the team tools for any work, delivery or formal review.")
	}
	return s.next, stdout, nil
}

func instructions(role string, board bool) string {
	common := " Speak naturally. Use cv_talk for private messages and cv_inbox for replies. Write any explanation in your own words. Only tool calls have effects. Finish the turn after a handoff."
	if board {
		common += " You may search or post on the shared board via cv_read and cv_post."
	}
	switch role {
	case "lead":
		return "You are the Lead. Your checkout is read-only. Choose the team size and delegate edits with cv_assign, supplying a spec when required. Use cv_integrate to sync the target and combine work as needed. cv_review also syncs and requests independent review. Ask a human via cv_needs_input when blocked — the run waits for the human reply before you continue. Use cv_comment to share information without waiting. Use cv_comment to promptly answer new questions, including progress updates, in your own words. Do not repeat past replies or treat comments as merge authorization." + common
	case "worker":
		return "You are a Worker in your own detached checkout. Implement your assignment and submit your result and evidence with cv_done. The harness captures the commits." + common
	case "reviewer":
		return "Independently inspect the pinned candidate against the issue and evidence. Use cv_approve, cv_changes or cv_wait for your formal decision." + common
	}
	return common
}
