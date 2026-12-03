package intake

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const maxIssueBodyBytes = 30000

var criterionPrefix = regexp.MustCompile(`(?i)^(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?(?:\[[ x]\](?:[ \t]+|$))?`)
var dependencyDirective = regexp.MustCompile(`(?im)^([ \t]*(?:[-*][ \t]+)?depends-on):`)

func validDraft(d *Draft) bool {
	if d == nil || strings.TrimSpace(d.Title) == "" || strings.TrimSpace(d.Goal) == "" ||
		len(acceptanceItems(d.AcceptanceCriteria)) == 0 {
		return false
	}
	for _, ref := range d.Dependencies {
		repo, number, ok := strings.Cut(strings.TrimSpace(ref), "#")
		id, err := strconv.Atoi(number)
		if !ok || err != nil || id <= 0 || strings.TrimLeft(number, "0123456789") != "" {
			return false
		}
		if repo != "" && !repoRe.MatchString(repo) {
			return false
		}
	}
	return true
}

func acceptanceItems(criteria string) []string {
	var items []string
	for line := range strings.SplitSeq(criteria, "\n") {
		item := strings.TrimSpace(criterionPrefix.ReplaceAllString(strings.TrimSpace(line), ""))
		if item != "" {
			items = append(items, item)
		}
	}
	return items
}

// buildIssueBody owns Markdown structure. The draft supplies the contents,
// and the same renderer handles legacy and current drafts.
func buildIssueBody(in *store.Intake, d *Draft) string {
	problem := strings.TrimSpace(d.ProblemEvidence)
	if problem == "" {
		problem = d.Background
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Problem & Evidence\n\n%s\n\n## Goal\n\n%s\n\n## Non-goals\n\n%s\n",
		draftProse(orUnknown(problem)), draftProse(strings.TrimSpace(d.Goal)), draftProse(orUnknown(d.NonGoals)))
	fmt.Fprintf(&b, "\n## Architecture & Technical Constraints\n\n- **Architecture impact**: %s\n", draftProse(orUnknown(d.ArchitectureImpact)))
	b.WriteString("\n## Acceptance Criteria\n\n")
	for _, item := range acceptanceItems(d.AcceptanceCriteria) {
		fmt.Fprintf(&b, "- [ ] %s\n", draftProse(item))
	}
	b.WriteString("\n## Dependencies\n\n")
	if len(d.Dependencies) == 0 {
		b.WriteString("- None\n")
	}
	seen := make(map[string]bool)
	for _, item := range d.Dependencies {
		ref := strings.TrimSpace(item)
		key := strings.ToLower(ref)
		if !seen[key] {
			fmt.Fprintf(&b, "- Depends-on: %s\n", ref)
			seen[key] = true
		}
	}
	fmt.Fprintf(&b, "\n> 本需求由飞书群提出人 `%s` 确认提交。\n", in.RequesterOpenID)
	return b.String()
}

// Keep scheduling directives quoted in prose from being applied by Daemon.
func draftProse(text string) string {
	text = dependencyDirective.ReplaceAllString(text, `${1}\:`)
	return strings.ReplaceAll(text, "<!-- clickvibe:ignore -->", "&lt;!-- clickvibe:ignore --&gt;")
}

func orUnknown(s string) string {
	if text := strings.TrimSpace(s); text != "" {
		return text
	}
	return "unknown"
}
