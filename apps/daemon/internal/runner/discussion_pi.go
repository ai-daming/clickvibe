package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

func discussionPiFile(id string) string { return "discussion_" + id + ".jsonl" }

// adoptDiscussionPi copies a discussion's Pi session into the daemon session
// directory once, preserving the original file and never overwriting a target.
func adoptDiscussionPi(topicDir, sessionDir, workDir, id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return fmt.Errorf("invalid pi session ID")
	}
	if st, err := os.Stat(workDir); err != nil {
		return fmt.Errorf("stat pi work directory: %w", err)
	} else if !st.IsDir() {
		return fmt.Errorf("pi work directory is not a directory")
	}
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return fmt.Errorf("create pi session directory: %w", err)
	}
	matches, err := filepath.Glob(filepath.Join(sessionDir, "*_"+id+".jsonl"))
	if err != nil || len(matches) > 1 {
		return fmt.Errorf("pi session file was not uniquely identified")
	}
	if len(matches) == 1 {
		_, err = piSession(sessionDir, id, workDir)
		return err
	}

	in, err := os.Open(filepath.Join(topicDir, "pi.jsonl"))
	if err != nil {
		return fmt.Errorf("open discussion pi session: %w", err)
	}
	defer in.Close()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("discussion pi session is not a regular file")
	}
	reader := bufio.NewReader(in)
	headerLine, err := reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read discussion pi session: %w", err)
	}
	var header map[string]json.RawMessage
	if err := json.Unmarshal(headerLine, &header); err != nil {
		return fmt.Errorf("invalid pi session header")
	}
	var kind, hid, cwd string
	if json.Unmarshal(header["type"], &kind) != nil || kind != "session" ||
		json.Unmarshal(header["id"], &hid) != nil || hid != id ||
		json.Unmarshal(header["cwd"], &cwd) != nil || !sameWorktreeCwd(cwd, topicDir) {
		return fmt.Errorf("pi session header does not match")
	}
	cwdJSON, err := json.Marshal(workDir)
	if err != nil {
		return fmt.Errorf("encode pi session cwd: %w", err)
	}
	header["cwd"] = cwdJSON

	tmp, err := os.CreateTemp(sessionDir, "discussion-*.tmp")
	if err != nil {
		return fmt.Errorf("create pi session file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	defer tmp.Close()
	if err := json.NewEncoder(tmp).Encode(header); err != nil {
		return fmt.Errorf("write pi session header: %w", err)
	}
	if _, err := io.Copy(tmp, reader); err != nil {
		return fmt.Errorf("write pi session body: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync pi session file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close pi session file: %w", err)
	}
	target := filepath.Join(sessionDir, discussionPiFile(id))
	if err := os.Link(tmpName, target); err != nil && !os.IsExist(err) {
		return fmt.Errorf("link pi session file: %w", err)
	}
	_, err = piSession(sessionDir, id, workDir)
	return err
}

func sameWorktreeCwd(cwd, topicDir string) bool {
	if filepath.Base(cwd) != "repo" {
		return false
	}
	got, err := os.Stat(filepath.Dir(cwd))
	if err != nil {
		return false
	}
	topic, err := os.Stat(topicDir)
	if err != nil {
		return false
	}
	return os.SameFile(got, topic)
}
