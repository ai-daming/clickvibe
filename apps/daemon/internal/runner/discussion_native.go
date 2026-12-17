package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/cliauth"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/codexhome"
	"github.com/google/uuid"
)

var (
	errDiscussionID         = errors.New("invalid discussion id")
	errDiscussionBackend    = errors.New("unsupported discussion backend")
	errDiscussionNotFound   = errors.New("discussion transcript not found")
	errDiscussionMultiple   = errors.New("multiple discussion transcripts found")
	errDiscussionTranscript = errors.New("invalid discussion transcript")
	errDiscussionImport     = errors.New("discussion import failed")
	errDiscussionTarget     = errors.New("discussion target conflict")
	claudeProjectPath       = regexp.MustCompile("[^a-zA-Z0-9]")
)

func validDiscussionID(id string) bool {
	return len(id) == 36 && uuid.Validate(id) == nil
}

func sanitizeClaudeProjectPath(path string) string {
	return claudeProjectPath.ReplaceAllString(path, "-")
}

// findDiscussionTranscript locates the single transcript under baseDir/<backend>/{sessions,projects}.
func findDiscussionTranscript(backend, baseDir, id string) (string, bool, error) {
	if baseDir == "" {
		return "", false, nil
	}
	backendDir := filepath.Join(baseDir, backend)
	info, err := os.Lstat(backendDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, errDiscussionImport
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", false, errDiscussionImport
	}
	if !info.IsDir() {
		return "", false, nil
	}
	sub := "projects"
	if backend == "codex" {
		sub = "sessions"
	}
	scanRoot := filepath.Join(backendDir, sub)
	info, err = os.Lstat(scanRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, errDiscussionImport
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false, nil
	}

	var match string
	count := 0
	walkErr := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return errDiscussionImport
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		name := d.Name()
		if backend == "codex" {
			if !strings.HasPrefix(name, "rollout-") ||
				!strings.HasSuffix(name, "-"+id+".jsonl") ||
				len(name) <= len("rollout-")+1+len(id)+len(".jsonl") {
				return nil
			}
		} else {
			if name != id+".jsonl" {
				return nil
			}
			rel, relErr := filepath.Rel(scanRoot, path)
			if relErr != nil || strings.Count(rel, string(filepath.Separator)) != 1 {
				return nil
			}
		}
		fileInfo, statErr := os.Lstat(path)
		if statErr != nil {
			return errDiscussionImport
		}
		if !fileInfo.Mode().IsRegular() {
			return nil
		}
		count++
		if count == 1 {
			match = path
			return nil
		}
		return errDiscussionMultiple
	})
	if walkErr != nil {
		return "", false, walkErr
	}
	if count == 0 {
		return "", false, nil
	}
	return match, true, nil
}

func openSessionRoot(sessionDir string) (*os.Root, error) {
	if sessionDir == "" {
		return nil, errDiscussionImport
	}
	info, err := os.Lstat(sessionDir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			return nil, errDiscussionImport
		}
	} else if err != nil {
		return nil, errDiscussionImport
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errDiscussionTarget
	}
	root, err := os.OpenRoot(sessionDir)
	if err != nil {
		return nil, errDiscussionImport
	}
	return root, nil
}

func checkBackendDir(root *os.Root, backend string) error {
	info, err := root.Lstat(backend)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errDiscussionImport
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errDiscussionTarget
	}
	return nil
}

func discussionTargetRel(backend, topicDir, workDir, src, id string) (string, error) {
	if backend == "codex" {
		sessionsRoot := filepath.Join(topicDir, "codex", "sessions")
		rel, err := filepath.Rel(sessionsRoot, src)
		if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", errDiscussionTranscript
		}
		return filepath.Join("codex", "sessions", rel), nil
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", errDiscussionImport
	}
	return filepath.Join("claude", "projects", sanitizeClaudeProjectPath(absWorkDir), id+".jsonl"), nil
}

func existingDiscussionTarget(backend, sessionDir, workDir, id string) (bool, error) {
	if sessionDir == "" {
		return false, nil
	}
	info, err := os.Lstat(sessionDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errDiscussionImport
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, errDiscussionTarget
	}
	root, err := os.OpenRoot(sessionDir)
	if err != nil {
		return false, errDiscussionImport
	}
	defer root.Close()
	if err := checkBackendDir(root, backend); err != nil {
		return false, err
	}
	if backend == "codex" {
		_, found, findErr := findDiscussionTranscript(backend, sessionDir, id)
		return found, findErr
	}
	dst, err := discussionTargetRel(backend, "", workDir, "", id)
	if err != nil {
		return false, err
	}
	info, err = root.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errDiscussionImport
	}
	if !info.Mode().IsRegular() {
		return false, errDiscussionTarget
	}
	return true, nil
}

