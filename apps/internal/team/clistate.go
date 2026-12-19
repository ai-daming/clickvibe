package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// State for tool locks, sessions and databases lives outside TMPDIR (required
// for Codex helpers) and is removed as soon as the invocation returns.
func privateCLI(parent string, argv []string) (string, string, error) {
	if len(argv) == 0 {
		return "", "", nil
	}
	name := filepath.Base(argv[0])
	var key, defaultDir string
	var files []string
	switch name {
	case "codex":
		key, defaultDir = "CODEX_HOME", ".codex"
		files = []string{"auth.json", "config.toml", "skills", "AGENTS.md", "hooks.json", "rules", "prompts"}
	case "claude":
		key, defaultDir = "CLAUDE_CONFIG_DIR", ".claude"
		files = []string{"settings.json", ".credentials.json", "skills", "hooks", "commands", "CLAUDE.md", "agents", "plugins", "rules"}
	case "pi":
		key, defaultDir = "PI_CODING_AGENT_DIR", ".pi/agent"
		files = []string{"auth.json", "models.json", "settings.json", "skills", "extensions", "prompts", "AGENTS.md", "themes"}
	default:
		return "", "", nil
	}
	src := os.Getenv(key)
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		src = filepath.Join(home, defaultDir)
	}
	if !filepath.IsAbs(src) {
		return "", "", fmt.Errorf("%s must be absolute", key)
	}
	state, err := os.MkdirTemp(parent, "cli-")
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
			if name == "pi" && file == "auth.json" {
				// Pi locks the real path next to its credential store. A symlink
				// would request a write in the read-only host configuration.
				var data []byte
				if data, err = os.ReadFile(path); err == nil {
					err = os.WriteFile(dest, data, 0600)
				}
			} else {
				err = os.Symlink(path, dest)
			}
		}
		if err != nil {
			os.RemoveAll(state)
			return "", "", err
		}
	}
	return key, state, nil
}

// The explicit Runner-only value is invalid as a standalone Codex option.
// Resolve it only inside a successfully constructed OS sandbox, never on an
// unwrapped command. Keep read-only and other native CLI policies intact.
func managedCodex(boxed, argv []string) {
	if len(argv) == 0 || filepath.Base(argv[0]) != "codex" || len(boxed) <= len(argv) {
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
