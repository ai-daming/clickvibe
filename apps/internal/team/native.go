package team

// CLI adapters and native session capture for Codex, Claude and Pi (#637).
//
// The Team runs each model CLI inside a private, writable state directory.
// Ephemeral directories are removed when the launch returns. This adapter knows, for each supported CLI, which session files
// are native session evidence inside that directory, which argv flags
// disable persistence, and how to copy exactly those allowlisted bytes into
// the launch journal before the private directory is removed.
//
// Capture has no switch (#705): a legacy persistence-disable flag is
// removed from the launch argv before exec (sanitizeSessionlessArgs), so
// the CLI always writes its native sessions where the launch journal can
// spool them. The disabled-by-flag gap below remains as the classification
// for historical records, which stay readable.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	nativeCLICodex  = "codex"
	nativeCLIClaude = "claude"
	nativeCLIPi     = "pi"

	// nativeSpoolPrefix is the spool-relative directory where allowlisted
	// native session files are stored, keeping their relative allowlist
	// name below it. The journal treats every spool file as an original.
	nativeSpoolPrefix = "native"
	// nativeEvidenceName is the spool-relative normalized evidence file.
	nativeEvidenceName = "evidence.json"
	// nativeMaxLine bounds one native JSONL line parsed for evidence. The
	// exact raw bytes are always preserved by the spool regardless.
	nativeMaxLine = 32 << 20
)

// Stable gap reasons. Journal summaries carry the formatted gap text, and
// the evidence file keeps the structured reason so readers never have to
// guess from wording.
const (
	nativeGapDisabledByFlag  = "disabled-by-flag"
	nativeGapExpectedMissing = "expected-missing"
	nativeGapMalformedRecord = "malformed-record"
	nativeGapTruncatedRecord = "truncated-record"
	nativeGapOversizedLine   = "oversized-line"
	nativeGapUnsafeEntry     = "unsafe-entry"
	nativeGapReadError       = "read-error"
	nativeGapUnsupportedCLI  = "unsupported-cli"
)

// nativeGap is one explicit, bounded gap in native evidence capture.
type nativeGap struct {
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
	File   string `json:"file,omitempty"` // allowlisted relative name only, never a private absolute path
	Line   int    `json:"line,omitempty"`
}

func (g nativeGap) String() string {
	s := g.Reason
	if g.File != "" {
		s += " " + g.File
		if g.Line > 0 {
			s += fmt.Sprintf(":%d", g.Line)
		}
	}
	if g.Detail != "" {
		s += ": " + g.Detail
	}
	return s
}

// nativeFile is one allowlisted native session file discovered inside the
// private CLI state directory. Name is relative to that directory using
// forward slashes; Path is private to this process and never serialized.
type nativeFile struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Format   string `json:"format,omitempty"`
	Encoding string `json:"encoding,omitempty"` // "" (plain) or "zstd"
	Size     int64  `json:"size"`
	Modified string `json:"modified,omitempty"`
	path     string
}

// nativeCapturePlan is the per-launch capture plan for one CLI invocation.
type nativeCapturePlan struct {
	CLI           string
	StateDir      string
	Roots         []string
	DisabledFlags []string
	Persistence   bool
	Notes         []string
	// Switch facts (#645): set only when the launch is a fallback
	// attempt; absent on a first attempt and on recovery rescans, where
	// the cause of a previous round's failure is unknowable.
	Attempt          int
	PreviousProvider string
	PreviousModel    string
	SwitchReason     string
	// HostOS/HostArch are the runtime platform of the process that built
	// this plan — the launcher that actually spawned the CLI (#824). They
	// are recorded at launch time from the launcher's own runtime, never
	// from a compile target, dispatch machine label or model self-report,
	// and never backfilled: the recovery path builds its plan without
	// them, so a salvaged spool keeps them absent.
	HostOS   string
	HostArch string
	// Launch is the spool's own dispatch identity. It is archived inside
	// usage.json so two launches with identical facts never share one
	// content digest across the original store.
	Launch LaunchIdent
	// Sel carries the actual launch's credential-selection facts (#1194):
	// the configured position before cooldown filtering, the provably
	// skipped candidates, the launch start and the recognized credential.
	// It is set only by the live launch path; a recovery rescan builds its
	// plan without it, so recovery never fabricates a selection.
	Sel *launchSelection
}

// nativeCLIFor returns the supported CLI base name of argv[0], or "".
// The identity follows protocol.CommandName: the exact basename elsewhere,
// and on Windows the actual executable form — case-insensitive with the
// .exe and .cmd entry suffixes ignored. It never replaces the configured
// path or any authorization judgment.
func nativeCLIFor(argv []string) string {
	switch name := protocol.CommandName(argv); name {
	case nativeCLICodex, nativeCLIClaude, nativeCLIPi:
		return name
	}
	return ""
}

// nativeJournalRoots mirrors the CLIJournalRoots contract: the native
// session-side subpaths each supported CLI keeps inside its private state.
func nativeJournalRoots(cli string) []string {
	switch cli {
	case nativeCLICodex:
		return []string{"sessions", "history.jsonl"}
	case nativeCLIClaude:
		return []string{"projects"}
	case nativeCLIPi:
		return []string{"sessions"}
	}
	return nil
}

