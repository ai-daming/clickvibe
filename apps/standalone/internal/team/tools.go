package team

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func toolsFor(role string, board, reply bool) []modeltools.Definition {
	var defs []modeltools.Definition
	add := func(name, description string, fields ...string) {
		props := map[string]any{}
		required := []string{}
		for _, raw := range fields {
			key := strings.TrimSuffix(raw, "?")
			if raw == key {
				required = append(required, key)
			}
			switch key {
			case "assignments":
				props[key] = map[string]any{"type": "array", "minItems": 1, "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"id", "task"},
					"properties": map[string]any{"id": map[string]string{"type": "string"}, "task": map[string]string{"type": "string"}}}}
			case "quotes", "integrate":
				props[key] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
			default:
				props[key] = map[string]string{"type": "string"}
			}
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false})
		defs = append(defs, modeltools.Definition{Name: "cv_" + name, Description: description, Schema: schema})
	}
	add("team", "See the team, roles, availability and worker capacity.")
	add("talk", "Send a private, free-form message to a teammate by ID (including lead and review).", "to", "message")
	add("inbox", "Read your new messages.")
	if board {
		add("read", "Search the shared board for posts and IDs.", "query?")
		add("post", "Share a public post. Optional quotes are post IDs.", "message", "quotes?")
	}
	if reply {
		return defs
	}
	switch role {
	case "lead":
		add("assign", "Delegate tasks to one or more workers in isolated checkouts. Supply the plan in spec if the project requires it.", "assignments", "spec?")
		add("stop", "Stop a worker and withdraw its unintegrated result. Integrated code stays.", "to", "summary?")
		add("wait", "Wait for a message or a worker result.")
		add("integrate", "Refresh the target branch and merge finished work. Select worker IDs, omit integrate for all finished work, or pass [] to sync only.", "integrate?")
		add("review", "Run checks and independent review. Select finished workers to review now, or omit integrate to wait for all. Approval returns to you while other work is pending. Supply or update the plan in spec as needed.", "integrate?", "summary?", "spec?")
		add("needs_input", "Ask the human a question on the comment channel. The run pauses here until a human reply arrives.", "summary")
		add("comment", "Post a comment to the human without waiting for a reply.", "message")
		add("no_changes", "Report that the original target already satisfies the request.", "summary")
	case "worker":
		add("done", "Submit your work and describe the result and checks. The harness records the commits.", "summary")
	case "reviewer":
		add("approve", "Formally approve the inspected candidate. Include review evidence.", "summary")
		add("changes", "Return findings and request changes.", "summary")
		add("wait", "Identify missing evidence that prevents a decision.", "summary")
	}
	return defs
}

type toolSession struct {
	ctx      context.Context
	team     *team
	me       *member
	defs     []modeltools.Definition
	reply    bool
	mu       sync.Mutex
	receipts map[string]receipt
	next     operation
	used     bool
	closed   bool
}
type receipt struct {
	key    string
	result modeltools.Result
}

func newSession(ctx context.Context, t *team, m *member, reply bool) *toolSession {
	return &toolSession{ctx: ctx, team: t, me: m, reply: reply, defs: toolsFor(m.role, t.job.Board, reply), receipts: map[string]receipt{}}
}

func (s *toolSession) call(id, name string, args json.RawMessage) modeltools.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return modeltools.Reply("", fmt.Errorf("turn ended"))
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	key := name + " " + string(args)
	if rec, ok := s.receipts[id]; ok {
		if rec.key != key {
			return modeltools.Reply("", fmt.Errorf("tool request ID conflict"))
		}
		return rec.result
	}
	t, m := s.team, s.me
	if err := t.logf(s.ctx, m.id, m.role, "tool_call", name, string(args)); err != nil {
		return modeltools.Reply("", err)
	}
	text, err := s.invoke(name, args)
	reply := modeltools.Reply(text, err)
	s.receipts[id] = receipt{key, reply}
	kind := "tool_result"
	if err != nil {
		kind = "tool_error"
	}
	t.logf(s.ctx, m.id, m.role, kind, name, reply.Content[0]["text"])
	t.remember(m, name+" → "+reply.Content[0]["text"])
	if err == nil {
		s.used = true
	}
	return reply
}

