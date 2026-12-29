package intake

// CLI private-state setup and native session capture for Intake model calls
// (#641). This mirrors the verified CLI behavior and allowlist from the Team
// launch journal (#637), adapted to Intake's one-shot calls: every call runs
// with a fresh private CLI state directory, legacy persistence-disable flags
// are stripped from the launch argv before exec, and the allowlisted native
// session bytes are copied into the call's durable spool before that state
// directory is removed.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	intakeNativeCodex  = "codex"
	intakeNativeClaude = "claude"
	intakeNativePi     = "pi"

	nativeMaxLine = 16 << 20
)

type nativeFile struct {
	Name     string
	Kind     string
	Format   string
	Encoding string
	Size     int64
	path     string
}

type archivedNative struct {
	Entry       protocol.JournalEntry
	LocalPath   string
	OriginalRel string
	Encoding    string
}

// intakePrivateCLI prepares a fresh private state directory for the supported
// CLI, linking/copying only the same configuration allowlist the Team uses.
// Credentials and config stay outside any persistent store; the directory is
// removed once its native session bytes are safely in the call spool.
// privateCLIStateNames is the single authoritative config/auth allowlist of
// each supported CLI: both the per-call ephemeral state (intakePrivateCLI)
// and the durable conversation generations (provisionNativeStateDir) install
// exactly these entries and nothing else, so ambient session roots and any
// unlisted file never cross the isolation boundary.
type privateCLIStateEntry struct {
	name string
	// dir marks the manifest entries the CLIs treat as directories
	// (skills, commands, plugins, …). File entries must stay exact files:
	// a type mismatch is never promoted into a directory grant.
	dir bool
}

type privateCLIStateNames struct {
	envKey     string
	defaultDir string
	files      []privateCLIStateEntry
}

func privateCLIStateNamesFor(cli string) (privateCLIStateNames, bool) {
	switch cli {
	case intakeNativeCodex:
		return privateCLIStateNames{"CODEX_HOME", ".codex", []privateCLIStateEntry{
			{"auth.json", false}, {"config.toml", false}, {"skills", true}, {"AGENTS.md", false},
			{"hooks.json", false}, {"rules", true}, {"prompts", true},
		}}, true
	case intakeNativeClaude:
		return privateCLIStateNames{"CLAUDE_CONFIG_DIR", ".claude", []privateCLIStateEntry{
			{"settings.json", false}, {".credentials.json", false}, {"skills", true}, {"hooks", true},
			{"commands", true}, {"CLAUDE.md", false}, {"agents", true}, {"plugins", true}, {"rules", true},
		}}, true
	case intakeNativePi:
		return privateCLIStateNames{"PI_CODING_AGENT_DIR", ".pi/agent", []privateCLIStateEntry{
			{"auth.json", false}, {"models.json", false}, {"settings.json", false}, {"skills", true},
			{"extensions", true}, {"prompts", true}, {"AGENTS.md", false}, {"themes", true},
		}}, true
	}
	return privateCLIStateNames{}, false
}

// privateCLISourceDir resolves the host-side config source directory the
// same way for per-call and durable provisioning. A failure names the CLI
// identity whose configuration could not be resolved, so a configuration
// error identifies its source instead of a bare path error.
func privateCLISourceDir(cli string, names privateCLIStateNames) (string, error) {
	src := os.Getenv(names.envKey)
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("CLI %s 配置来源不可解析（%s 未配置且无法确定用户主目录）: %w", cli, names.envKey, err)
		}
		src = filepath.Join(home, names.defaultDir)
	}
	if !filepath.IsAbs(src) {
		return "", fmt.Errorf("CLI %s 配置来源不可用: %s 必须是绝对路径，当前为 %q", cli, names.envKey, src)
	}
	return src, nil
}

// installPrivateCLIState installs the allowlisted config/auth entries of one
// CLI from src into dest via the platform installer. Absent entries are
// skipped; any install failure aborts so the caller can discard the whole
// destination instead of publishing a half-provisioned state directory.
func installPrivateCLIState(cli string, names privateCLIStateNames, src, dest string) error {
	for _, entry := range names.files {
		path := filepath.Join(src, entry.name)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		if cli == intakeNativePi && entry.name == "settings.json" {
			if err := installPISettings(path, filepath.Join(dest, entry.name)); err != nil {
				return err
			}
			continue
		}
		if err := installCLIState(cli, entry.name, path, filepath.Join(dest, entry.name)); err != nil {
			return err
		}
	}
	return nil
}

