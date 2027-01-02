package credrecog

// Issue #1193: the single authoritative identity of the supported AI CLIs
// and of each CLI's private configuration allowlist, shared by the Intake
// and the Runner. The constants and the state-name/source resolution were
// moved verbatim from the Intake's native capture so the recognition and
// the launch provisioning keep reading exactly the same configuration
// boundary — the actual running account's documented CLI state root,
// overridable by the CLI's own environment variable.

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The supported CLI identities. Recognition and launch provisioning know
// exactly these; any other command stays unsupported.
const (
	NativeCodex  = "codex"
	NativeClaude = "claude"
	NativePi     = "pi"
)

// NativeCLIFor returns the supported CLI identity a launch argv names, or
// "" when the command is not one of the supported CLIs.
func NativeCLIFor(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	switch name := protocol.CommandName(argv); name {
	case NativeCodex, NativeClaude, NativePi:
		return name
	}
	return ""
}

// CLIStateEntry is one entry of a CLI's private configuration allowlist.
type CLIStateEntry struct {
	Name string
	// Dir marks the manifest entries the CLIs treat as directories
	// (skills, commands, plugins, …). File entries must stay exact files:
	// a type mismatch is never promoted into a directory grant.
	Dir bool
}

// CLIStateNames is the single authoritative config/auth allowlist of one
// supported CLI: the environment variable that overrides its state root and
// the default root under the user home. Both the per-call ephemeral state
// and the durable conversation generations install exactly these entries
// and nothing else, so ambient session roots and any unlisted file never
// cross the isolation boundary.
type CLIStateNames struct {
	EnvKey     string
	DefaultDir string
	Files      []CLIStateEntry
}

// PrivateCLIStateNamesFor returns the configuration allowlist of one
// supported CLI.
func PrivateCLIStateNamesFor(cli string) (CLIStateNames, bool) {
	switch cli {
	case NativeCodex:
		return CLIStateNames{"CODEX_HOME", ".codex", []CLIStateEntry{
			{"auth.json", false}, {"config.toml", false}, {"skills", true}, {"AGENTS.md", false},
			{"hooks.json", false}, {"rules", true}, {"prompts", true},
		}}, true
	case NativeClaude:
		return CLIStateNames{"CLAUDE_CONFIG_DIR", ".claude", []CLIStateEntry{
			{"settings.json", false}, {".credentials.json", false}, {"skills", true}, {"hooks", true},
			{"commands", true}, {"CLAUDE.md", false}, {"agents", true}, {"plugins", true}, {"rules", true},
		}}, true
	case NativePi:
		return CLIStateNames{"PI_CODING_AGENT_DIR", ".pi/agent", []CLIStateEntry{
			{"auth.json", false}, {"models.json", false}, {"settings.json", false}, {"skills", true},
			{"extensions", true}, {"prompts", true}, {"AGENTS.md", false}, {"themes", true},
		}}, true
	}
	return CLIStateNames{}, false
}

// PrivateCLISourceDir resolves the host-side config source directory the
// same way for per-call provisioning and read-only recognition: the CLI's
// own environment variable when set, else the user home's documented state
// root — the actual running account's configuration boundary. A failure
// names the CLI identity whose configuration could not be resolved, so a
// configuration error identifies its source instead of a bare path error.
func PrivateCLISourceDir(cli string, names CLIStateNames) (string, error) {
	src := os.Getenv(names.EnvKey)
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("CLI %s 配置来源不可解析（%s 未配置且无法确定用户主目录）: %w", cli, names.EnvKey, err)
		}
		src = filepath.Join(home, names.DefaultDir)
	}
	if !filepath.IsAbs(src) {
		return "", fmt.Errorf("CLI %s 配置来源不可用: %s 必须是绝对路径，当前为 %q", cli, names.EnvKey, src)
	}
	return src, nil
}
