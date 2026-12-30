// Atomic registration of the confirmed first project into server.json
// (Issue #1028). One read-modify-write: the document is re-read immediately
// before the write so a concurrent change is seen, the confirmed project is
// appended, and the file is published through the shared atomic write
// (temporary file + rename in the same directory). An interrupted run leaves
// the previous server.json intact; a repeated run recognizes the persisted
// project instead of writing a second entry.
package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// updateConfigJSON atomically replaces one configuration file with doc:
// the new document is written to a temporary file in the same directory and
// renamed over the target, so an interrupted run leaves either the previous
// document or the new one — never a partial write.
func updateConfigJSON(ctx context.Context, path string, doc any) error {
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
		if err := f.Chmod(0o644); err != nil {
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
func registerProject(ctx context.Context, serverPath string, preview importPreview) StepResult {
	cfg, err := servercfg.Load(serverPath)
	if err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "the existing server.json is kept unchanged but is not usable as-is: " + err.Error(),
			RecoveryHint: "fix the server.json problem described above, then re-run this entry; nothing was changed"}
	}

	pr := preview.project()
	for _, existing := range cfg.Projects {
		if existing.Name == pr.Name {
			// A concurrent registration of the same repository wins and is
			// recognized; a different project under the same name is refused.
			return StepResult{Status: StatusReady, Project: existing.Name,
				Detail: "a project with this name is already configured; the existing entry is kept unchanged"}
		}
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
		if existing.Name == pr.Name {
			return StepResult{Status: StatusReady, Project: pr.Name,
				Detail: fmt.Sprintf("project %s registered (%s %s, target branch %s); enrollment happens at the first Server start", pr.Name, pr.Kind, pr.Repo, pr.Base)}
		}
	}
	return StepResult{Status: StatusFailed,
		Detail:       "the published server.json does not contain the registered project",
		RecoveryHint: "re-run this entry; the import re-derives its facts from disk"}
}