// installPISettings installs Pi's copied settings.json without its
// `sessionDir` setting: Pi derives default session storage from the agent
// directory, and a copied `sessionDir` outranks that default, so the value
// would point Pi's session store outside the app-controlled private
// directory. Every other setting is preserved verbatim; settings that are
// not valid JSON are copied unchanged — an unreadable value cannot hide a
// sessionDir, and Pi rejects malformed settings on its own.
func installPISettings(path, dest string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err == nil {
		if _, ok := settings["sessionDir"]; ok {
			delete(settings, "sessionDir")
			if clean, merr := json.Marshal(settings); merr == nil {
				raw = clean
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dest, raw, 0o600)
}

// injectPrivatePiSessionDir adds Pi's highest-precedence storage selector to
// one invocation's argv, pointing Pi at the call's app-controlled private
// session store. `--session-dir` outranks both PI_CODING_AGENT_SESSION_DIR
// and any pre-existing `sessionDir` in agent or project settings, so a
// durable or isolated call can never write outside its own boundary. The
// flag is inserted before any configured `--` positional separator.
func injectPrivatePiSessionDir(argv []string, stateDir string) []string {
	if len(argv) == 0 || stateDir == "" {
		return argv
	}
	out := make([]string, 0, len(argv)+2)
	out = append(out, argv[0], "--session-dir", filepath.Join(stateDir, "sessions"))
	out = append(out, argv[1:]...)
	return out
}

func intakePrivateCLI(parent string, argv []string) (key, state string, err error) {
	if len(argv) == 0 {
		return "", "", nil
	}
	cli := protocol.CommandName(argv)
	names, ok := privateCLIStateNamesFor(cli)
	if !ok {
		return "", "", nil
	}
	src, err := privateCLISourceDir(cli, names)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", "", err
	}
	state, err = os.MkdirTemp(parent, "cli-")
	if err != nil {
		return "", "", err
	}
	if err := installPrivateCLIState(cli, names, src, state); err != nil {
		os.RemoveAll(state)
		return "", "", err
	}
	return names.envKey, state, nil
}

// provisionNativeStateDir builds one durable generation of a conversation's
// private CLI state directory: the allowlisted config/auth entries are
// installed into a staging directory first and published by an atomic
// rename, so a provisioning failure never leaves a half-provisioned usable
// state directory behind. Ambient session roots are not part of the
// allowlist and are never copied.
func provisionNativeStateDir(cli, stateDir, stageParent string) error {
	names, ok := privateCLIStateNamesFor(cli)
	if !ok {
		return fmt.Errorf("CLI %q 不支持显式会话恢复，不能作为 Intake 会话使用", cli)
	}
	src, err := privateCLISourceDir(cli, names)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(stageParent, "gen-")
	if err != nil {
		return err
	}
	if err := installPrivateCLIState(cli, names, src, stage); err != nil {
		os.RemoveAll(stage)
		return err
	}
	if err := os.Rename(stage, stateDir); err != nil {
		os.RemoveAll(stage)
		return err
	}
	return nil
}

var sessionlessLogged sync.Map

func noteSessionless(removed []string) {
	if len(removed) == 0 {
		return
	}
	key := strings.Join(removed, " ")
	if _, loaded := sessionlessLogged.LoadOrStore(key, true); loaded {
		return
	}
	slog.Warn("legacy persistence-disable flag(s) removed from Intake model argv; native session capture is mandatory", "flags", key)
}

func nativeCLIFor(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	switch name := protocol.CommandName(argv); name {
	case intakeNativeCodex, intakeNativeClaude, intakeNativePi:
		return name
	}
	return ""
}

func boolFlagTrue(arg, flag string) bool {
	rest, ok := strings.CutPrefix(arg, flag+"=")
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(rest)) {
	case "false", "0", "no", "off":
		return false
	}
	return true
}

func nativeDisableFlag(cli, arg string) string {
	flag := map[string]string{
		intakeNativeCodex:  "--ephemeral",
		intakeNativeClaude: "--no-session-persistence",
		intakeNativePi:     "--no-session",
	}[cli]
	if flag == "" {
		return ""
	}
	if arg == flag || boolFlagTrue(arg, flag) {
		return flag
	}
	return ""
}

