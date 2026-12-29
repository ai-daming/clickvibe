package team

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// An operator may check a device from the host, outside the task sandbox.
// This receipt is a historical observation, never a command or credential.
// Only the trusted probe writes it. No job input triggers a host connection.
type hostReceipt struct {
	Device   string
	Digest   string
	Feedback string
	Observed time.Time
	HyperV   string
	VMTools  *bool `json:"vm_tools"`
	Image    string
	Runner   *bool
}

func observationPath(root string, j p.Job) string {
	key := sha256.Sum256([]byte(j.Project.Name + "\x00" + j.Project.Repo + "\x00" + j.Issue.ID))
	return filepath.Join(root, fmt.Sprintf("%x.host.json", key))
}

var deviceLabel = regexp.MustCompile(`^[\p{L}\p{N}_-]{1,40}$`)

// Bind to the same requirement and current human thread across reclaims.
// Reconstruct a bounded message from typed facts, never remote stdout.
func hostObservation(root string, j p.Job, feedback string, now time.Time) string {
	if j.Project.Kind != "github" || j.Project.Name == "" || j.Project.Repo == "" || j.Issue.ID == "" || j.Digest == "" || feedback == "" || j.Queue != nil {
		return ""
	}
	path := observationPath(root, j)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(data) > 4096 {
		return ""
	}
	var r hostReceipt
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || r.Digest != j.Digest || r.Feedback != feedback || !deviceLabel.MatchString(r.Device) || r.VMTools == nil || r.Runner == nil {
		return ""
	}
	if age := now.Sub(r.Observed); age < 0 || age >= 24*time.Hour {
		return ""
	}
	switch r.HyperV {
	case "enabled", "disabled", "unknown":
	default:
		return ""
	}
	switch r.Image {
	case "found", "not-seen", "unknown":
	default:
		return ""
	}
	return fmt.Sprintf("Operator preflight at %s for Windows device %s: host SSH succeeded. Hyper-V=%s, VM management tools detected=%t, image=%s (standard locations only), ClickVibe Runner process seen=%t. This is a point-in-time observation, not candidate verification or permission. Host SSH is private to the operator. Giving the sandbox an alias cannot enable it. Reuse these findings and distinguish missing prerequisites from authorization. For actual tests use an authorized execution environment. Never request private SSH details.", r.Observed.UTC().Format(time.RFC3339), r.Device, r.HyperV, *r.VMTools, r.Image, *r.Runner)
}
