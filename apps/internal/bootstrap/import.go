// First-repository import for the post-ready phase of the standalone
// initialization entry (Issue #1028). importEntry runs after the pre-ready
// run and the authorization phase are ready: the repository is already
// customer-selected and its read/pull access was verified (#1026). This step
// re-derives every fact live, previews the adoption scope, registers the
// confirmed project into server.json atomically, and never executes
// repository code or adopts a suggestion without the customer's explicit
// confirmation.
//
// Invariants:
//   - An already configured project is recognized and reused exactly as-is:
//     its branch, label, checks and approval rules are never broadened, its
//     enrollment boundary (the enrolled-<hash> marker in the data directory)
//     is never rewritten, and re-entering needs no second confirmation.
//   - Registration is one atomic read-modify-write of server.json (temporary
//     file + rename); an interrupted run leaves the file unchanged and a
//     repeated run recognizes the persisted import instead of duplicating it.
//   - The project name stays free of collisions; no second Server writer is
//     introduced here — the Server's own data-directory lock owns that.
//   - A check suggestion from the #1020 analysis is adopted only after the
//     customer confirms it; declining keeps the checks exactly as they were.
package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// importEntry is the import phase of the post-ready sequence. repository is
// the customer-selected location (an absolute local checkout path, or a
// GitHub owner/name or URL) whose read/pull access the authorization step
// verified (#1026); a changed selection is re-verified here before anything
// is previewed or registered.
func importEntry(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult {
	if err := ctx.Err(); err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the first-repository import was interrupted before an answer",
			RecoveryHint: "re-run this entry; completed stages are re-derived from disk and skipped"}
	}
	if term == nil || pctx == nil || pctx.Bootstrap == nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the import step has no interactive console or install context",
			RecoveryHint: "re-run this entry"}
	}

	// Inspect: the server.json this entry's configuration step prepared (or
	// recognized) is the only thing this step reads and later updates.
	serverPath := pctx.ServerConfigPath()
	cfg, err := servercfg.Load(serverPath)
	if err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the existing server.json is kept unchanged but is not usable as-is: " + err.Error(),
			RecoveryHint: "fix the server.json problem described above, then re-run this entry; this entry never replaces an existing configuration silently"}
	}

	gitDir := verifiedBinDir(pctx.Results, CompGit)
	if gitDir == "" {
		return StepResult{Status: StatusFailed,
			Detail:       "no verified Git tool exists in this run's component results; the repository cannot be validated",
			RecoveryHint: "re-run this entry so the Git component is verified, then the import step can run"}
	}

	entry, res := resolveRepoEntry(ctx, gitDir, repository)
	if res != nil {
		return *res
	}
	cand, res := classifyCheckout(ctx, gitDir, entry)
	if res != nil {
		return *res
	}

	// A project already configured for this repository is recognized as-is:
	// no second import, no broadened adoption scope, no reset boundary.
	if pr, ok := matchExistingProject(&cfg, cand); ok {
		boundary := recognizedBoundary(cfg.DataDir, pr.Name, pr.Path, pr.Repo)
		fmt.Fprintf(term.Out, "\nThe repository is already configured as project %s; its branch, label, checks and approval rules are kept unchanged.%s\n", pr.Name, boundary)
		return StepResult{Status: StatusReady, Project: pr.Name,
			Detail: "existing project recognized; adoption scope and enrollment boundary kept unchanged"}
	}

	preview, res := derivePreview(ctx, gitDir, cand, cfg.DataDir, term.Out)
	if res != nil {
		return *res
	}
	if nameCollision(&cfg, cand) {
		return StepResult{Status: StatusFailed,
			Detail:       "a configured project already uses the name " + cand.name + " for a different repository",
			RecoveryHint: "check the existing server.json project of that name; this entry never replaces or renames an existing project"}
	}

	// Preview, then one explicit confirmation. Nothing is written before it.
	preview.render(term.Out)
	trial, err := term.confirm("Take over through a single trial issue first?", false)
	if err != nil {
		if errors.Is(err, ErrCancelled) {
			return StepResult{Status: StatusFailed,
				Detail:       "the import was cancelled before confirmation; nothing was changed",
				RecoveryHint: "re-run this entry to preview the repository again"}
		}
		return StepResult{Status: StatusFailed, Detail: "reading the trial-limit answer failed: " + err.Error(),
			RecoveryHint: "check the console input, then re-run this entry"}
	}
	if trial {
		locator, err := term.ask("Trial issue (number, URL or issue ID; create it in the repository first):")
		if err != nil {
			if errors.Is(err, ErrCancelled) {
				return StepResult{Status: StatusFailed,
					Detail:       "the import was cancelled before confirmation; nothing was changed",
					RecoveryHint: "re-run this entry to preview the repository again"}
			}
			return StepResult{Status: StatusFailed, Detail: "reading the trial issue failed: " + err.Error(),
				RecoveryHint: "check the console input, then re-run this entry"}
		}
		ghDir := verifiedBinDir(pctx.Results, CompHostingTool)
		issue, res := resolveTrialIssue(ctx, gitDir, ghDir, cfg.DataDir, cand, preview.base, preview.label, locator)
		if res != nil {
			return *res
		}
		preview.trial, preview.trialID = true, issue.ID
		fmt.Fprintf(term.Out, "Trial issue %s (%s) verified; it is the only pre-confirmation issue taken over, and the confirmed scope never widens when it closes.\n", issue.ID, issue.Title)
	}
	// Each #1020 suggestion is adopted only on its own explicit confirmation;
	// declining one never removes or reorders another, and the configured
	// checks (none for a new project) are preserved either way.
	for _, s := range preview.suggested {
		adopt, err := term.confirm(fmt.Sprintf("Adopt the suggested check `%s`?", strings.Join(s.Argv, " ")), false)
		if err != nil {
			if errors.Is(err, ErrCancelled) {
				return StepResult{Status: StatusFailed,
					Detail:       "the import was cancelled before confirmation; nothing was changed",
					RecoveryHint: "re-run this entry to preview the repository again"}
			}
			return StepResult{Status: StatusFailed, Detail: "reading the check-suggestion answer failed: " + err.Error(),
				RecoveryHint: "check the console input, then re-run this entry"}
		}
		if adopt {
			preview.checks = append(preview.checks, s.Argv)
		}
	}
	ok, err := term.confirm("Adopt this project with exactly the scope above?", false)
	if err != nil {
		if errors.Is(err, ErrCancelled) {
			return StepResult{Status: StatusFailed,
				Detail:       "the import was cancelled before confirmation; nothing was changed",
				RecoveryHint: "re-run this entry to preview the repository again"}
		}
		return StepResult{Status: StatusFailed, Detail: "reading the confirmation failed: " + err.Error(),
			RecoveryHint: "check the console input, then re-run this entry"}
	}
	if !ok {
		return StepResult{Status: StatusMissing,
			Detail:       "the previewed adoption scope was not confirmed; nothing was changed",
			RecoveryHint: "re-run this entry to preview the repository again, adjust the repository or its configuration, then confirm"}
	}
	return registerProject(ctx, serverPath, gitDir, preview, time.Now().UTC())
}