// sanitizeSessionlessArgs removes legacy persistence-disable flags before
// exec so old intake.json configurations automatically stop disabling native
// session capture. Explicit false values and arguments after `--` stay
// untouched; the configured argv itself is never mutated.
func sanitizeSessionlessArgs(argv []string) ([]string, []string) {
	cli := nativeCLIFor(argv)
	if cli == "" {
		return argv, nil
	}
	out := make([]string, 0, len(argv))
	var removed []string
	for i, a := range argv {
		if i > 0 && a == "--" {
			return append(out, argv[i:]...), removed
		}
		if i > 0 {
			if flag := nativeDisableFlag(cli, a); flag != "" {
				if !slices.Contains(removed, flag) {
					removed = append(removed, flag)
				}
				continue
			}
		}
		out = append(out, a)
	}
	return out, removed
}

func nativeCLIForArgv(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return protocol.CommandName(argv)
}

func nativeJournalRoots(cli string) []string {
	switch cli {
	case intakeNativeCodex:
		return []string{"sessions", "history.jsonl"}
	case intakeNativeClaude:
		return []string{"projects"}
	case intakeNativePi:
		return []string{"sessions"}
	}
	return nil
}

func nativeFileAllowlist(cli, rel string) (kind, format, encoding string, ok bool) {
	clean := path.Clean(rel)
	if clean == "." || clean != rel || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return "", "", "", false
	}
	for _, r := range clean {
		if r < 0x20 || r == 0x7f {
			return "", "", "", false
		}
	}
	base := path.Base(clean)
	switch cli {
	case intakeNativeCodex:
		if clean == "history.jsonl" {
			return "codex_history", "codex-history-jsonl", "", true
		}
		if strings.HasPrefix(clean, "sessions/") {
			switch {
			case strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl"):
				return "codex_rollout", "codex-rollout-jsonl", "", true
			case strings.HasPrefix(base, "rollout-") && strings.HasSuffix(base, ".jsonl.zst"):
				return "codex_rollout", "codex-rollout-jsonl", "zstd", true
			}
		}
	case intakeNativeClaude:
		if !strings.HasPrefix(clean, "projects/") {
			return "", "", "", false
		}
		rest := strings.TrimPrefix(clean, "projects/")
		parts := strings.Split(rest, "/")
		if len(parts) < 2 || parts[0] == "" || parts[0] == "memory" {
			return "", "", "", false
		}
		if len(parts) == 2 && strings.HasSuffix(parts[1], ".jsonl") {
			return "claude_transcript", "claude-transcript-jsonl", "", true
		}
		if len(parts) == 4 && parts[2] == "subagents" && strings.HasSuffix(parts[3], ".jsonl") {
			return "claude_subagent", "claude-subagent-jsonl", "", true
		}
		if len(parts) == 4 && parts[2] == "tool-results" && parts[3] != "" {
			return "claude_tool_result", "raw", "", true
		}
	case intakeNativePi:
		if strings.HasPrefix(clean, "sessions/") && strings.HasSuffix(clean, ".jsonl") {
			return "pi_session", "pi-session-jsonl", "", true
		}
	}
	return "", "", "", false
}

// nativeErrCategory keeps diagnostics bounded and free of private host or
// spool paths while still distinguishing missing and permission failures.
func nativeErrCategory(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	default:
		return "I/O error"
	}
}

// discoverNativeFiles is the two-value view of scanNativeFiles kept for
// existing callers and tests; real I/O errors surface only through
// scanNativeFiles.
func discoverNativeFiles(cli, stateDir string) ([]nativeFile, []string) {
	files, gaps, _ := scanNativeFiles(cli, stateDir)
	return files, gaps
}