// nativeDisableFlag reports the canonical persistence-disable flag when arg
// disables persistence for cli. An explicit false value is not a disable.
func nativeDisableFlag(cli, arg string) string {
	flag := map[string]string{
		nativeCLICodex:  "--ephemeral",
		nativeCLIClaude: "--no-session-persistence",
		nativeCLIPi:     "--no-session",
	}[cli]
	if flag == "" {
		return ""
	}
	if arg == flag || boolFlagTrue(arg, flag) {
		return flag
	}
	return ""
}

// nativeDisabledFlags reports the known persistence-disable flags present
// in argv before the option terminator. Only flags that actually disable
// persistence are reported; an explicit false value is not a disable.
func nativeDisabledFlags(argv []string) []string {
	cli := nativeCLIFor(argv)
	if cli == "" {
		return nil
	}
	var out []string
	add := func(flag string) {
		for _, f := range out {
			if f == flag {
				return
			}
		}
		out = append(out, flag)
	}
	for _, a := range argv[1:] {
		if a == "--" {
			break
		}
		if f := nativeDisableFlag(cli, a); f != "" {
			add(f)
		}
	}
	return out
}

// sanitizeSessionlessArgs removes the known persistence-disable flags from
// a launch argv before exec (#705): capture has no switch, so a legacy
// configuration that still carries codex --ephemeral, claude
// --no-session-persistence or pi --no-session gets those arguments dropped
// and the CLI always writes its native sessions into the private state
// directory the launch journal spools. Flags after the option terminator
// and explicit false values are kept. The configured member argv is never
// mutated — the caller receives a fresh slice only when something was
// removed. The returned list names what was dropped so the run log stays
// honest about the legacy configuration; historical disabled-by-flag
// records are never rewritten.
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

// nativeSessionlessFlag returns the first known disable flag, or "".
func nativeSessionlessFlag(argv []string) string {
	if flags := nativeDisabledFlags(argv); len(flags) > 0 {
		return flags[0]
	}
	return ""
}

// planNativeCapture builds the per-launch plan from argv and the private
// CLI state directory. It preserves argv and only reports what it observes.
func planNativeCapture(argv []string, stateDir string) nativeCapturePlan {
	cli := nativeCLIFor(argv)
	flags := nativeDisabledFlags(argv)
	p := nativeCapturePlan{
		CLI:           cli,
		StateDir:      stateDir,
		Roots:         nativeJournalRoots(cli),
		DisabledFlags: flags,
		Persistence:   cli != "" && len(flags) == 0,
		// The launcher's own platform, read in the process that is about
		// to exec the CLI (#824). A cross-compiled CLI on this host still
		// records this host, because this host is what actually ran it.
		HostOS:   runtime.GOOS,
		HostArch: runtime.GOARCH,
	}
	for _, flag := range flags {
		p.Notes = append(p.Notes, fmt.Sprintf("legacy persistence-disable flag %s keeps native session capture unavailable; raw stream capture continues; remove %s to persist native sessions", flag, flag))
	}
	return p
}

// discoverNativeFiles walks only the allowlisted native-session roots of
// the private CLI state directory. Symlinks and non-regular entries are
// never followed; disallowed regular files are ignored, not copied.
//
// discoverNativeFilesOutcome is the full discovery result: the allowlisted
// files, the explicit gaps and how many of those gaps are I/O failures
// (read errors, not the typed unsafe-entry observations). That count is the
// capture's shared outcome with the copy step: a discovery I/O failure
// means the source may still hold uncaptured bytes even when nothing else
// was found or spooled.
type nativeDiscovery struct {
	files      []nativeFile
	gaps       []nativeGap
	ioFailures int
}

func discoverNativeFiles(cli, stateDir string, roots []string) ([]nativeFile, []nativeGap) {
	d := discoverNativeFilesOutcome(cli, stateDir, roots)
	return d.files, d.gaps
}

