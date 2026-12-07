package maintenance

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Playbook describes a built-in catalog entry.
type Playbook struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// Request selects a built-in playbook for one engineer-selected module, path,
// or bounded subsystem. The caller checks repository membership and authorization.
//
// Repo must be an owner/repo name of at most 140 bytes. TargetScope and each
// optional item must be non-empty, single-line UTF-8. TargetScope allows up to
// 200 bytes, and each optional array allows up to 10 items of 500 bytes each.
// These limits apply before trimming surrounding spaces from scope and items.
// Playbook IDs are exact and case-sensitive.
type Request struct {
	Repo             string   `json:"repo"`
	PlaybookID       string   `json:"playbook_id"`
	TargetScope      string   `json:"target_scope"`
	NonGoals         []string `json:"non_goals,omitempty"`
	ExtraConstraints []string `json:"extra_constraints,omitempty"`
}

// Draft is an Issue title and Markdown body ready for caller review.
type Draft struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

const (
	maxRepoBytes   = 140
	maxScopeBytes  = 200
	maxOptionItems = 10
	maxOptionBytes = 500

	// Byte caps also bound Unicode code point and UTF-16 code unit counts.
	maxTitleBytes = 256
	maxBodyBytes  = 65536

	optOutMarker = "<!-- clickvibe:ignore -->"
)

