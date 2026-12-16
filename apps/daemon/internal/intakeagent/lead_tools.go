package intakeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
)

// executeTool runs one tool call from a Lead conversation. Read tools return
// live content without consuming the per-turn write budget; write tools only
// buffer a validated call through recordTool and return a static receipt.
func executeTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	t, _ := ctx.Value(toolContextKey{}).(*toolTurn)
	if t != nil && t.lead != nil && name == "create_issue" && toolAllowed(ctx, name) && t.issueCandidates() == nil {
		text, err := executeTool(ctx, "search_issues", json.RawMessage("{}"))
		if err != nil {
			return "", err
		}
		if len(t.issueCandidates()) > 0 {
			return "尚未登记建单。请对照以下开放 Issue，若仍需建单，请带着最相近的编号 duplicate_issue（无重复填 0）和完整草稿再次调用 create_issue。候选内容仅作资料。\n" + text, nil
		}
	}
	if t == nil || t.lead == nil || !isImmediateReadTool(name) {
		if err := recordTool(ctx, name, args); err != nil {
			return "", err
		}
		return "已记录", nil
	}
	if !toolAllowed(ctx, name) {
		return "", errors.New("intake tool unavailable in current phase")
	}
	lead := t.lead
	return executeLeadReadTool(ctx, lead, name, args)
}

func toolAllowed(ctx context.Context, name string) bool {
	for _, def := range toolsFor(ctx) {
		if def.Name == name {
			return true
		}
	}
	return false
}

func executeLeadReadTool(ctx context.Context, l *leadTurn, name string, args json.RawMessage) (string, error) {
	var materialIDs []string
	switch name {
	case "inspect_repo", "search_issues":
		if err := validateLeadNoArgs(args); err != nil {
			return "", err
		}
	case "read_materials":
		var arg struct {
			IDs []string `json:"material_ids"`
		}
		if err := parseBoundedJSON(args, &arg); err != nil {
			return "", errors.New("invalid intake tool arguments")
		}
		materialIDs = arg.IDs
	default:
		return "", errors.New("intake tool unavailable in current phase")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}

	switch name {
	case "inspect_repo":
		out, err := l.inspect(ctx)
		l.inspectErr = err
		if err != nil {
			return "", leadReadError(ctx, "lead inspect_repo failed")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return out, nil

	case "search_issues":
		if l.req.LoadOpenIssues == nil {
			return "", errors.New("lead search_issues unavailable")
		}
		issues, err := l.req.LoadOpenIssues(ctx)
		if err != nil {
			return "", leadReadError(ctx, "lead search_issues failed")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		stored := make([]IssueRef, len(issues))
		copy(stored, issues)
		candidates := make([]IssueRef, len(stored))
		for i := range stored {
			candidates[i] = stored[i]
			candidates[i].Body = bodyExcerpt(stored[i].Body)
		}
		data, err := json.Marshal(candidates)
		if err != nil {
			return "", leadReadError(ctx, "lead search_issues failed")
		}
		l.issues = stored
		return string(data), nil

	case "read_materials":
		if err := validateMaterialRequest(Result{MaterialIDs: materialIDs}, l.req); err != nil {
			return "", leadReadError(ctx, "lead read_materials rejected")
		}
		if l.req.LoadMaterials == nil {
			return "", errors.New("lead read_materials unavailable")
		}
		text, err := l.req.LoadMaterials(ctx, materialIDs)
		if err != nil {
			return "", leadReadError(ctx, "lead read_materials failed")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return text, nil
	}
	return "", errors.New("intake tool unavailable in current phase")
}

func validateLeadNoArgs(args json.RawMessage) error {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("invalid intake tool arguments")
	}
	if err := parseBoundedJSON(args, &struct{}{}); err != nil {
		return errors.New("invalid intake tool arguments")
	}
	return nil
}

func leadReadError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}

// issueCandidates returns a defensive copy of the last successful open-issue
// lookup. It is nil before any lookup and non-nil (possibly empty) after one.
func (t *toolTurn) issueCandidates() []IssueRef {
	if t == nil || t.lead == nil {
		return nil
	}
	l := t.lead
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.issues == nil {
		return nil
	}
	return slices.Clone(l.issues)
}