func discoverNativeFilesOutcome(cli, stateDir string, roots []string) nativeDiscovery {
	var d nativeDiscovery
	if cli == "" || stateDir == "" {
		return d
	}
	if len(roots) == 0 {
		roots = nativeJournalRoots(cli)
	}
	var files []nativeFile
	var gaps []nativeGap
	ioFailures := 0
	// readGap records an I/O failure gap: the source may still hold
	// uncaptured bytes, so the capture outcome counts it as a read failure.
	readGap := func(g nativeGap) {
		gaps = append(gaps, g)
		ioFailures++
	}
	seen := map[string]bool{}
	addFile := func(full, rel string, info fs.FileInfo) {
		kind, format, encoding, ok := nativeFileAllowlist(cli, rel)
		if !ok || seen[rel] {
			return
		}
		seen[rel] = true
		files = append(files, nativeFile{
			Name: rel, Kind: kind, Format: format, Encoding: encoding,
			Size: info.Size(), Modified: info.ModTime().UTC().Format(time.RFC3339Nano),
			path: full,
		})
	}
	// Managed Pi sessions use an explicit flat --session-dir. Keep
	// scanning the original sessions root for ephemeral launches.
	if cli == nativeCLIPi {
		entries, err := os.ReadDir(stateDir)
		if err != nil && !os.IsNotExist(err) {
			readGap(nativeGap{Reason: nativeGapReadError, Detail: scrubNativeErr(err, stateDir)})
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !memberPiJournalFile(entry.Name()) {
				continue
			}
			if info, err := entry.Info(); err == nil {
				addFile(filepath.Join(stateDir, entry.Name()), entry.Name(), info)
			} else {
				readGap(nativeGap{Reason: nativeGapReadError, File: entry.Name(), Detail: scrubNativeErr(err, stateDir)})
			}
		}
	}
	for _, root := range roots {
		if root == "" || filepath.IsAbs(root) || strings.Contains(root, "..") {
			gaps = append(gaps, nativeGap{Reason: nativeGapUnsafeEntry, Detail: "invalid capture root"})
			continue
		}
		rootRel := path.Clean(filepath.ToSlash(root))
		if rootRel == "." || strings.HasPrefix(rootRel, "../") || rootRel == ".." {
			gaps = append(gaps, nativeGap{Reason: nativeGapUnsafeEntry, Detail: "invalid capture root"})
			continue
		}
		src := filepath.Join(stateDir, filepath.FromSlash(rootRel))
		info, err := os.Lstat(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			readGap(nativeGap{Reason: nativeGapReadError, File: rootRel, Detail: scrubNativeErr(err, stateDir)})
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			gaps = append(gaps, nativeGap{Reason: nativeGapUnsafeEntry, File: rootRel, Detail: "symlink root is not followed"})
			continue
		}
		if info.Mode().IsRegular() {
			addFile(src, rootRel, info)
			continue
		}
		if !info.IsDir() {
			gaps = append(gaps, nativeGap{Reason: nativeGapUnsafeEntry, File: rootRel, Detail: "root is not a regular file or directory"})
			continue
		}
		werr := filepath.WalkDir(src, func(full string, d fs.DirEntry, err error) error {
			if err != nil {
				rel, _ := filepath.Rel(stateDir, full)
				readGap(nativeGap{Reason: nativeGapReadError, File: filepath.ToSlash(rel), Detail: scrubNativeErr(err, stateDir)})
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if full == src {
				return nil
			}
			rel, rerr := filepath.Rel(stateDir, full)
			if rerr != nil {
				readGap(nativeGap{Reason: nativeGapReadError, File: rootRel, Detail: "relative path unavailable"})
				return nil
			}
			rel = filepath.ToSlash(rel)
			if d.Type()&os.ModeSymlink != 0 {
				gaps = append(gaps, nativeGap{Reason: nativeGapUnsafeEntry, File: rel, Detail: "symlink is not followed"})
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				gaps = append(gaps, nativeGap{Reason: nativeGapUnsafeEntry, File: rel, Detail: "entry is not a regular file"})
				return nil
			}
			fi, ierr := d.Info()
			if ierr != nil {
				readGap(nativeGap{Reason: nativeGapReadError, File: rel, Detail: scrubNativeErr(ierr, stateDir)})
				return nil
			}
			addFile(full, rel, fi)
			return nil
		})
		if werr != nil {
			readGap(nativeGap{Reason: nativeGapReadError, File: rootRel, Detail: scrubNativeErr(werr, stateDir)})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return nativeDiscovery{files: files, gaps: gaps, ioFailures: ioFailures}
}

// nativeFileAllowlist decides exactly which files under the private CLI
// state are native session evidence. Configuration, credentials, caches,
// databases and unrelated project files are never selected.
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
	case nativeCLICodex:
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
	case nativeCLIClaude:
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
	case nativeCLIPi:
		if (strings.HasPrefix(clean, "sessions/") && strings.HasSuffix(clean, ".jsonl")) || memberPiJournalFile(clean) {
			return "pi_session", "pi-session-jsonl", "", true
		}
	}
	return "", "", "", false
}

func boundedNativeErr(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, err.Error())
	if len(msg) > 200 {
		msg = msg[:200] + "…[truncated]"
	}
	return msg
}

// openNativeFile opens one discovered allowlisted file without following a
// symlink and without blocking on a FIFO. The caller closes the file.
func openNativeFile(file nativeFile) (*os.File, error) {
	if file.path == "" {
		return nil, errors.New("native file path unavailable")
	}
	f, err := openReadNoFollow(file.path)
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

// streamNativeFile streams the exact discovered bytes to w (when non-nil)
// and returns the byte count and lowercase SHA-256 digest.
func streamNativeFile(file nativeFile, w io.Writer) (int64, string, error) {
	f, err := openNativeFile(file)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	dst := io.Writer(h)
	if w != nil {
		dst = io.MultiWriter(w, h)
	}
	n, err := io.Copy(dst, f)
	if err != nil {
		return n, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}
