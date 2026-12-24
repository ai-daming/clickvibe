package team

// Regression tests for the Team per-request usage path (#645): the facts
// derived from each CLI's preserved evidence, the distinct treatment of
// real usage, real zeros and missing reports, tool endings, provider-true
// token items, dual-source and replay deduplication, compressed rescan and
// the bounded counts inside evidence.json.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	usz "github.com/klauspost/compress/zstd"

	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func requireFact(t *testing.T, spool string) ([]usage.Fact, usageCounts, nativeEvidence) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(spool, usageName))
	if err != nil {
		t.Fatal(err)
	}
	var rec usageRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("usage.json: %v", err)
	}
	var ev nativeEvidence
	evBody, err := os.ReadFile(filepath.Join(spool, nativeEvidenceName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(evBody, &ev); err != nil {
		t.Fatalf("evidence.json: %v", err)
	}
	return rec.Facts, rec.Counts, ev
}

func TestUsageFactsPiReportedZeroAndMissing(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`,
		// Reported usage with a real cacheRead zero and a CLI cost object.
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"api":"openai-completions","provider":"zai","model":"glm-test","usage":{"input":12,"output":3,"cacheRead":0,"cost":{"total":0.001}},"stopReason":"toolUse","responseId":"resp_1","durationMs":250,"timestamp":1797811202000}}`,
		// A request that ran but reported nothing: a missing report.
		`{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-12-22T00:00:03.000Z","message":{"role":"assistant","content":[{"type":"text","text":"partial"}],"api":"openai-completions","provider":"zai","model":"glm-test","stopReason":"stop","responseId":"resp_2","timestamp":1797811203000}}`,
		// A reported real zero from a rate-limited error request.
		`{"type":"message","id":"m5","parentId":"m4","timestamp":"2026-12-22T00:00:04.000Z","message":{"role":"assistant","content":[{"type":"text","text":""}],"provider":"zai","model":"glm-test","stopReason":"error","errorMessage":"429: rate limited","usage":{"input":0,"output":0,"totalTokens":0},"timestamp":1797811204000}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(fixture))
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "-p"}, state), nil); err != nil {
		t.Fatal(err)
	}
	facts, counts, ev := requireFact(t, spool)
	if len(facts) != 3 || counts.Requests != 3 || counts.Reported != 1 || counts.TrueZero != 1 || counts.Missing != 1 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	if ev.UsageCounts == nil || *ev.UsageCounts != counts {
		t.Fatalf("evidence usage counts = %+v want %+v", ev.UsageCounts, counts)
	}
	reported, missing, zero := facts[0], facts[1], facts[2]
	if reported.State() != usage.StateReported {
		t.Fatalf("first fact state = %s", reported.State())
	}
	if reported.InputTokens == nil || *reported.InputTokens != 12 || reported.OutputTokens == nil || *reported.OutputTokens != 3 {
		t.Fatalf("reported tokens = %+v", reported)
	}
	if reported.CacheReadTokens == nil || *reported.CacheReadTokens != 0 {
		t.Fatalf("cache read zero lost: %+v", reported)
	}
	if reported.StopReason != "toolUse" {
		t.Fatalf("tool ending lost: %+v", reported)
	}
	if reported.RequestID != "resp_1" || reported.Origin != usage.OriginNative || reported.File == "" {
		t.Fatalf("identity/anchor = %+v", reported)
	}
	if reported.Cost == nil || reported.Cost.Amount == nil || *reported.Cost.Amount != 0.001 || reported.Cost.Basis != usage.CostEstimated || reported.Cost.Source == "" {
		t.Fatalf("cost = %+v", reported.Cost)
	}
	if missing.State() != usage.StateMissing || missing.InputTokens != nil || len(missing.RawUsage) != 0 {
		t.Fatalf("missing fact = %+v", missing)
	}
	if zero.State() != usage.StateTrueZero || zero.ErrorKind == "" {
		t.Fatalf("zero fact = %+v", zero)
	}
	if n := usage.MissingReports(facts); n != 1 {
		t.Fatalf("MissingReports = %d", n)
	}
	if total, ok := usage.SumTokens(facts, func(f usage.Fact) *int64 { return f.InputTokens }); !ok || total != 12 {
		t.Fatalf("input sum = %d %v", total, ok)
	}
	// The input sum must not include the cache read: separate items only.
	in, out, cr, cw := usageTokensOf(reported.RawUsage)
	if in == nil || cr == nil || out == nil || cw != nil {
		t.Fatalf("pi token projection = %v %v %v %v", in, out, cr, cw)
	}
}

func TestUsageFactsClaudeTokensAndTerminalOnly(t *testing.T) {
	t.Parallel()
	t.Run("transcript requests carry provider tokens", func(t *testing.T) {
		fixture := strings.Join([]string{
			`{"type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","model":"glm-test","content":[{"type":"text","text":"checking"}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":4,"cache_creation_input_tokens":6}},"uuid":"a1","timestamp":"2026-12-22T00:00:01Z","sessionId":"sess-c","version":"2.1.222"}`,
		}, "\n") + "\n"
		state := t.TempDir()
		nativeWriteFile(t, state, "projects/a/sess.jsonl", []byte(fixture))
		spool := t.TempDir()
		if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"claude", "-p"}, state), nil); err != nil {
			t.Fatal(err)
		}
		facts, counts, _ := requireFact(t, spool)
		if len(facts) != 1 || counts.Reported != 1 || counts.TrueZero != 0 || counts.Missing != 0 {
			t.Fatalf("facts = %+v counts = %+v", facts, counts)
		}
		f := facts[0]
		if f.InputTokens == nil || *f.InputTokens != 100 || f.OutputTokens == nil || *f.OutputTokens != 20 {
			t.Fatalf("tokens = %+v", f)
		}
		if f.CacheReadTokens == nil || *f.CacheReadTokens != 4 || f.CacheWriteTokens == nil || *f.CacheWriteTokens != 6 {
			t.Fatalf("cache items = %+v", f)
		}
		if f.StopReason != "tool_use" {
			t.Fatalf("tool ending lost: %+v", f)
		}
	})
	t.Run("stdout-only launch keeps a terminal-origin fact, not a guess", func(t *testing.T) {
		stdout := strings.Join([]string{
			`{"type":"result","subtype":"success","is_error":false,"duration_ms":123,"num_turns":1,"result":"done","session_id":"sess-s","usage":{"input_tokens":7,"output_tokens":1},"total_cost_usd":0.01}`,
		}, "\n") + "\n"
		spool := t.TempDir()
		// The stdout-only path records an expected-missing gap for the
		// absent native file; the facts still travel.
		if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"claude", "-p"}, t.TempDir()), []byte(stdout)); err != nil && !strings.Contains(err.Error(), "expected-missing") {
			t.Fatal(err)
		}
		facts, counts, _ := requireFact(t, spool)
		if len(facts) != 1 {
			t.Fatalf("facts = %+v", facts)
		}
		f := facts[0]
		if f.Origin != usage.OriginTerminal || f.InputTokens == nil || *f.InputTokens != 7 || f.OutputTokens == nil || *f.OutputTokens != 1 {
			t.Fatalf("terminal fact = %+v", f)
		}
		if f.Cost == nil || f.Cost.Amount == nil || *f.Cost.Amount != 0.01 || f.Cost.Currency != "USD" {
			t.Fatalf("terminal cost = %+v", f.Cost)
		}
		if counts.Requests != 1 || counts.Reported != 1 {
			t.Fatalf("counts = %+v", counts)
		}
	})
}

