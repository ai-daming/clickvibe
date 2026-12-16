package intakeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
)

// A turn buffers requests only. No tool can dispatch a write while the model
// is still running. Intake checks the saved revision and actor on commit.
type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}
type toolContextKey struct{}
type toolCall struct {
	name string
	args json.RawMessage
}
type toolTurn struct {
	definitions []toolDefinition
	mu          sync.Mutex
	calls       []toolCall
	err         error
}

func withTools(ctx context.Context, defs []toolDefinition) (context.Context, *toolTurn) {
	t := &toolTurn{definitions: defs}
	return context.WithValue(ctx, toolContextKey{}, t), t
}

func toolsFor(ctx context.Context) []toolDefinition {
	if t, _ := ctx.Value(toolContextKey{}).(*toolTurn); t != nil {
		return t.definitions
	}
	return nil
}

func recordTool(ctx context.Context, name string, args json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t, _ := ctx.Value(toolContextKey{}).(*toolTurn)
	if t == nil {
		return errors.New("no active intake tool session")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err != nil {
		return t.err
	}
	args = bytes.TrimSpace(args)
	if !slices.ContainsFunc(t.definitions, func(d toolDefinition) bool { return d.Name == name }) {
		t.err = errors.New("intake tool unavailable in current phase")
	} else if len(args) == 0 || len(args) > 256<<10 || args[0] != '{' || !json.Valid(args) {
		t.err = errors.New("invalid intake tool arguments")
	} else if len(t.calls) >= 10 {
		t.err = errors.New("intake tool call limit exceeded")
	} else {
		t.calls = append(t.calls, toolCall{name, bytes.Clone(args)})
	}
	return t.err
}

func (t *toolTurn) result() ([]toolCall, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.calls), t.err
}

func objectSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func runDedupeResult(ctx context.Context, req DedupeRequest, run func(context.Context) ([]byte, error)) (DedupeResult, error) {
	ids := []int{0}
	for _, i := range req.Candidates {
		if i.Number > 0 {
			ids = append(ids, i.Number)
		}
	}
	schema := objectSchema(map[string]any{"number": map[string]any{"type": "integer", "enum": ids}}, "number")
	ctx, t := withTools(ctx, []toolDefinition{{"report_duplicate", "提交重复 Issue 的候选编号，无重复填 0。", schema}})
	if _, err := run(ctx); err != nil {
		return DedupeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return DedupeResult{}, err
	}
	calls, err := t.result()
	if err != nil {
		return DedupeResult{}, err
	}
	var arg struct {
		Number *int `json:"number"`
	}
	if len(calls) != 1 || parseBoundedJSON(calls[0].args, &arg) != nil || arg.Number == nil || !slices.Contains(ids, *arg.Number) {
		return DedupeResult{}, errors.New("duplicate check requires one valid candidate decision")
	}
	return DedupeResult{DuplicateIssue: *arg.Number}, nil
}
