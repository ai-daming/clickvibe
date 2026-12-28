package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// State for tool locks, sessions and databases lives outside TMPDIR (required
// for Codex helpers). Each
// existing manifest entry is installed into that directory by
// installCLIState, which is where the platforms differ: links on Unix, an
// independent copy on Windows.
func privateCLI(parent string, argv []string) (string, string, error) {
	return provisionCLI(nativeCLIFor(argv), func() (string, error) {
		return os.MkdirTemp(parent, "cli-")
	})
}

func provisionCLI(name string, create func() (string, error)) (string, string, error) {
	var key, defaultDir string
	var files []string
	switch name {
	case nativeCLICodex:
		key, defaultDir = "CODEX_HOME", ".codex"
		files = []string{"auth.json", "config.toml", "skills", "AGENTS.md", "hooks.json", "rules", "prompts"}
	case nativeCLIClaude:
		key, defaultDir = "CLAUDE_CONFIG_DIR", ".claude"
		files = []string{"settings.json", ".credentials.json", "skills", "hooks", "commands", "CLAUDE.md", "agents", "plugins", "rules"}
	case nativeCLIPi:
		key, defaultDir = "PI_CODING_AGENT_DIR", ".pi/agent"
		files = []string{"auth.json", "models.json", "settings.json", "skills", "extensions", "prompts", "AGENTS.md", "themes"}
	default:
		return "", "", nil
	}
	src, err := cliStateSource(key, defaultDir)
	if err != nil {
		return "", "", err
	}
	state, err := create()
	if err != nil {
		return "", "", err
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
			return "", "", err
		}
	}
	return key, state, nil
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