func TestUsageFactsCodexDualSourceAndReplayDedup(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"sess-codex","id":"sess-codex","timestamp":"2026-12-22T00:00:00Z","cli_version":"0.178.0","model_provider":"openai","cwd":"/work"}}`,
		`{"timestamp":"2026-12-22T00:00:00.200Z","type":"turn_context","payload":{"model":"gpt-test","cwd":"/work"}}`,
		`{"timestamp":"2026-12-22T00:00:01.100Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"resp_1","usage":{"input_tokens":10,"output_tokens":2,"cached_input_tokens":8,"total_tokens":12}}}`,
		`{"timestamp":"2026-12-22T00:00:02.200Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"all done","duration_ms":200}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/2026/12/22/rollout-1.jsonl", []byte(fixture))
	spool := t.TempDir()
	ev, err := spoolNativeCapture(spool, planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
	if err != nil {
		t.Fatal(err)
	}
	facts, counts, _ := requireFact(t, spool)
	if len(facts) != 1 || counts.Reported != 1 || counts.Missing != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	f := facts[0]
	if f.RequestID != "resp_1" || f.Provider != "openai" {
		t.Fatalf("identity = %+v", f)
	}
	if f.InputTokens == nil || *f.InputTokens != 10 || f.CacheReadTokens == nil || *f.CacheReadTokens != 8 {
		t.Fatalf("codex tokens = %+v (cached_input_tokens must stay a separate cache-read item)", f)
	}
	// Dual source: the stdout channel re-observes the same provider
	// request. The merge must not double count it.
	streamFact := f
	streamFact.Origin = usage.OriginStream
	merged, deduped := usage.Merge(facts, []usage.Fact{streamFact})
	if deduped != 1 || len(merged) != 1 {
		t.Fatalf("dual-source merge = %+v deduped %d", merged, deduped)
	}
	// Replay: the same facts again dedup, and missing reports neither
	// duplicate nor vanish.
	replay, deduped := usage.Merge(facts, facts)
	if deduped != len(facts) || len(replay) != len(facts) || usage.MissingReports(replay) != usage.MissingReports(facts) {
		t.Fatalf("replay merge = %+v deduped %d", replay, deduped)
	}
	_ = ev
}

func TestUsageFactsReplayWritesIdenticalBytes(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hi"}],"provider":"zai","model":"glm-test","usage":{"input":5,"output":1},"stopReason":"stop","responseId":"r1","timestamp":1797811202000}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(fixture))
	read := func() []byte {
		spool := t.TempDir()
		plan := planNativeCapture([]string{"pi", "-p"}, state)
		plan.Launch = LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 1, Attempt: 1, Inst: "inst"}
		if _, err := spoolNativeCapture(spool, plan, nil); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(spool, usageName))
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	first, second := read(), read()
	if !bytes.Equal(first, second) {
		t.Fatalf("replay produced different usage.json:\n%s\n%s", first, second)
	}
}

func TestUsageFactsZstdRescanMatchesPlain(t *testing.T) {
	t.Parallel()
	raw := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s-z","cli_version":"0.178.0","model_provider":"openai"}}` + "\n" +
		`{"timestamp":"2026-12-22T00:00:01Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r1","usage":{"input_tokens":1,"output_tokens":2}}}` + "\n" +
		`{"timestamp":"2026-12-22T00:00:02Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"ok"}}` + "\n"
	capture := func(name string, write func(state string)) []usage.Fact {
		state := t.TempDir()
		write(state)
		spool := t.TempDir()
		if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"codex", "exec", "-"}, state), nil); err != nil {
			t.Fatal(err)
		}
		facts, counts, _ := requireFact(t, spool)
		if counts.Requests != 1 || counts.Reported != 1 {
			t.Fatalf("%s counts = %+v", name, counts)
		}
		return facts
	}
	plain := capture("plain", func(state string) {
		nativeWriteFile(t, state, "sessions/rollout-z.jsonl", []byte(raw))
	})
	compressed := capture("zstd", func(state string) {
		var buf bytes.Buffer
		zw, err := usz.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		nativeWriteFile(t, state, "sessions/rollout-z.jsonl.zst", buf.Bytes())
	})
	if len(plain) != 1 || len(compressed) != 1 {
		t.Fatalf("facts = %d / %d", len(plain), len(compressed))
	}
	a, b := plain[0], compressed[0]
	if a.Key() != b.Key() || a.State() != b.State() ||
		(a.InputTokens == nil) != (b.InputTokens == nil) ||
		(a.InputTokens != nil && *a.InputTokens != *b.InputTokens) ||
		a.OccurredAt != b.OccurredAt {
		t.Fatalf("zstd rescan fact drift:\nplain %+v\nzstd %+v", a, b)
	}
}

