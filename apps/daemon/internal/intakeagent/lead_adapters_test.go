package intakeagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func leadAdapterScope(t *testing.T) (context.Context, []toolDefinition) {
	t.Helper()
	req := Request{
		ConversationID: "test",
		phase:          phaseDiscussion,
		Repo:           "owner/repo",
		BaseBranch:     "main",
		LoadOpenIssues: func(ctx context.Context) ([]IssueRef, error) {
			return []IssueRef{{Number: 9, Title: "Test-hit"}}, nil
		},
	}
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	ctx, snap, cleanup, err := p.prepareLead(context.Background(), req)
	if err != nil {
		t.Fatalf("prepareLead: %v", err)
	}
	if cleanup != nil {
		t.Cleanup(cleanup)
	}
	_ = snap
	ctx, turn := withTools(ctx, intakeTools(req))
	_ = turn
	return ctx, toolsFor(ctx)
}

func TestLeadAdaptersSearchIssuesViaClaudeMCP(t *testing.T) {
	ctx, defs := leadAdapterScope(t)
	srv, url, err := startClaudeMCP(ctx, defs)
	if err != nil {
		t.Fatalf("startClaudeMCP: %v", err)
	}
	defer srv.close()

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_issues","arguments":{}}}`
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("tools/call: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var rpc struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &rpc); err != nil {
		t.Fatalf("decode response %q: %v", data, err)
	}
	if len(rpc.Error) != 0 && string(rpc.Error) != "null" {
		t.Fatalf("unexpected RPC error: %s", rpc.Error)
	}
	if rpc.Result.IsError {
		t.Fatalf("tool reported error: %q", rpc.Result.Content)
	}
	if len(rpc.Result.Content) == 0 || !strings.Contains(rpc.Result.Content[0].Text, "Test-hit") {
		t.Fatalf("expected immediate issue result, got %q", rpc.Result.Content)
	}
}

func TestLeadAdaptersSearchIssuesViaCodexDynamicTool(t *testing.T) {
	ctx, _ := leadAdapterScope(t)
	var frames bytes.Buffer
	frames.WriteString(`{"id":"call-1","method":"item/tool/call","params":{"threadId":"thread","turnId":"turn","tool":"search_issues","arguments":{}}}` + "\n")
	frames.WriteString(`{"method":"turn/completed","params":{"threadId":"thread","turnId":"turn","turn":{"id":"turn","status":"completed"}}}` + "\n")
	var replies bytes.Buffer
	wire := &codexWire{
		in:  json.NewEncoder(&replies),
		out: bufio.NewScanner(strings.NewReader(frames.String())),
	}
	scope := &codexScope{ctx: ctx}
	if _, err := wire.finish(scope, "thread", "turn", false, nil, nil, "test-model"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	line, err := bufio.NewReader(&replies).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read tool reply: %v", err)
	}
	var reply struct {
		ID     string `json:"id"`
		Result struct {
			Success      bool `json:"success"`
			ContentItems []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"contentItems"`
		} `json:"result"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		t.Fatalf("decode tool reply %q: %v", line, err)
	}
	if reply.ID != "call-1" || !reply.Result.Success {
		t.Fatalf("unexpected tool reply: %s", line)
	}
	if len(reply.Result.ContentItems) == 0 || !strings.Contains(reply.Result.ContentItems[0].Text, "Test-hit") {
		t.Fatalf("expected immediate issue result, got %q", reply.Result.ContentItems)
	}
}
