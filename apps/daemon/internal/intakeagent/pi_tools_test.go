package intakeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiNativeTools(t *testing.T) {
	dir, cleanup, err := emptyIntakeScope()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	writeScript := func(t *testing.T, lines ...string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "pi")
		script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n'"
		for _, line := range lines {
			script += " '" + line + "'"
		}
		script += "\n"
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("dedupe records successful tools only", func(t *testing.T) {
		p := NewPiAgent(PiOptions{})
		p.bin = writeScript(t,
			`{"type":"tool_execution_end","toolName":"report_duplicate","isError":true,"result":{"details":{"args":{"number":0}}}}`,
			`{"type":"tool_execution_end","toolName":"report_duplicate","isError":false,"result":{"details":{"args":{"number":23}}}}`,
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"没有重复。"}]}}`,
		)
		res, err := runDedupeResult(t.Context(), DedupeRequest{Candidates: []IssueRef{{Number: 23}}}, func(ctx context.Context) ([]byte, error) {
			return p.runPi(ctx, dir, piDedupeArgs(p.model), "测试工具调用", nil, nil, nil, nil)
		})
		if err != nil || res.DuplicateIssue != 23 {
			t.Fatalf("dedupe result = %#v, err = %v", res, err)
		}
	})

	t.Run("records native tool result args", func(t *testing.T) {
		p := NewPiAgent(PiOptions{})
		p.bin = writeScript(t,
			`{"type":"tool_execution_start","toolName":"report_duplicate","args":{"number":12}}`,
			`{"type":"tool_execution_end","toolName":"report_duplicate","isError":false,"result":{"details":{"args":{"number":23}}}}`,
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"  hello  "}]}}`,
		)
		ctx, turn := withTools(t.Context(), []toolDefinition{{Name: "report_duplicate", Description: "提交查重", InputSchema: objectSchema(nil)}})
		out, err := p.runPi(ctx, dir, piIntakeArgs(p.model, guardPath(dir)), "prompt", nil, rootsEnv([]string{dir}), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != "  hello  " {
			t.Fatalf("output = %q, want %q", string(out), "  hello  ")
		}
		calls, err := turn.result()
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 {
			t.Fatalf("calls = %#v, want 1", calls)
		}
		if calls[0].name != "report_duplicate" {
			t.Fatalf("call name = %q, want %q", calls[0].name, "report_duplicate")
		}
		if string(calls[0].args) != `{"number":23}` {
			t.Fatalf("call args = %s, want %s", calls[0].args, `{"number":23}`)
		}
	})

	t.Run("missing details args errors without echoing arguments", func(t *testing.T) {
		p := NewPiAgent(PiOptions{})
		p.bin = writeScript(t,
			`{"type":"tool_execution_start","toolName":"report_duplicate","args":{"number":987654321}}`,
			`{"type":"tool_execution_end","toolName":"report_duplicate","isError":false,"result":{"details":{}}}`,
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"  hello  "}]}}`,
		)
		ctx, _ := withTools(t.Context(), []toolDefinition{{Name: "report_duplicate", Description: "提交查重", InputSchema: objectSchema(nil)}})
		_, err := p.runPi(ctx, dir, piIntakeArgs(p.model, guardPath(dir)), "prompt", nil, rootsEnv([]string{dir}), nil, nil)
		if err == nil {
			t.Fatal("expected error for tool execution missing details.args")
		}
		if strings.Contains(err.Error(), "987654321") {
			t.Fatalf("error echoes tool arguments: %q", err.Error())
		}
	})
}

func TestLeadPiDefaultFollowsCLI(t *testing.T) {
	for _, model := range []string{"", "default", "test-provider/test-model"} {
		p := NewPiAgent(PiOptions{Model: model})
		args := strings.Join(piIntakeArgs(p.model, "guard"), " ")
		if model == "" || model == "default" {
			if strings.Contains(args, "--model") {
				t.Fatalf("CLI default was overridden: %q", args)
			}
		} else if !strings.Contains(args, "--model "+model+" ") {
			t.Fatalf("lost explicit model: %q", args)
		}
	}
}