func TestUsageFactsIncompleteCodexIsMissingNotZero(t *testing.T) {
	t.Parallel()
	fixture := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s","cli_version":"0.178.0","model_provider":"openai"}}` + "\n" +
		`{"timestamp":"2026-12-22T00:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}}` + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/rollout-x.jsonl", []byte(fixture))
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"codex", "exec", "-"}, state), nil); err != nil {
		t.Fatal(err)
	}
	facts, counts, _ := requireFact(t, spool)
	if len(facts) != 1 || counts.Missing != 1 || counts.Reported != 0 || counts.TrueZero != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	if facts[0].State() != usage.StateMissing || len(facts[0].RawUsage) != 0 {
		t.Fatalf("fact = %+v", facts[0])
	}
}

// The claude failure shape the review blocker named, exercised through the
// real Team writer path: an assistant line whose usage is the empty object
// the API error lines carry must classify as a MISSING report, never a true
// zero (未知≠真零). The raw object stays verbatim for drill-down; only the
// classification changes, via the shared Fact.State.
func TestUsageFactsClaudeEmptyUsageIsMissingNotZero(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"type":"assistant","message":{"id":"msg_e1","type":"message","role":"assistant","model":"glm-test","content":[],"stop_reason":"error","usage":{}},"uuid":"e1","timestamp":"2026-12-22T00:00:01Z","sessionId":"sess-e","version":"2.1.222"}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "projects/a/err.jsonl", []byte(fixture))
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"claude", "-p"}, state), nil); err != nil {
		t.Fatal(err)
	}
	facts, counts, _ := requireFact(t, spool)
	if len(facts) != 1 || counts.Requests != 1 || counts.Missing != 1 || counts.TrueZero != 0 || counts.Reported != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	f := facts[0]
	if f.State() != usage.StateMissing {
		t.Fatalf("empty usage object must classify as missing, got %s (%+v)", f.State(), f)
	}
	if f.InputTokens != nil || f.OutputTokens != nil || f.CacheReadTokens != nil || f.CacheWriteTokens != nil {
		t.Fatalf("no token item may be projected from an empty usage: %+v", f)
	}
	if len(f.RawUsage) == 0 {
		t.Fatalf("the original usage bytes must stay verbatim for drill-down: %+v", f)
	}
}
