package github

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

const prFilesPageSize = 100

// GetPRChangedPaths reads complete changed-file evidence for the merge gate.
// A full first page is indeterminate. Reading only one page avoids combining
// pages from different PR revisions and stays below GitHub's 3,000-file cap.
func (c *Client) GetPRChangedPaths(ctx context.Context, repo config.Repo, number int) ([]string, error) {
	if !validRepo(repo.Repo) || number <= 0 {
		return nil, fmt.Errorf("read PR changed files: a configured repository and positive PR number are required")
	}
	endpoint := fmt.Sprintf("repos/%s/pulls/%d/files?per_page=%d", repoSlug(repo), number, prFilesPageSize)
	out, err := c.apiGET(ctx, repo, endpoint)
	if err != nil {
		return nil, fmt.Errorf("read PR #%d changed files: %w", number, err)
	}
	var files []struct {
		Filename string `json:"filename"`
		Previous string `json:"previous_filename"`
		Status   string `json:"status"`
	}
	if !utf8.Valid(out) || json.Unmarshal(out, &files) != nil || files == nil {
		return nil, fmt.Errorf("PR #%d changed files response is not a valid JSON file list", number)
	}
	if len(files) >= prFilesPageSize {
		return nil, fmt.Errorf("PR #%d changed files reached the %d-file limit; inspect the full diff on GitHub", number, prFilesPageSize)
	}

	paths := make([]string, 0, len(files))
	seen := make(map[string]bool, len(files))
	for i, file := range files {
		if !validChangedPath(file.Filename) || seen[file.Filename] {
			return nil, fmt.Errorf("PR #%d changed files entry %d has a missing, invalid or duplicate filename", number, i+1)
		}
		switch file.Status {
		case "added", "removed", "modified", "changed", "unchanged", "renamed", "copied":
		default:
			return nil, fmt.Errorf("PR #%d changed files entry %d has a missing or unknown status", number, i+1)
		}
		seen[file.Filename] = true
		paths = append(paths, file.Filename)
		if file.Status == "renamed" || file.Previous != "" {
			if !validChangedPath(file.Previous) || file.Previous == file.Filename {
				return nil, fmt.Errorf("PR #%d changed files entry %d has a missing or invalid previous filename", number, i+1)
			}
			paths = append(paths, file.Previous)
		}
	}
	return paths, nil
}

func validChangedPath(name string) bool {
	// encoding/json substitutes RuneError for invalid UTF-16 surrogate pairs.
	// A path containing it cannot safely establish a negative match.
	return name != "" && name != "." && name != ".." && !path.IsAbs(name) &&
		!strings.HasPrefix(name, "../") && path.Clean(name) == name &&
		!strings.ContainsAny(name, "\x00"+string(utf8.RuneError))
}
