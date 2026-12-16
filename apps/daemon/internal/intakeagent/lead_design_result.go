package intakeagent

import (
	"context"
	"errors"
)

func leadDesignResult(ctx context.Context, req Request, calls []toolCall, reply string) (Result, error) {
	snap, sha := leadRepository(ctx)
	return evaluateDesign(req, calls, reply, snap, sha)
}

func evaluateDesign(req Request, calls []toolCall, reply, snap, sha string) (Result, error) {
	spec := *req.Design
	var artifacts []Artifact
	var m specModelResult
	for _, call := range calls {
		if call.name == "attach_artifact" {
			var item Artifact
			if err := parseBoundedJSON(call.args, &item); err != nil {
				return Result{}, err
			}
			artifacts = append(artifacts, item)
			continue
		}
		if m.Status != "" {
			return Result{}, errors.New("multiple design decisions")
		}
		if err := parseBoundedJSON(call.args, &m); err != nil {
			return Result{}, err
		}
		if m.Status != "" || m.MaterialIDs != nil || m.Artifacts != nil {
			return Result{}, errors.New("decision sets gateway-owned fields")
		}
		switch call.name {
		case "submit_design":
			m.Status = SpecReady
		case "ask_design_decision":
			m.Status = SpecQuestion
		case "report_satisfied":
			m.Status = SpecSatisfied
		case "report_design_blocker":
			m.Status = SpecBlocked
		default:
			return Result{}, errors.New("unknown design tool")
		}
	}
	if m.Status == "" {
		m.Status = SpecBlocked
	}
	if m.Summary == "" {
		m.Summary = reply
		if m.Summary == "" {
			m.Summary = "no design submitted"
		}
	}
	result, err := m.specResult(spec)
	if err != nil {
		return Result{}, err
	}
	if len(result.Evidence) > 0 {
		if snap == "" || sha != spec.BaseSHA || !validFullSHA(sha) {
			return Result{}, errors.New("design evidence requires a verified repository base")
		}
		if err := verifyPreflightEvidence(snap, result.Evidence); err != nil {
			return Result{}, errors.New("design evidence failed preflight verification")
		}
	}
	result.SchemaVersion = specSchemaVersion
	result.BaseSHA = spec.BaseSHA
	result.InputVersion = spec.InputVersion
	result.IssueDigest = specIssueDigest(spec)
	result.Artifacts = artifacts
	return Result{Reply: reply, Design: &result}, nil
}
