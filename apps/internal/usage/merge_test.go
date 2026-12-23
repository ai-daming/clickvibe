package usage

import (
	"encoding/json"
	"testing"
)

func int64p(v int64) *int64     { return &v }
func floatp(v float64) *float64 { return &v }
func boolp(v bool) *bool        { return &v }

func raw(t *testing.T, s string) json.RawMessage {
	t.Helper()
	return json.RawMessage(s)
}

func TestKeyStableAcrossReplayAndSources(t *testing.T) {
	a := Fact{CLI: "claude", NativeSessionID: "s1", RequestID: "requ_01", Origin: OriginNative, File: "sessions/s1.jsonl", Line: 12, Index: 1}
	b := Fact{CLI: "claude", NativeSessionID: "s1", RequestID: "requ_01", Origin: OriginStream, File: "stdout.spool", Index: 4}
	if a.Key() == "" || a.Key() != b.Key() {
		t.Fatalf("same provider request id must share one identity: %q vs %q", a.Key(), b.Key())
	}
	// Replay: the identical fact parses to the identical key.
	c := a
	if c.Key() != a.Key() {
		t.Fatal("replay must not change identity")
	}
}

func TestKeyMessageIDFallback(t *testing.T) {
	a := Fact{CLI: "codex", NativeSessionID: "s2", MessageID: "msg_42", Origin: OriginNative, Index: 2}
	b := Fact{CLI: "codex", NativeSessionID: "s2", MessageID: "msg_42", Origin: OriginStream, Index: 7}
	if a.Key() != b.Key() {
		t.Fatalf("message id fallback should dedup dual sources: %q vs %q", a.Key(), b.Key())
	}
}

func TestKeyWeakIdentityKeepsUnidentifiableChannelsDistinct(t *testing.T) {
	a := Fact{CLI: "pi", NativeSessionID: "s3", Origin: OriginNative, Index: 1}
	b := Fact{CLI: "pi", NativeSessionID: "s3", Origin: OriginStream, Index: 1}
	if a.Key() == b.Key() {
		t.Fatal("without provider identifiers two channels cannot prove the same request; they must stay distinct")
	}
	empty := Fact{}
	if empty.Key() != "" {
		t.Fatal("a fact without session or source cannot be deduplicated")
	}
}

func TestMergeDualSourceDoesNotDoubleCount(t *testing.T) {
	native := Fact{
		CLI: "claude", NativeSessionID: "s1", RequestID: "r1",
		Origin: OriginNative, File: "sessions/s1.jsonl", Line: 30, Index: 1,
		OccurredAt: "2026-02-11T09:15:00+08:00", Model: "claude-opus-4-6", Provider: "anthropic",
		InputTokens: int64p(120), OutputTokens: int64p(45), CacheReadTokens: int64p(80),
		RawUsage: raw(t, `{"input_tokens":120,"output_tokens":45,"cache_read_input_tokens":80}`),
	}
	// The stdout stream saw the same request but reported fewer items.
	stream := Fact{
		CLI: "claude", NativeSessionID: "s1", RequestID: "r1",
		Origin: OriginStream, Index: 1,
		OutputTokens: int64p(45), Cost: &Cost{Amount: floatp(0.021), Currency: "USD", Basis: CostActual, Source: "provider usage record"},
	}
	merged, deduped := Merge([]Fact{native}, []Fact{stream})
	if deduped != 1 || len(merged) != 1 {
		t.Fatalf("dual source must collapse to one request: deduped=%d len=%d", deduped, len(merged))
	}
	m := merged[0]
	if m.Origin != OriginNative {
		t.Fatalf("native evidence must outrank the stream, got %q", m.Origin)
	}
	if m.InputTokens == nil || *m.InputTokens != 120 || m.OutputTokens == nil || *m.OutputTokens != 45 {
		t.Fatalf("token items must survive the merge: %+v", m)
	}
	if m.Cost == nil || m.Cost.Amount == nil || *m.Cost.Amount != 0.021 {
		t.Fatalf("cost filled from the losing observation must survive: %+v", m.Cost)
	}
	if m.File != "sessions/s1.jsonl" || m.Line != 30 {
		t.Fatalf("original anchors must survive: %s:%d", m.File, m.Line)
	}
}

func TestMergeReplayAndIncrementalNoDuplication(t *testing.T) {
	first := []Fact{
		{CLI: "codex", NativeSessionID: "s2", RequestID: "a", Origin: OriginNative, Index: 1, InputTokens: int64p(10), OutputTokens: int64p(2)},
		{CLI: "codex", NativeSessionID: "s2", RequestID: "b", Origin: OriginNative, Index: 2, InputTokens: int64p(20), OutputTokens: int64p(4)},
	}
	// An incremental rescan replays the whole session file plus one new request.
	rescan := []Fact{
		first[0], first[1],
		{CLI: "codex", NativeSessionID: "s2", RequestID: "c", Origin: OriginNative, Index: 3, InputTokens: int64p(30), OutputTokens: int64p(6)},
	}
	merged, deduped := Merge(first, rescan)
	if deduped != 2 || len(merged) != 3 {
		t.Fatalf("replayed requests must dedup, new one must stay: deduped=%d len=%d", deduped, len(merged))
	}
	in, known := SumTokens(merged, func(f Fact) *int64 { return f.InputTokens })
	if !known || in != 60 {
		t.Fatalf("summed input across distinct requests must be 60, got %d (known=%v)", in, known)
	}
	// A second identical merge is a no-op.
	merged2, deduped2 := Merge(merged, merged)
	if deduped2 != 3 || len(merged2) != 3 {
		t.Fatalf("merging a set with itself must be a no-op: deduped=%d len=%d", deduped2, len(merged2))
	}
}

