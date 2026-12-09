package intakeagent

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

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

// buildIssueBody renders drafts and optionally prepends server-owned metadata.
func BuildIssueBody(d *Draft, overrideBranch string) string {
	var b strings.Builder
	if overrideBranch != "" {
		fmt.Fprintf(&b, "Base Branch: %s\n\n", overrideBranch)
	}
	problem := strings.TrimSpace(d.ProblemEvidence)
	if problem == "" {
		problem = d.Background
	}
	fmt.Fprintf(&b, "## Problem & Evidence\n\n%s\n\n## Goal\n\n%s\n\n## Non-goals\n\n%s\n",
		draftProse(orUnknown(problem)), draftProse(strings.TrimSpace(d.Goal)), draftProse(orUnknown(d.NonGoals)))
	fmt.Fprintf(&b, "\n## Architecture & Technical Constraints\n\n- **Architecture impact**: %s\n", draftProse(orUnknown(d.ArchitectureImpact)))
	// Verified checkup findings render with the contract's section labels,
	// one single-line bullet per item; absent for legacy drafts.
	if items := draftListItems(d.DesignModuleAnchors); len(items) > 0 {
		b.WriteString("- **Design / Module Anchors**:\n")
		for _, item := range items {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
	if items := draftListItems(d.TechnicalConstraints); len(items) > 0 {
		b.WriteString("- **Invariants**:\n")
		for _, item := range items {
			fmt.Fprintf(&b, "  - %s\n", item)
		}
	}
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
	return b.String()
}

// Match the whitespace Daemon trims before recognizing a metadata label.
var baseBranchProseLabel = regexp.MustCompile(`(?im)^([\p{Z}\t\v\f\r\x{85}]*base)[ \t]+(branch)\b`)

// Escape scheduling directives in prose. Comment delimiters are escaped so
// stripping a comment cannot expose or reconstruct a Base Branch label.
func draftProse(text string) string {
	text = dependencyDirective.ReplaceAllString(text, `${1}\:`)
	text = strings.ReplaceAll(text, "<!--", "&lt;!--")
	text = strings.ReplaceAll(text, "-->", "--&gt;")
	return baseBranchProseLabel.ReplaceAllString(text, `${1}&#32;${2}`)
}

// draftListItems renders structured checkup items (anchors/constraints) as
// safely formatted single-line bullets: blank entries are dropped, control
// characters (including newlines) collapse to spaces so an item can never
// break out of its bullet, and the existing prose safety keeps quoted
// scheduling directives inert.
func draftListItems(items []string) []string {
	var out []string
	for _, item := range items {
		var b strings.Builder
		for _, r := range strings.TrimSpace(item) {
			if r < 0x20 || r == 0x7f {
				b.WriteByte(' ')
				continue
			}
			b.WriteRune(r)
		}
		if safe := strings.TrimSpace(draftProse(b.String())); safe != "" {
			out = append(out, safe)
		}
	}
	return out
}

func orUnknown(s string) string {
	if text := strings.TrimSpace(s); text != "" {
		return text
	}
	return "unknown"
}
