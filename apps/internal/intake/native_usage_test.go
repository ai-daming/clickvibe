package intake

// Regression coverage for the per-request #645 usage accounting on Intake
// (#645): every counted request keeps one usage.Fact anchored to the
// archived original, provider semantics survive verbatim (missing vs true
// zero vs reported), replay/compression-rescan/repeated salvage never
// double count, legacy records without facts stay valid, and the existing
// aggregate IntakeUsage keeps its meaning.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
	"github.com/klauspost/compress/zstd"
)

func extractFactsFixture(t *testing.T, cli string, write func(state string)) []archivedNative {
	t.Helper()
	state := t.TempDir()
	write(state)
	files, gaps := discoverNativeFiles(cli, state)
	if len(gaps) != 0 {
		t.Fatalf("discover gaps: %v", gaps)
	}
	archived, copyGaps := copyNativeFiles(t.TempDir(), cli, files)
	if len(copyGaps) != 0 || len(archived) == 0 {
		t.Fatalf("copy = %+v gaps=%v", archived, copyGaps)
	}
	return archived
}

func zstdCompress(t *testing.T, plain string) []byte {
	t.Helper()
	var buf strings.Builder
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(plain)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return []byte(buf.String())
}

func intPtr(v int64) *int64 { return &v }

func TestNativeUsageFactsPerRequestPerCLI(t *testing.T) {
	t.Run("claude transcript with cache and streamed duplicate", func(t *testing.T) {
		archived := extractFactsFixture(t, intakeNativeClaude, func(state string) {
			writeNativeFixture(t, state, "projects/-slug/sess-c.jsonl", strings.Join([]string{
				`{"type":"assistant","message":{"id":"msg_1","model":"glm-test","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}},"timestamp":"2026-12-22T10:00:00+08:00","sessionId":"sess-c","requestId":"req_9"}`,
				`{"type":"assistant","message":{"id":"msg_1","model":"glm-test","content":[{"type":"tool_use","id":"c1","name":"Read","input":{}}],"usage":{"input_tokens":100,"output_tokens":20}},"timestamp":"2026-12-22T10:00:01+08:00","sessionId":"sess-c"}`,
				`{"type":"assistant","message":{"id":"msg_2","model":"glm-test","content":[],"usage":{"input_tokens":0,"output_tokens":0}},"timestamp":"2026-12-22T10:00:02+08:00","sessionId":"sess-c"}`,
			}, "\n")+"\n")
		})
		facts := extractNativeUsageFacts(intakeNativeClaude, archived)
		session, model, agg := extractNativeFacts(intakeNativeClaude, archived)
		if session != "sess-c" || model != "glm-test" {
			t.Fatalf("session/model = %q/%q", session, model)
		}
		if len(facts) != agg.Requests || agg.Requests != 2 {
			t.Fatalf("facts=%d requests=%d: %+v", len(facts), agg.Requests, facts)
		}
		first := facts[0]
		if first.CLI != "claude" || first.NativeSessionID != "sess-c" || first.Origin != usage.OriginNative {
			t.Fatalf("identity = %+v", first)
		}
		if first.MessageID != "msg_1" || first.RequestID != "req_9" || first.OccurredAt != "2026-12-22T10:00:00+08:00" {
			t.Fatalf("request identity/time = %+v", first)
		}
		if first.File != "projects/-slug/sess-c.jsonl" || first.Line != 1 {
			t.Fatalf("anchor = %s:%d", first.File, first.Line)
		}
		if *first.InputTokens != 100 || *first.OutputTokens != 20 || *first.CacheReadTokens != 7 || *first.CacheWriteTokens != 3 {
			t.Fatalf("provider tokens = %+v", first)
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(first.RawUsage, &raw) != nil || len(raw["cache_read_input_tokens"]) == 0 {
			t.Fatalf("raw usage not verbatim: %s", first.RawUsage)
		}
		if first.State() != usage.StateReported {
			t.Fatalf("state = %s", first.State())
		}
		// The streamed duplicate row of msg_1 is one request; its fact keeps
		// the first row's raw usage and does not re-add tokens.
		second := facts[1]
		if second.MessageID != "msg_2" || second.Line != 3 {
			t.Fatalf("second fact = %+v", second)
		}
		if second.State() != usage.StateTrueZero || second.InputTokens == nil || *second.InputTokens != 0 {
			t.Fatalf("true zero = %+v state=%s", second, second.State())
		}
		// Aggregate stays input-only per provider semantics: cache items are
		// separate and never folded into it. The streamed duplicate of msg_1
		// and msg_2's true zero add nothing.
		if agg.InputTokens != 100 || agg.OutputTokens != 20 {
			t.Fatalf("aggregate = %+v", agg)
		}
		if usage.MissingReports(facts) != 0 {
			t.Fatalf("unexpected missing reports")
		}
	})

	t.Run("codex zstd rollout keeps facts after compression", func(t *testing.T) {
		plain := strings.Join([]string{
			`{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"sess-codex"}}`,
			`{"timestamp":"2026-12-22T00:00:01Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r1","usage":{"input_tokens":10,"output_tokens":2}}}`,
			`{"timestamp":"2026-12-22T00:00:02Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r2","usage":{"input_tokens":20,"output_tokens":3,"cached_tokens":5}}}`,
			`{"timestamp":"2026-12-22T00:00:03Z","type":"event_msg","payload":{"type":"token_count","response_id":"r2","usage":{"input_tokens":999,"output_tokens":999}}}`,
		}, "\n") + "\n"
		archived := extractFactsFixture(t, intakeNativeCodex, func(state string) {
			full := filepath.Join(state, "sessions", "2026", "12", "22", "rollout-1.jsonl.zst")
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, zstdCompress(t, plain), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		if archived[0].Encoding != "zstd" {
			t.Fatalf("fixture must exercise the zstd rescan path")
		}
		facts := extractNativeUsageFacts(intakeNativeCodex, archived)
		if len(facts) != 2 {
			t.Fatalf("facts = %+v", facts)
		}
		// The token_count summary of r2 supplements, never duplicates, the
		// per-request record.
		r1, r2 := facts[0], facts[1]
		if r1.RequestID != "r1" || r1.OccurredAt != "2026-12-22T00:00:01Z" || *r1.InputTokens != 10 {
			t.Fatalf("r1 = %+v", r1)
		}
		if r2.RequestID != "r2" || *r2.InputTokens != 20 || r2.CacheReadTokens == nil || *r2.CacheReadTokens != 5 {
			t.Fatalf("r2 = %+v", r2)
		}
		if r2.File != "sessions/2026/12/22/rollout-1.jsonl.zst" {
			t.Fatalf("r2 anchor = %+v", r2)
		}
	})

	t.Run("pi session with provider and stop reason", func(t *testing.T) {
		archived := extractFactsFixture(t, intakeNativePi, func(state string) {
			writeNativeFixture(t, state, "sessions/slug/s.jsonl", strings.Join([]string{
				`{"type":"session","version":3,"id":"sess-pi"}`,
				`{"type":"model_change","provider":"zai","modelId":"glm-test"}`,
				`{"type":"message","id":"m1","message":{"role":"assistant","model":"glm-test","content":[],"usage":{"input":12,"output":3},"stopReason":"stop"}}`,
			}, "\n")+"\n")
		})
		facts := extractNativeUsageFacts(intakeNativePi, archived)
		if len(facts) != 1 {
			t.Fatalf("facts = %+v", facts)
		}
		f := facts[0]
		if f.CLI != "pi" || f.NativeSessionID != "sess-pi" || f.Provider != "zai" || f.StopReason != "stop" {
			t.Fatalf("fact = %+v", f)
		}
		if *f.InputTokens != 12 || *f.OutputTokens != 3 || f.State() != usage.StateReported {
			t.Fatalf("tokens/state = %+v/%s", f, f.State())
		}
		if f.CacheReadTokens != nil || f.CacheWriteTokens != nil {
			t.Fatalf("unreported cache items must stay absent: %+v", f)
		}
	})
}

func TestNativeUsageFactsMissingTrueZeroAndFailure(t *testing.T) {
	t.Run("missing report is not zero", func(t *testing.T) {
		archived := extractFactsFixture(t, intakeNativePi, func(state string) {
			writeNativeFixture(t, state, "sessions/slug/s.jsonl", strings.Join([]string{
				`{"type":"session","id":"sess-pi"}`,
				`{"type":"message","id":"m1","message":{"role":"assistant","content":[]}}`,
				`{"type":"message","id":"m2","message":{"role":"assistant","content":[],"usage":{}}}`,
			}, "\n")+"\n")
		})
		facts := extractNativeUsageFacts(intakeNativePi, archived)
		if len(facts) != 2 {
			t.Fatalf("facts = %+v", facts)
		}
		for i, want := range []usage.State{usage.StateMissing, usage.StateMissing} {
			if facts[i].State() != want {
				t.Fatalf("fact %d state = %s, want %s", i, facts[i].State(), want)
			}
			if facts[i].RawUsage != nil || facts[i].InputTokens != nil {
				t.Fatalf("missing fact must not carry usage: %+v", facts[i])
			}
		}
		if usage.MissingReports(facts) != 2 {
			t.Fatalf("missing reports = %d", usage.MissingReports(facts))
		}
	})

	t.Run("claude error result is a failed request fact", func(t *testing.T) {
		archived := extractFactsFixture(t, intakeNativeClaude, func(state string) {
			writeNativeFixture(t, state, "projects/-slug/sess-e.jsonl", strings.Join([]string{
				`{"type":"result","subtype":"error_during_execution","session_id":"sess-e","is_error":true,"timestamp":"2026-12-22T10:00:00Z"}`,
			}, "\n")+"\n")
		})
		facts := extractNativeUsageFacts(intakeNativeClaude, archived)
		if len(facts) != 1 {
			t.Fatalf("facts = %+v", facts)
		}
		f := facts[0]
		if f.IsError == nil || !*f.IsError || f.ErrorKind != "error_during_execution" {
			t.Fatalf("failure fact = %+v", f)
		}
		if f.State() != usage.StateMissing {
			t.Fatalf("failed request state = %s", f.State())
		}
	})

	t.Run("codex request without any usage record", func(t *testing.T) {
		archived := extractFactsFixture(t, intakeNativeCodex, func(state string) {
			writeNativeFixture(t, state, "sessions/2026/12/22/rollout-2.jsonl", strings.Join([]string{
				`{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"sess-codex","model":"gpt-test"}}`,
				`{"timestamp":"2026-12-22T00:00:01Z","type":"event_msg","payload":{"type":"token_count","response_id":"r9"}}`,
			}, "\n")+"\n")
		})
		facts := extractNativeUsageFacts(intakeNativeCodex, archived)
		if len(facts) != 1 || facts[0].State() != usage.StateMissing || facts[0].RequestID != "r9" {
			t.Fatalf("facts = %+v", facts)
		}
	})
}

func TestNativeUsageFactsRescanAndReplayNeverDouble(t *testing.T) {
	plain := strings.Join([]string{
		`{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"sess-codex","model":"gpt-test"}}`,
		`{"timestamp":"2026-12-22T00:00:01Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r1","usage":{"input_tokens":10,"output_tokens":2}}}`,
	}, "\n") + "\n"
	archived := extractFactsFixture(t, intakeNativeCodex, func(state string) {
		writeNativeFixture(t, state, "sessions/2026/12/22/rollout-3.jsonl.zst", string(zstdCompress(t, plain)))
	})
	first := extractNativeUsageFacts(intakeNativeCodex, archived)
	// Full rescan (same archived bytes, e.g. after restart or repeated
	// salvage) reproduces the same stable keys.
	second := extractNativeUsageFacts(intakeNativeCodex, archived)
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("extract = %+v / %+v", first, second)
	}
	merged, deduped := usage.Merge(first, second)
	if len(merged) != 1 || deduped != 1 {
		t.Fatalf("rescan merge = %+v deduped=%d", merged, deduped)
	}
	// A different observation channel of the same provider request
	// (dual-source: stdout stream supplementing the native session)
	// deduplicates on the provider request id and fills absent fields.
	stream := usage.Fact{
		CLI: "codex", NativeSessionID: "sess-codex", RequestID: "r1",
		Origin: usage.OriginStream, OutputTokens: intPtr(2),
	}
	merged, deduped = usage.Merge(first, []usage.Fact{stream})
	if len(merged) != 1 || deduped != 1 {
		t.Fatalf("dual-source merge = %+v deduped=%d", merged, deduped)
	}
	if merged[0].InputTokens == nil || *merged[0].InputTokens != 10 || merged[0].OutputTokens == nil || *merged[0].OutputTokens != 2 {
		t.Fatalf("reconciled fact = %+v", merged[0])
	}
	if merged[0].Origin != usage.OriginNative {
		t.Fatalf("higher-ranked origin must win: %+v", merged[0])
	}
	// Summing after merge equals one request's tokens: no replay doubling.
	total, known := usage.SumTokens(merged, func(f usage.Fact) *int64 { return f.InputTokens })
	if !known || total != 10 {
		t.Fatalf("sum = %d known=%v", total, known)
	}
}

func TestIntakeCallFactsCompatAndRoundTrip(t *testing.T) {
	// A legacy record (written before per-request facts) keeps parsing and
	// stays valid; its aggregate meaning is untouched.
	legacy := `{"kind":"discussion","cli":"pi","usage":{"requests":1,"input_tokens":12,"output_tokens":3}}`
	var call protocol.IntakeCall
	if err := json.Unmarshal([]byte(legacy), &call); err != nil {
		t.Fatalf("legacy record: %v", err)
	}
	if len(call.Facts) != 0 || call.Usage.Requests != 1 {
		t.Fatalf("legacy call = %+v", call)
	}
	// A record with facts round-trips losslessly, including the verbatim
	// raw usage and the missing/zero distinction.
	call = protocol.IntakeCall{Kind: "discussion", CLI: "pi", NativeSession: "s", Usage: protocol.IntakeUsage{Requests: 2, InputTokens: 12},
		Facts: []usage.Fact{
			{CLI: "pi", NativeSessionID: "s", MessageID: "m1", Origin: usage.OriginNative, File: "sessions/s.jsonl", Line: 2,
				RawUsage: json.RawMessage(`{"input":12,"output":3}`), InputTokens: intPtr(12), OutputTokens: intPtr(3)},
			{CLI: "pi", NativeSessionID: "s", MessageID: "m2", Origin: usage.OriginNative, File: "sessions/s.jsonl", Line: 3},
		}}
	blob, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	var back protocol.IntakeCall
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Facts) != 2 || string(back.Facts[0].RawUsage) != `{"input":12,"output":3}` {
		t.Fatalf("round trip = %s", blob)
	}
	if back.Facts[0].State() != usage.StateReported || back.Facts[1].State() != usage.StateMissing {
		t.Fatalf("states = %s/%s", back.Facts[0].State(), back.Facts[1].State())
	}
	if usage.MissingReports(back.Facts) != 1 || back.Usage.InputTokens != 12 {
		t.Fatalf("missing/aggregate = %d/%d", usage.MissingReports(back.Facts), back.Usage.InputTokens)
	}
}

func TestSalvagePersistsPerRequestFactsIdempotently(t *testing.T) {
	dir := t.TempDir()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-facts", User: "u", Project: "demo"}
	env := spoolEnvelope{ArchiveToken: "tok"}
	env.Record = protocol.IntakeRecord{
		Scope: scope, Key: "call:conv-facts:01", Kind: protocol.IntakeKindCall, Seq: 7,
		Call: &protocol.IntakeCall{Kind: "discussion", CLI: intakeNativePi, Outcome: "ok"},
	}
	// A crashed call leaves its private CLI state inside the spool.
	state := filepath.Join(dir, "cli-crash")
	writeNativeFixture(t, state, "sessions/slug/s.jsonl", strings.Join([]string{
		`{"type":"session","id":"sess-pi"}`,
		`{"type":"model_change","provider":"zai","modelId":"glm-test"}`,
		`{"type":"message","id":"m1","message":{"role":"assistant","content":[],"usage":{"input":12,"output":3},"stopReason":"stop"}}`,
		`{"type":"message","id":"m2","message":{"role":"assistant","content":[]}}`,
	}, "\n")+"\n")
	if err := persistSpoolEnvelope(dir, env); err != nil {
		t.Fatal(err)
	}
	if _, err := salvageCLIState(dir, &env); err != nil {
		t.Fatal(err)
	}
	call := env.Record.Call
	if call.NativeSession != "sess-pi" || len(call.Native) != 1 {
		t.Fatalf("salvaged call = %+v", call)
	}
	if len(call.Facts) != 2 || call.Usage.Requests != 2 || call.Usage.InputTokens != 12 {
		t.Fatalf("facts/usage = %+v %+v", call.Facts, call.Usage)
	}
	if call.Facts[0].MessageID != "m1" || *call.Facts[0].InputTokens != 12 || call.Facts[0].Provider != "zai" {
		t.Fatalf("fact 0 = %+v", call.Facts[0])
	}
	if call.Facts[1].MessageID != "m2" || call.Facts[1].State() != usage.StateMissing {
		t.Fatalf("fact 1 = %+v", call.Facts[1])
	}
	// The facts are durably in the spool record, anchored to the archived
	// original that is also persisted there.
	stored, err := readSpoolEnvelope(dir)
	if err != nil || len(stored.Record.Call.Facts) != 2 || stored.Record.Call.Facts[0].File != "sessions/slug/s.jsonl" {
		t.Fatalf("persisted facts = %+v err=%v", stored.Record.Call, err)
	}
	// Repeated salvage (restart, replays) of the same state recomputes the
	// same facts: no doubling, no new facts.
	env2 := stored
	if _, err := salvageCLIState(dir, &env2); err != nil {
		t.Fatal(err)
	}
	if len(env2.Record.Call.Facts) != 2 || env2.Record.Call.Usage.InputTokens != 12 {
		t.Fatalf("resalvage = %+v", env2.Record.Call)
	}
	if env2.Record.Call.Facts[0].Key() != call.Facts[0].Key() {
		t.Fatalf("resalvaged key changed: %q vs %q", env2.Record.Call.Facts[0].Key(), call.Facts[0].Key())
	}
}
