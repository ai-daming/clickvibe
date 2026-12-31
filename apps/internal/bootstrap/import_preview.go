// Preview derivation for the first-repository import (Issue #1028). The
// preview is derived live from the actual repository entry — target branch,
// adoption label, history scope, approval rules and existing checks — and
// the check suggestions come from the #1020 actual fixed-entry analysis
// (checkenv.Resolve over detected entry files): every suggestion carries its
// file provenance and is adopted only on the customer's explicit
// confirmation. Nothing here executes repository code; reads are bounded
// file reads and read-only Git queries through the run's verified Git.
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

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// defaultAdoptionLabel matches the Server entry's own default for new GitHub
// projects (cmd/clickvibe-server/main.go): a project without required_label
// and without all_new_issues gets "clickvibe".
const defaultAdoptionLabel = "clickvibe"

// fileReader adapts one checkout's files to checkenv.Reader: exact bounded
// reads of real files, never execution.
type fileReader string

func (dir fileReader) Read(_ context.Context, path string) (checkenv.File, error) {
	data, err := os.ReadFile(filepath.Join(string(dir), filepath.FromSlash(path)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return checkenv.File{}, checkenv.ErrNotFound
		}
		return checkenv.File{}, err
	}
	return checkenv.File{Data: data, Complete: true}, nil
}

// checkSuggestion is one evidence-backed check suggestion the customer may
// adopt. Facts keep their file provenance from the #1020 analysis.
type checkSuggestion struct {
	Argv   []string
	Facts  []string
	Origin string // the actual entry file the suggestion was detected in
}

// detectCheckSuggestions inspects the checkout's actual entry files and
// resolves each candidate entry through the #1020 fixed-entry analysis.
// Only declared, well-known entries are proposed; everything not covered is
// simply absent from the suggestions, never guessed.
func detectCheckSuggestions(ctx context.Context, checkout string) []checkSuggestion {
	var out []checkSuggestion
	if _, err := os.Stat(filepath.Join(checkout, "go.mod")); err == nil {
		sug := resolveSuggestion(ctx, checkout, []string{"go", "test", "./..."})
		sug.Origin = "go.mod"
		out = append(out, sug)
	}
	if argv, ok := packageJSONTestEntry(checkout); ok {
		sug := resolveSuggestion(ctx, checkout, argv)
		sug.Origin = "package.json scripts.test"
		out = append(out, sug)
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

// resolveSuggestion runs the #1020 analysis over one candidate entry and
// renders the declared facts with their file provenance.
func resolveSuggestion(ctx context.Context, checkout string, argv []string) checkSuggestion {
	sug := checkSuggestion{Argv: argv}
	snap := checkenv.Resolve(ctx, fileReader(checkout), []checkenv.Entry{{Index: 0, Argv: argv, Dir: "."}})
	for _, f := range snap.StepFacts(0) {
		origin := "the entry itself"
		if f.Origin.File != "" {
			origin = f.Origin.File
		}
		sug.Facts = append(sug.Facts, fmt.Sprintf("%s %s (from %s)", f.Tool, f.Constraint, origin))
	}
	for _, u := range snap.Unknowns {
		if u.Origin.Entry != 0 {
			continue
		}
		sug.Facts = append(sug.Facts, fmt.Sprintf("%s: unknown (%s)", u.Tool, u.Cause))
	}
	return sug
}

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
			for _, f := range s.Facts {
				fmt.Fprintf(&b, "        %s\n", f)
			}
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
