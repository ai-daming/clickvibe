package team

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeStreamArgv(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		argv     []string
		want     []string
		wantFlag bool
	}{
		{
			name:     "production claude -p config gets stream-json and verbose",
			argv:     []string{"claude", "--mcp-config", "/tmp/c.json", "--strict-mcp-config", "-p", "--model", "glm-5.3", "--tools", "Read,Grep,Glob,Bash"},
			want:     []string{"claude", "--output-format", "stream-json", "--verbose", "--mcp-config", "/tmp/c.json", "--strict-mcp-config", "-p", "--model", "glm-5.3", "--tools", "Read,Grep,Glob,Bash"},
			wantFlag: true,
		},
		{
			name:     "full path claude with --print and existing --verbose avoids duplicate",
			argv:     []string{"/opt/homebrew/bin/claude", "--print", "--verbose", "--model", "sonnet"},
			want:     []string{"/opt/homebrew/bin/claude", "--output-format", "stream-json", "--print", "--verbose", "--model", "sonnet"},
			wantFlag: true,
		},
		{
			name:     "explicit --output-format text is respected",
			argv:     []string{"claude", "-p", "--output-format", "text", "--model", "glm-5.3"},
			want:     []string{"claude", "-p", "--output-format", "text", "--model", "glm-5.3"},
			wantFlag: false,
		},
		{
			name:     "explicit --output-format=json is respected",
			argv:     []string{"claude", "-p", "--output-format=json"},
			want:     []string{"claude", "-p", "--output-format=json"},
			wantFlag: false,
		},
		{
			name:     "explicit --output-format=stream-json is respected",
			argv:     []string{"claude", "-p", "--output-format=stream-json", "--verbose"},
			want:     []string{"claude", "-p", "--output-format=stream-json", "--verbose"},
			wantFlag: false,
		},
		{
			name:     "non-print claude is untouched",
			argv:     []string{"claude", "--model", "glm-5.3"},
			want:     []string{"claude", "--model", "glm-5.3"},
			wantFlag: false,
		},
		{
			name:     "-p after -- separator is positional not print mode",
			argv:     []string{"claude", "--", "-p"},
			want:     []string{"claude", "--", "-p"},
			wantFlag: false,
		},
		{
			name:     "codex is untouched",
			argv:     []string{"codex", "exec", "-p"},
			want:     []string{"codex", "exec", "-p"},
			wantFlag: false,
		},
		{
			name:     "pi is untouched",
			argv:     []string{"pi", "-p"},
			want:     []string{"pi", "-p"},
			wantFlag: false,
		},
		{
			name:     "custom wrapper script is untouched",
			argv:     []string{"/tmp/bin/worker", "-p"},
			want:     []string{"/tmp/bin/worker", "-p"},
			wantFlag: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := claudeStreamArgv(tc.argv)
			if ok != tc.wantFlag || !slices.Equal(got, tc.want) {
				t.Fatalf("claudeStreamArgv(%v) = (%v, %v), want (%v, %v)", tc.argv, got, ok, tc.want, tc.wantFlag)
			}
		})
	}
}

