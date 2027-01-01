package team

import (
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Prefer the role's effective command (including a local binding), then its
// fallbacks. Other roles can supply host paths and CLI settings too.
func identityTemplate(local protocol.Models, role, cli string) []string {
	match := func(r string) []string {
		if cmd := local.Command(r); protocol.CommandName(cmd) == cli {
			return cmd
		}
		for _, cmd := range local.Fallbacks(r) {
			if protocol.CommandName(cmd) == cli {
				return cmd
			}
		}
		return nil
	}
	if cmd := match(role); cmd != nil {
		return cmd
	}
	for _, r := range bindingRoles {
		if r != role {
			if cmd := match(r); cmd != nil {
				return cmd
			}
		}
	}
	return nil
}

// The Runner uses the same native workspace tools for all three active
// roles (see examples/runner-pi.json). Role-specific MCP permissions and
// idle board narrowing are applied separately at launch.
func defaultIdentityTemplate(entry, cli string) []string {
	switch cli {
	case nativeCLICodex:
		return []string{entry, "exec", "-"}
	case nativeCLIClaude:
		const tools = "Read,Grep,Glob,Bash,Edit,Write,Skill"
		return []string{entry, "-p", "--tools", tools, "--allowedTools", tools}
	case nativeCLIPi:
		return []string{entry, "--no-extensions", "--tools", "read,bash,edit,write,grep,find,ls", "-p"}
	default:
		return []string{entry}
	}
}

// identityModelArgv replaces the template's model and effort, including
// clearing stale effort when the frozen identity leaves it unspecified.
// Build fresh storage: several identities may share one Runner template.
func identityModelArgv(local protocol.Models, role string, m *protocol.IdentityModel) []string {
	if m == nil || m.CLI == "" || m.Model == "" {
		return nil
	}
	cli := protocol.CommandName([]string{m.CLI})
	cmd := identityTemplate(local, role, cli)
	if cmd == nil {
		cmd = defaultIdentityTemplate(m.CLI, cli)
	}

	// Keep options before positional input and never rewrite literal arguments.
	end := slices.Index(cmd, "--")
	if end < 0 {
		end = len(cmd)
	}
	if end > 1 && ((cli == nativeCLICodex && cmd[end-1] == "-") ||
		(cli == nativeCLIPi && (cmd[end-1] == "-p" || cmd[end-1] == "--print"))) {
		end--
	}
	out := []string{cmd[0]}
	sandbox := false
	for i := 1; i < end; i++ {
		arg := cmd[i]
		key, value, inline := strings.Cut(arg, "=")
		// Codex also accepts attached short values, e.g. -mold or -ckey=value.
		if cli == nativeCLICodex && len(arg) > 2 {
			switch arg[:2] {
			case "-m", "-s", "-c", "-a":
				key, value, inline = arg[:2], strings.TrimPrefix(arg[2:], "="), true
			}
		}
		switch {
		case key == "--model", cli == nativeCLICodex && (key == "-m" || key == "-a" || key == "--ask-for-approval"),
			cli == nativeCLIClaude && key == "--effort",
			cli == nativeCLIPi && (key == "--thinking" || (key == "--provider" && strings.Contains(m.Model, "/"))):
			if !inline {
				i++
			}
			continue
		case cli == nativeCLICodex && (key == "-c" || key == "--config"):
			if !inline && i+1 < end {
				value = cmd[i+1]
			}
			field, _, _ := strings.Cut(value, "=")
			switch strings.TrimSpace(field) {
			case "model", "model_reasoning_effort", "approval_policy":
				if !inline {
					i++
				}
				continue
			}
		case cli == nativeCLICodex && (key == "--sandbox" || key == "-s"):
			sandbox = true
			// managedCodex only recognizes the two-token long form.
			if !inline && i+1 < end {
				i++
				value = cmd[i]
			}
			if value == "runner" {
				key = "--sandbox"
			}
			out = append(out, key, value)
			continue
		}
		out = append(out, arg)
	}

	switch cli {
	case nativeCLICodex:
		if !slices.Contains(out, "--skip-git-repo-check") {
			out = append(out, "--skip-git-repo-check")
		}
		if !sandbox {
			out = append(out, "--sandbox", "runner")
		}
		// Override the host config even when it requests interactive approval.
		out = append(out, "-c", `approval_policy="never"`, "--model", m.Model)
		if m.Effort != "" {
			out = append(out, "-c", "model_reasoning_effort="+m.Effort)
		}
	case nativeCLIClaude:
		out = append(out, "--model", m.Model)
		if m.Effort != "" {
			out = append(out, "--effort", m.Effort)
		}
	default:
		// Pi and generic wrappers carry effort in the model token.
		model := m.Model
		if m.Effort != "" {
			model += ":" + m.Effort
		}
		out = append(out, "--model", model)
	}
	return append(out, cmd[end:]...)
}

// IdentityModelArgv builds the exact launch argv the Team runs for one
// frozen identity's model projection, on the Runner's local device-default
// configuration. It is the single authority the read-only credential
// recognition reuses (#1193): the recognition reads the same launch
// selector the actual execution uses, never a re-derived guess. An empty
// result means the projection names no runnable model (unknown).
func IdentityModelArgv(local protocol.Models, role string, m *protocol.IdentityModel) []string {
	return identityModelArgv(local, role, m)
}
