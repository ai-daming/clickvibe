package runner

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

// Pi silently creates a new session for an unrecognized --session-id. Resume
// only after verifying the stored session header and original working directory.
func piSession(dir, id, cwd string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("pi resume requires a session directory")
	}
	if _, err := uuid.Parse(id); err != nil {
		return "", fmt.Errorf("invalid pi session ID")
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*_"+id+".jsonl"))
	if err != nil || len(matches) != 1 {
		return "", fmt.Errorf("pi session file was not uniquely identified")
	}
	f, err := os.Open(matches[0])
	if err != nil {
		return "", err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	if !scan.Scan() {
		return "", fmt.Errorf("pi session header is missing")
	}
	var header struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Cwd  string `json:"cwd"`
	}
	if err := json.Unmarshal(scan.Bytes(), &header); err != nil || header.Type != "session" || header.ID != id {
		return "", fmt.Errorf("pi session header does not match")
	}
	want, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	got, err := filepath.EvalSymlinks(header.Cwd)
	if err != nil || want != got {
		return "", fmt.Errorf("pi session belongs to a different worktree")
	}
	return matches[0], nil
}
