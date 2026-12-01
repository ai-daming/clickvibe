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

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var ErrNoLog = errors.New("runlog: no raw log for run")

type Page struct {
	Entries    []json.RawMessage `json:"entries"`
	NextOffset int               `json:"next_offset"`
	HasMore    bool              `json:"has_more"`
}

const maxLimit = 1000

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

func scan(root, path string, read func([]byte) bool) error {
	f, err := openWithin(root, path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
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
	f, err := scope.Open(relative)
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
