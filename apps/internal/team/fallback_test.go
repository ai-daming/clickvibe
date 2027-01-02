package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// failingModelScript creates an executable script that counts every invocation
// in bin/<name>.count, prints stderrMsg to stderr, and exits with exitCode.
func failingModelScript(t *testing.T, bin, name, stderrMsg string, exitCode int) []string {
	t.Helper()
	path := filepath.Join(bin, name)
	count := filepath.Join(bin, name+".count")
	errFile := filepath.Join(bin, name+".stderr")
	if err := os.WriteFile(errFile, []byte(stderrMsg), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
echo x >> %q
cat %q >&2
exit %d
`, count, errFile, exitCode)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

func scriptCount(t *testing.T, bin, name string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(bin, name+".count"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "x")
}

func zhipu1308Msg(reset time.Time) string {
	return fmt.Sprintf(`exit status 1 429: {"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 %s 重置。"}`, reset.Format("2006-01-02 15:04:05"))
}

func TestZhipu1308WaitAndRetryAtWithoutFallback(t *testing.T) {
	var repo, bin, dir string
	if useSandboxStandinIfNestedDenied(t) {
		repo, bin, dir = serialFixture(t)
	} else {
		repo, bin, dir = parallelFixture(t)
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/zhipu-wait"
	j.Digest = "d-zhipu-wait"

	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"implement"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
	})
	worker := failingModelScript(t, bin, "worker-zhipu", zhipu1308Msg(resetAt), 1)
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         append(worker, "--model", "glm-5.3"),
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("expected wait result, got error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("expected status wait, got %+v", res)
	}
	diff := res.RetryAt.Sub(resetAt)
	if res.RetryAt.IsZero() || diff < -5*time.Second || diff > 5*time.Second {
		t.Fatalf("expected RetryAt near %v, got %v", resetAt, res.RetryAt)
	}
	if strings.Contains(res.Summary, "预计恢复时间") || sink.hasEvent("wait", "预计恢复时间") {
		t.Fatalf("a provider reset hint must not be presented as a scheduled recovery: %q", res.Summary)
	}
}

func TestWorkerFallbackAndSharedCooldown(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("GOCACHE", bin)
	repo := initRepoIn(t, t.TempDir())
	runtimeDir := t.TempDir()
	run1Dir := filepath.Join(runtimeDir, "run1")
	run2Dir := filepath.Join(runtimeDir, "run2")
	if err := os.MkdirAll(run1Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(run2Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	resetAt := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	primaryWorker := append(failingModelScript(t, bin, "worker-primary", zhipu1308Msg(resetAt), 1), "--model", "glm-5.3")
	fallbackWorker := fakeModelIn(t, bin, "worker-fb", "", []string{
		`{"name":"cv_done","arguments":{"summary":"done via fallback"}}`,
	})
	lead1 := fakeModelIn(t, bin, "lead1", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"finished after fallback worker"}}`,
	})
	models1 := protocol.Models{
		Lead:            lead1,
		Worker:          primaryWorker,
		WorkerFallbacks: [][]string{fallbackWorker},
		Reviewer:        []string{"true"},
		TimeoutSeconds:  30,
	}

	j1 := baseJob(repo)
	j1.Base = headSHA(t, repo)
	j1.Branch = "clickvibe/fb-1"
	j1.Digest = "d-fb-1"
	sink1 := &memSink{repo: repo}

	res1, err := Run(context.Background(), j1, models1, run1Dir, sink1)
	if err != nil {
		t.Fatalf("run1 failed: %v", err)
	}
	if res1.Status != "no_changes" {
		t.Fatalf("run1 expected no_changes, got %+v", res1)
	}
	if n := scriptCount(t, bin, "worker-primary"); n != 1 {
		t.Fatalf("run1 expected primary worker invoked once, got %d", n)
	}
	if n := invocations(t, bin, "worker-fb"); n != 1 {
		t.Fatalf("run1 expected fallback worker invoked once, got %d", n)
	}

	// Verify model-cooldown.json was persisted.
	cdPath := filepath.Join(runtimeDir, "model-cooldown.json")
	raw, err := os.ReadFile(cdPath)
	if err != nil {
		t.Fatalf("expected cooldown file at %s: %v", cdPath, err)
	}
	entries := map[string]cooldownEntry{}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("invalid cooldown JSON: %v", err)
	}
	if _, ok := entries[modelKey(primaryWorker)]; !ok {
		t.Fatalf("expected primary worker key in cooldown file, got %+v", entries)
	}

	// Run 2 shares runtimeDir and must skip the cooled primary directly.
	lead2 := fakeModelIn(t, bin, "lead2", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work 2"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"finished on run 2"}}`,
	})
	fallbackWorker2 := fakeModelIn(t, bin, "worker-fb2", "", []string{
		`{"name":"cv_done","arguments":{"summary":"done via fallback 2"}}`,
	})
	models2 := protocol.Models{
		Lead:            lead2,
		Worker:          primaryWorker,
		WorkerFallbacks: [][]string{fallbackWorker2},
		Reviewer:        []string{"true"},
		TimeoutSeconds:  30,
	}
	j2 := baseJob(repo)
	j2.Base = headSHA(t, repo)
	j2.Branch = "clickvibe/fb-2"
	j2.Digest = "d-fb-2"
	sink2 := &memSink{repo: repo}

	res2, err := Run(context.Background(), j2, models2, run2Dir, sink2)
	if err != nil {
		t.Fatalf("run2 failed: %v", err)
	}
	if res2.Status != "no_changes" {
		t.Fatalf("run2 expected no_changes, got %+v", res2)
	}
	if n := scriptCount(t, bin, "worker-primary"); n != 1 {
		t.Fatalf("run2 should skip cooled primary worker; total invocations=%d, want 1", n)
	}
	if n := invocations(t, bin, "worker-fb2"); n != 1 {
		t.Fatalf("run2 expected fallback worker2 invoked once, got %d", n)
	}
}

