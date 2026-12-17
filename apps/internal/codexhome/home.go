// Package codexhome connects isolated CLI session directories to the
// service user's login without copying or parsing refresh tokens.
package codexhome

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

func NativeDir(getenv func(string) string) (string, error) {
	dir := getenv("CODEX_HOME")
	if dir == "" {
		home := getenv("HOME")
		if home == "" {
			return "", nil
		}
		dir = filepath.Join(home, ".codex")
	}
	return filepath.Abs(dir)
}

// LinkLogin keeps Codex in charge of login refresh and its write lock.
// Multiple launches can share the source. Never replace an existing file.
func LinkLogin(dst, src string) error {
	return LinkOptional(dst, src, "auth.json", "auth.lock")
}

// LinkConfig is for execution sessions. Read-only discussions import only
// the selected model connection, never user hooks or tools.
func LinkConfig(dst, src string) error {
	return LinkOptional(dst, src, "config.toml")
}

// LinkOptional links a native CLI file (and any companion files it needs)
// only when present. A missing source must not silently activate another
// home's login or settings in a previously imported session.
func LinkOptional(dst, src, name string, companions ...string) error {
	if src != "" {
		_, err := os.Stat(filepath.Join(src, name))
		if err == nil {
			for _, companion := range companions {
				if err := link(dst, src, companion); err != nil {
					return err
				}
			}
			return link(dst, src, name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// A dangling link to the same source is harmless, e.g. after logout.
	current, err := os.Readlink(filepath.Join(dst, name))
	if errors.Is(err, os.ErrNotExist) || (err == nil && src != "" && current == filepath.Join(src, name)) {
		return nil
	}
	return os.ErrExist
}

func link(dst, src, name string) error {
	orig, target := filepath.Join(src, name), filepath.Join(dst, name)
	if orig == target {
		return nil
	}
	err := os.Symlink(orig, target)
	if errors.Is(err, os.ErrExist) {
		if path, e := os.Readlink(target); e == nil && path == orig {
			return nil
		}
	}
	return err
}

// Config contains only CLI connection and model preferences.
type Config struct {
	Model          string                    `toml:"model,omitempty"`
	ModelProvider  string                    `toml:"model_provider,omitempty"`
	OpenAIBaseURL  string                    `toml:"openai_base_url,omitempty"`
	ChatGPTBaseURL string                    `toml:"chatgpt_base_url,omitempty"`
	Providers      map[string]map[string]any `toml:"model_providers,omitempty"`
}

func ReadConfig(src string) (Config, error) {
	var cfg Config
	if src == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(filepath.Join(src, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil || toml.Unmarshal(data, &cfg) != nil {
		return Config{}, errors.New("cannot read Codex connection settings")
	}
	return cfg, nil
}
