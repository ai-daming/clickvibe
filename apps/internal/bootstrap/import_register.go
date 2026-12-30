// Atomic registration of the confirmed first project into server.json
// (Issue #1028). The confirmed scope is validated with the shared Server
// project validation, then published through one serialized read-modify-
// write: an exclusive lock file guards the document, the current document
// is compared against the confirmed identity and scope immediately before
// the write, and the file is published through the atomic write (temporary
// file + rename in the same directory). The confirmed history exclusion
// (enrollment marker) and the trial record are written into the data
// directory before the configuration changes, so a failure keeps either
// the previous configuration with the new boundary or everything unchanged.
package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// updateConfigJSON atomically replaces one configuration file with doc:
// the new document is written to a temporary file in the same directory
// and renamed over the target, so an interrupted run leaves either the
// previous document or the new one — never a partial write.
func updateConfigJSON(ctx context.Context, path string, doc any) error {
	return writeAtomicJSON(ctx, path, doc, 0o644)
}

// writeDataRecord atomically replaces one data-directory record with the
// Server's own record mode.
func writeDataRecord(ctx context.Context, path string, v any) error {
	return writeAtomicJSON(ctx, path, v, 0o600)
}

func writeAtomicJSON(ctx context.Context, path string, doc any, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	publish := func() error {
		if err := f.Chmod(mode); err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			return err
		}
		return f.Close()
	}
	if err := publish(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// registerDocument renders the updated configuration for publication. The
// deprecated #952 discussion flags are round-tripped only when the original
// document carried them: their type always marshals a placeholder value the
// loader would otherwise warn about as present.
func registerDocument(serverPath string, cfg servercfg.Config) (any, error) {
	var hadDeprecated struct{ Web, Feishu bool }
	if raw, err := os.ReadFile(serverPath); err == nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			_, hadDeprecated.Web = fields["web_discussion"]
			_, hadDeprecated.Feishu = fields["feishu_discussion"]
		}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if !hadDeprecated.Web {
		delete(doc, "web_discussion")
	}
	if !hadDeprecated.Feishu {
		delete(doc, "feishu_discussion")
	}
	return doc, nil
}

// registerProject persists the confirmed preview as a new project entry in
// server.json and re-reads the published document before reporting ready.
// confirmedAt is the history exclusion instant: the enrollment boundary
// records it before the configuration changes. An enrollment marker a
// previous interrupted run already wrote is kept: its recorded instant
// stays the boundary, so a re-run never advances (narrows) the exclusion
// and the split state resolves into exactly one published scope.
func registerProject(ctx context.Context, serverPath, gitDir string, preview importPreview, confirmedAt time.Time) StepResult {
	pr := preview.project()
	if preview.trial {
		pr.TrialIssueID = preview.trialID
	}
	if res := validateRegistration(ctx, gitDir, pr); res != nil {
		return *res
	}

	// Serialize against every other writer of this document: the lock file
	// sits next to server.json and is held through read, compare and write.
	unlockConfig, err := acquireFileLock(ctx, serverPath+".lock", 10*time.Second)
	if err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the server.json write could not be serialized: " + err.Error(),
			RecoveryHint: "check that no other process holds the configuration, then re-run this entry; nothing was changed"}
	}
	defer unlockConfig.Close()

	cfg, err := servercfg.Load(serverPath)
	if err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the existing server.json is kept unchanged but is not usable as-is: " + err.Error(),
			RecoveryHint: "fix the server.json problem described above, then re-run this entry; nothing was changed"}
	}
	for _, existing := range cfg.Projects {
		if sameProjectIdentity(existing, pr) || (existing.Name == pr.Name) {
			// Identity compare first: this repository under another name, or
			// this name for another repository, is a conflict — never a
			// silent ready or a clobber.
			if existing.Name == pr.Name {
				if !sameProjectIdentity(existing, pr) || !sameProjectScope(existing, pr) {
					return StepResult{Status: StatusFailed,
						Detail:       "a configured project already holds the name " + pr.Name + " with a different repository or a different scope",
						RecoveryHint: "inspect server.json, resolve the conflict, then re-run this entry; nothing was changed"}
				}
				return StepResult{Status: StatusReady, Project: existing.Name,
					Detail: "a project with this name and the same confirmed identity and scope is already configured; the existing entry is kept unchanged"}
			}
			return StepResult{Status: StatusFailed,
				Detail:       "a configured project (" + existing.Name + ") already uses this repository",
				RecoveryHint: "this entry never configures one repository twice; inspect server.json, then re-run this entry"}
		}
		if evalPath(existing.Path) == evalPath(pr.Path) {
			return StepResult{Status: StatusFailed,
				Detail:       "a configured project (" + existing.Name + ") already uses the checkout path " + pr.Path,
				RecoveryHint: "the Server rejects one path in two projects; inspect server.json, then re-run this entry"}
		}
	}

	// The confirmed history exclusion lands in the data directory before
	// the configuration changes: a failure here keeps the previous
	// configuration intact, and a written boundary without the project
	// entry only ever narrows what an already absent project could claim —
	// the registration keeps its recorded instant and rewrites the entry on
	// the next run. The trial issue lives in the project entry itself, so
	// it is published with the same atomic scope and never needs a second
	// record.
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the data directory is not usable: " + err.Error(),
			RecoveryHint: "check the write permission of the install root, then re-run this entry; nothing was changed"}
	}
	marker := filepath.Join(cfg.DataDir, "enrolled-"+enrollmentHash(pr.Name, pr.Path, pr.Repo))
	if data, err := os.ReadFile(marker); err == nil {
		var m struct {
			At time.Time `json:"enrolled_at"`
		}
		if json.Unmarshal(data, &m) != nil || m.At.IsZero() {
			return StepResult{Status: StatusFailed,
				Detail:       "an unreadable enrollment marker already records this repository's history boundary",
				RecoveryHint: "inspect the marker in the data directory, resolve it, then re-run this entry; nothing was changed"}
		}
		// A marker from an interrupted registration stays authoritative: keep
		// its recorded instant, never rewrite the boundary on a re-run.
		confirmedAt = m.At.UTC()
	} else if !os.IsNotExist(err) {
		return StepResult{Status: StatusFailed,
			Detail:       "the enrollment marker could not be read: " + err.Error(),
			RecoveryHint: "check the read permission of the data directory, then re-run this entry; nothing was changed"}
	} else if err := writeDataRecord(ctx, marker,
		map[string]time.Time{"enrolled_at": confirmedAt.UTC()}); err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "recording the history boundary failed; the previous configuration is kept unchanged: " + err.Error(),
			RecoveryHint: "check the write permission of the data directory, then re-run this entry"}
	}

	cfg.Projects = append(cfg.Projects, pr)
	doc, err := registerDocument(serverPath, cfg)
	if err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "writing server.json failed; the previous configuration is kept unchanged",
			RecoveryHint: "check the write permission of the install root, then re-run this entry"}
	}
	if err := updateConfigJSON(ctx, serverPath, doc); err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "writing server.json failed; the previous configuration is kept unchanged",
			RecoveryHint: "check the write permission of the install root, then re-run this entry"}
	}

	// The published document must re-validate through the same loader the
	// Server entry uses; anything else is a failed write, not a ready import.
	published, err := servercfg.Load(serverPath)
	if err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the written server.json does not re-validate: " + err.Error(),
			RecoveryHint: "inspect server.json, then re-run this entry; valid configuration already written is kept"}
	}
	for _, existing := range published.Projects {
		if existing.Name == pr.Name && sameProjectIdentity(existing, pr) && sameProjectScope(existing, pr) {
			return StepResult{Status: StatusReady, Project: pr.Name,
				Detail: fmt.Sprintf("project %s registered (%s %s, target branch %s); enrollment happens at the first Server start", pr.Name, pr.Kind, pr.Repo, pr.Base)}
		}
	}
	return StepResult{Status: StatusFailed,
		Detail:       "the published server.json does not contain the registered project with its confirmed scope",
		RecoveryHint: "re-run this entry; the import re-derives its facts from disk"}
}