func TestBillingFailoverAndNoFallback(t *testing.T) {
	t.Parallel()
	t.Run("with_fallback", func(t *testing.T) {
		repo, bin, dir := serialFixture(t)
		lead := append(failingModelScript(t, bin, "lead-billing", "error: insufficient_quota", 1), "--provider", "openai")
		leadFB := fakeModelIn(t, bin, "lead-fb", "", []string{
			`{"name":"cv_no_changes","arguments":{"summary":"recovered via billing fallback"}}`,
		})
		models := protocol.Models{
			Lead:           lead,
			LeadFallbacks:  [][]string{leadFB},
			Worker:         []string{"true"},
			Reviewer:       []string{"true"},
			TimeoutSeconds: 30,
		}
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/bill-fb"
		j.Digest = "d-bill-fb"
		res, err := Run(context.Background(), j, models, dir, &memSink{repo: repo})
		if err != nil {
			t.Fatalf("expected billing failover success, got: %v", err)
		}
		if res.Status != "no_changes" {
			t.Fatalf("expected no_changes, got %+v", res)
		}
	})

	t.Run("without_fallback", func(t *testing.T) {
		repo, bin, dir := serialFixture(t)
		lead := append(failingModelScript(t, bin, "lead-billing-only", "error: insufficient_quota", 1), "--provider", "openai")
		models := protocol.Models{
			Lead:           lead,
			Worker:         []string{"true"},
			Reviewer:       []string{"true"},
			TimeoutSeconds: 30,
		}
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/bill-fail"
		j.Digest = "d-bill-fail"
		res, err := Run(context.Background(), j, models, dir, &memSink{repo: repo})
		if err == nil {
			t.Fatalf("expected hard failure for billing without fallback, got result %+v", res)
		}
		if res.Status == "wait" {
			t.Fatalf("billing refusal must not return status=wait: %+v", res)
		}
	})
}

