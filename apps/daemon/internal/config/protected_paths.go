package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

func validateProtectedPaths(patterns []string) error {
	for i, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("protected_paths[%d] must be nonblank", i)
		}
		for _, segment := range strings.Split(pattern, "/") {
			if segment == "" || segment == "." || segment == ".." || strings.ContainsRune(segment, 0) {
				return fmt.Errorf("protected_paths[%d] must use nonempty repo-relative path segments", i)
			}
			if _, err := path.Match(segment, ""); err != nil {
				return fmt.Errorf("protected_paths[%d] has invalid glob syntax: %w", i, err)
			}
		}
	}
	return nil
}

// MatchProtectedPath matches a validated pattern against a repo-relative path.
// Matching is case sensitive, starts at the root and consumes the entire path.
// A whole ** segment consumes zero or more segments; other segments use Go's
// path.Match syntax, including *, ?, character classes and backslash escapes.
func MatchProtectedPath(pattern, name string) bool {
	if name == "" {
		return false
	}
	parts := strings.Split(name, "/")
	// matched[i] records whether the pattern prefix consumes parts[:i].
	matched := make([]bool, len(parts)+1)
	matched[0] = true
	for _, segment := range strings.Split(pattern, "/") {
		if segment == "**" {
			for i := 1; i < len(matched); i++ {
				matched[i] = matched[i] || matched[i-1]
			}
			continue
		}
		for i := len(parts); i > 0; i-- {
			match, _ := path.Match(segment, parts[i-1])
			matched[i] = matched[i-1] && match
		}
		matched[0] = false
	}
	return matched[len(parts)]
}

// validateReloadProtectedPaths inspects only the fields added for this policy.
// The capacity loader historically ignores unrelated fields and repo shapes.
func validateReloadProtectedPaths(defaults, repos json.RawMessage) error {
	validate := func(raw json.RawMessage) error {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' {
			return nil
		}
		var entry struct {
			ProtectedPaths []string `json:"protected_paths"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			return fmt.Errorf("protected_paths must be an array of glob strings")
		}
		return validateProtectedPaths(entry.ProtectedPaths)
	}
	if err := validate(defaults); err != nil {
		return fmt.Errorf("config: defaults.%w", err)
	}
	var entries []json.RawMessage
	if json.Unmarshal(repos, &entries) == nil {
		for i, entry := range entries {
			if err := validate(entry); err != nil {
				return fmt.Errorf("config: repos[%d].%w", i, err)
			}
		}
	}
	return nil
}
