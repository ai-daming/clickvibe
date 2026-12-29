package server

// #1083: the tool ceiling of each CV permission scope for team identities.
//
// A TeamIdentity's optional tools whitelist may only narrow what the role
// actually offers at runtime (team/tools.go toolsForBound + specialist.go
// checkRoleTools): it may never name a tool the role is never offered, and
// it may never strip a tool the role needs for communication or formal
// delivery. The sets below mirror that runtime source exactly; a test in
// identity_tools_test.go pins them against the team package's rendered tool
// definitions so the two cannot drift silently.

import (
	"fmt"
	"slices"
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// identityRoleToolSet describes the tools one permission scope is actually
// offered. common are always offered; board are offered only when the
// deployment mounts the shared board; required are the formal/communication
// tools an allowlist may never remove; optional are offered only
// conditionally (cv_exec via the shell fallback) or are narrowable formal
// tools (cv_reset, cv_withdraw_proposal, cv_platform_verify, cv_sync) that
// runtime keeps optional so an allowlist written before they existed keeps
// binding.
type identityRoleToolSet struct {
	common   []string
	board    []string
	required []string
	optional []string
}

// identityBoardTools are the shared-board tools every role is offered when
// the board is mounted.
func identityBoardTools() []string { return []string{"cv_board_read", "cv_board_post"} }

// identityToolSets is the single source for identity tool validation: the
// server-side mirror of team/tools.go toolsForBound(role, true, false) plus
// the cv_exec shell fallback and specialist.go checkRoleTools.
func identityToolSets() map[p.IdentityRole]identityRoleToolSet {
	common := []string{"cv_comment", "cv_team", "cv_talk", "cv_inbox"}
	return map[p.IdentityRole]identityRoleToolSet{
		p.IdentityRoleLead: {
			common: common,
			board:  identityBoardTools(),
			required: []string{
				"cv_comment", "cv_team", "cv_talk", "cv_inbox",
				"cv_assign", "cv_stop", "cv_wait", "cv_integrate", "cv_review", "cv_needs_input", "cv_no_changes",
			},
			optional: []string{"cv_exec", "cv_reset", "cv_withdraw_proposal", "cv_platform_verify"},
		},
		p.IdentityRoleWorker: {
			common:   common,
			board:    identityBoardTools(),
			required: []string{"cv_comment", "cv_team", "cv_talk", "cv_inbox", "cv_done"},
			optional: []string{"cv_exec", "cv_sync"},
		},
		p.IdentityRoleReviewer: {
			common:   common,
			board:    identityBoardTools(),
			required: []string{"cv_comment", "cv_team", "cv_talk", "cv_inbox", "cv_approve", "cv_changes", "cv_wait"},
			optional: []string{"cv_exec"},
		},
	}
}

// offered is every tool name the role can ever be offered.
func (s identityRoleToolSet) offered() []string {
	out := make([]string, 0, len(s.common)+len(s.board)+len(s.required)+len(s.optional))
	for _, list := range [][]string{s.common, s.board, s.required, s.optional} {
		for _, name := range list {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

// validateIdentityTools refuses an allowlist that names a tool the role is
// never offered or removes a tool the role needs for communication or formal
// delivery. nil keeps the role's full set; an explicit empty slice is a
// valid narrow only when the role has no required tools.
func validateIdentityTools(role p.IdentityRole, tools []string) error {
	set, ok := identityToolSets()[role]
	if !ok {
		return fmt.Errorf("%w: unknown role %q", p.ErrIdentityInvalid, string(role))
	}
	if tools == nil {
		return nil
	}
	offered := set.offered()
	for _, name := range tools {
		if !slices.Contains(offered, name) {
			return fmt.Errorf("%w: tool %q is never offered to the %s scope", p.ErrIdentityInvalid, name, role)
		}
	}
	for _, name := range set.required {
		if !slices.Contains(tools, name) {
			return fmt.Errorf("%w: tool allowlist would remove %s, which the %s scope needs for communication or formal delivery", p.ErrIdentityInvalid, name, role)
		}
	}
	return nil
}

// narrowIdentityTools intersects a global allowlist with a project narrowing:
// the project may only subtract. nil means "no narrowing" (keeps the upper
// set). The intersection preserves the global order and drops duplicates.
func narrowIdentityTools(global, project []string) []string {
	if project == nil {
		return cloneTools(global)
	}
	if global == nil {
		// The project narrows a role that had no global allowlist: the
		// project's own list is the narrowing (already checked against the
		// role ceiling).
		return cloneTools(project)
	}
	out := make([]string, 0, len(global))
	for _, name := range global {
		if slices.Contains(project, name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func cloneTools(tools []string) []string {
	if tools == nil {
		return nil
	}
	return append([]string{}, tools...)
}

// identityToolsForRole returns the sorted offered tool names for a role, for
// tests and diagnostics.
func identityToolsForRole(role p.IdentityRole) []string {
	set, ok := identityToolSets()[role]
	if !ok {
		return nil
	}
	out := set.offered()
	sort.Strings(out)
	return out
}
