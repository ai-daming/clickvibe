// Preview derivation for the first-repository import (Issue #1028). The
// preview is derived live from the actual repository entry — target branch,
// adoption label, history scope, approval rules and existing checks — and
// the check suggestions come from explicit supported entry manifests
// (go.mod, package.json scripts.test). Static toolchain-guessing is
// retired (#1222): a suggestion names only the check command and the
// manifest it was detected in — never a runtime version requirement. The
// runtime environment is judged and provisioned at claim and check time
// from the same manifests and the trusted toolchain configuration.
// Nothing here executes repository code; reads are bounded file reads and
// read-only Git queries through the run's verified Git.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// defaultAdoptionLabel matches the Server entry's own default for new GitHub
// projects (cmd/clickvibe-server/main.go): a project without required_label
// and without all_new_issues gets "clickvibe".
const defaultAdoptionLabel = "clickvibe"

// checkSuggestion is one evidence-backed check suggestion the customer may
// adopt. Origin names the explicit manifest the entry was detected in; no
// runtime requirement is claimed (#1222).
type checkSuggestion struct {
	Argv   []string
	Origin string // the actual entry file the suggestion was detected in
}

// detectCheckSuggestions inspects the checkout's explicit supported entry
// manifests. Only declared, well-known entries are proposed; everything
// not covered is simply absent from the suggestions, never guessed.
func detectCheckSuggestions(ctx context.Context, checkout string) []checkSuggestion {
	var out []checkSuggestion
	if _, err := os.Stat(filepath.Join(checkout, "go.mod")); err == nil {
		out = append(out, checkSuggestion{Argv: []string{"go", "test", "./..."}, Origin: "go.mod"})
	}
	if argv, ok := packageJSONTestEntry(checkout); ok {
		out = append(out, checkSuggestion{Argv: argv, Origin: "package.json scripts.test"})
	}
	return out
}

// packageJSONTestEntry reports the npm test entry when package.json declares
// a non-empty scripts.test.
func packageJSONTestEntry(checkout string) ([]string, bool) {
	data, err := os.ReadFile(filepath.Join(checkout, "package.json"))
	if err != nil {
		return nil, false
	}
	var doc struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Scripts["test"] == "" {
		return nil, false
	}
	return []string{"npm", "test"}, true
}

// resolveSuggestion ran the #1020 analysis over one candidate entry; the
// fact/unknown claims it carried retired with the static guessing (#1222).

// derivePreview builds the full preview the customer confirms: target
// branch, adoption label, history scope, approval rules, existing checks
// (always empty for a new project — an existing project never reaches this
// path) and the evidence-backed check suggestions.
func derivePreview(ctx context.Context, gitDir string, cand importCandidate, dataDir string, out io.Writer) (importPreview, *StepResult) {
	preview := importPreview{
		name:     cand.name,
		kind:     cand.kind,
		checkout: cand.entry.checkout,
		repo:     cand.repo,
	}
	if cand.kind == "github" {
		preview.label = defaultAdoptionLabel
	}

	// Target branch: the checkout's actual branch the deliveries base on.
	base, err := deriveBaseBranch(ctx, gitDir, cand)
	if err != nil {
		hint := "check out the branch deliveries should base on in the checkout, then re-run this entry"
		if cand.kind == "github" {
			hint = "run `git fetch origin` and `git remote set-head origin -a` in the checkout, then re-run this entry"
		}
		return importPreview{}, &StepResult{Status: StatusFailed,
			Detail:       "the target branch could not be determined: " + err.Error(),
			RecoveryHint: hint}
	}
	preview.base = base

	// History scope: an enrollment boundary already recorded for this exact
	// repository identity is recognized and shown; it is never rewritten.
	preview.enrolledAt = recognizedBoundary(dataDir, cand.name, cand.entry.checkout, cand.repo)
	if preview.enrolledAt == "" {
		fmt.Fprintln(out, "\nNo existing adoption boundary was found for this repository; confirming the import records the boundary at the confirmation instant and issues created before it stay historical.")
	}

	// Check suggestions from the actual entry files (#1020).
	preview.suggested = detectCheckSuggestions(ctx, cand.entry.checkout)
	return preview, nil
}

