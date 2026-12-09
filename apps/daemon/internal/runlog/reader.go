package runlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var ErrNoLog = errors.New("runlog: no raw log for run")

type Page struct {
	Entries    []json.RawMessage `json:"entries"`
	NextOffset int               `json:"next_offset"`
	HasMore    bool              `json:"has_more"`
}

const maxLimit = 1000
const maxRawLineBytes = 16 << 20

func Read(root string, run store.Run, offset, limit int) (Page, error) {
	offset, limit = max(0, offset), min(maxLimit, max(1, limit))
	page := Page{Entries: []json.RawMessage{}, NextOffset: offset}
	count := 0
	err := scan(root, run.LogPath, func(line []byte) bool {
		if count < offset {
			count++
			return true
		}
		if len(page.Entries) == limit {
			page.HasMore = true
			return false
		}
		page.Entries = append(page.Entries, bytes.Clone(line))
		return true
	})
	page.NextOffset += len(page.Entries)
	return page, err
}

func Tail(root string, run store.Run, limit int) (Page, error) {
	limit = min(maxLimit, max(1, limit))
	buffer := make([]json.RawMessage, limit)
	total := 0
	err := scan(root, run.LogPath, func(line []byte) bool {
		buffer[total%limit] = append(buffer[total%limit][:0], line...)
		total++
		return true
	})
	result := Page{Entries: make([]json.RawMessage, 0, min(total, limit)), NextOffset: total}
	for i := max(0, total-limit); i < total; i++ {
		result.Entries = append(result.Entries, buffer[i%limit])
	}
	return result, err
}

func Prompt(root string, run store.Run) ([]byte, error) {
	f, err := openWithin(root, run.PromptPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// codexUsageMethod is the Codex app-server notification that reports token
// usage for the active thread; the driver persists each raw frame verbatim
// as Entry.Detail of a turn entry.
const codexUsageMethod = "thread/tokenUsage/updated"

var codexUsageFrame = []byte(codexUsageMethod)

// LastCodexInputTokens returns the input tokens of the most recent single
// model call, read from the newest Codex thread/tokenUsage/updated frame in
// the persisted turn's raw log (params.tokenUsage.last.inputTokens).
// Deliberately not total.inputTokens or the top-level tokens_in: both
// accumulate across many model calls and would overstate the current
// context evidence. The log is streamed once and only the extracted reading
// is retained. It returns 0 when the log is absent, unreadable, malformed,
// contains no usage frame, or the newest frame's reading is missing or not
// positive — context evidence is gathered best-effort, so a missing reading
// must never block a launch or fall back to stale evidence.
func LastCodexInputTokens(root string, turn store.ActorTurn) int {
	latest := 0
	if err := scan(root, turn.LogPath, func(line []byte) bool {
		// Cheap pre-filter keeps unrelated (possibly large) details
		// unmarshalled: only lines that mention the frame are parsed.
		if !bytes.Contains(line, codexUsageFrame) {
			return true
		}
		var probe struct {
			Detail struct {
				Method string `json:"method"`
				Params struct {
					TokenUsage struct {
						Last struct {
							InputTokens int `json:"inputTokens"`
						} `json:"last"`
					} `json:"tokenUsage"`
				} `json:"params"`
			} `json:"detail"`
		}
		parseErr := json.Unmarshal(line, &probe)
		// A frame is identified by its native method field; a line that merely
		// quotes the frame name inside unrelated detail is not a frame, so a
		// preceding complete usage frame keeps counting.
		if probe.Detail.Method != codexUsageMethod {
			return true
		}
		// The newest frame decides: a missing, malformed, or non-positive
		// reading yields zero instead of stale evidence from an earlier one.
		reading := probe.Detail.Params.TokenUsage.Last.InputTokens
		if parseErr != nil || reading <= 0 {
			latest = 0
			return true
		}
		latest = reading
		return true
	}); err != nil {
		// A corrupt or otherwise unreadable log destroys ordering guarantees,
		// so no reading rather than possibly stale evidence.
		return 0
	}
	// latest is already normalized: 0 for invalid readings, else a positive
	// one.
	return latest
}

func scan(root, path string, read func([]byte) bool) error {
	f, err := openWithin(root, path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxRawLineBytes)
	sc.Split(completeLine)
	for sc.Scan() {
		line := sc.Bytes()
		if !json.Valid(line) {
			return errors.New("runlog: invalid NDJSON line")
		}
		if !read(line) {
			return nil
		}
	}
	return sc.Err()
}

func completeLine(data []byte, atEOF bool) (int, []byte, error) {
	if newline := bytes.IndexByte(data, '\n'); newline >= 0 {
		return newline + 1, data[:newline], nil
	}
	if atEOF {
		// An interrupted final write may leave a partial record.
		return len(data), nil, nil
	}
	return 0, nil, nil
}

func openWithin(root, path string) (*os.File, error) {
	if root == "" || path == "" {
		return nil, ErrNoLog
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return nil, errors.New("runlog: path escapes log root")
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoLog
		}
		return nil, err
	}
	defer scope.Close()
	// O_NONBLOCK keeps a named pipe in the log root from blocking the open
	// until a writer appears (a no-op on regular files): the regular-file
	// check below rejects it immediately instead of stalling callers.
	f, err := scope.OpenFile(relative, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoLog
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("runlog: expected a regular file for %q", relative)
	}
	return f, nil
}
