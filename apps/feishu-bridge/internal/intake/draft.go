package intake

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const maxIssueBodyBytes = 30000

// canonicalAssetURLLen is the exact byte length of every canonical
// user-attachments asset URL (https scheme, github.com host, assets
// collection, 36-byte lowercase UUID), so a pending upload can reserve its
// final body space before dispatch.
const canonicalAssetURLLen = len("https://github.com/user-attachments/assets/") + 36

// attachmentsSectionHeader opens the rendered Attachments section.
const attachmentsSectionHeader = "\n## Attachments\n\n"

// issueAttachment is one trusted image to render into an issue body's
// Attachments section. The URL must already have passed
// validateAttachmentURL at the trust boundary; it is embedded verbatim.
type issueAttachment struct {
	Name string
	URL  string
}

// canonicalAssetURLPlaceholder reserves the exact space of the asset URL a
// pending upload will receive, for pre-dispatch body-size accounting.
func canonicalAssetURLPlaceholder() string { return strings.Repeat("x", canonicalAssetURLLen) }

// markdownImageAlt escapes a file name for safe use as Markdown image alt
// text: control characters (including newlines) become spaces and Markdown
// bracket markup is backslash-escaped, so a hostile file name can never
// break out of the image syntax.
func markdownImageAlt(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte(' ')
		case r == '[', r == ']', r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// attachmentLine renders one complete Markdown image with the escaped file
// name as alt text and the trusted asset URL as target.
func attachmentLine(a issueAttachment) string {
	return "![" + markdownImageAlt(a.Name) + "](" + a.URL + ")\n"
}

// renderAttachmentsSection renders the complete Attachments section for the
// given images; empty input renders nothing.
func renderAttachmentsSection(imgs []issueAttachment) string {
	if len(imgs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(attachmentsSectionHeader)
	for _, a := range imgs {
		b.WriteString(attachmentLine(a))
	}
	return b.String()
}

// attachmentsSectionLen is the exact byte size renderAttachmentsSection
// would produce, without building it.
func attachmentsSectionLen(imgs []issueAttachment) int {
	n := len(attachmentsSectionHeader)
	for _, a := range imgs {
		n += attachmentLineLen(a)
	}
	return n
}

// attachmentLineLen is the exact byte size attachmentLine produces.
func attachmentLineLen(a issueAttachment) int {
	return len("![") + len(markdownImageAlt(a.Name)) + len("](") + len(a.URL) + len(")\n")
}

// attachmentLineFits reports whether next can still be appended to the
// rendered images against a base body of baseLen bytes without exceeding
// maxIssueBodyBytes.
func attachmentLineFits(baseLen int, rendered []issueAttachment, next issueAttachment) bool {
	return baseLen+attachmentsSectionLen(rendered)+attachmentLineLen(next) <= maxIssueBodyBytes
}

// appendAttachmentsSection appends the complete Attachments section for the
// given trusted images to an issue body.
func appendAttachmentsSection(body string, imgs []issueAttachment) string {
	return body + renderAttachmentsSection(imgs)
}

var criterionPrefix = regexp.MustCompile(`(?i)^(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?(?:\[[ x]\](?:[ \t]+|$))?`)

// contractProse renders full-contract prose (External I/O & Failure
// Contract, Contract & Compatibility, Verification): credential-shaped
// samples the read-only checkup may have quoted from the repository are
// redacted first, then the shared scheduling-directive escaping applies, so
// neither secrets nor scheduling markers can reach the issue body.
func contractProse(text string) string {
	return draftProse(SanitizeSecretsKeepLinks(strings.TrimSpace(text)))
}

var dependencyDirective = regexp.MustCompile(`(?im)^([ \t]*(?:[-*][ \t]+)?depends-on):`)

// fullContract reports whether the draft's graded contract requires the
// complete engineering sections (External I/O & Failure Contract, Contract
// & Compatibility, Verification): whenever an architecture impact is
// declared and it is not explicitly "none". An absent impact (legacy
// drafts) stays light; unknown facts render as explicit "None"/"unknown"
// placeholders instead of invented content.
func fullContract(d *Draft) bool {
	impact := strings.ToLower(strings.TrimSpace(d.ArchitectureImpact))
	return impact != "" && impact != "none"
}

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
func buildIssueBody(in *store.Intake, d *Draft, overrideBranch ...string) string {
	var b strings.Builder
	if len(overrideBranch) > 0 && overrideBranch[0] != "" {
		fmt.Fprintf(&b, "Base Branch: %s\n\n", overrideBranch[0])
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
	full := fullContract(d)
	if txt := strings.TrimSpace(d.ExternalIOFailureContract); txt != "" || full {
		fmt.Fprintf(&b, "- **External I/O & Failure Contract**: %s\n", contractProse(orNone(txt)))
	}
	if txt := strings.TrimSpace(d.ContractCompatibility); txt != "" || full {
		fmt.Fprintf(&b, "- **Contract & Compatibility**: %s\n", contractProse(orNone(txt)))
	}
	b.WriteString("\n## Acceptance Criteria\n\n")
	for _, item := range acceptanceItems(d.AcceptanceCriteria) {
		fmt.Fprintf(&b, "- [ ] %s\n", draftProse(item))
	}
	if txt := strings.TrimSpace(d.Verification); txt != "" || full {
		fmt.Fprintf(&b, "\n## Verification\n\n%s\n", contractProse(orUnknown(txt)))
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
// break out of its bullet, credential-shaped samples quoted from the
// repository are redacted, and the existing prose safety keeps quoted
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
		if safe := strings.TrimSpace(draftProse(SanitizeSecretsKeepLinks(b.String()))); safe != "" {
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

func orNone(s string) string {
	if text := strings.TrimSpace(s); text != "" {
		return text
	}
	return "None"
}
