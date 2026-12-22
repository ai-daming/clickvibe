package modeltools

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestPiExtensionNativeToolReports drives the actual embedded Pi extension
// (through the generated -e module and the live loopback Handler) with a
// fake Pi event emitter: concurrent same-name calls keep their call ids and
// out-of-order results, a CLI-truncated result's full-output file is
// preserved, CLI-blocked calls still report through tool_execution_end,
// cv_* calls are left to the Team tool handler, a started-only call stays
// started (interruption), and the pending inbox hint still applies to a
// bash tool result.
func TestPiExtensionNativeToolReports(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the project's Pi extension tests require Node")
	}
	defs := []Definition{
		{Name: "cv_team", Description: "team", Schema: json.RawMessage(`{"type":"object"}`)},
		{Name: "cv_talk", Description: "talk", Schema: json.RawMessage(`{"type":"object"}`)},
	}
	var mu sync.Mutex
	var reports []ToolReport
	h := Handler{
		Definitions: defs,
		Tool: func(r ToolReport) bool {
			mu.Lock()
			reports = append(reports, r)
			mu.Unlock()
			return r.Tool == "bash" && r.CallID == "hint-call" && r.Stage == "completed"
		},
	}
	dir := t.TempDir()
	ep, err := h.Start(dir, []string{"pi", "--tools", "read", "-p"})
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	if len(ep.Args) < 3 || ep.Args[1] != "-e" {
		t.Fatalf("generated pi extension args: %v", ep.Args)
	}
	extPath := ep.Args[2]
	fullLong := "START " + strings.Repeat("a", 5000) + " MIDDLE-MARKER-642 " + strings.Repeat("b", 5000) + " END"
	fullPath := filepath.Join(t.TempDir(), "full-output.txt")
	if err := os.WriteFile(fullPath, []byte(fullLong), 0600); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(t.TempDir(), "pi-extension-harness.mjs")
	script := `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.env.CV_EXT).href);
const handlers = {};
const tools = {};
const pi = {
  on(name, fn) { (handlers[name] ||= []).push(fn); },
  registerTool(def) { tools[def.name] = true; },
};
mod.default(pi);
const emit = async (name, event) => {
  let out;
  for (const fn of handlers[name] || []) {
    const r = await fn(event);
    if (r !== undefined) out = r;
  }
  return out;
};
const endpoint = process.env.CLICKVIBE_MCP;
await emit("tool_execution_start", { toolName: "bash", toolCallId: "c1", args: { command: "echo " + endpoint } });
await emit("tool_execution_start", { toolName: "bash", toolCallId: "c2", args: { command: "make build" } });
const resultPromise = [
  emit("tool_result", { toolName: "bash", toolCallId: "c2", input: { command: "make build" }, content: [{ type: "text", text: "c2 result" }], isError: false }),
  emit("tool_result", { toolName: "bash", toolCallId: "c1", input: { command: "echo " + endpoint }, content: [{ type: "text", text: "truncated tail at " + endpoint }], details: { truncation: { truncated: true }, fullOutputPath: process.env.CV_FULL_OUTPUT }, structuredContent: { exit_code: 0, wall_time_seconds: 3 }, isError: false }),
];
await Promise.all(resultPromise);
await emit("tool_execution_start", { toolName: "write", toolCallId: "w1", args: { path: "notes.txt", content: "hello" } });
await emit("tool_result", { toolName: "write", toolCallId: "w1", input: { path: "notes.txt", content: "hello" }, content: [{ type: "text", text: "wrote notes" }], isError: false });
await emit("tool_execution_start", { toolName: "cv_talk", toolCallId: "cv1", args: { to: "lead", message: "hi" } });
await emit("tool_result", { toolName: "cv_talk", toolCallId: "cv1", input: { to: "lead", message: "hi" }, content: [{ type: "text", text: "sent" }], isError: false });
await emit("tool_execution_start", { toolName: "bash", toolCallId: "cut1", args: { command: "make check" } });
await emit("tool_execution_end", { toolName: "bash", toolCallId: "blocked1", isError: true, durationMs: 77, result: { content: [{ type: "text", text: "blocked by policy" }], details: {} } });
await emit("tool_execution_start", { toolName: "bash", toolCallId: "hint-call", args: { command: "ls" } });
const hint = await emit("tool_result", { toolName: "bash", toolCallId: "hint-call", input: { command: "ls" }, content: [{ type: "text", text: "a.txt" }], structuredContent: { keep: true }, isError: false });
process.stdout.write(JSON.stringify({ tools: Object.keys(tools).sort(), hint }));
`
	if err := os.WriteFile(harness, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, harness)
	cmd.Env = append(os.Environ(), ep.Env...)
	cmd.Env = append(cmd.Env, "CV_EXT="+extPath, "CV_FULL_OUTPUT="+fullPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("pi extension harness failed: %v\n%s", err, out)
	}
	var harnessOut struct {
		Tools []string `json:"tools"`
		Hint  *struct {
			Content           []map[string]any `json:"content"`
			StructuredContent map[string]any   `json:"structuredContent"`
		} `json:"hint"`
	}
	if err := json.Unmarshal(out, &harnessOut); err != nil {
		t.Fatalf("harness output: %v\n%s", err, out)
	}
	if len(harnessOut.Tools) != 2 {
		t.Fatalf("registered cv tools: %v", harnessOut.Tools)
	}
	if harnessOut.Hint == nil || len(harnessOut.Hint.Content) != 2 {
		t.Fatalf("pending inbox hint missing: %+v", harnessOut.Hint)
	}
	if harnessOut.Hint.Content[1]["text"] != "[Team] New messages in cv_inbox." || harnessOut.Hint.StructuredContent["keep"] != true {
		t.Fatalf("hint patch content: %+v", harnessOut.Hint)
	}

	u, _ := url.Parse(ep.URL)
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 10 {
		t.Fatalf("expected 10 native reports (2 c starts + 2 c results + write start/result + cut started + blocked end + hint start/result; cv_* skipped), got %d: %+v", len(reports), reports)
	}
	byKey := map[string]ToolReport{}
	for _, r := range reports {
		if strings.HasPrefix(r.Tool, "cv_") {
			t.Fatalf("cv_* tool must not be reported by the native extension: %+v", r)
		}
		key := r.Tool + "|" + r.CallID + "|" + r.Stage
		byKey[key] = r
		if strings.Contains(string(r.Args), ep.URL) || strings.Contains(string(r.Args), u.Path) ||
			strings.Contains(string(r.Result), ep.URL) || strings.Contains(string(r.Result), u.Path) {
			t.Fatalf("endpoint leaked in report %s: args=%s result=%s", key, r.Args, r.Result)
		}
	}
	c1 := byKey["bash|c1|completed"]
	if c1.CallID != "c1" || c1.Source != "pi-extension" || c1.FullOutput == nil || *c1.FullOutput != fullLong {
		t.Fatalf("c1 long result/full output wrong: %+v", c1)
	}
	if !strings.Contains(string(c1.Args), "[redacted]") || !strings.Contains(string(c1.Result), "[redacted]") {
		t.Fatalf("endpoint redaction missing: args=%s result=%s", c1.Args, c1.Result)
	}
	if c1.DurationMS == nil || c1.DurationSource != "reporter-elapsed" {
		t.Fatalf("c1 timing missing: %+v", c1)
	}
	c2 := byKey["bash|c2|completed"]
	if !strings.Contains(string(c2.Result), "c2 result") || c2.FullOutput != nil {
		t.Fatalf("c2 result wrong: %+v", c2)
	}
	w := byKey["write|w1|completed"]
	if !strings.Contains(string(w.Args), `"path":"notes.txt"`) || !strings.Contains(string(w.Result), "wrote notes") {
		t.Fatalf("write report wrong: %+v", w)
	}
	cut := byKey["bash|cut1|started"]
	if cut.Stage != "started" || !strings.Contains(string(cut.Args), "make check") {
		t.Fatalf("started-only call wrong: %+v", cut)
	}
	if _, ok := byKey["bash|cut1|completed"]; ok {
		t.Fatal("started-only call must not fabricate a result")
	}
	blocked := byKey["bash|blocked1|failed"]
	if blocked.DurationMS == nil || *blocked.DurationMS != 77 || blocked.DurationSource != "cli" || !strings.Contains(string(blocked.Result), "blocked by policy") {
		t.Fatalf("blocked call end report wrong: %+v", blocked)
	}
	if hint := byKey["bash|hint-call|completed"]; hint.CallID != "hint-call" {
		t.Fatalf("hint call missing: %+v", hint)
	}
}
