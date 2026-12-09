package runner

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// phaseTimingTestLogger returns a local slog.Logger bound to buf, so tests
// never mutate the process-wide default logger or the standard log stream.
func phaseTimingTestLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, nil))
}

// TestLogPhaseTimingPayload checks that the #378 timing milestone logs one
// bounded structured line carrying only safe identity, exact caller-given
// commit IDs, numeric durations and the advisory phase — never prompts or
// free-form causes.
func TestLogPhaseTimingPayload(t *testing.T) {
	var buf bytes.Buffer
	logger := phaseTimingTestLogger(&buf)

	created := time.Now().Add(-2 * time.Hour)
	task := &store.Task{ID: "t1", Repo: "ai-daming/clickvibe", IssueNumber: 378,
		PRNumber: 42, ReviewReport: "secret prompt body", CreatedAt: created}
	logger.Info("engine phase timing", phaseTimingAttrs(task, "hosted_merge_commit_proven",
		time.Now().Add(-time.Second), "merge_commit", "fedcba9876543210fedcba9876543210fedcba98")...)

	line := buf.String()
	if strings.Count(line, "\n") != 1 {
		t.Fatalf("expected exactly one log line, got %q", line)
	}
	if strings.Contains(line, "secret prompt body") {
		t.Fatal("payload leaked prompt/report content")
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		t.Fatalf("log line is not structured JSON: %v", err)
	}
	for _, key := range []string{"phase", "task", "repo", "issue", "pr",
		"elapsed_ms", "task_age_ms", "merge_commit"} {
		if _, ok := record[key]; !ok {
			t.Fatalf("missing %q in %v", key, record)
		}
	}
	if record["phase"] != "hosted_merge_commit_proven" {
		t.Fatalf("unexpected phase %v", record["phase"])
	}
	if record["merge_commit"] != "fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("merge_commit not exact: %v", record["merge_commit"])
	}
	if age, ok := record["task_age_ms"].(float64); !ok || age < 7_200_000-1_000 {
		t.Fatalf("task_age_ms not numeric or wrong: %v", record["task_age_ms"])
	}
	if elapsed, ok := record["elapsed_ms"].(float64); !ok || elapsed < 0 || elapsed > 5_000 {
		t.Fatalf("elapsed_ms not numeric or wrong: %v", record["elapsed_ms"])
	}
}

// TestLogPhaseTimingOmitsEmptyIdentity keeps sparse tasks honest: no
// zero-value identity fields are emitted.
func TestLogPhaseTimingOmitsEmptyIdentity(t *testing.T) {
	var buf bytes.Buffer
	logger := phaseTimingTestLogger(&buf)

	logger.Info("engine phase timing", phaseTimingAttrs(&store.Task{ID: "t2", Repo: "r", IssueNumber: 1},
		"ci_wait_green", time.Now(), "ci_head_matched", true)...)
	line := buf.String()
	for _, absent := range []string{"\"pr\"", "\"task_age_ms\""} {
		if strings.Contains(line, absent) {
			t.Fatalf("unexpected empty-identity key %s in %s", absent, line)
		}
	}
	if !strings.Contains(line, "ci_head_matched") {
		t.Fatalf("missing advisory field: %s", line)
	}
}
