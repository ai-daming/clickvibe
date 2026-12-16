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
	if req.Design != nil {
		return leadDesignResult(ctx, req, calls, res.Reply)
	}
	if lead := leadFrom(ctx); lead != nil {
		res.IssueCandidates = turn.issueCandidates()
		lead.mu.Lock()
		req.checkRepo = lead.sha != ""
		failed := lead.inspectErr
		lead.mu.Unlock()
		if failed != nil && !req.checkRepo && res.Reply != "" && (len(calls) == 0 || (len(calls) == 1 && calls[0].name == "propose_scope")) {
			return unverifiedClarification(res, failed), nil
		}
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
		if call.name == "propose_scope" && decision == "propose_scope" {
			// Multiple proposals in one round are revisions: only the last
			// one counts, and an omitted target_branch must not inherit an
			// earlier proposal's branch.
			res.TargetBranch = nil
			res.Intent = ""
			res.ScopeRestatement = ""
			res.ScopeUnchanged = false
			if err := applyTool(ctx, &res, req, call); err != nil {
				return Result{}, err
			}
			continue
		}
		if decision != "" {
			return Result{Reply: "这轮出现了不同的操作请求，未执行任何操作。请说明你现在希望怎么处理。"}, nil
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
		if res.Action == "direct" || res.Action == "confirm" {
			if err := ValidateLeadDraft(req, res); err != nil {
				return Result{}, err
			}
		}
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
	case "inspect_repo", "search_issues":
		if err := validateLeadNoArgs(call.args); err != nil {
			return err
		}
		// Only replay adapters record read requests. Native CLIs execute them inline.
		if call.name == "search_issues" {
			res.SearchIssues = true
		} else {
			res.Investigate = true
		}
		if res.Reply == "" {
			res.Reply = "还需要查证。"
		}
	default:
		t, ok := currentRequester(req)
		if !ok {
			return errors.New("action requires a current requester message")
		}
		if call.name == "create_issue" {
			var arg leadCreateArg
			if err := parseBoundedJSON(call.args, &arg); err != nil {
				return err
			}
			if arg.DuplicateIssue == nil {
				return errors.New("create_issue requires duplicate_issue")
			}
			if *arg.DuplicateIssue < 0 {
				return errors.New("negative duplicate_issue")
			}
			if arg.Only && !req.CreateOnlyAllowed {
				return errors.New("issue-only action unavailable")
			}
			draft, err := applyDraftArg(req, res, arg.Draft, arg.Difference, arg.Source)
			if err != nil {
				return err
			}
			res.CreateOnly = arg.Only
			res.Intent, res.Draft = IntentComplete, &draft
			res.DuplicateIssue = *arg.DuplicateIssue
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