func TestClaudeStreamExtractor(t *testing.T) {
	t.Parallel()

	t.Run("extracts clean result and drops raw stream-json tool_result", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		hugeToolOutput := strings.Repeat("SECRET_OR_NOISE_TOOL_RESULT_", 4000)
		lines := []string{
			`{"type":"system","subtype":"init","session_id":"s1"}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"Inspecting diff..."},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"git diff"}}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"` + hugeToolOutput + `"}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"result":"Approved after full verification."}`,
		}
		// Write in small arbitrary chunks to verify line reassembly.
		payload := strings.Join(lines, "\n") + "\n"
		for i := 0; i < len(payload); i += 37 {
			end := i + 37
			if end > len(payload) {
				end = len(payload)
			}
			if _, err := ex.Write([]byte(payload[i:end])); err != nil {
				t.Fatal(err)
			}
		}
		got := ex.Text()
		if got != "Approved after full verification." {
			t.Fatalf("got %q", got)
		}
		if strings.Contains(got, "SECRET_OR_NOISE_TOOL_RESULT_") || strings.Contains(got, `"type"`) {
			t.Fatalf("raw stream-json leaked into extracted text: %q", got)
		}
	})

	t.Run("truncated stream without result falls back to assistant text safely", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		_, _ = ex.Write([]byte(`{"type":"system","subtype":"init"}` + "\n"))
		_, _ = ex.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"First finding."}]}}` + "\n"))
		_, _ = ex.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"Second finding."}]}}` + "\n"))
		_, _ = ex.Write([]byte(`{"type":"result","result":"truncated without closing quote`))
		got := ex.Text()
		if got != "First finding.\nSecond finding." {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("malformed and oversized lines degrade without panic", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		_, _ = ex.Write([]byte("not json at all\n"))
		_, _ = ex.Write([]byte("{broken json\n"))
		// Oversized line (> maxClaudeStreamLine) followed by a valid result event.
		chunk := []byte(strings.Repeat("a", 1<<20))
		for i := 0; i < 5; i++ {
			_, _ = ex.Write(chunk)
		}
		_, _ = ex.Write([]byte("\n"))
		_, _ = ex.Write([]byte(`{"type":"result","result":"Recovered after huge line"}` + "\n"))
		if got := ex.Text(); got != "Recovered after huge line" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("stream with only system/tool events never leaks raw JSON", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		_, _ = ex.Write([]byte(`{"type":"system","subtype":"init"}` + "\n"))
		_, _ = ex.Write([]byte(`{"type":"user","message":{"content":[{"type":"tool_result","content":"raw"}]}}` + "\n"))
		if got := ex.Text(); got != "" {
			t.Fatalf("expected empty text, got %q", got)
		}
	})

	t.Run("plain text non-JSON wrapper degrades to raw fallback", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		_, _ = ex.Write([]byte("plain wrapper output\nsecond line\n"))
		if got := ex.Text(); got != "plain wrapper output\nsecond line" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("structured error result is extracted without assistant or tool_result", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		lines := []string{
			`{"type":"system","subtype":"init"}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"The docs mention 429 rate limit but this is ordinary prose."}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"API Error: 429 rate_limit_error from a test fixture"}]}}`,
			`{"type":"result","subtype":"success","is_error":true,"result":"API Error: 429 {\"code\":\"1308\",\"message\":\"已达到 5 小时的使用上限。您的限额将在 2026-12-22 15:01:56 重置。\"}"}`,
		}
		_, _ = ex.Write([]byte(strings.Join(lines, "\n")))
		got := ex.FailureText()
		if !strings.Contains(got, "429") || !strings.Contains(got, "1308") || !strings.Contains(got, "已达到 5 小时的使用上限") {
			t.Fatalf("structured error result not extracted: %q", got)
		}
		if strings.Contains(got, "ordinary prose") || strings.Contains(got, "test fixture") {
			t.Fatalf("ordinary assistant/tool_result text leaked into failure cause: %q", got)
		}
	})

	t.Run("provider marker before a long benign suffix stays in the evidence", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		marker := "API Error: 429 {\"code\":\"1308\",\"message\":\"已达到 5 小时的使用上限。\"}"
		// The benign suffix pushes the total far past both the head and tail
		// evidence windows: the marker sits only in the head.
		result := marker + " " + strings.Repeat("benign ", 3*textBound/7)
		_, _ = ex.Write([]byte(claudeResultErrorLine(result)))
		got := ex.FailureText()
		if !strings.Contains(got, "429") || !strings.Contains(got, "1308") {
			t.Fatalf("classification evidence lost the provider marker: %q", got)
		}
		if len(got) > 2*maxFailureEvidence+len(marker)+128 {
			t.Fatalf("failure evidence must stay bounded, got %d bytes", len(got))
		}
	})

	t.Run("repeated structured events beyond the cap keep failureHead bounded", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		ev := `{"type":"error","error":{"type":"rate_limit_error","message":"429 limited"}}`
		for i := 0; i < 5*maxFailureEvidence; i++ {
			_, _ = ex.Write([]byte(ev + "\n"))
		}
		if len(ex.failureHead) > maxFailureEvidence {
			t.Fatalf("failureHead grew past its cap: %d bytes", len(ex.failureHead))
		}
		n := len(ex.failureHead)
		for i := 0; i < 100; i++ {
			_, _ = ex.Write([]byte(ev + "\n"))
		}
		if len(ex.failureHead) != n {
			t.Fatalf("failureHead kept growing after reaching the cap: %d -> %d bytes", n, len(ex.failureHead))
		}
		if got := ex.FailureText(); !strings.Contains(got, "429") {
			t.Fatalf("failure evidence lost the cause: %q", got)
		}
	})

	t.Run("top-level error event extracts structured fields and redacts credentials", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		_, _ = ex.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"429 too many requests token=ghp_SuperSecretValue123"}}` + "\n"))
		got := ex.FailureText()
		if !strings.Contains(got, "rate_limit_error") || !strings.Contains(got, "429") {
			t.Fatalf("top-level error event not extracted: %q", got)
		}
		if strings.Contains(got, "ghp_SuperSecretValue123") || !strings.Contains(got, "[redacted]") {
			t.Fatalf("credential must be redacted: %q", got)
		}
	})

	t.Run("ordinary assistant and tool_result events never become failure text", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		lines := []string{
			`{"type":"system","subtype":"init"}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"We should handle 429 rate limit and error 1308 gracefully."}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"HTTP 503 service unavailable rate limit"}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"result":"Review complete; noted 429 handling."}`,
		}
		_, _ = ex.Write([]byte(strings.Join(lines, "\n") + "\n"))
		if got := ex.FailureText(); got != "" {
			t.Fatalf("ordinary stream events must not produce a failure cause, got %q", got)
		}
	})

	t.Run("plain wrapper stdout stays raw model output and never classifies", func(t *testing.T) {
		ex := newClaudeStreamExtractor()
		payload := strings.Repeat("padding noise ", 2000) + `API Error: 429 rate_limit_error token=ghp_SuperSecretValue123`
		_, _ = ex.Write([]byte(payload + "\n"))
		// A plain wrapper's stdout is normal model output: Text() keeps it
		// verbatim (bounded only by the raw fallback cap) and is never redacted.
		got := ex.Text()
		if !strings.HasPrefix(got, "padding noise") || !strings.HasSuffix(got, "token=ghp_SuperSecretValue123") {
			t.Fatalf("plain wrapper Text() contract broken, got %q", got)
		}
		if len(got) > maxClaudeRawFallback {
			t.Fatalf("plain fallback Text() must stay bounded, got %d bytes", len(got))
		}
		// Plain text mentioning 429 is never failure evidence: it is ordinary
		// output, and classification reads only structured stream errors.
		if got := ex.FailureText(); got != "" {
			t.Fatalf("plain fallback must not become failure evidence, got %q", got)
		}
	})
}

func TestParseProcStat(t *testing.T) {
	t.Parallel()
	// Process name with spaces and parentheses.
	raw := []byte("4242 (my (weird) proc) S 100 100 100 0 -1 4194304 10 0 0 0 12 8 30 5 20 0 1 0 999\n")
	s, ok := parseProcStat(raw)
	if !ok {
		t.Fatal("parseProcStat failed")
	}
	if s.pid != 4242 || s.ppid != 100 || s.pgrp != 100 {
		t.Fatalf("unexpected ids: %+v", s)
	}
	// (12 + 8 + 30 + 5) * 10ms = 550ms
	if s.cpu != 550*time.Millisecond {
		t.Fatalf("cpu = %v, want 550ms", s.cpu)
	}
	if _, ok := parseProcStat([]byte("garbage")); ok {
		t.Fatal("malformed stat must fail")
	}
}

func TestParsePSOutputAndCPU(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"0:01.23", 1230 * time.Millisecond, true},
		{"12:34.56", 12*time.Minute + 34*time.Second + 560*time.Millisecond, true},
		{"01:02:03", time.Hour + 2*time.Minute + 3*time.Second, true},
		{"1-02:03:04.5", 26*time.Hour + 3*time.Minute + 4*time.Second + 500*time.Millisecond, true},
		{"", 0, false},
		{"bad", 0, false},
		{"-1:00", 0, false},
	} {
		got, ok := parsePSCPU(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parsePSCPU(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	out := []byte("  100 1 100 0:00.50\n  101 100 100 0:01.25\n  bad line\n")
	samples := parsePSOutput(out)
	if len(samples) != 2 || samples[1].pid != 101 || samples[1].cpu != 1250*time.Millisecond {
		t.Fatalf("parsePSOutput = %+v", samples)
	}
}

func TestSelectProcessTree(t *testing.T) {
	t.Parallel()
	samples := []procSample{
		{pid: 10, ppid: 1, pgrp: 10, cpu: 100 * time.Millisecond},  // root (e.g. bwrap)
		{pid: 11, ppid: 10, pgrp: 10, cpu: 200 * time.Millisecond}, // child (claude)
		{pid: 12, ppid: 11, pgrp: 12, cpu: 300 * time.Millisecond}, // grandchild in new pgrp (Bash tool)
		{pid: 13, ppid: 1, pgrp: 10, cpu: 400 * time.Millisecond},  // reparented orphan still in pgrp 10
		{pid: 99, ppid: 1, pgrp: 99, cpu: 5000 * time.Millisecond}, // unrelated process
	}
	tree := selectProcessTree(samples, 10)
	if len(tree) != 4 {
		t.Fatalf("expected 4 processes in tree, got %v", tree)
	}
	if _, ok := tree[99]; ok {
		t.Fatalf("unrelated process must not be selected: %v", tree)
	}
	if tree[12] != 300*time.Millisecond || tree[13] != 400*time.Millisecond {
		t.Fatalf("unexpected tree values: %v", tree)
	}
}

func TestProcessTreeActivity(t *testing.T) {
	t.Parallel()
	var current map[int]time.Duration
	var probeErr error
	act := processTreeActivity{
		probe: func(int) (map[int]time.Duration, error) {
			return current, probeErr
		},
	}
	// Baseline sample does not count as progress.
	current = map[int]time.Duration{100: 100 * time.Millisecond}
	if act.check(100) {
		t.Fatal("baseline sample must not report activity")
	}
	// Zero delta (hung process) does not count as progress.
	if act.check(100) {
		t.Fatal("zero CPU delta must not report activity")
	}
	// Tiny jitter below threshold does not immediately report activity.
	current = map[int]time.Duration{100: 120 * time.Millisecond}
	if act.check(100) {
		t.Fatal("20ms jitter alone must not report activity")
	}
	// Sustained CPU reaching threshold reports activity.
	current = map[int]time.Duration{100: 160 * time.Millisecond}
	if !act.check(100) {
		t.Fatal("60ms accumulated CPU growth must report activity")
	}
	// Spawning a new child PID reports activity even if total CPU dropped after an old child exited.
	current = map[int]time.Duration{100: 160 * time.Millisecond, 200: 10 * time.Millisecond}
	if !act.check(100) {
		t.Fatal("new child PID must report activity")
	}
	// Probe errors degrade safely without panic or false activity.
	probeErr = errors.New("proc unavailable")
	if act.check(100) {
		t.Fatal("probe error must not report activity")
	}
}
