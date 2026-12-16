package intakeagent

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

// The final text is always conversation. Only native tool events have
// semantics, and none of them can publish an Issue inside an invocation.
func runIntakeResult(ctx context.Context, run func(context.Context) ([]byte, error), req Request) (Result, error) {
	ctx, turn := withTools(ctx, intakeTools(req))
	out, err := run(ctx)
	if err != nil {
		return Result{}, err
	}
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	calls, err := turn.result()
	if err != nil {
		return Result{}, err
	}
	if !utf8.Valid(out) {
		return Result{}, errors.New("invalid response encoding")
	}
	res := Result{Reply: strings.TrimSpace(stripANSI(string(out)))}
	if req.phase == phaseSummary {
		res.Intent = IntentUnclear
	}
	var decision string
	for _, call := range calls {
		if call.name == "attach_artifact" {
			var item Artifact
			if err := parseBoundedJSON(call.args, &item); err != nil {
				return Result{}, err
			}
			res.Artifacts = append(res.Artifacts, item)
			continue
		}
		if decision != "" {
			return Result{}, errors.New("conflicting intake tool calls")
		}
		decision = call.name
		if err := applyTool(ctx, &res, req, call); err != nil {
			return Result{}, err
		}
	}
	if len(res.Artifacts) > 0 && (res.Action != "" || res.Investigate || res.SearchIssues || res.MaterialIDs != nil) {
		return Result{}, errors.New("cannot attach a deliverable to a pending operation")
	}
	if res.Action != "" {
		return res, nil
	}
	if err := validatePhaseResult(res, req); err != nil {
		return Result{}, err
	}
	return res, nil
}

func currentRequester(req Request) (Turn, bool) {
	for i := len(req.Turns) - 1; i >= 0; i-- {
		t := req.Turns[i]
		if t.Role == RoleAssistant {
			continue
		}
		return t, !t.Handled && t.MessageID != "" && req.RequesterOpenID != "" && t.SenderOpenID == req.RequesterOpenID
	}
	return Turn{}, false
}

func applyTool(ctx context.Context, res *Result, req Request, call toolCall) error {
	switch call.name {
	case "read_materials":
		var arg struct {
			IDs []string `json:"material_ids"`
		}
		if err := checkMaterialCarrier(string(call.args)); err != nil {
			return err
		}
		if err := parseBoundedJSON(call.args, &arg); err != nil {
			return err
		}
		*res = Result{MaterialIDs: arg.IDs}
		return validateMaterialRequest(*res, req)
	case "submit_draft":
		var arg struct {
			Draft
			Difference string `json:"difference"`
			Source     int    `json:"source_turn"`
		}
		if err := parseBoundedJSON(call.args, &arg); err != nil {
			return err
		}
		if arg.Source < 0 || arg.Source > len(req.Turns) {
			return errors.New("invalid difference source")
		}
		if arg.Source > 0 {
			res.PreflightDifferenceMessageID = req.Turns[arg.Source-1].MessageID
		}
		res.PreflightDifference = arg.Difference
		// The public Issue contract renders an empty dependency list as None.
		// Preserve that representation when a backend sends the rendered value.
		if len(arg.Dependencies) == 1 && strings.EqualFold(strings.TrimSpace(arg.Dependencies[0]), "None") {
			arg.Dependencies = nil
		}
		if req.ConfirmedScope != "" {
			arg.Goal = req.ConfirmedScope
		}
		res.Intent, res.Draft = IntentComplete, &arg.Draft
		res.DecisionMessageID, res.DecisionSenderOpenID = req.authority.messageID, req.RequesterOpenID
		res.DuplicateChoice, res.DuplicateIssue = req.authority.choice, req.authority.issueNumber
	case "already_satisfied":
		var arg struct {
			Evidence []PreflightEvidence `json:"evidence"`
		}
		if err := parseBoundedJSON(call.args, &arg); err != nil {
			return err
		}
		res.Intent, res.PreflightEvidence = IntentAlreadySatisfied, arg.Evidence
	case "propose_scope":
		var arg struct {
			Scope        string  `json:"scope"`
			TargetBranch *string `json:"target_branch"`
		}
		if err := parseBoundedJSON(call.args, &arg); err != nil {
			return err
		}
		if scopeProse(arg.Scope) == "" {
			return errors.New("missing scope")
		}
		if arg.TargetBranch != nil {
			t, ok := currentRequester(req)
			if _, command, _ := ParseTargetBranch(t.Text); !ok || command {
				return errors.New("branch proposal unavailable")
			}
			if b := *arg.TargetBranch; b != "" {
				if strings.Contains(b, "<!--") || strings.Contains(b, "-->") {
					return errInvalidBranch
				}
				if err := validateBranch(ctx, b); err != nil {
					return err
				}
			}
			res.TargetBranch = arg.TargetBranch
		}
		res.Intent, res.ScopeRestatement = IntentSupplement, arg.Scope
		if res.Reply == "" {
			res.Reply = "建议按以下范围处理。"
		}
	case "inspect_repo", "keep_scope", "search_issues":
		if err := parseBoundedJSON(call.args, &struct{}{}); err != nil {
			return err
		}
		if call.name == "search_issues" {
			res.SearchIssues = true
			res.Reply = "需要核对相关 Issue。"
		} else if call.name == "inspect_repo" {
			res.Investigate = true
			if res.Reply == "" {
				res.Reply = "需要核对仓库才能确定。"
			}
		} else {
			res.ScopeUnchanged = true
		}
	default:
		t, ok := currentRequester(req)
		if !ok {
			return errors.New("action requires a current requester message")
		}
		if call.name == "create_issue" {
			var arg struct {
				Only bool `json:"create_only"`
			}
			if err := parseBoundedJSON(call.args, &arg); err != nil {
				return err
			}
			if arg.Only && !req.CreateOnlyAllowed {
				return errors.New("issue-only action unavailable")
			}
			res.CreateOnly = arg.Only
		} else if err := parseBoundedJSON(call.args, &struct{}{}); err != nil {
			return err
		}
		for _, a := range req.Actions {
			if tool, ok := actionTools[a]; ok && tool.name == call.name {
				res.Action = a
				res.DecisionMessageID, res.DecisionSenderOpenID = t.MessageID, t.SenderOpenID
				res.Reply = ""
				return nil
			}
		}
		return errors.New("action unavailable for this turn")
	}
	return nil
}
