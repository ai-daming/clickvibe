package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
)

const (
	modelOutputLimit = 1 << 20 // 1 MiB of stdout is plenty for one draft
	modelPromptLimit = 1 << 20
)

// Only a tool call can produce a draft. The CLI's text is conversation.
type modelOutput struct{ Question, Title, Body string }

type modelRunner struct {
	argv    []string
	timeout time.Duration
	secrets []string
}

const modelInstructions = `请根据用户消息和已有 Issue 起草提案。
缺少关键业务信息时，直接用自然语言向用户提问。信息足够时调用 cv_draft 提交标题和符合下方契约的 Markdown 正文。
你只能提交提案，用户确认后由系统创建 Issue。未经用户明示，避免将私有材料原文写入公开文本。`

// Only one proposal is accepted per turn. Repeated calls cannot create an issue.
type proposal struct {
	mu    sync.Mutex
	draft modelOutput
}

func (p *proposal) call(_ string, name string, args json.RawMessage) modeltools.Result {
	if name != "cv_draft" {
		return modeltools.Reply("", errors.New("只能提交草稿"))
	}
	var d struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&d); err != nil {
		return modeltools.Reply("", errors.New("请提供标题和正文"))
	}
	if err := validateIssueDraft(d.Title, d.Body); err != nil {
		return modeltools.Reply("", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	next := modelOutput{Title: d.Title, Body: d.Body}
	if p.draft.Title != "" && p.draft != next {
		return modeltools.Reply("", errors.New("本轮已有一份待确认草稿"))
	}
	p.draft = next
	return modeltools.Reply("草稿已收到，等待用户确认。", nil)
}

var draftTool = modeltools.Definition{Name: "cv_draft", Description: "提交待用户确认的 Issue 提案。body 使用 Markdown。", Schema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"},"body":{"type":"string"}},"required":["title","body"],"additionalProperties":false}`)}

func (m *modelRunner) run(ctx context.Context, prompt string) (modelOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	if len(m.argv) == 0 {
		return modelOutput{}, failf("model", "模型未配置")
	}
	if len(prompt) > modelPromptLimit {
		return modelOutput{}, failf("model", "提示内容超过上限")
	}

	// The model CLI never needs the repo checkout: run it in a fresh temp
	// workdir so it cannot read or mutate the project tree.
	dir, err := os.MkdirTemp("", "cv-model-")
	if err != nil {
		return modelOutput{}, failf("model", "无法创建临时工作目录: %v", err)
	}
	defer os.RemoveAll(dir)
	var capture proposal
	ep, err := (modeltools.Handler{Definitions: []modeltools.Definition{draftTool}, Call: capture.call}).Start(dir, m.argv)
	if err != nil {
		return modelOutput{}, causef("model tools", m.secrets, err)
	}
	defer ep.Close()
	cmd := exec.CommandContext(ctx, ep.Args[0], ep.Args[1:]...)
	cmd.Env = append(modelEnv(), ep.Env...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader([]byte(prompt))
	var out, errBuf bytes.Buffer
	// One extra byte is buffered past the limit so an over-limit output is
	// detected even if the CLI exits successfully.
	cmd.Stdout = &limitedWriter{w: &out, n: modelOutputLimit + 1}
	cmd.Stderr = &limitedWriter{w: &errBuf, n: 4096}
	// Bound the wait even when a killed wrapper leaves an orphan holding the
	// stdio pipes.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded || errors.Is(err, exec.ErrWaitDelay) {
			return modelOutput{}, failf("model", "执行超时（%s）", m.timeout)
		}
		// Surface the actual stderr diagnostic (bounded and redacted), never
		// just the bare exit code.
		detail := strings.ReplaceAll(strings.TrimSpace(errBuf.String()), ep.URL, "[tool endpoint]")
		if detail == "" {
			detail = err.Error()
		} else {
			detail = detail + " (" + err.Error() + ")"
		}
		return modelOutput{}, causef("model", m.secrets, errors.New(detail))
	}
	if out.Len() > modelOutputLimit {
		return modelOutput{}, failf("model", "输出超过 %d 字节上限，已拒绝", modelOutputLimit)
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if capture.draft.Title != "" {
		return capture.draft, nil
	}
	return modelOutput{Question: strings.TrimSpace(out.String())}, nil
}

// modelEnv builds a filtered environment for the model CLI: credential
// variables are dropped so a prompt-injected command cannot read them.
func modelEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		switch key {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN":
			continue
		}
		if strings.HasPrefix(key, "CV_") || strings.HasPrefix(key, "CLICKVIBE_") || strings.HasPrefix(key, "FEISHU_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// limitedWriter keeps at most n bytes and silently drops the excess;
// Write always reports the full len(p), nil so a talkative writer (e.g. a
// CLI echoing the prompt to stderr) never becomes a false failure.
type limitedWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room < len(p) {
		if room > 0 {
			l.w.Write(p[:room])
		}
		return len(p), nil
	}
	return l.w.Write(p)
}

// clipRunes clips text to n runes with an ellipsis, for chat previews.
func clipRunes(text string, n int) string {
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return string(r[:n]) + "…"
}