func adoptDiscussionNative(backend, topicDir, sessionDir, workDir, id string) error {
	if !validDiscussionID(id) {
		return errDiscussionID
	}
	if backend != "codex" && backend != "claude" {
		return errDiscussionBackend
	}
	src, found, err := findDiscussionTranscript(backend, topicDir, id)
	if err != nil {
		return err
	}
	if !found {
		// Keep an existing imported record when an idempotent retry has no source.
		exists, err := existingDiscussionTarget(backend, sessionDir, workDir, id)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		return errDiscussionNotFound
	}

	root, err := openSessionRoot(sessionDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := checkBackendDir(root, backend); err != nil {
		return err
	}
	dst, err := discussionTargetRel(backend, topicDir, workDir, src, id)
	if err != nil {
		return err
	}
	if info, statErr := root.Lstat(dst); statErr == nil {
		if info.Mode().IsRegular() {
			return nil
		}
		return errDiscussionTarget
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return errDiscussionImport
	}
	if err := root.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return errDiscussionImport
	}

	tmp := filepath.Join(filepath.Dir(dst), ".discussion-"+uuid.NewString())
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errDiscussionImport
	}
	defer func() { _ = root.Remove(tmp) }()

	var writeErr error
	if backend == "codex" {
		writeErr = writeCodexDiscussion(f, src, id)
	} else {
		srcFile, openErr := os.Open(src)
		if openErr != nil {
			writeErr = errDiscussionImport
		} else {
			_, writeErr = io.Copy(f, srcFile)
			_ = srcFile.Close()
			if writeErr != nil {
				writeErr = errDiscussionImport
			}
		}
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return errDiscussionImport
	}
	if err := root.Link(tmp, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			if info, statErr := root.Lstat(dst); statErr == nil && info.Mode().IsRegular() {
				return nil
			}
		}
		return errDiscussionImport
	}
	return nil
}

type codexRecord struct {
	Type    string `json:"type"`
	Payload struct {
		Role           string          `json:"role"`
		ID             string          `json:"id"`
		ThreadSettings json.RawMessage `json:"thread_settings"`
	} `json:"payload"`
}

// writeCodexDiscussion copies Codex JSONL, dropping legacy developer and provider settings.
func writeCodexDiscussion(dst *os.File, src, id string) error {
	f, err := os.Open(src)
	if err != nil {
		return errDiscussionImport
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	seenMeta := false
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			out := line
			if len(trimmed) > 0 {
				var rec codexRecord
				if err := json.Unmarshal(trimmed, &rec); err != nil {
					return errDiscussionTranscript
				}
				switch rec.Type {
				case "session_meta":
					if rec.Payload.ID != id {
						return errDiscussionTranscript
					}
					var obj, payload map[string]json.RawMessage
					if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
						return errDiscussionTranscript
					}
					if err := json.Unmarshal(obj["payload"], &payload); err != nil || payload == nil {
						return errDiscussionTranscript
					}
					// Codex reads the old provider first; keep only user and conversation fields.
					delete(payload, "dynamic_tools")
					delete(payload, "model_provider")
					newPayload, err := json.Marshal(payload)
					if err != nil {
						return errDiscussionTranscript
					}
					obj["payload"] = newPayload
					newObj, err := json.Marshal(obj)
					if err != nil {
						return errDiscussionTranscript
					}
					out = newObj
					if line[len(line)-1] == '\n' {
						out = append(out, '\n')
					}
					seenMeta = true
				case "event_msg":
					if len(rec.Payload.ThreadSettings) > 0 {
						out = nil
					}
				case "response_item":
					if rec.Payload.Role == "developer" {
						out = nil
					}
				}
			}
			if out != nil {
				if _, err := dst.Write(out); err != nil {
					return errDiscussionImport
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return errDiscussionImport
		}
	}
	if !seenMeta {
		return errDiscussionTranscript
	}
	return nil
}

func discussionNativeHome(req AgentRequest) (key, value string, err error) {
	backend := string(req.Role.Backend)
	if backend != "codex" && backend != "claude" {
		return "", "", nil
	}
	if req.SessionDir == "" || !validDiscussionID(req.SessionID) {
		return "", "", nil
	}
	_, found, findErr := findDiscussionTranscript(backend, req.SessionDir, req.SessionID)
	if findErr != nil {
		return "", "", findErr
	}
	if !found {
		return "", "", nil
	}
	absSessionDir, absErr := filepath.Abs(req.SessionDir)
	if absErr != nil {
		return "", "", absErr
	}
	home := filepath.Join(absSessionDir, backend)
	if backend == "codex" {
		return "CODEX_HOME", home, nil
	}
	return "CLAUDE_CONFIG_DIR", home, nil
}

// The actor directory owns the imported transcript, but the original CLI
// still owns its settings and refreshable login. Never copy these into a task.
func (cli CLI) restoreDiscussionLogin(req AgentRequest, home string, env map[string]string) error {
	switch req.Role.Backend {
	case config.BackendCodex:
		src, err := codexhome.NativeDir(cli.nativeEnv)
		if err != nil || codexhome.LinkConfig(home, src) != nil {
			return errors.New("restore Codex discussion: native configuration unavailable")
		}
		if len(req.credentialEnv) == 0 && codexhome.LinkLogin(home, src) != nil {
			return errors.New("restore Codex discussion: native login unavailable")
		}
	case config.BackendClaude:
		env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] = cliauth.ClaudeStorageDir(cli.nativeEnv)
		src := cliauth.ClaudeConfigDir(cli.nativeEnv)
		if err := codexhome.LinkOptional(home, src, "settings.json"); err != nil {
			return errors.New("restore Claude discussion: native configuration unavailable")
		}
	}
	return nil
}
