package protocol

import (
	"strings"
	"testing"
)

func TestSnapshotActivity(t *testing.T) {
	for in, want := range map[string]string{
		"/opt/go/bin/go test ./... -token=private": "go test",
		"git status\ncat private":                  "git status",
		"git " + strings.Repeat("a", 48):           "git",
		"npm run custom-task":                      "npm run",
		"curl https://user:secret@example.net":     "curl",
		"CV_SERVER_TOKEN=sensitive make":           "command",
		"echo private":                             "command",
		"":                                         "command",
	} {
		if got := CommandActivity(in); got != want || SafeActivity(got) != got {
			t.Errorf("activity for %q = %q, want %q", in, got, want)
		}
	}
	if SafeActivity("cv_board_read") != "cv_board_read" {
		t.Fatal("lost tool name")
	}
	for _, raw := range []string{"go test ./...", "git\nstatus", "cv_private_secret", "Bearer secret", strings.Repeat("e", 48)} {
		if SafeActivity(raw) != "" {
			t.Errorf("accepted untrusted label %q", raw)
		}
	}
}