// deriveBaseBranch reads the checkout's actual branch: the checked-out
// branch for a local project, the origin default branch for GitHub.
//
// For GitHub the short branch name (e.g. "main") is required: the Server's
// Github Host.Base fetches "refs/heads/<base>", so a remote-tracking ref
// like "refs/remotes/origin/main" written here would make every claim fail.
// The checked-out local branch never establishes the remote default — a
// missing or unusable refs/remotes/origin/HEAD is a reported failure.
func deriveBaseBranch(ctx context.Context, gitDir string, cand importCandidate) (string, error) {
	if cand.kind == "github" {
		originHEAD, err := accessCommand(ctx, gitDir, "git", "-C", cand.entry.checkout,
			"symbolic-ref", "refs/remotes/origin/HEAD")
		if err != nil {
			return "", errors.New("the checkout's origin default branch could not be resolved (no usable refs/remotes/origin/HEAD)")
		}
		short, ok := strings.CutPrefix(strings.TrimSpace(originHEAD), "refs/remotes/origin/")
		if !ok || short == "" || strings.HasPrefix(short, "-") {
			return "", fmt.Errorf("the origin default branch reference %q is not a usable remote branch name", strings.TrimSpace(originHEAD))
		}
		if _, err := accessCommand(ctx, gitDir, "git", "check-ref-format", "refs/heads/"+short); err != nil {
			return "", fmt.Errorf("the origin default branch name %q is not a valid Git branch reference", short)
		}
		// symbolic-ref alone also succeeds on a dangling origin/HEAD — one
		// pointing at a remote-tracking ref that no longer exists — so the
		// target must resolve, or the default stays unresolved.
		if _, err := accessCommand(ctx, gitDir, "git", "-C", cand.entry.checkout,
			"rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+short); err != nil {
			return "", fmt.Errorf("the origin default branch reference points at refs/remotes/origin/%s, which does not exist in the checkout", short)
		}
		return short, nil
	}
	ref := "HEAD"
	branch, err := accessCommand(ctx, gitDir, "git", "-C", cand.entry.checkout, "symbolic-ref", "--short", ref)
	if err != nil {
		return "", errors.New("the checkout is in detached-HEAD state or has no branch")
	}
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "-") {
		return "", errors.New("the checked-out branch name is not usable as a target branch")
	}
	if _, err := accessCommand(ctx, gitDir, "git", "check-ref-format", "refs/heads/"+branch); err != nil {
		return "", errors.New("the checked-out branch name is not a valid Git branch reference")
	}
	return branch, nil
}

// importPreview is everything the customer confirms before registration.
type importPreview struct {
	name       string
	kind       string
	checkout   string
	repo       string // GitHub owner/name; empty for local
	base       string
	label      string // adoption label; empty means no label filter
	enrolledAt string // existing adoption boundary recognized from disk; empty means none
	// trial is the single-trial takeover: the named issue is the only one
	// created before the confirmation instant that the runtime takes over;
	// it stays the exact confirmed scope forever — closing it never widens
	// the scope, and no other historical issue is ever admitted. It never
	// sets the project's manual (branch-wide human merge approval) rule.
	trial     bool
	trialID   string
	checks    [][]string
	suggested []checkSuggestion
}

// render writes the preview the customer confirms.
func (p importPreview) render(out io.Writer) {
	var b strings.Builder
	fmt.Fprintf(&b, "\nFirst repository import preview\n")
	fmt.Fprintf(&b, "  project name:    %s\n", p.name)
	fmt.Fprintf(&b, "  hosting:         %s\n", p.kind)
	if p.repo != "" {
		fmt.Fprintf(&b, "  repository:      %s\n", p.repo)
	}
	fmt.Fprintf(&b, "  checkout:        %s\n", p.checkout)
	fmt.Fprintf(&b, "  target branch:   %s\n", p.base)
	if p.label != "" {
		fmt.Fprintf(&b, "  adoption label:  %s (only issues carrying this label are claimed)\n", p.label)
	} else {
		fmt.Fprintf(&b, "  adoption scope:  issues admitted by the project's own rules\n")
	}
	if p.enrolledAt != "" {
		fmt.Fprintf(&b, "  history scope:   issues created before %s are historical and are not taken over; the existing boundary is kept unchanged\n", p.enrolledAt)
	} else {
		fmt.Fprintf(&b, "  history scope:   issues created before your confirmation are historical and are not taken over\n")
	}
	if p.trial {
		fmt.Fprintf(&b, "  trial scope:     issue %s is the only issue created before your confirmation that is taken over; it keeps the same label, dependency and approval rules, and the confirmed scope never widens when it closes\n", p.trialID)
	}
	if len(p.checks) > 0 {
		fmt.Fprintf(&b, "  existing checks: %s (kept unchanged)\n", renderArgvList(p.checks))
	} else {
		fmt.Fprintf(&b, "  existing checks: none\n")
	}
	if len(p.suggested) > 0 {
		fmt.Fprintf(&b, "  check suggestions (adopted only if you confirm below):\n")
		for _, s := range p.suggested {
			fmt.Fprintf(&b, "    - %s (detected from %s)\n", strings.Join(s.Argv, " "), s.Origin)
		}
	}
	fmt.Fprintf(&b, "  approval rules:  independent review, delivery gates and protected paths keep the project defaults; no branch-wide manual merge approval is added\n")
	fmt.Fprintln(out, b.String())
}

func renderArgvList(checks [][]string) string {
	parts := make([]string, 0, len(checks))
	for _, argv := range checks {
		parts = append(parts, strings.Join(argv, " "))
	}
	return strings.Join(parts, "; ")
}

// project materializes the confirmed preview as the server.json entry.
func (pv importPreview) project() protocol.Project {
	pr := protocol.Project{
		Name:   pv.name,
		Kind:   pv.kind,
		Path:   pv.checkout,
		Repo:   pv.repo,
		Base:   pv.base,
		Checks: pv.checks,
	}
	if pv.label != "" {
		pr.RequiredLabel = pv.label
	}
	return pr
}