func TestAllModelsCooledReturnsWaitWithEarliestRetryAt(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("", "cv-allcool-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })

	repo, bin, _ := parallelFixture(t)
	runDir := filepath.Join(runtimeDir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}

	lead1 := append(failingModelScript(t, bin, "lead-p1", "error: 429", 1), "--model", "glm-5.3")
	lead2 := append(failingModelScript(t, bin, "lead-p2", "error: 429", 1), "--model", "glm-4.5")

	store := newModelCooldownStore(runtimeDir)
	now := time.Now()
	earlier := now.Add(20 * time.Minute).Truncate(time.Second)
	later := now.Add(45 * time.Minute).Truncate(time.Second)
	store.mark(lead1, later, "rate limited 1", true, now)
	store.mark(lead2, earlier, "rate limited 2", true, now)

	models := protocol.Models{
		Lead:           lead1,
		LeadFallbacks:  [][]string{lead2},
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/all-cooled"
	j.Digest = "d-all-cooled"

	res, err := Run(context.Background(), j, models, runDir, &memSink{repo: repo})
	if err != nil {
		t.Fatalf("expected wait result, got error: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("expected status wait, got %+v", res)
	}
	if !res.RetryAt.Equal(earlier) {
		t.Fatalf("expected earliest RetryAt %v, got %v", earlier, res.RetryAt)
	}
	if n := scriptCount(t, bin, "lead-p1"); n != 0 {
		t.Fatalf("cooled lead-p1 should not be invoked, got %d", n)
	}
	if n := scriptCount(t, bin, "lead-p2"); n != 0 {
		t.Fatalf("cooled lead-p2 should not be invoked, got %d", n)
	}
}

func TestLeadAndReviewerFallbacksOn429(t *testing.T) {
	t.Parallel()
	t.Run("lead_fallback", func(t *testing.T) {
		repo, bin, dir := serialFixture(t)
		primaryLead := append(failingModelScript(t, bin, "lead-429", zhipu1308Msg(time.Now().Add(time.Hour)), 1), "--model", "glm-5.3")
		fallbackLead := fakeModelIn(t, bin, "lead-ok", "", []string{
			`{"name":"cv_no_changes","arguments":{"summary":"lead fallback ok"}}`,
		})
		models := protocol.Models{
			Lead:           primaryLead,
			LeadFallbacks:  [][]string{fallbackLead},
			Worker:         []string{"true"},
			Reviewer:       []string{"true"},
			TimeoutSeconds: 30,
		}
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/lead-fb"
		j.Digest = "d-lead-fb"

		res, err := Run(context.Background(), j, models, dir, &memSink{repo: repo})
		if err != nil {
			t.Fatalf("lead fallback failed: %v", err)
		}
		if res.Status != "no_changes" {
			t.Fatalf("expected no_changes, got %+v", res)
		}
		if scriptCount(t, bin, "lead-429") != 1 || invocations(t, bin, "lead-ok") != 1 {
			t.Fatalf("unexpected invocations: primary=%d fallback=%d", scriptCount(t, bin, "lead-429"), invocations(t, bin, "lead-ok"))
		}
	})

	t.Run("reviewer_fallback", func(t *testing.T) {
		repo, bin, dir := serialFixture(t)
		primaryRev := append(failingModelScript(t, bin, "rev-429", zhipu1308Msg(time.Now().Add(time.Hour)), 1), "--model", "glm-5.3")
		fallbackRev := fakeModelIn(t, bin, "rev-ok", "", []string{
			`{"name":"cv_approve","arguments":{"summary":"approved via reviewer fallback"}}`,
		})
		worker := fakeModelIn(t, bin, "worker-rev", "echo change > change.txt", []string{
			`{"name":"cv_done","arguments":{"summary":"added change"}}`,
		})
		lead := fakeModelIn(t, bin, "lead-rev", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"add change"}]}}`,
			`{"name":"cv_review","arguments":{"integrate":["w1"],"summary":"please review"}}`,
		})
		models := protocol.Models{
			Lead:              lead,
			Worker:            worker,
			Reviewer:          primaryRev,
			ReviewerFallbacks: [][]string{fallbackRev},
			TimeoutSeconds:    30,
		}
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/rev-fb"
		j.Digest = "d-rev-fb"

		res, err := Run(context.Background(), j, models, dir, &memSink{repo: repo})
		if err != nil {
			t.Fatalf("reviewer fallback failed: %v", err)
		}
		if res.Status != "ready" {
			t.Fatalf("expected ready, got %+v", res)
		}
		if scriptCount(t, bin, "rev-429") != 1 || invocations(t, bin, "rev-ok") != 1 {
			t.Fatalf("unexpected reviewer invocations: primary=%d fallback=%d", scriptCount(t, bin, "rev-429"), invocations(t, bin, "rev-ok"))
		}
	})
}

// TestOrderedModelCandidates pins the shared ordered candidate fold: the
// primary first, then the role's fallbacks in configured order, exact
// argv duplicates collapsing to their first slot and empty commands
// skipped — the same sequence modelCandidates builds for a launch and the
// Runner's credential reporting reuses (#1193).
func TestOrderedModelCandidates(t *testing.T) {
	models := protocol.Models{
		Worker:          []string{"a", "1"},
		WorkerFallbacks: [][]string{{"a", "1"}, {"b", "2"}, {"b", "2"}, {"c", "3"}},
	}
	got := OrderedModelCandidates(models, "worker", models.Worker)
	want := [][]string{{"a", "1"}, {"b", "2"}, {"c", "3"}}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	for i := range want {
		for j := range want[i] {
			if got[i][j] != want[i][j] {
				t.Fatalf("candidates = %v, want %v", got, want)
			}
		}
	}
	if empty := OrderedModelCandidates(models, "reviewer", nil); len(empty) != 0 {
		t.Fatalf("an unknown role with no primary = %v, want no candidates", empty)
	}
	// An empty primary is skipped; the fallbacks still follow, as a launch
	// would try them.
	if got := OrderedModelCandidates(models, "worker", nil); len(got) != 3 {
		t.Fatalf("an empty primary = %v, want the fallbacks only", got)
	}
}
