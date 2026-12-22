package intake

// CLI private-state setup and native session capture for Intake model calls
// (#641). This mirrors the verified CLI behavior and allowlist from the Team
// launch journal (#637), adapted to Intake's one-shot calls: every call runs
// with a fresh private CLI state directory, legacy persistence-disable flags
// are stripped from the launch argv before exec, and the allowlisted native
// session bytes are copied into the call's durable spool before that state
// directory is removed.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/klauspost/compress/zstd"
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
func intakePrivateCLI(parent string, argv []string) (key, state string, err error) {
	if len(argv) == 0 {
		return "", "", nil
	}
	name := filepath.Base(argv[0])
	var defaultDir string
	var files []string
	switch name {
	case intakeNativeCodex:
		key, defaultDir = "CODEX_HOME", ".codex"
		files = []string{"auth.json", "config.toml", "skills", "AGENTS.md", "hooks.json", "rules", "prompts"}
	case intakeNativeClaude:
		key, defaultDir = "CLAUDE_CONFIG_DIR", ".claude"
		files = []string{"settings.json", ".credentials.json", "skills", "hooks", "commands", "CLAUDE.md", "agents", "plugins", "rules"}
	case intakeNativePi:
		key, defaultDir = "PI_CODING_AGENT_DIR", ".pi/agent"
		files = []string{"auth.json", "models.json", "settings.json", "skills", "extensions", "prompts", "AGENTS.md", "themes"}
	default:
		return "", "", nil
	}
	src := os.Getenv(key)
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		src = filepath.Join(home, defaultDir)
	}
	if !filepath.IsAbs(src) {
		return "", "", fmt.Errorf("%s must be absolute", key)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", "", err
	}
	state, err = os.MkdirTemp(parent, "cli-")
	if err != nil {
		return "", "", err
	}
	for _, file := range files {
		path := filepath.Join(src, file)
		if _, err = os.Stat(path); os.IsNotExist(err) {
			continue
		}
		dest := filepath.Join(state, file)
		if err == nil {
			if name == intakeNativePi && file == "auth.json" {
				// Pi locks the real path beside its credential store; a
				// symlink would ask it to write in the read-only host config.
				var data []byte
				if data, err = os.ReadFile(path); err == nil {
					if err = os.MkdirAll(filepath.Dir(dest), 0o700); err == nil {
						err = os.WriteFile(dest, data, 0o600)
					}
				}
			} else {
				if err = os.MkdirAll(filepath.Dir(dest), 0o700); err == nil {
					err = os.Symlink(path, dest)
				}
			}
		}
		if err != nil {
			os.RemoveAll(state)
			return "", "", err
		}
	}
	return key, state, nil
}