// scanNativeFiles walks only the allowlisted native-session roots of the
// private CLI state directory without following symlinks. Gaps carry only
// allowlisted relative names, never host paths. Real I/O errors while
// inspecting the tree (Lstat, walk, stat) are returned as an error instead
// of being swallowed into gap markers, so callers can retry; a genuinely
// absent allowlisted root is normal and skipped silently, and explicit
// symlinks or non-regular files stay recorded as gaps.
func scanNativeFiles(cli, stateDir string) ([]nativeFile, []string, error) {
	if cli == "" || stateDir == "" {
		return nil, nil, nil
	}
	var files []nativeFile
	var gaps []string
	seen := map[string]bool{}
	addFile := func(full, rel string, info fs.FileInfo) {
		kind, format, encoding, ok := nativeFileAllowlist(cli, rel)
		if !ok || seen[rel] {
			return
		}
		seen[rel] = true
		files = append(files, nativeFile{Name: rel, Kind: kind, Format: format, Encoding: encoding, Size: info.Size(), path: full})
	}
	for _, root := range nativeJournalRoots(cli) {
		rootRel := path.Clean(filepath.ToSlash(root))
		src := filepath.Join(stateDir, filepath.FromSlash(rootRel))
		info, err := os.Lstat(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			gaps = append(gaps, "symlink not followed: "+rootRel)
			continue
		}
		if info.Mode().IsRegular() {
			addFile(src, rootRel, info)
			continue
		}
		if !info.IsDir() {
			gaps = append(gaps, "not a regular file or directory: "+rootRel)
			continue
		}
		werr := filepath.WalkDir(src, func(full string, d fs.DirEntry, err error) error {
			rel, rerr := filepath.Rel(stateDir, full)
			if rerr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if err != nil {
				// The root itself was verified above; any walk failure here is
				// a real read error, not an honest gap. Abort so the caller
				// keeps the state and retries.
				return err
			}
			if full == src {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				gaps = append(gaps, "symlink not followed: "+rel)
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				gaps = append(gaps, "not a regular file: "+rel)
				return nil
			}
			fi, ierr := d.Info()
			if ierr != nil {
				return ierr
			}
			addFile(full, rel, fi)
			return nil
		})
		if werr != nil {
			return nil, nil, werr
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, gaps, nil
}

func openNativeFile(file nativeFile) (*os.File, error) {
	if file.path == "" {
		return nil, errors.New("native file path unavailable")
	}
	f, err := fileopen.ReadNoFollow(file.path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("native file is not a regular file")
	}
	if file.Size >= 0 && info.Size() != file.Size {
		f.Close()
		return nil, errors.New("native file changed since discovery")
	}
	return f, nil
}

// copyNativeFiles copies every discovered allowlisted file byte-exactly into
// the call spool before the private CLI state directory is removed. Each
// archived entry also carries the local spool path used later for archival.
func copyNativeFiles(spoolDir, cli string, files []nativeFile) ([]archivedNative, []string) {
	var out []archivedNative
	var gaps []string
	for _, file := range files {
		entry, local, err := copyOneNative(spoolDir, cli, file)
		if err != nil {
			gaps = append(gaps, "copy native session "+file.Name+": "+nativeErrCategory(err))
			continue
		}
		out = append(out, archivedNative{Entry: entry, LocalPath: local, OriginalRel: file.Name, Encoding: file.Encoding})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entry.Rel < out[j].Entry.Rel })
	return out, gaps
}

func copyOneNative(spoolDir, cli string, file nativeFile) (protocol.JournalEntry, string, error) {
	var entry protocol.JournalEntry
	in, err := openNativeFile(file)
	if err != nil {
		return entry, "", err
	}
	defer in.Close()
	rel := path.Join("native", file.Name)
	dest := filepath.Join(spoolDir, "files", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return entry, "", err
	}
	tmp := dest + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return entry, "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return entry, "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return entry, "", err
	}
	entry = protocol.JournalEntry{Rel: rel, Digest: hex.EncodeToString(h.Sum(nil)), Size: n}
	return entry, dest, nil
}

func contentTypeForNative(name string) string {
	switch {
	case strings.HasSuffix(name, ".jsonl"):
		return "application/x-ndjson"
	case strings.HasSuffix(name, ".json"):
		return "application/json"
	case strings.HasSuffix(name, ".zst"):
		return "application/zstd"
	default:
		return "application/octet-stream"
	}
}

func modelArgFromArgv(argv []string) string {
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if (a == "--model" || a == "-m") && i+1 < len(argv) {
			return argv[i+1]
		}
		if v, ok := strings.CutPrefix(a, "--model="); ok && v != "" {
			return v
		}
	}
	return ""
}
