// Package issue holds the neutral, normalized issue representation shared
// across discovery and execution phases.
package issue

import "time"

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
