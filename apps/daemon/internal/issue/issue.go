// Package issue holds the neutral, normalized issue representation shared
// across discovery and execution phases.
package issue

import (
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// IgnoreLabel opts an issue out of automatic admission on the code host.
const IgnoreLabel = "clickvibe:ignore"

// Issue is a normalized issue or pull request marker.
type Issue struct {
	Repo          string
	Number        int
	Title         string
	Body          string
	State         string
	Labels        []string
	CreatedAt     time.Time
	IsPullRequest bool
	// Dependencies are GitHub-native (sub-issue / tracked) dependencies
	// supplied by the Source in normalized "owner/repo#number" form.
	Dependencies []string
}

// Admits applies the opt-out / required-label admission rules (spec §4.2/§4.3).
// The required_label gate is evaluated first; the built-in opt-out labels
// then always exclude, honoring clickvibe:ignored as a case-insensitive
// alias of clickvibe:ignore so either canonical spelling blocks admission.
// Discovery scanning and the runner's pre-execution recheck share this one
// function as the single authoritative admission decision.
func Admits(repo config.Repo, is Issue) bool {
	if repo.RequiredLabel != "" && !hasLabel(is.Labels, repo.RequiredLabel) {
		return false
	}
	for _, want := range [...]string{IgnoreLabel, "clickvibe:ignored", "draft", "wontfix", "question"} {
		if hasLabel(is.Labels, want) {
			return false
		}
	}

	title := strings.ToLower(is.Title)
	return !strings.HasPrefix(title, "[wip]") && !strings.HasPrefix(title, "[draft]")
}

func hasLabel(labels []string, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return false
	}
	for _, l := range labels {
		if strings.ToLower(strings.TrimSpace(l)) == want {
			return true
		}
	}
	return false
}
