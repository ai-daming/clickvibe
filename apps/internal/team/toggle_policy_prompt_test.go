package team

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestFeatureTogglePolicyPrompt (#1000) keeps the platform-wide
// no-unrequested-switches rule present in the prompts actually assembled
// for the Lead and the Worker: no feature flags, gradual-release toggles,
// environment variables, CLI flags, or default-off configuration without an
// explicit request; Expand-Contract first for split compatibility; user
// consent through cv_needs_input plus an explicit cleanup closure for an
// unavoidable temporary Release Toggle; no rewriting design documents to
// endorse unapproved switches; default-configuration effectiveness for new
// features; explicitly requested switches and normal gates untouched.
func TestFeatureTogglePolicyPrompt(t *testing.T) {
	want := []string{
		"Do not introduce feature flags, gradual-release toggles, environment variables, CLI flags, or default-off configuration",
		"prefer Expand-Contract",
		"cv_needs_input",
		"remove the switch and the old branch",
		"not complete until that cleanup is delivered",
		"must never be rewritten to endorse an unapproved switch",
		"take effect under the default configuration",
		"fixtures that manually enable a switch",
		"normal permission or security gates are unaffected",
	}
	for _, role := range []string{"lead", "worker"} {
		text := memberInstructions(&team{}, &member{id: role, role: role})
		if n := strings.Count(text, togglePolicy); n != 1 {
			t.Errorf("%s prompt must state the toggle policy once, found %d", role, n)
		}
		for _, phrase := range want {
			if !strings.Contains(text, phrase) {
				t.Errorf("%s prompt missing toggle-policy phrase %q", role, phrase)
			}
		}
	}
}

// TestReviewerToggleBoundaryPrompt (#1000) keeps the forced per-item diff
// traceability rule in the Reviewer role prompt, so both the default and a
// custom Reviewer receive it regardless of which specialist definition is
// bound: untraceable new configuration fields, environment variables, CLI
// flags, switches, or default-off branches — or a new feature ineffective
// under the default configuration — are blockers, never approved as
// rollout-pace control, while explicitly requested switches and normal
// gates stay untouched.
func TestReviewerToggleBoundaryPrompt(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    *member
	}{
		{"default", &member{id: "review", role: "reviewer"}},
		{"custom", &member{id: "review", role: "reviewer", prof: &specialist{def: protocol.Specialist{ID: "custom", Name: "Custom"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := memberInstructions(&team{}, tc.m)
			if n := strings.Count(text, reviewerToggleBoundary); n != 1 {
				t.Fatalf("%s reviewer prompt must state the toggle boundary once, found %d", tc.name, n)
			}
			for _, phrase := range []string{
				"item by item, directly to the Issue body or an explicit user decision",
				"is a blocker",
				"did not ask to be default-off",
				"controlling rollout pace",
				"normal permission or security gates are not flagged",
			} {
				if !strings.Contains(text, phrase) {
					t.Errorf("%s reviewer prompt missing %q", tc.name, phrase)
				}
			}
		})
	}
}

// TestReviewerDefaultSpecToggleTraceability (#1000) keeps the default
// Reviewer professional spec aligned with the role-prompt boundary so the
// red-team review covers the same traceability duty.
func TestReviewerDefaultSpecToggleTraceability(t *testing.T) {
	text := strings.TrimSpace(reviewerSpec)
	for _, phrase := range []string{
		"trace each addition item by item to the Issue body or an explicit user decision",
		"is a `blocker`",
		"did not ask to be default-off",
		"does not take effect under the default configuration",
		"normal permission or security gates are not flagged",
	} {
		if !strings.Contains(text, phrase) {
			t.Errorf("reviewer_default.md missing %q", phrase)
		}
	}
}