func (s *toolSession) invoke(name string, args json.RawMessage) (string, error) {
	if s.next.Action != "" {
		return "", fmt.Errorf("handoff already recorded, finish this turn")
	}
	var def *modeltools.Definition
	for i := range s.defs {
		if s.defs[i].Name == name {
			def = &s.defs[i]
			break
		}
	}
	if def == nil {
		return "", fmt.Errorf("tool unavailable for this role")
	}
	var schema struct {
		Properties map[string]json.RawMessage
		Required   []string
	}
	if err := json.Unmarshal(def.Schema, &schema); err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return "", fmt.Errorf("tool arguments must be an object")
	}
	for k := range fields {
		if schema.Properties[k] == nil {
			return "", fmt.Errorf("unexpected tool argument %q", k)
		}
	}
	for _, k := range schema.Required {
		raw := fields[k]
		if len(raw) == 0 || string(raw) == "null" || string(raw) == "[]" {
			return "", fmt.Errorf("missing %s", k)
		}
		if raw[0] == '"' {
			var v string
			_ = json.Unmarshal(raw, &v)
			if strings.TrimSpace(v) == "" {
				return "", fmt.Errorf("empty %s", k)
			}
		}
	}
	var op operation
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&op); err != nil {
		return "", fmt.Errorf("tool arguments: %w", err)
	}
	op.Action = strings.TrimPrefix(name, "cv_")
	t, m := s.team, s.me
	defer func() {
		var details []string
		for _, a := range op.Assignments {
			details = append(details, a.ID+" — "+a.Task)
		}
		details = append(details, op.Spec, strings.Join(op.Integrate, ", "), op.Summary, op.To, op.Message, op.Query, strings.Join(op.Quotes, ", "))
		if line := strings.TrimSpace(strings.Join(details, " ")); line != "" {
			t.remember(m, name+" request — "+line)
		}
	}()
	switch op.Action {
	case "assign":
		if len(op.Assignments) == 0 {
			return "", fmt.Errorf("no assignments")
		}
		for _, a := range op.Assignments {
			if strings.TrimSpace(a.Task) == "" || a.ID == "" {
				return "", fmt.Errorf("each assignment needs a worker ID and task")
			}
		}
	case "team":
		return t.roster(), nil
	case "inbox":
		msgs := t.drain(m.id)
		var lines []string
		for _, v := range msgs {
			lines = append(lines, v.From+" — "+v.Text)
			t.logf(s.ctx, m.id, m.role, "received", v.From, v.Text)
		}
		return strings.Join(lines, "\n"), nil
	case "talk":
		if op.To == "reviewer" {
			op.To = "review"
		}
		t.mu.Lock()
		valid := op.To == "review" || t.members[op.To] != nil
		t.mu.Unlock()
		if !valid || op.To == m.id {
			return "", fmt.Errorf("unknown teammate or self")
		}
		if s.reply {
			t.queueMessage(s.ctx, m.id, op.To, op.Message)
		} else {
			t.deliver(s.ctx, m.id, op.To, op.Message)
		}
		return "Message sent. Check your inbox for replies.", nil
	case "read", "post":
		posts, e := t.sink.Board(s.ctx, protocol.BoardRequest{ID: hexID(12), Agent: m.id, Role: m.role, Op: op.Action, Text: op.Message, Query: op.Query, Quotes: op.Quotes})
		if e != nil {
			t.note(m.id, "board "+op.Action+" failed: "+protocol.Diagnostic(e.Error())+". Continue without the board.")
			return "", e
		}
		t.logf(s.ctx, m.id, m.role, "board", "", op.Action+" "+op.Message+op.Query)
		var lines []string
		for _, v := range posts {
			lines = append(lines, fmt.Sprintf("[%s] %s/%s: %s", v.ID, v.Project, v.Agent, v.Text))
		}
		return strings.Join(lines, "\n"), nil
	case "comment":
		if err := t.sink.Comment(s.ctx, protocol.Comment{RequestID: rand.Text(), Role: m.role, Text: op.Message}); err != nil {
			return "", fmt.Errorf("post comment: %s", protocol.Diagnostic(err.Error()))
		}
		t.logf(s.ctx, m.id, m.role, "comment", "", op.Message)
		return "Comment sent to the human.", nil
	}
	s.next = op
	return "Handoff recorded. Finish this turn. The team will process it on return.", nil
}

func (t *team) roster() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := []string{fmt.Sprintf("lead (lead), review (reviewer), workers active: %d, capacity: %d", t.active, t.models.MaxWorkers)}
	for _, id := range t.order {
		state := "idle"
		if t.busy[id] {
			state = "working"
		}
		lines = append(lines, fmt.Sprintf("%s (worker, %s)", id, state))
	}
	return strings.Join(lines, "\n")
}
