package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
)

const maxDecideFileSize = 128 << 10

var (
	errDecideStatusRequired          = errors.New("decide requires a status")
	errDecideInvalidStatus           = errors.New("invalid decide status")
	errDecideInvalidArgs             = errors.New("invalid decide arguments")
	errDecideInvalidTurn             = errors.New("decide turn must be a positive integer")
	errDecideMessageRequired         = errors.New("decide requires --message-file")
	errDecideInvalidFile             = errors.New("decide file must be a regular file no larger than 128 KiB")
	errDecideInvalidEdits            = errors.New("decide github edits must be a JSON object")
	errDecideInvalidDeliveryDecision = errors.New("invalid delivery decision")
)

func decideRequest(args []string) (Request, error) {
	if len(args) == 0 {
		return Request{}, errDecideStatusRequired
	}
	status := args[0]
	switch status {
	case "done", "answer", "review", "no_changes", "needs_input":
	default:
		return Request{}, errDecideInvalidStatus
	}

	fs := flag.NewFlagSet("decide", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}

	var (
		turn                int64
		messageFile         string
		options             []string
		prBodyFile          string
		takeOver            bool
		continueWork        bool
		githubAuthorization []string
		githubEditsFile     string
		deliveryDecision    string
		deferredEvidence    []string
		remainingFile       string
	)
	fs.Int64Var(&turn, "turn", 0, "")
	fs.StringVar(&messageFile, "message-file", "", "")
	fs.Func("option", "", func(value string) error {
		options = append(options, value)
		return nil
	})
	fs.StringVar(&prBodyFile, "pr-body-file", "", "")
	fs.BoolVar(&takeOver, "take-over", false, "")
	fs.BoolVar(&continueWork, "continue-work", false, "")
	clearAuthorization := fs.Bool("clear-github-authorization", false, "")
	fs.Func("github-authorization", "", func(value string) error {
		githubAuthorization = append(githubAuthorization, value)
		return nil
	})
	fs.StringVar(&githubEditsFile, "github-edits-file", "", "")
	fs.StringVar(&deliveryDecision, "delivery-decision", "", "")
	fs.Func("deferred-evidence", "", func(value string) error {
		deferredEvidence = append(deferredEvidence, value)
		return nil
	})
	fs.StringVar(&remainingFile, "remaining-file", "", "")

	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return Request{}, errDecideInvalidArgs
	}
	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	if !visited["turn"] || turn <= 0 {
		return Request{}, errDecideInvalidTurn
	}
	if !visited["message-file"] || messageFile == "" {
		return Request{}, errDecideMessageRequired
	}
	if visited["delivery-decision"] && deliveryDecision != "partial" && deliveryDecision != "complete" {
		return Request{}, errDecideInvalidDeliveryDecision
	}

	message, err := readDecideFile(messageFile)
	if err != nil {
		return Request{}, err
	}

	payload := map[string]any{
		"status": status,
	}
	if status == "needs_input" {
		payload["question"] = string(message)
	} else {
		payload["summary"] = string(message)
	}
	if len(options) > 0 {
		payload["options"] = options
	}
	if visited["pr-body-file"] {
		prBody, err := readDecideFile(prBodyFile)
		if err != nil {
			return Request{}, err
		}
		payload["pr_body"] = string(prBody)
	}
	if visited["take-over"] {
		payload["take_over"] = takeOver
	}
	if visited["continue-work"] {
		payload["continue_work"] = continueWork
	}
	if *clearAuthorization {
		if status != "answer" || len(githubAuthorization) > 0 {
			return Request{}, errDecideInvalidArgs
		}
		payload["github_authorization"] = []string{}
	} else if len(githubAuthorization) > 0 {
		if status != "answer" {
			return Request{}, errDecideInvalidArgs
		}
		payload["github_authorization"] = githubAuthorization
	}
	if visited["github-edits-file"] {
		edits, err := readDecideFile(githubEditsFile)
		if err != nil {
			return Request{}, err
		}
		trimmed := bytes.TrimSpace(edits)
		var object map[string]json.RawMessage
		if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &object) != nil || object == nil {
			return Request{}, errDecideInvalidEdits
		}
		payload["github_edits"] = json.RawMessage(trimmed)
	}
	if visited["delivery-decision"] {
		payload["delivery_decision"] = deliveryDecision
	}
	if len(deferredEvidence) > 0 {
		payload["deferred_evidence"] = deferredEvidence
	}
	if visited["remaining-file"] {
		remaining, err := readDecideFile(remainingFile)
		if err != nil {
			return Request{}, err
		}
		payload["partial_delivery"] = map[string]any{"remaining": string(remaining)}
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return Request{}, errDecideInvalidArgs
	}
	return Request{Op: "decide", Prompt: string(data), TurnID: turn}, nil
}

func readDecideFile(path string) ([]byte, error) {
	if path == "" {
		return nil, errDecideInvalidFile
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxDecideFileSize {
		return nil, errDecideInvalidFile
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errDecideInvalidFile
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxDecideFileSize+1))
	if err != nil || len(data) > maxDecideFileSize {
		return nil, errDecideInvalidFile
	}
	return data, nil
}