func nativeCLIFor(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	switch name := filepath.Base(argv[0]); name {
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
	return filepath.Base(argv[0])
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

func scrubNativeErr(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, err.Error())
	if len(msg) > 160 {
		msg = msg[:160] + "…"
	}
	return msg
}

// discoverNativeFiles walks only the allowlisted native-session roots of the
// private CLI state directory without following symlinks. Gaps carry only
// allowlisted relative names, never host paths.
func discoverNativeFiles(cli, stateDir string) ([]nativeFile, []string) {
	if cli == "" || stateDir == "" {
		return nil, nil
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
			gaps = append(gaps, "cannot inspect "+rootRel+": "+scrubNativeErr(err))
			continue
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
		_ = filepath.WalkDir(src, func(full string, d fs.DirEntry, err error) error {
			rel, rerr := filepath.Rel(stateDir, full)
			if rerr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if err != nil {
				gaps = append(gaps, "read error: "+rel)
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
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
				gaps = append(gaps, "cannot stat: "+rel)
				return nil
			}
			addFile(full, rel, fi)
			return nil
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, gaps
}

func openNativeFile(file nativeFile) (*os.File, error) {
	if file.path == "" {
		return nil, errors.New("native file path unavailable")
	}
	f, err := os.OpenFile(file.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
			gaps = append(gaps, "copy native session "+file.Name+": "+scrubNativeErr(err))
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

// scanJSONLines reads newline-delimited JSON with a bounded per-line buffer;
// oversized lines are skipped rather than unboundedly buffered.
func scanJSONLines(r io.Reader, fn func(line []byte)) {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	oversized := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && !oversized {
			if len(buf)+len(chunk) > nativeMaxLine {
				buf = nil
				oversized = true
			} else {
				buf = append(buf, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if !oversized && len(buf) > 0 {
			line := bytes.TrimSpace(buf)
			if len(line) > 0 {
				fn(line)
			}
		}
		buf = buf[:0]
		oversized = false
		if err != nil {
			return
		}
	}
}

func scanNativeFile(f *archivedNative, fn func(line []byte)) {
	file, err := os.Open(f.LocalPath)
	if err != nil {
		return
	}
	defer file.Close()
	var r io.Reader = file
	var zr *zstd.Decoder
	if f.Encoding == "zstd" {
		zr, err = zstd.NewReader(file)
		if err != nil {
			return
		}
		defer zr.Close()
		r = zr
	}
	scanJSONLines(r, fn)
}

func decodeJSONObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) > 0 && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func jsonInt(raw json.RawMessage) (int64, bool) {
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&n) != nil {
		return 0, false
	}
	if v, err := n.Int64(); err == nil {
		return v, true
	}
	f, err := n.Float64()
	if err != nil || f < 0 {
		return 0, false
	}
	return int64(f), true
}

func usageCounters(raw json.RawMessage) (in, out int64, ok bool) {
	m, valid := decodeJSONObject(raw)
	if !valid {
		return 0, 0, false
	}
	for _, k := range []string{"input_tokens", "prompt_tokens", "input"} {
		if v, found := jsonInt(m[k]); found {
			in, ok = v, true
			break
		}
	}
	outOK := false
	for _, k := range []string{"output_tokens", "completion_tokens", "output"} {
		if v, found := jsonInt(m[k]); found {
			out, outOK = v, true
			break
		}
	}
	return in, out, ok || outOK
}

type nativeFacts struct {
	Session string
	Model   string
	Usage   protocol.IntakeUsage
	seen    map[string]bool
}

func (f *nativeFacts) request(key string, rawUsage json.RawMessage) {
	if key != "" {
		if f.seen[key] {
			return
		}
		f.seen[key] = true
	}
	f.Usage.Requests++
	if in, out, ok := usageCounters(rawUsage); ok {
		f.Usage.InputTokens += in
		f.Usage.OutputTokens += out
	}
}

func extractNativeFacts(cli string, files []archivedNative) (session, model string, usage protocol.IntakeUsage) {
	facts := &nativeFacts{seen: map[string]bool{}}
	for i := range files {
		f := &files[i]
		lineNo := 0
		switch cli {
		case intakeNativePi:
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type     string          `json:"type"`
					ID       string          `json:"id"`
					ModelID  string          `json:"modelId"`
					Provider string          `json:"provider"`
					Message  json.RawMessage `json:"message"`
				}
				if json.Unmarshal(line, &row) != nil {
					return
				}
				switch row.Type {
				case "session":
					if facts.Session == "" && row.ID != "" {
						facts.Session = row.ID
					}
				case "model_change":
					if facts.Model == "" && row.ModelID != "" {
						facts.Model = row.ModelID
					}
				case "message":
					m, ok := decodeJSONObject(row.Message)
					if !ok || jsonString(m["role"]) != "assistant" {
						return
					}
					if facts.Model == "" {
						if v := jsonString(m["model"]); v != "" {
							facts.Model = v
						}
					}
					key := row.ID
					if key == "" {
						key = fmt.Sprintf("pi:%d:%d", i, lineNo)
					} else {
						key = "pi:" + key
					}
					facts.request(key, m["usage"])
				}
			})
		case intakeNativeClaude:
			assistantSeen := false
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type      string          `json:"type"`
					Subtype   string          `json:"subtype"`
					SessionID string          `json:"sessionId"`
					RequestID string          `json:"requestId"`
					Message   json.RawMessage `json:"message"`
					Usage     json.RawMessage `json:"usage"`
				}
				if json.Unmarshal(line, &row) != nil {
					return
				}
				if facts.Session == "" && row.SessionID != "" {
					facts.Session = row.SessionID
				}
				switch row.Type {
				case "assistant":
					m, ok := decodeJSONObject(row.Message)
					if !ok {
						return
					}
					assistantSeen = true
					if facts.Model == "" {
						if v := jsonString(m["model"]); v != "" {
							facts.Model = v
						}
					}
					id := jsonString(m["id"])
					if id == "" {
						id = row.RequestID
					}
					if id == "" {
						id = fmt.Sprintf("%d:%d", i, lineNo)
					}
					facts.request("claude:"+id, m["usage"])
				case "result":
					if assistantSeen {
						return
					}
					facts.request(fmt.Sprintf("claude-result:%d:%d", i, lineNo), row.Usage)
				}
			})
		case intakeNativeCodex:
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type    string          `json:"type"`
					Payload json.RawMessage `json:"payload"`
				}
				if json.Unmarshal(line, &row) != nil {
					return
				}
				payload, ok := decodeJSONObject(row.Payload)
				if !ok {
					return
				}
				switch row.Type {
				case "session_meta":
					if facts.Session == "" {
						if v := jsonString(payload["session_id"]); v != "" {
							facts.Session = v
						} else if v := jsonString(payload["id"]); v != "" {
							facts.Session = v
						}
					}
					if facts.Model == "" {
						facts.Model = jsonString(payload["model"])
					}
				case "turn_context":
					if facts.Model == "" {
						facts.Model = jsonString(payload["model"])
					}
				case "token_usage_record":
					if facts.Model == "" {
						facts.Model = jsonString(payload["model"])
					}
					id := jsonString(payload["response_id"])
					if id == "" {
						id = fmt.Sprintf("%d:%d", i, lineNo)
					}
					facts.request("codex:"+id, payload["usage"])
				case "event_msg":
					if jsonString(payload["type"]) != "token_count" {
						return
					}
					usageRaw := payload["usage"]
					if len(bytes.TrimSpace(usageRaw)) == 0 {
						if info, ok := decodeJSONObject(payload["info"]); ok {
							usageRaw = info["last_token_usage"]
						}
					}
					id := jsonString(payload["response_id"])
					if id == "" {
						id = fmt.Sprintf("codex-count:%d:%d", i, lineNo)
					}
					facts.request("codex:"+id, usageRaw)
				}
			})
		}
	}
	return facts.Session, facts.Model, facts.Usage
}

// joinNativeGaps bounds deterministic gap text for the record's Missing field.
func joinNativeGaps(gaps []string) string {
	if len(gaps) == 0 {
		return ""
	}
	unique := make([]string, 0, len(gaps))
	seen := map[string]bool{}
	for _, g := range gaps {
		g = strings.TrimSpace(g)
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		unique = append(unique, g)
	}
	if len(unique) == 0 {
		return ""
	}
	s := strings.Join(unique, "; ")
	if len(s) > 900 {
		s = s[:900] + "…"
	}
	return strings.Join(strings.Fields(s), " ")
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

var _ = strconv.Itoa
