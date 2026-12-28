package team

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

func memberCodexExec(argv []string) bool {
	if len(argv) < 3 || argv[len(argv)-1] != "-" {
		return false
	}
	for i := 1; i < len(argv)-1; i++ {
		switch argv[i] {
		case "-c", "--config", "-m", "--model", "-s", "--sandbox", "--profile", "-p":
			i++ // the value cannot be a subcommand
		case "exec":
			return true
		case "--":
			return false
		}
	}
	return false
}

// Isolated launches own session selection. A configured identity or
// "most recent" switch must not leak into a Worker, Lead or review turn.
func isolatedMemberArgs(argv []string) []string {
	switch nativeCLIFor(argv) {
	case nativeCLIClaude:
		return withoutMemberSessionOptions(argv, []string{"--session-id", "--resume", "-r"}, []string{"--continue", "-c", "--fork-session"})
	case nativeCLIPi:
		return withoutMemberSessionOptions(argv, []string{"--session-dir", "--session-id", "--session", "--fork"}, []string{"--continue", "-c", "--resume", "-r"})
	case nativeCLICodex:
		if memberCodexExec(argv) {
			// resume is a subcommand, not part of an exec option's value.
			return cleanCodexResume(argv)
		}
	}
	return argv
}

func (g *memberSession) args(argv []string) []string {
	if g == nil {
		return argv
	}
	switch g.cli {
	case nativeCLIClaude:
		flag := "--session-id"
		if g.file != "" {
			flag = "--resume"
		}
		return append([]string{argv[0], flag, g.id}, argv[1:]...)
	case nativeCLIPi:
		return piMemberSessionArgs(argv, g.dir, g.id)
	case nativeCLICodex:
		if g.file != "" {
			return append(append([]string(nil), argv[:len(argv)-1]...), "resume", g.id, "-")
		}
	}
	return argv
}

func piMemberSessionArgs(argv []string, dir, id string) []string {
	at := 1
	if len(argv) >= 3 && argv[1] == "-e" {
		// modeltools installs its steering extension at the front. Keep
		// that prefix intact while overriding Pi's session storage.
		at = 3
	}
	flags := []string{"--session-dir", dir}
	if id != "" {
		flags = append(flags, "--session-id", id)
	}
	return slices.Insert(slices.Clone(argv), at, flags...)
}

func cleanCodexResume(argv []string) []string {
	out := []string{argv[0]}
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case arg == "resume":
			// Positional ID may be omitted in a configured --last form.
			if i+1 < len(argv)-1 && !strings.HasPrefix(argv[i+1], "-") {
				i++
			}
		case arg == "--last":
		case slices.Contains([]string{"-c", "--config", "-m", "--model", "-s", "--sandbox", "--profile", "-p", "--add-dir", "-i", "--image", "-C", "--cd", "-o", "--output-last-message", "--color", "--output-schema", "--enable", "--disable"}, arg) && i+1 < len(argv):
			out = append(out, arg, argv[i+1])
			i++
		default:
			out = append(out, arg)
		}
	}
	return out
}

func withoutMemberSessionOptions(argv, values, switches []string) []string {
	clean := []string{argv[0]}
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			return append(clean, argv[i:]...)
		}
		flag, _, assigned := strings.Cut(arg, "=")
		if slices.Contains(switches, flag) {
			continue
		}
		if slices.Contains(values, flag) {
			// Claude --resume may be a bare switch.
			if !assigned && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
				i++
			}
			continue
		}
		clean = append(clean, arg)
	}
	return clean
}

func (g *memberSession) findFile(id string) (string, error) {
	if id == "" {
		return "", nil
	}
	files, gaps := discoverNativeFiles(g.cli, g.dir, nil)
	var match string
	for _, file := range files {
		base := filepath.Base(file.Name)
		switch g.cli {
		case nativeCLIClaude:
			if file.Kind != "claude_transcript" || base != id+".jsonl" {
				continue
			}
		case nativeCLIPi:
			if filepath.ToSlash(file.Name) != base || !memberPiFile(base, id) {
				continue
			}
		case nativeCLICodex:
			stem := strings.TrimSuffix(strings.TrimSuffix(base, ".zst"), ".jsonl")
			if file.Kind != "codex_rollout" || !strings.HasSuffix(stem, "-"+id) {
				continue
			}
		}
		if match != "" {
			return "", errors.New("multiple native files match the session identity")
		}
		match = file.path
	}
	if match == "" {
		for _, gap := range gaps {
			if gap.Reason == nativeGapReadError || gap.Reason == nativeGapUnsafeEntry {
				return "", errors.New(gap.String())
			}
		}
	}
	return match, nil
}

func memberPiFile(name, id string) bool {
	if name == id+".jsonl" {
		return true
	}
	prefix, ok := strings.CutSuffix(name, "_"+id+".jsonl")
	return ok && len(prefix) == len("2006-01-02T15-04-05-000Z") && piSessionTimestamp(prefix)
}