// repoEntry is one validated repository location for import: the absolute
// checkout path, which must be the repository root itself.
type repoEntry struct {
	checkout string
}

// resolveRepoEntry re-validates the customer-selected repository locator.
// The locator must be the absolute path of the repository root this
// installation works in: #1026 verified read/pull through that checkout and
// the Server works in it, so a bare GitHub owner/name cannot be imported
// here. No network probe runs — access was verified by the authorization
// step; this re-establishes only the local facts the preview and the
// persisted entry derive from.
func resolveRepoEntry(ctx context.Context, gitDir, repository string) (repoEntry, *StepResult) {
	repository = strings.TrimSpace(repository)
	if repository == "" {
		return repoEntry{}, &StepResult{Status: StatusMissing,
			Detail:       "no repository was named for the first import",
			RecoveryHint: "re-run this entry and give the repository root (the absolute local checkout path this installation works in)"}
	}
	if !filepath.IsAbs(repository) || strings.HasPrefix(filepath.Clean(repository), "-") {
		return repoEntry{}, &StepResult{Status: StatusMissing,
			Detail:       "the repository locator is not an absolute local checkout path; a GitHub owner/name alone cannot be imported because the Server works in a checkout",
			RecoveryHint: "name the local checkout whose origin points at the repository, then re-run this entry"}
	}
	checkout := filepath.Clean(repository)
	if err := verifyRepoRoot(ctx, gitDir, checkout); err != nil {
		return repoEntry{}, &StepResult{Status: StatusFailed,
			Detail:       "the named repository could not be used: " + err.Error(),
			RecoveryHint: "give the repository root itself as the repository input, then re-run this entry"}
	}
	return repoEntry{checkout: checkout}, nil
}

