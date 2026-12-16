package runner

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
)

const validSubmissionVerdict = `{"decision":"APPROVE","baseline":"head-sha","breakerState":"NORMAL","scopeAudit":"COMPLETE","summary":"formal decision","decisionBrief":"ok"}`

func TestReviewSubmissionOrdinaryJSONHasNoAuthority(t *testing.T) {
	root := shimtest.ShortSocketRoot(t)
	name, prompt, err := prepareReviewSubmissionPrompt(root, config.BackendPi, "base prompt")
	if err != nil {
		t.Fatalf("prepareReviewSubmissionPrompt: %v", err)
	}
	if name == "" {
		t.Fatal("decision file name is empty")
	}
	if filepath.Base(name) != name {
		t.Fatalf("decision file name %q is not a scratch basename", name)
	}
	info, err := os.Lstat(filepath.Join(root, name))
	if err != nil {
		t.Fatalf("stat decision file: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("decision file mode = %v, want regular 0600", info.Mode())
	}
	if info.Size() != 0 {
		t.Fatalf("decision file size = %d, want 0", info.Size())
	}
	if !strings.Contains(prompt, name) {
		t.Fatalf("prompt missing decision file name %q", name)
	}
	if strings.Contains(prompt, root) {
		t.Fatalf("prompt leaked scratch host path %q", root)
	}
	if _, _, err := resolveReviewSubmission(root, name, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("ordinary response JSON was accepted without a formal decision file")
	}
}

func TestReviewSubmissionFormalDecisionAccepted(t *testing.T) {
	root := shimtest.ShortSocketRoot(t)
	name, prompt, err := prepareReviewSubmissionPrompt(root, config.BackendPi, "base prompt")
	if err != nil {
		t.Fatalf("prepareReviewSubmissionPrompt: %v", err)
	}
	if !strings.Contains(prompt, name) {
		t.Fatalf("prompt missing decision file name %q", name)
	}
	if err := os.WriteFile(filepath.Join(root, name), []byte(validSubmissionVerdict), 0600); err != nil {
		t.Fatalf("write formal decision: %v", err)
	}
	verdict, text, err := resolveReviewSubmission(root, name, config.BackendPi, "ordinary prose body")
	if err != nil {
		t.Fatalf("resolveReviewSubmission: %v", err)
	}
	if verdict.Decision != review.Approve {
		t.Fatalf("decision = %q, want %q", verdict.Decision, review.Approve)
	}
	if text != validSubmissionVerdict {
		t.Fatalf("formal text = %q, want frozen file content", text)
	}
}

func TestReviewSubmissionLegacyDecisionCompatibility(t *testing.T) {
	root := shimtest.ShortSocketRoot(t)
	for _, backend := range []string{config.BackendPi, config.BackendCodex, config.BackendClaude} {
		binding := reviewContinuation{Backend: backend, CandidateHEAD: "head-sha"}
		if verdict, text, err := binding.resolveSubmission(root, validSubmissionVerdict); err == nil || verdict != nil || text != "" {
			t.Fatalf("%s treated ordinary JSON as approval: %#v %v", backend, verdict, err)
		}
		binding.Result = &reviewerTurnResult{Text: validSubmissionVerdict}
		verdict, result := binding.storedVerdict()
		if verdict == nil || verdict.Decision != review.Approve || result == nil || result.Text != validSubmissionVerdict {
			t.Fatalf("lost frozen %s result: %+v %+v", backend, verdict, result)
		}
	}
	claudeName, claudePrompt, err := prepareReviewSubmissionPrompt(root, config.BackendClaude, "base prompt")
	if err != nil {
		t.Fatalf("prepare claude prompt: %v", err)
	}
	if claudeName != "" || claudePrompt != "base prompt" {
		t.Fatalf("claude should keep its native structured output: name=%q prompt=%q", claudeName, claudePrompt)
	}
}

func TestReviewSubmissionRejectsUnsafeOrMissingDecisionFiles(t *testing.T) {
	root := shimtest.ShortSocketRoot(t)
	name, _, err := prepareReviewSubmissionPrompt(root, config.BackendPi, "base prompt")
	if err != nil {
		t.Fatalf("prepareReviewSubmissionPrompt: %v", err)
	}
	path := filepath.Join(root, name)

	if _, _, err := resolveReviewSubmission(root, name, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("missing decision file was accepted")
	} else if !strings.Contains(err.Error(), "Reviewing") || strings.Contains(err.Error(), root) {
		t.Fatalf("missing decision error must name the phase without leaking host paths: %v", err)
	}
	if err := os.WriteFile(path, []byte(" \n\t"), 0600); err != nil {
		t.Fatalf("write empty decision: %v", err)
	}
	if _, _, err := resolveReviewSubmission(root, name, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("empty decision file was accepted")
	}
	if err := os.WriteFile(path, []byte(`{"decision":"APPROVE"`), 0600); err != nil {
		t.Fatalf("write incomplete decision: %v", err)
	}
	if _, _, err := resolveReviewSubmission(root, name, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("incomplete decision file was accepted")
	}

	other := filepath.Join(root, "..", filepath.Base(root)+"-other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatalf("create other dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(other) })
	otherFile := filepath.Join(other, name)
	if err := os.WriteFile(otherFile, []byte(validSubmissionVerdict), 0600); err != nil {
		t.Fatalf("write other decision: %v", err)
	}
	escape := filepath.Join("..", filepath.Base(other), name)
	if _, _, err := resolveReviewSubmission(root, escape, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("cross-directory decision path was accepted")
	}
	if _, _, err := resolveReviewSubmission(root, otherFile, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("absolute decision path was accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove decision: %v", err)
	}
	if err := os.Symlink(otherFile, path); err != nil {
		t.Fatalf("create symlink decision: %v", err)
	}
	if _, _, err := resolveReviewSubmission(root, name, config.BackendPi, validSubmissionVerdict); err == nil {
		t.Fatal("symlinked decision file was accepted")
	}
}

