package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validLeadSubmission = `{"status":"done","summary":"complete"}`

func TestLeadSubmissionSaveRejectsEmptyLogPath(t *testing.T) {
	if err := saveLeadSubmission("", validLeadSubmission); err == nil {
		t.Fatal("expected empty logPath to be rejected")
	}
}

func TestLeadSubmissionSaveAndReadRoundTrip(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	if err := saveLeadSubmission(logPath, validLeadSubmission); err != nil {
		t.Fatalf("saveLeadSubmission() error = %v", err)
	}

	if _, err := os.Stat(logPath + ".lead-decision.json"); err != nil {
		t.Fatalf("submission file missing: %v", err)
	}

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != validLeadSubmission {
		t.Fatalf("readLeadSubmission() = %q, want %q", got, validLeadSubmission)
	}
}

func TestLeadSubmissionReadMissingReturnsEmpty(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != "" {
		t.Fatalf("readLeadSubmission() = %q, want empty", got)
	}

	got, err = readLeadSubmission("")
	if err != nil {
		t.Fatalf("readLeadSubmission(empty) error = %v", err)
	}
	if got != "" {
		t.Fatalf("readLeadSubmission(empty) = %q, want empty", got)
	}
}

func TestLeadSubmissionSaveSameDecisionIdempotent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	if err := saveLeadSubmission(logPath, validLeadSubmission); err != nil {
		t.Fatalf("first saveLeadSubmission() error = %v", err)
	}
	if err := saveLeadSubmission(logPath, validLeadSubmission); err != nil {
		t.Fatalf("repeated saveLeadSubmission() error = %v", err)
	}

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != validLeadSubmission {
		t.Fatalf("readLeadSubmission() = %q, want %q", got, validLeadSubmission)
	}
}

func TestLeadSubmissionSaveDifferentDecisionConflicts(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")
	first := validLeadSubmission
	second := `{"status":"review","summary":"waiting"}`

	if err := saveLeadSubmission(logPath, first); err != nil {
		t.Fatalf("first saveLeadSubmission() error = %v", err)
	}
	if err := saveLeadSubmission(logPath, second); err != errLeadSubmissionConflict {
		t.Fatal("expected conflicting decision to be rejected")
	}

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != first {
		t.Fatalf("readLeadSubmission() = %q, want original %q", got, first)
	}
}

func TestLeadSubmissionSaveInvalidDecisionRejected(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	if err := saveLeadSubmission(logPath, `not-json`); err == nil {
		t.Fatal("expected invalid decision to be rejected")
	}
	if _, err := os.Stat(logPath + ".lead-decision.json"); !os.IsNotExist(err) {
		t.Fatalf("submission file should not exist after invalid decision, stat err = %v", err)
	}
}

func TestLeadSubmissionFileErrorsAreRedacted(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "missing", "turn.json")

	err := saveLeadSubmission(logPath, validLeadSubmission)
	if err == nil {
		t.Fatal("expected saveLeadSubmission() to fail for missing directory")
	}
	if strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), validLeadSubmission) {
		t.Fatalf("error leaked path or content: %v", err)
	}

	if _, err := readLeadSubmission(filepath.Join(dir, "turn.json")); err != nil {
		t.Fatalf("readLeadSubmission() on absent file error = %v", err)
	}
}