func TestStateReportedTrueZeroMissing(t *testing.T) {
	reported := Fact{InputTokens: int64p(5)}
	if got := reported.State(); got != StateReported {
		t.Fatalf("non-zero report = reported, got %q", got)
	}
	trueZero := Fact{RawUsage: raw(t, `{"input_tokens":0,"output_tokens":0}`), InputTokens: int64p(0), OutputTokens: int64p(0)}
	if got := trueZero.State(); got != StateTrueZero {
		t.Fatalf("reported all-zero record = true zero, got %q", got)
	}
	missing := Fact{Model: "gpt-5.2", IsError: boolp(true), ErrorKind: "rate_limit"}
	if got := missing.State(); got != StateMissing {
		t.Fatalf("a failed request without any usage record = missing, got %q", got)
	}
	// A usage object that reports no token item — the "usage":{} shape API
	// error lines carry, or one with only unprojected keys — ran but proved
	// nothing about tokens: missing, never a true zero (#645 review blocker).
	emptyUsage := Fact{RawUsage: raw(t, `{}`)}
	if got := emptyUsage.State(); got != StateMissing {
		t.Fatalf("an empty usage object = missing, got %q", got)
	}
	unknownKeys := Fact{RawUsage: raw(t, `{"total_cost_usd":0.02}`)}
	if got := unknownKeys.State(); got != StateMissing {
		t.Fatalf("a usage object with no token item = missing, got %q", got)
	}
	if MissingReports([]Fact{reported, trueZero, missing}) != 1 {
		t.Fatal("only the missing fact counts as a missing report")
	}
}

func TestMergeReportedZeroNeverOverwritten(t *testing.T) {
	// Terminal summary reports a real zero; a weaker stream entry omits it.
	terminal := Fact{CLI: "pi", NativeSessionID: "s3", Origin: OriginTerminal, Index: 1, RequestID: "z", InputTokens: int64p(0), RawUsage: raw(t, `{"input_tokens":0}`)}
	stream := Fact{CLI: "pi", NativeSessionID: "s3", Origin: OriginStream, Index: 1, RequestID: "z"}
	merged, deduped := Merge(nil, []Fact{stream, terminal})
	if deduped != 1 || len(merged) != 1 {
		t.Fatalf("same request across channels is one fact: deduped=%d len=%d", deduped, len(merged))
	}
	m := merged[0]
	if m.InputTokens == nil || *m.InputTokens != 0 || len(m.RawUsage) == 0 {
		t.Fatalf("a measured zero must never be overwritten by an absent value: %+v", m)
	}
	if m.State() != StateTrueZero {
		t.Fatalf("measured zero stays a true zero, got %q", m.State())
	}
}

func TestSwitchFieldsCarried(t *testing.T) {
	switched := Fact{
		CLI: "claude", NativeSessionID: "s1", RequestID: "r2", Origin: OriginNative, Index: 2,
		Attempt: 2, PreviousModel: "claude-opus-4-6", PreviousProvider: "anthropic",
		SwitchReason: "rate_limit", Model: "gpt-5.2", Provider: "openai",
		InputTokens: int64p(7), OutputTokens: int64p(3),
	}
	merged, deduped := Merge(nil, []Fact{switched, switched})
	if deduped != 1 || len(merged) != 1 {
		t.Fatalf("switch fact replays without duplication: deduped=%d len=%d", deduped, len(merged))
	}
	m := merged[0]
	if m.Attempt != 2 || m.PreviousProvider != "anthropic" || m.SwitchReason != "rate_limit" {
		t.Fatalf("switch provenance must survive: %+v", m)
	}
	if m.Model != "gpt-5.2" || m.Provider != "openai" {
		t.Fatalf("the model that actually served the request wins: %+v", m)
	}
}

func TestCrossDayTimesPreserved(t *testing.T) {
	day1 := Fact{CLI: "codex", NativeSessionID: "s9", RequestID: "d1", Origin: OriginNative, Index: 1, OccurredAt: "2026-02-10T23:59:30+08:00", InputTokens: int64p(1)}
	day2 := Fact{CLI: "codex", NativeSessionID: "s9", RequestID: "d2", Origin: OriginNative, Index: 2, OccurredAt: "2026-02-11T00:00:30+08:00", InputTokens: int64p(2)}
	merged, deduped := Merge(nil, []Fact{day1, day2})
	if deduped != 0 || len(merged) != 2 {
		t.Fatalf("different requests across a day boundary stay distinct: deduped=%d len=%d", deduped, len(merged))
	}
	if merged[0].OccurredAt != day1.OccurredAt || merged[1].OccurredAt != day2.OccurredAt {
		t.Fatal("actual occurrence times are never reassigned")
	}
	undated := Fact{CLI: "codex", NativeSessionID: "s9", RequestID: "d3", Origin: OriginNative, Index: 3, InputTokens: int64p(3)}
	merged, _ = Merge(merged, []Fact{undated})
	if merged[2].OccurredAt != "" {
		t.Fatal("an undated request stays undated, never borrowed from a sibling")
	}
}

func TestEmptyKeyFactsKeptAsIs(t *testing.T) {
	orphan := Fact{Model: "m", InputTokens: int64p(1)}
	merged, deduped := Merge(nil, []Fact{orphan, orphan})
	if deduped != 0 || len(merged) != 2 {
		t.Fatalf("facts without identity are kept, never guessed duplicate: deduped=%d len=%d", deduped, len(merged))
	}
}