func TestCodexReviewToolBoundToTurn(t *testing.T) {
	dir := t.TempDir()
	name, prompt, err := prepareReviewSubmissionPrompt(dir, config.BackendCodex, "请审查")
	if err != nil || !strings.Contains(prompt, "submit_review") || strings.Contains(prompt, "--message-file") {
		t.Fatalf("prompt %s err %v", prompt, err)
	}
	d := &stdioDriver{config: SessionConfig{Role: config.Role{Backend: config.BackendCodex, Sandbox: config.SandboxReadOnly}, WorkDir: dir, reviewDecisionFile: name}, session: "thread", turn: &driverTurn{id: "turn"}}
	call := func(turn, text string) bool {
		params, err := json.Marshal(map[string]any{"tool": "submit_review", "threadId": "thread", "turnId": turn, "arguments": json.RawMessage(text)})
		if err != nil {
			t.Fatal(err)
		}
		res := d.serverRequestReply(driverFrame{Method: "item/tool/call", ID: json.RawMessage("42"), Params: params})
		result, _ := res["result"].(map[string]any)
		return result["success"] == true
	}
	if call("old", validSubmissionVerdict) || call("turn", "{}") {
		t.Fatal("accepted stale or invalid approval")
	}
	if !call("turn", validSubmissionVerdict) || !call("turn", validSubmissionVerdict) {
		t.Fatal("valid decision or replay rejected")
	}
	if call("turn", strings.Replace(validSubmissionVerdict, "APPROVE", "WAIT", 1)) {
		t.Fatal("conflicting decision replaced the original")
	}
	v, _, err := resolveReviewSubmission(dir, name, "codex", "随附示例，不作正式决定")
	if err != nil || v.Decision != review.Approve {
		t.Fatalf("decision %+v err %v", v, err)
	}
}

// Codex can issue its first tool request in the same batch as the
// turn/start response, before the waiting prompt goroutine is scheduled.
func TestCodexReviewToolImmediatelyAfterTurnStart(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	d := &stdioDriver{cmd: &exec.Cmd{}, input: w, config: SessionConfig{Role: config.Role{Backend: config.BackendCodex}, reviewDecisionFile: "decision"}, waiting: map[string]chan driverFrame{}, session: "thread", turn: &driverTurn{}}
	_, tidy, err := d.dispatchRPC(t.Context(), "turn/start", map[string]any{"threadId": "thread"})
	if err != nil {
		t.Fatal(err)
	}
	defer tidy()
	d.onLine([]byte(`{"id":1,"result":{"turn":{"id":"turn-one"}}}`))
	if d.turn.id != "turn-one" {
		t.Fatalf("turn/start not bound before next frame: %q", d.turn.id)
	}
}