func codexOutputThread(stdout string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		var event struct {
			Type string `json:"type"`
			ID   string `json:"thread_id"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.Type == "thread.started" {
			return event.ID
		}
	}
	return ""
}

func (g *memberSession) codexRollouts() []nativeFile {
	files, _ := discoverNativeFiles(nativeCLICodex, g.dir, []string{"sessions"})
	return files
}

// When exec isn't configured for --json, the new rollout's session_meta
// identifies the thread. A pre-turn app-server fallback may leave a rollout
// too, so consider only files created during this particular exec.
func (g *memberSession) newCodexThread(before map[string]bool) string {
	if before == nil {
		return ""
	}
	var id string
	for _, file := range g.codexRollouts() {
		if before[file.Name] {
			continue
		}
		var meta struct {
			Type    string `json:"type"`
			Payload struct {
				ID string `json:"id"`
			} `json:"payload"`
		}
		err := readMemberJSONL(file.path, func(line []byte) bool {
			_ = json.Unmarshal(line, &meta)
			return false
		})
		if err != nil || meta.Type != "session_meta" || meta.Payload.ID == "" || id != "" {
			return ""
		}
		id = meta.Payload.ID
	}
	return id
}

// Read only the observation fields we need. Harvest owns the full evidence
// parse and keeps its existing native artifact format.
func readMemberJSONL(path string, visit func([]byte) bool) error {
	f, err := openNativeFile(nativeFile{path: path, Size: -1})
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".zst") {
		zr, err := newNativeZstdReader(f)
		if err != nil {
			return err
		}
		defer zr.Close()
		r = zr
	}
	scan := bufio.NewScanner(r)
	scan.Buffer(nil, nativeMaxLine)
	for scan.Scan() {
		if !visit(scan.Bytes()) {
			break
		}
	}
	return scan.Err()
}

func (g *memberSession) latestModel() string {
	var model string
	_ = readMemberJSONL(g.file, func(line []byte) bool {
		var event struct {
			Type     string `json:"type"`
			ModelID  string `json:"modelId"`
			Provider string `json:"provider"`
			Payload  struct {
				Model string `json:"model"`
			} `json:"payload"`
			Message struct {
				Role, Model, Provider string
			} `json:"message"`
		}
		if json.Unmarshal(line, &event) != nil {
			return true
		}
		switch {
		case g.cli == nativeCLICodex && event.Type == "turn_context" && event.Payload.Model != "":
			model = event.Payload.Model
		case g.cli == nativeCLIClaude && event.Type == "assistant" && event.Message.Model != "" && event.Message.Model != "<synthetic>":
			model = event.Message.Model
		case g.cli == nativeCLIPi && event.Type == "model_change" && event.ModelID != "":
			model = event.Provider + "/" + event.ModelID
		case g.cli == nativeCLIPi && event.Type == "message" && event.Message.Role == "assistant" && event.Message.Model != "":
			model = event.Message.Provider + "/" + event.Message.Model
		}
		return true
	})
	return model
}

func memberModelConfig(cli string) [32]byte {
	var key, defaultDir string
	var files []string
	switch cli {
	case nativeCLICodex:
		key, defaultDir, files = "CODEX_HOME", ".codex", []string{"config.toml"}
	case nativeCLIClaude:
		key, defaultDir, files = "CLAUDE_CONFIG_DIR", ".claude", []string{"settings.json"}
	case nativeCLIPi:
		key, defaultDir, files = "PI_CODING_AGENT_DIR", ".pi/agent", []string{"settings.json", "models.json"}
	}
	src, _ := cliStateSource(key, defaultDir)
	h := sha256.New()
	fmt.Fprintln(h, src)
	if src != "" {
		for _, name := range files {
			if f, err := os.Open(filepath.Join(src, name)); err == nil {
				fmt.Fprintln(h, name)
				_, _ = io.CopyN(h, f, 1<<20)
				_ = f.Close()
			}
		}
	}
	return [32]byte(h.Sum(nil))
}

func memberPiJournalFile(name string) bool {
	stem, ok := strings.CutSuffix(name, ".jsonl")
	if !ok {
		return false
	}
	if strings.ContainsRune(name, '/') {
		return false
	}
	if _, id, ok := strings.Cut(stem, "_"); ok {
		stem = id
	}
	_, err := uuid.Parse(stem)
	return err == nil && memberPiFile(name, stem)
}

func piSessionTimestamp(value string) bool {
	_, err := time.Parse("2006-01-02T15-04-05.000Z", value[:19]+"."+value[20:])
	return value[19] == '-' && err == nil
}

// A rejected thread/resume is distinct from an unavailable RPC method or
// broken transport. Do not route an actual state or provider error to exec.
type codexThreadResumeError struct {
	message string
}

func (e *codexThreadResumeError) Error() string { return "Codex thread/resume: " + e.message }

// As with a fresh privateCLI, start from host auth when it changes between
// rounds. Unix links already follow the host file. Windows copies and files
// replaced by an in-sandbox rotation need to be refreshed explicitly.
func (g *memberSession) refreshCodexAuth() error {
	host, err := codexHostDir()
	if err != nil {
		return err
	}
	src, dest := filepath.Join(host, "auth.json"), filepath.Join(g.dir, "auth.json")
	// For a Unix manifest symlink the original already resolves to src.
	if info, err := os.Lstat(dest); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	raw, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		if g.hostAuth != "" {
			if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
				return err
			}
			g.hostAuth = ""
		}
		return nil
	}
	if err != nil {
		return err
	}
	digest := stateAuthDigest(raw)
	if digest == g.hostAuth {
		return nil
	}
	if private, err := readPrivateStateAuth(dest); err != nil || stateAuthDigest(private) != digest {
		if err := writeAuthFileAtomic(dest, raw); err != nil {
			return err
		}
	}
	g.hostAuth = digest
	return nil
}