// importCandidate is the repository as it would be configured, before the
// customer confirms: hosting kind, GitHub owner/name (empty for local) and
// the derived project name.
type importCandidate struct {
	entry repoEntry
	kind  string // "local" or "github"
	repo  string // GitHub owner/name; empty for local
	name  string
}

// classifyCheckout derives the hosting kind from the checkout's actual
// origin: an origin naming a GitHub owner/repository makes the candidate a
// github project (mirroring the Server entry's own origin checks); any
// other origin, or none, stays local. The derived project name is the
// checkout's base name, which must be a valid project name.
func classifyCheckout(ctx context.Context, gitDir string, entry repoEntry) (importCandidate, *StepResult) {
	cand := importCandidate{entry: entry, kind: "local", name: filepath.Base(entry.checkout)}
	if cand.name == "" || cand.name == "." || cand.name == ".." || filepath.Base(cand.name) != cand.name || strings.HasPrefix(cand.name, "-") {
		return importCandidate{}, &StepResult{Status: StatusFailed,
			Detail:       "the checkout's base name cannot be used as a project name",
			RecoveryHint: "use a checkout directory whose base name is a plain project name, then re-run this entry"}
	}
	if raw, err := accessCommand(ctx, gitDir, "git", "-C", entry.checkout, "remote", "get-url", "origin"); err == nil {
		if owner, name, e := hostedOriginOwnerName(strings.TrimSpace(raw)); e == nil {
			cand.kind = "github"
			cand.repo = owner + "/" + name
		}
	}
	return cand, nil
}

// matchExistingProject reports the configured project this import would
// otherwise create, matched by GitHub owner/name or by the checkout path
// (symlink-resolved the way the Server entry resolves paths). A different
// project holding the same name is a collision, not a match.
func matchExistingProject(cfg *servercfg.Config, cand importCandidate) (p.Project, bool) {
	want := evalPath(cand.entry.checkout)
	for _, pr := range cfg.Projects {
		if pr.Name == cand.name {
			// Same name: a match only when it is genuinely this repository;
			// otherwise the name is taken and registration must not clobber.
			if sameRepository(pr, cand, want) {
				return pr, true
			}
			continue
		}
	}
	for _, pr := range cfg.Projects {
		if sameRepository(pr, cand, want) {
			return pr, true
		}
	}
	return p.Project{}, false
}

// nameCollision reports whether some configured project already holds the
// derived name with a different repository.
func nameCollision(cfg *servercfg.Config, cand importCandidate) bool {
	want := evalPath(cand.entry.checkout)
	for _, pr := range cfg.Projects {
		if pr.Name == cand.name && !sameRepository(pr, cand, want) {
			return true
		}
	}
	return false
}

// sameRepository reports whether the configured project is this repository:
// the same GitHub owner/name, or the same resolved checkout path.
func sameRepository(pr p.Project, cand importCandidate, want string) bool {
	if pr.Kind == "github" && cand.repo != "" && strings.EqualFold(strings.TrimSpace(pr.Repo), cand.repo) {
		return true
	}
	return want != "" && evalPath(pr.Path) == want
}

// evalPath resolves symlinks for repository identity comparison; an
// unresolvable path compares unresolved, like the Server entry's
// unique-path check does before EvalSymlinks.
func evalPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// recognizedBoundary renders the enrollment boundary already recorded on
// disk for this repository identity. It is display-only and is never
// rewritten by this entry.
func recognizedBoundary(dataDir, name, path, repo string) string {
	data, err := os.ReadFile(filepath.Join(dataDir, "enrolled-"+enrollmentHash(name, path, repo)))
	if err != nil {
		return ""
	}
	var m struct {
		At time.Time `json:"enrolled_at"`
	}
	if json.Unmarshal(data, &m) != nil || m.At.IsZero() {
		return ""
	}
	return " Issues created before " + m.At.UTC().Format(time.RFC3339) + " stay historical and are not taken over."
}

// enrollmentHash matches the Server's own marker identity
// (internal/server/project.go hash of name, path, repo) so this entry reads
// exactly the markers the Server writes.
func enrollmentHash(name, path, repo string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{name, path, repo}, "\x00")))
	return hex.EncodeToString(sum[:])
}
