package intakeagent

import (
	"context"
	"slices"
)

// leadThreadTools returns the stable native journal tool signature. Actual
// tool calls are still authorized per turn through toolsFor and toolAllowed;
// a resumed native thread never bypasses the current request's permissions.
func leadThreadTools(ctx context.Context) []toolDefinition {
	l := leadFrom(ctx)
	if l == nil || !toolAllowed(ctx, "create_issue") || l.req.Design != nil {
		return toolsFor(ctx)
	}
	// Normalize create_issue to one durable schema so Codex thread/resume and
	// Claude resume share the journal across direct discussion, chat confirm,
	// and button confirm. The server checks real permissions every turn.
	req := l.req
	req.Actions = []string{"cancel", "direct"}
	req.CreateOnlyAllowed = true
	req.ConfirmedScope = ""
	defs := intakeTools(req)
	for i := range defs {
		d := &defs[i]
		if d.Name != "create_issue" {
			continue
		}
		if props, ok := d.InputSchema["properties"].(map[string]any); ok {
			props["goal"] = map[string]any{"type": "string", "description": "没有已确认方案时必填，已确认的范围由服务端直接沿用，无须重写。"}
		}
		if required, ok := d.InputSchema["required"].([]string); ok {
			if idx := slices.Index(required, "goal"); idx >= 0 {
				d.InputSchema["required"] = slices.Delete(required, idx, idx+1)
			}
		}
	}
	return defs
}
