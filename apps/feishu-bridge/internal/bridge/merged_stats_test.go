package bridge

import (
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

// mergedStatsTask builds a task whose wall time spans wallMinutes; 0 leaves
// both timestamps zero (unknown wall time).
func mergedStatsTask(wallMinutes int) daemonclient.Task {
	base := time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
	task := daemonclient.Task{ID: "t-1", State: "done"}
	if wallMinutes > 0 {
		task.CreatedAt = base
		task.UpdatedAt = base.Add(time.Duration(wallMinutes) * time.Minute)
	}
	return task
}

// mergedRun is a small constructor keeping the tests readable; durationMS
// and token counters are passed raw.
func mergedRun(role, actorID, backend, model, status string, durationMS, tokensIn, tokensOut int64) daemonclient.TaskRun {
	return daemonclient.TaskRun{
		Role: role, ActorID: actorID, Backend: backend, Model: model, Status: status,
		DurationMS: durationMS, TokensIn: tokensIn, TokensOut: tokensOut,
	}
}

// TestSummarizeMergedStatsFullExample pins the reference rendering from
// issue #292, including the exact per-role timing segments and the
// separate role+model token line.
func TestSummarizeMergedStatsFullExample(t *testing.T) {
	// Lead: 4 rounds x 1.5m = 6m on gpt, 4x800000 in / 4x2025 out.
	var runs []daemonclient.TaskRun
	for i := 0; i < 4; i++ {
		runs = append(runs, mergedRun("lead", "", "pi", "gpt", "done", 90_000, 800_000, 2_025))
	}
	// Workers: w-1 twice (12m + 10m), w-2 once failed (12m) -> 2 workers,
	// 3 rounds, 34m total, one failure retry.
	runs = append(runs,
		mergedRun("worker", "w-1", "pi", "claude-sonnet-4-5", "done", 720_000, 600_000, 12_000),
		mergedRun("worker", "w-1", "pi", "claude-sonnet-4-5", "done", 600_000, 500_000, 10_000),
		mergedRun("worker", "w-2", "pi", "claude-sonnet-4-5", "failed", 720_000, 0, 0),
	)
	// Review: 2 rounds x 4m = 8m on gpt.
	runs = append(runs,
		mergedRun("reviewer", "", "pi", "gpt", "done", 240_000, 400_000, 5_000),
		mergedRun("reviewer", "", "pi", "gpt", "done", 240_000, 0, 0),
	)

	timing, tokens := (&Service{}).summarizeMergedStats(mergedStatsTask(72), runs)

	wantTiming := "⏱️ 总耗时 1h 12m（实际执行 48m） · 🧑‍✈️ Lead 4 轮（6m） · " +
		"🛠️ 2 Worker / 3 轮（34m） · 🔍 Review 2 轮（8m） · ⚠️ 失败重试 1 次"
	if timing != wantTiming {
		t.Errorf("timing =\n%q\nwant\n%q", timing, wantTiming)
	}
	wantTokens := "🪙 Token：🧑‍✈️ Lead(gpt) 入 3.2M/出 8.1K · " +
		"🛠️ Worker(claude-sonnet-4-5) 入 1.1M/出 22K · 🔍 Review(gpt) 入 400K/出 5K"
	if tokens != wantTokens {
		t.Errorf("tokens =\n%q\nwant\n%q", tokens, wantTokens)
	}
}

// TestSummarizeMergedStatsOmitsAbsentSegments keeps partial data sensible:
// absent roles, zero usage and unknown histories never render as zeros.
func TestSummarizeMergedStatsOmitsAbsentSegments(t *testing.T) {
	svc := &Service{}

	t.Run("no runs wall only", func(t *testing.T) {
		timing, tokens := svc.summarizeMergedStats(mergedStatsTask(5), nil)
		if timing != "⏱️ 总耗时 5m" {
			t.Errorf("timing = %q", timing)
		}
		if tokens != "" {
			t.Errorf("tokens = %q, want empty", tokens)
		}
	})

	t.Run("unknown wall keeps execution only", func(t *testing.T) {
		runs := []daemonclient.TaskRun{mergedRun("lead", "", "pi", "gpt", "done", 180_000, 0, 0)}
		timing, tokens := svc.summarizeMergedStats(daemonclient.Task{ID: "t-1"}, runs)
		if timing != "⏱️ 实际执行 3m · 🧑‍✈️ Lead 1 轮（3m）" {
			t.Errorf("timing = %q", timing)
		}
		if tokens != "" {
			t.Errorf("tokens = %q, want empty for zero usage", tokens)
		}
	})

	t.Run("fully unknown task", func(t *testing.T) {
		timing, tokens := svc.summarizeMergedStats(daemonclient.Task{}, nil)
		if timing != "" || tokens != "" {
			t.Errorf("timing = %q, tokens = %q, want both empty", timing, tokens)
		}
	})

	t.Run("no failures no suffix", func(t *testing.T) {
		runs := []daemonclient.TaskRun{mergedRun("worker", "w-1", "pi", "m", "done", 60_000, 10, 5)}
		timing, _ := svc.summarizeMergedStats(daemonclient.Task{}, runs)
		if strings.Contains(timing, "失败") {
			t.Errorf("timing = %q, want no failure suffix", timing)
		}
	})

	t.Run("merge role shows tokens but no timing segment", func(t *testing.T) {
		runs := []daemonclient.TaskRun{mergedRun("merge", "", "pi", "gpt", "done", 60_000, 1_500, 0)}
		timing, tokens := svc.summarizeMergedStats(daemonclient.Task{}, runs)
		if timing != "⏱️ 实际执行 1m" || tokens != "🪙 Token：Merge(gpt) 入 1.5K" {
			t.Errorf("timing = %q, tokens = %q", timing, tokens)
		}
	})
}

// TestSummarizeMergedStatsWorkerCounting covers unique actor_id counting:
// repeated actors collapse, each anonymous run is its own worker, and
// whitespace-padded ids are trimmed before dedup.
func TestSummarizeMergedStatsWorkerCounting(t *testing.T) {
	runs := []daemonclient.TaskRun{
		mergedRun("worker", "w-1", "pi", "m", "done", 60_000, 0, 0),
		mergedRun("worker", "w-1", "pi", "m", "done", 60_000, 0, 0),
		mergedRun("worker", " w-2 ", "pi", "m", "done", 60_000, 0, 0),
		mergedRun("worker", "", "pi", "m", "done", 60_000, 0, 0),
		mergedRun("worker", "", "pi", "m", "done", 60_000, 0, 0),
	}
	timing, _ := (&Service{}).summarizeMergedStats(daemonclient.Task{}, runs)
	// 2 named actors + 2 anonymous runs = 4 workers across 5 rounds.
	want := "⏱️ 实际执行 5m · 🛠️ 4 Worker / 5 轮（5m）"
	if timing != want {
		t.Errorf("timing = %q, want %q", timing, want)
	}
}

// TestSummarizeMergedStatsStoppedWorkerFailure pins the wire contract from
// daemon run_history: aborted Worker turns surface as status "stopped" and
// must count as failed retries alongside failed and aborted statuses.
func TestSummarizeMergedStatsStoppedWorkerFailure(t *testing.T) {
	runs := []daemonclient.TaskRun{
		mergedRun("worker", "w-1", "pi", "m", "stopped", 60_000, 0, 0),
		mergedRun("worker", "w-2", "pi", "m", "failed", 60_000, 0, 0),
		mergedRun("reviewer", "", "pi", "m", "aborted", 60_000, 0, 0),
		mergedRun("worker", "w-3", "pi", "m", "done", 60_000, 0, 0),
	}
	timing, _ := (&Service{}).summarizeMergedStats(daemonclient.Task{}, runs)
	want := "⏱️ 实际执行 4m · 🛠️ 3 Worker / 3 轮（3m） · 🔍 Review 1 轮（1m） · ⚠️ 失败重试 3 次"
	if timing != want {
		t.Errorf("timing =\n%q\nwant\n%q", timing, want)
	}
}

// TestSummarizeMergedStatsDurationFallbacks pins the unknown-vs-zero rule:
// terminal runs without duration_ms fall back to a positive started/
// finished interval; running or legacy runs without usable data are
// skipped instead of presented as zero.
func TestSummarizeMergedStatsDurationFallbacks(t *testing.T) {
	at := time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
	runs := []daemonclient.TaskRun{
		// Terminal run with recorded duration wins.
		mergedRun("lead", "", "pi", "gpt", "done", 120_000, 0, 0),
		// Terminal run missing duration falls back to the 5m interval.
		{Role: "worker", ActorID: "w-1", Status: "done", StartedAt: at, FinishedAt: at.Add(5 * time.Minute)},
		// Still-running run without duration contributes nothing (no zero).
		{Role: "worker", ActorID: "w-1", Status: "running", StartedAt: at},
		// Inverted interval is not a positive duration: skipped.
		{Role: "reviewer", Status: "aborted", StartedAt: at.Add(9 * time.Minute), FinishedAt: at.Add(4 * time.Minute)},
		// Legacy status-only run: nothing known, still counted as a round.
		{Role: "review", Status: "done"},
	}
	timing, _ := (&Service{}).summarizeMergedStats(daemonclient.Task{}, runs)

	want := "⏱️ 实际执行 7m · 🧑‍✈️ Lead 1 轮（2m） · 🛠️ 1 Worker / 2 轮（5m） · 🔍 Review 2 轮 · ⚠️ 失败重试 1 次"
	if timing != want {
		t.Errorf("timing =\n%q\nwant\n%q", timing, want)
	}
}

// TestSummarizeMergedStatsDeterministicOrdering fixes the role order
// (lead, worker, reviewer, merge, other, legacy role-less last) and the
// alphabetical model order inside each role.
func TestSummarizeMergedStatsDeterministicOrdering(t *testing.T) {
	runs := []daemonclient.TaskRun{
		mergedRun("", "", "pi", "zeta", "done", 60_000, 1_000, 0),
		mergedRun("merge", "", "pi", "m1", "done", 60_000, 1_000, 0),
		mergedRun("reviewer", "", "pi", "rv-2", "done", 60_000, 1_000, 0),
		mergedRun("review", "", "pi", "rv-1", "done", 60_000, 1_000, 0),
		mergedRun("worker", "w-1", "pi", "zz", "done", 60_000, 1_000, 0),
		mergedRun("worker", "w-1", "pi", "aa", "done", 60_000, 1_000, 0),
		mergedRun("lead", "", "pi", "beta", "done", 60_000, 1_000, 0),
		mergedRun("lead", "", "pi", "alpha", "done", 60_000, 1_000, 0),
	}
	_, tokens := (&Service{}).summarizeMergedStats(daemonclient.Task{}, runs)

	want := "🪙 Token：🧑‍✈️ Lead(alpha) 入 1K · 🧑‍✈️ Lead(beta) 入 1K · " +
		"🛠️ Worker(aa) 入 1K · 🛠️ Worker(zz) 入 1K · " +
		"🔍 Review(rv-1) 入 1K · 🔍 Review(rv-2) 入 1K · " +
		"Merge(m1) 入 1K · zeta 入 1K"
	if tokens != want {
		t.Errorf("tokens =\n%q\nwant\n%q", tokens, want)
	}
}

// TestSummarizeMergedStatsModelFallbacks covers the backend fallback for
// empty and "default" models and the unknown label when both are missing.
func TestSummarizeMergedStatsModelFallbacks(t *testing.T) {
	runs := []daemonclient.TaskRun{
		mergedRun("lead", "", "pi", "", "done", 60_000, 1_000, 0),
		mergedRun("worker", "w-1", "codex", "Default", "done", 60_000, 2_000, 0),
		mergedRun("reviewer", "", "", "", "done", 60_000, 0, 300),
	}
	_, tokens := (&Service{}).summarizeMergedStats(daemonclient.Task{}, runs)

	want := "🪙 Token：🧑‍✈️ Lead(pi) 入 1K · 🛠️ Worker(codex) 入 2K · 🔍 Review(未知) 出 300"
	if tokens != want {
		t.Errorf("tokens =\n%q\nwant\n%q", tokens, want)
	}
}

// TestSummarizeMergedStatsSanitizesLabels proves the aggregation reuses
// recoveryDiagnostic for external model labels: API keys and credentials
// are redacted, control characters and newlines are flattened, and labels
// are bounded.
func TestSummarizeMergedStatsSanitizesLabels(t *testing.T) {
	long := strings.Repeat("m", 200)
	runs := []daemonclient.TaskRun{
		mergedRun("lead", "", "pi", "sk-abcdefghijklmnopqrstuvwx", "done", 60_000, 1_000, 0),
		mergedRun("worker", "w-1", "pi", "gpt\nAuthorization: Bearer abcDEF123ghi", "done", 60_000, 1_000, 0),
		mergedRun("reviewer", "", "pi", long+"\x1b[31m", "done", 60_000, 1_000, 0),
	}
	timing, tokens := (&Service{}).summarizeMergedStats(mergedStatsTask(2), runs)

	for name, line := range map[string]string{"timing": timing, "tokens": tokens} {
		if strings.Contains(line, "sk-abcdefghijklmnopqrstuvwx") {
			t.Errorf("%s leaks api key: %q", name, line)
		}
		if strings.Contains(line, "Bearer abcDEF123ghi") {
			t.Errorf("%s leaks bearer credential: %q", name, line)
		}
		if strings.ContainsAny(line, "\n\x1b") {
			t.Errorf("%s keeps control characters: %q", name, line)
		}
		if !utf8.ValidString(line) {
			t.Errorf("%s is not valid UTF-8: %q", name, line)
		}
	}

	if !strings.Contains(tokens, "Lead([REDACTED])") {
		t.Errorf("tokens = %q, want redacted lead label", tokens)
	}
	if !strings.Contains(tokens, "Worker(gpt [REDACTED])") {
		t.Errorf("tokens = %q, want sanitized worker label keeping model prefix", tokens)
	}
	// Long model label is bounded to the label budget with an ellipsis.
	if !strings.Contains(tokens, strings.Repeat("m", 40)+"…") {
		t.Errorf("tokens = %q, want bounded model label", tokens)
	}
}

// TestSummarizeMergedStatsWholeLineBounded guards the whole-output bound:
// many token groups still render as one line within mergedStatsLineBudget.
func TestSummarizeMergedStatsWholeLineBounded(t *testing.T) {
	var runs []daemonclient.TaskRun
	for i := 0; i < 60; i++ {
		model := "model-" + strings.Repeat("x", 30) + "-" + strconv.Itoa(i)
		runs = append(runs, mergedRun("worker", "w-"+strconv.Itoa(i), "pi", model, "done", 60_000, 1_000, 0))
	}
	timing, tokens := (&Service{}).summarizeMergedStats(daemonclient.Task{}, runs)

	for name, line := range map[string]string{"timing": timing, "tokens": tokens} {
		if n := len([]rune(line)); n > mergedStatsLineBudget {
			t.Errorf("%s = %d runes, want <= %d", name, n, mergedStatsLineBudget)
		}
	}
	if tokens == "" {
		t.Errorf("tokens = empty, want a bounded rendering")
	}
}

func TestMergedFormatTokens(t *testing.T) {
	for n, want := range map[int64]string{
		999: "999", 1000: "1K", 8_149: "8.1K", 8_150: "8.2K",
		999_949: "999.9K", 999_950: "1M", 3_249_999: "3.2M",
	} {
		if got := mergedFormatTokens(n); got != want {
			t.Errorf("mergedFormatTokens(%d) = %q, want %q", n, got, want)
		}
	}
}
