package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

func validateProtectedPaths(patterns []string) error {
	return validateProtectedGlobs("protected_paths", patterns)
}

func validateProtectedBranches(patterns []string) error {
	return validateProtectedGlobs("protected_branches", patterns)
}

func validateProtectedGlobs(field string, patterns []string) error {
	for i, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("%s[%d] must be nonblank", field, i)
		}
		for _, segment := range strings.Split(pattern, "/") {
			if segment == "" || segment == "." || segment == ".." || strings.ContainsRune(segment, 0) {
				return fmt.Errorf("%s[%d] must use nonempty repo-relative path segments", field, i)
			}
			if _, err := path.Match(segment, ""); err != nil {
				return fmt.Errorf("%s[%d] has invalid glob syntax: %w", field, i, err)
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

// MatchProtectedBranch matches a validated pattern against a short branch name
// such as main or release/v1. It uses the case-sensitive, whole-name matching
// semantics of MatchProtectedPath, including slash-separated segments and **.
func MatchProtectedBranch(pattern, branch string) bool {
	return MatchProtectedPath(pattern, branch)
}

// validateReloadProtectedGlobs inspects only the protected_paths and
// protected_branches policy fields. The capacity loader historically ignores
// unrelated fields and repo shapes.
func validateReloadProtectedGlobs(defaults, repos json.RawMessage) error {
	validate := func(raw json.RawMessage) error {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' {
			return nil
		}
		var paths struct {
			Patterns []string `json:"protected_paths"`
		}
		if err := json.Unmarshal(raw, &paths); err != nil {
			return fmt.Errorf("protected_paths must be an array of glob strings")
		}
		if err := validateProtectedPaths(paths.Patterns); err != nil {
			return err
		}
		var branches struct {
			Patterns []string `json:"protected_branches"`
		}
		if err := json.Unmarshal(raw, &branches); err != nil {
			return fmt.Errorf("protected_branches must be an array of glob strings")
		}
		return validateProtectedBranches(branches.Patterns)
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
