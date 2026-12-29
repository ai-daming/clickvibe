package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// State for tool locks, sessions and databases lives outside TMPDIR (required
// for Codex helpers). Each
// existing manifest entry is installed into that directory by
// installCLIState, which is where the platforms differ: links on Unix, an
// independent copy on Windows.
func privateCLI(parent string, argv []string) (string, string, string, error) {
	return provisionCLI(nativeCLIFor(argv), argv, func() (string, error) {
		return os.MkdirTemp(parent, "cli-")
	})
}

// provisionCLI prepares one private state generation: the host manifest
// entries are installed, and — at this one authoritative lifecycle boundary
// shared by every fresh state directory (#1015) — a documented environment
// login is mapped into the fresh state through the CLI's own native
// file/helper login, so an env-backed login works the same whether the
// state is an ephemeral launch directory or a member's native session
// generation. An existing provisioned file login always governs. The
// returned note is a bounded, secret-safe diagnostic for a pending env
// login that could not be mapped; it never carries a credential value.
func provisionCLI(name string, argv []string, create func() (string, error)) (string, string, string, error) {
	key, defaultDir, files := cliStateManifest(name)
	if key == "" {
		return "", "", "", nil
	}
	src, err := cliStateSource(key, defaultDir)
	if err != nil {
		return "", "", "", err
	}
	state, err := create()
	if err != nil {
		return "", "", "", err
	}
	for _, file := range files {
		path := filepath.Join(src, file)
		if _, err = os.Stat(path); os.IsNotExist(err) {
			continue
		}
		dest := filepath.Join(state, file)
		if err == nil {
			err = installCLIState(name, file, path, dest)
		}
		if err != nil {
			os.RemoveAll(state)
			return "", "", "", err
		}
	}
	note, err := procenv.ProvisionEnvLogin(name, state, argv)
	if err != nil {
		os.RemoveAll(state)
		return "", "", "", err
	}
	return key, state, note, nil
}

// cliStateManifest is the single mapping from one supported private CLI to
// its identity environment key, default host state directory and manifest
// entries. Both provisioning (installCLIState links) and the launch read
// grants (#1016) derive from it, so the granted identity configuration is
// exactly what the private state actually links.
func cliStateManifest(name string) (key, defaultDir string, files []string) {
	switch name {
	case nativeCLICodex:
		return "CODEX_HOME", ".codex", []string{"auth.json", "config.toml", "skills", "AGENTS.md", "hooks.json", "rules", "prompts"}
	case nativeCLIClaude:
		return "CLAUDE_CONFIG_DIR", ".claude", []string{"settings.json", ".credentials.json", "skills", "hooks", "commands", "CLAUDE.md", "agents", "plugins", "rules"}
	case nativeCLIPi:
		return "PI_CODING_AGENT_DIR", ".pi/agent", []string{"auth.json", "models.json", "settings.json", "skills", "extensions", "prompts", "AGENTS.md", "themes"}
	}
	return "", "", nil
}

func cliStateSource(key, defaultDir string) (string, error) {
	src := os.Getenv(key)
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		src = filepath.Join(home, defaultDir)
	}
	if !filepath.IsAbs(src) {
		return "", fmt.Errorf("%s must be absolute", key)
	}
	return src, nil
}

// The explicit Runner-only value is invalid as a standalone Codex option.
// Resolve it only inside a successfully constructed OS sandbox, never on an
// unwrapped command. Keep read-only and other native CLI policies intact.
func managedCodex(boxed, argv []string) {
	if !isCodexCLI(argv) || len(boxed) <= len(argv) {
		return
	}
	inner := boxed[len(boxed)-len(argv):]
	if !slices.Equal(inner, argv) {
		return
	}
	for i, a := range inner {
		if a == "--" {
			break
		}
		if a == "--sandbox" && i+1 < len(inner) && inner[i+1] == "runner" {
			inner[i+1] = "danger-full-access"
			return
		}
	}
}