var repoName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?/[A-Za-z0-9_.-]+$`)

type playbookTemplate struct {
	Playbook
	problem      string
	goal         string
	criteria     []string
	verification string
}

var catalog = [...]playbookTemplate{
	{
		Playbook: Playbook{
			ID:          "prune-code",
			Title:       "Prune redundant code",
			Description: "Target a 30%–50% reduction in scoped code while preserving behavior.",
		},
		problem: "Redundancy and its extent are unknown. Establish a baseline and identify candidate redundant paths by file or symbol, with evidence of their callers or equivalent behavior.",
		goal:    "Target a 30%–50% reduction in scoped source LOC by removing redundant code while preserving observable behavior.",
		criteria: []string{
			"Record the baseline and final revisions, exact file selection and exclusions, before/after LOC, and the calculated percentage using the same scope and counting method. Explain any shortfall with evidence.",
			"Link each substantive deletion to evidence of redundancy and show passing behavior tests for affected entry points on both revisions.",
			"Exclude formatting-only, file moves, and code shifted outside the scope from claimed deletions. Keep behavior tests and avoid padding the metric.",
		},
		verification: "Record the exact LOC command or a reproducible count procedure, with its inputs and results at both revisions. Record the scoped behavior-test commands and outputs.",
	},
	{
		Playbook: Playbook{
			ID:          "bugs-to-proptests",
			Title:       "Turn bug fixes into property tests",
			Description: "Trace recent fixes to executable regression properties.",
		},
		problem: "Recent fixes and gaps in regression coverage are unknown. Inspect the selected scope's history and cite the candidate fixes and the failures they addressed.",
		goal:    "Turn recent in-scope bug fixes into property or fuzz tests with traceable regression cases.",
		criteria: []string{
			"Add property or fuzz tests for the selected fixes. Record the revisions or PRs examined and map each selected fix to the input, property, and test that cover its failure mode.",
			"Show each test failing on the pre-fix revision and passing on the fixed revision, or supply an equivalent failing case with its rationale and the passing fixed result.",
			"Keep a reproducible input or seed for each demonstrated failure and run the scoped test suite.",
		},
		verification: "Record the exact test commands, revisions, inputs or seeds, and observed failing and passing outputs.",
	},
	{
		Playbook: Playbook{
			ID:          "invariants-audit",
			Title:       "Audit invariants",
			Description: "State assumptions and substantiate invariants with proofs or reproducible counterexamples.",
		},
		problem: "Which invariants hold under the scope's actual inputs and state transitions is unknown. Locate candidate invariants in code or documentation and cite their sources.",
		goal:    "Audit the selected scope's invariants and document where they hold, fail, or remain unverified.",
		criteria: []string{
			"List each audited invariant, its source, the assumptions under which it is claimed, and the relevant entry points or transitions.",
			"Provide a proof tied to the implementation or a reproducible counterexample for each conclusion. Identify unresolved invariants and the evidence still needed.",
			"For each counterexample, record the inputs or starting state, the reproduction steps, and the expected and observed behavior.",
		},
		verification: "Record the revision and code references used for proofs, plus commands and outputs for executable checks or counterexamples.",
	},
	{
		Playbook: Playbook{
			ID:          "rules-audit",
			Title:       "Audit engineering rules",
			Description: "Trace written engineering rules to enforceable checks and evidence.",
		},
		problem: "Which written rules apply and whether they are enforced is unknown. Inventory the relevant AGENTS.md, rules, and documentation under or governing the requested scope.",
		goal:    "Trace applicable unstructured rules to existing checks and add executable tests, lints, or code checks for uncovered rules that can reasonably be automated within the requested scope.",
		criteria: []string{
			"Map each applicable rule to its document path and section, the behavior it governs, and its existing or added check. For each uncovered rule, add an executable test, lint, or code check if it can reasonably be automated within the requested scope. Document a gap only when automation is impractical within that scope, and cite evidence for why.",
			"For each claimed enforcement check, show a compliant case passing and a representative violation failing with the expected diagnostic.",
			"Record the normal enforcement entry point, such as the repository test command or CI check, and any remaining manual verification.",
		},
		verification: "Record the commands, fixtures, and outputs used to demonstrate acceptance and rejection by the scoped checks.",
	},
}

// List returns a fresh copy of the catalog in its built-in display order.
func List() []Playbook {
	playbooks := make([]Playbook, 0, len(catalog))
	for _, entry := range catalog {
		playbooks = append(playbooks, entry.Playbook)
	}
	return playbooks
}

// Render validates the request and produces a deterministic draft. Errors name
// the field to correct without quoting caller input.
func Render(req Request) (Draft, error) {
	_, name, _ := strings.Cut(req.Repo, "/")
	if len(req.Repo) > maxRepoBytes || !repoName.MatchString(req.Repo) || name == "." || name == ".." {
		return Draft{}, fmt.Errorf("repo must be an owner/repo name of at most %d bytes", maxRepoBytes)
	}
	for _, entry := range catalog {
		if req.PlaybookID == entry.ID {
			return entry.render(req)
		}
	}
	return Draft{}, fmt.Errorf("playbook_id must match an ID from the built-in catalog")
}

func (entry playbookTemplate) render(req Request) (Draft, error) {
	scope, err := validateText("target_scope", req.TargetScope, maxScopeBytes)
	if err != nil {
		return Draft{}, err
	}
	title := entry.Title + ": " + scope
	if len(title) > maxTitleBytes {
		return Draft{}, fmt.Errorf("shorten target_scope to fit the %d-byte Issue title limit", maxTitleBytes)
	}

	var body strings.Builder
	fmt.Fprintf(&body, "## Problem & Evidence\n- Requested scope: %s\n- %s\n\n", literal(scope), entry.problem)
	fmt.Fprintf(&body, "## Goal\n- %s\n\n", entry.goal)
	body.WriteString("## Non-goals\n- Changes outside the requested scope or unrelated cleanup.\n- Changes to documented behavior or compatibility guarantees.\n")
	if err := writeOptions(&body, "non_goals", "Requested non-goal", req.NonGoals); err != nil {
		return Draft{}, err
	}

	body.WriteString("\n## Architecture & Technical Constraints\n" +
		"- **Architecture impact**: unknown. Record the affected modules and contracts, or confirm no impact after inspecting the scope.\n" +
		"- **Design / Module Anchors**: Cite applicable design sections and code paths. Reuse existing interfaces and components where they support the change.\n" +
		"- **Invariants**: Preserve applicable engineering invariants and keep the change within the requested scope.\n" +
		"- **External I/O & Failure Contract**: If applicable, preserve lifecycle boundaries, retry only transient pure reads within existing bounds, and reconcile uncertain writes before replay.\n" +
		"- **Contract & Compatibility**: Preserve documented public behavior and compatibility for existing callers and data.\n")
	if err := writeOptions(&body, "extra_constraints", "Requested constraint", req.ExtraConstraints); err != nil {
		return Draft{}, err
	}

	body.WriteString("\n## Acceptance Criteria\n")
	for _, criterion := range entry.criteria {
		fmt.Fprintf(&body, "- [ ] %s\n", criterion)
	}
	body.WriteString("- [ ] **Failure Path (if applicable)**: For in-scope external interactions, pauses, or manual intervention, reproduce a failure and provide evidence that the user-visible diagnostic names the phase, includes a bounded, single-line, redacted cause, and offers only valid recovery actions for the current state and pending effect.\n")
	fmt.Fprintf(&body, "\n## Verification\n- %s\n\n## Dependencies\n- None\n", entry.verification)

	if body.Len() > maxBodyBytes {
		return Draft{}, fmt.Errorf("shorten non_goals or extra_constraints to fit the %d-byte Issue body limit", maxBodyBytes)
	}
	return Draft{Title: title, Body: body.String()}, nil
}

func validateText(field, value string, maxBytes int) (string, error) {
	if len(value) > maxBytes {
		return "", fmt.Errorf("%s must be at most %d UTF-8 bytes", field, maxBytes)
	}
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	}) {
		return "", fmt.Errorf("%s must be valid single-line UTF-8 without control characters", field)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s must not be empty", field)
	}
	// Admission checks the raw Issue body, including text inside code spans.
	if strings.Contains(strings.ToLower(value), optOutMarker) {
		return "", fmt.Errorf("%s must not contain the ClickVibe opt-out marker", field)
	}
	return value, nil
}

func writeOptions(body *strings.Builder, field, label string, options []string) error {
	if len(options) > maxOptionItems {
		return fmt.Errorf("%s must contain at most %d items", field, maxOptionItems)
	}
	for i, option := range options {
		value, err := validateText(fmt.Sprintf("%s[%d]", field, i), option, maxOptionBytes)
		if err != nil {
			return err
		}
		fmt.Fprintf(body, "- %s: %s\n", label, literal(value))
	}
	return nil
}

// literal is used after a fixed list label. Keeping each value on one line
// prevents it from adding Markdown blocks or raw Depends-on lines. A longer
// backtick fence preserves punctuation, including any literal backticks.
func literal(value string) string {
	longest, run := 0, 0
	for _, r := range value {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	return fence + " " + value + " " + fence
}
