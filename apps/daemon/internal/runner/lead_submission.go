package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

var (
	errLeadSubmissionFile     = errors.New("lead submission: file operation failed")
	errLeadSubmissionConflict = errors.New("lead submission: conflicting decision already recorded")
	errLeadSubmissionRejected = errors.New("lead submission: decision rejected")
)

func leadSubmissionPath(logPath string) string {
	return logPath + ".lead-decision.json"
}

func saveLeadSubmission(logPath, raw string) error {
	if logPath == "" {
		return errLeadSubmissionRejected
	}
	if _, err := parseLeadResult(raw); err != nil {
		return err
	}

	target := leadSubmissionPath(logPath)
	tmp, err := os.CreateTemp(filepath.Dir(logPath), ".lead-decision-*")
	if err != nil {
		return errLeadSubmissionFile
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.WriteString(raw); err != nil {
		tmp.Close()
		return errLeadSubmissionFile
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return errLeadSubmissionFile
	}
	if err := tmp.Close(); err != nil {
		return errLeadSubmissionFile
	}

	if err := os.Link(tmpName, target); err != nil {
		existing, readErr := os.ReadFile(target)
		if readErr != nil {
			return errLeadSubmissionFile
		}
		if string(existing) == raw {
			return nil
		}
		return errLeadSubmissionConflict
	}
	return nil
}

func readLeadSubmission(logPath string) (string, error) {
	if logPath == "" {
		return "", nil
	}
	data, err := os.ReadFile(leadSubmissionPath(logPath))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", errLeadSubmissionFile
	}
	return string(data), nil
}

func (c *TaskController) SubmitLeadDecision(ctx context.Context, turnID int64, message string) error {
	return c.callWorker(ctx, workerCall{
		action:  "decide",
		turnID:  turnID,
		message: message,
	}).err
}

func (c *TaskController) submitLeadDecision(turnID int64, message string) error {
	rt := c.actors[c.leadID]
	if c.handoffRequested() || rt == nil || rt.turn == nil || rt.turn.ID != turnID || rt.stop != nil {
		return errLeadSubmissionRejected
	}
	if rt.operation != nil && rt.operation.kind == actorSteer {
		return errLeadSubmissionRejected
	}
	if err := saveLeadSubmission(rt.turn.LogPath, message); err != nil {
		return err
	}
	rt.deferSteer = true
	return nil
}