// validateRegistration applies the shared Server project validation — the
// same base-branch, check and GitHub origin fetch/push rules the Server
// entry enforces at startup — plus the project identity checks, before
// anything is written.
func validateRegistration(ctx context.Context, gitDir string, pr protocol.Project) *StepResult {
	if pr.Name == "" || pr.Name == "." || pr.Name == ".." || filepath.Base(pr.Name) != pr.Name || strings.HasPrefix(pr.Name, "-") || !filepath.IsAbs(pr.Path) {
		return &StepResult{Status: StatusFailed,
			Detail:       "the confirmed project does not satisfy the Server's project rules (plain name, absolute path)",
			RecoveryHint: "re-run this entry; the import derives the name from the checkout"}
	}
	if _, err := accessCommand(ctx, gitDir, "git", "-C", pr.Path, "check-ref-format", "refs/heads/"+pr.Base); err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "the confirmed target branch is not a valid branch reference: " + err.Error(),
			RecoveryHint: "check out the branch deliveries should base on, then re-run this entry"}
	}
	if err := servercfg.ValidateProject(ctx, pr); err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "the confirmed project does not pass the Server's own validation: " + err.Error(),
			RecoveryHint: "check the checkout's origin and base branch, then re-run this entry; nothing was changed"}
	}
	return nil
}

// sameProjectIdentity reports whether two configured entries describe the
// same repository: the same GitHub owner/name, or the same resolved
// checkout path.
func sameProjectIdentity(a, b protocol.Project) bool {
	if a.Kind == "github" && b.Kind == "github" && strings.EqualFold(strings.TrimSpace(a.Repo), strings.TrimSpace(b.Repo)) {
		return true
	}
	return evalPath(a.Path) != "" && evalPath(a.Path) == evalPath(b.Path)
}

// sameProjectScope reports whether the existing entry matches the confirmed
// scope exactly — serialization through JSON makes the comparison total, so
// any difference in branch, label, checks or any other field is a conflict.
func sameProjectScope(a, b protocol.Project) bool {
	ra, erra := json.Marshal(a)
	rb, errb := json.Marshal(b)
	return erra == nil && errb == nil && string(ra) == string(rb)
}
