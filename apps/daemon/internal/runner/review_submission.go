package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

const (
	maxReviewDecisionBytes   = review.MaxDecisionBytes
	reviewSubmissionPhaseErr = "Reviewing"
)

// reviewerUsesDecisionFile reports whether the backend produces its formal
// verdict through the daemon-owned scratch file. Claude keeps native
// structured output via claudeOutputSchema and structured_output.
func reviewerUsesDecisionFile(backend string) bool {
	return backend != config.BackendClaude
}

func prepareReviewSubmissionPrompt(scratchDir, backend, prompt string) (string, string, error) {
	if !reviewerUsesDecisionFile(backend) {
		return "", prompt, nil
	}
	name, err := createReviewDecisionFile(scratchDir)
	if err != nil {
		return "", "", fmt.Errorf("%s: create formal reviewer decision file: %s",
			reviewSubmissionPhaseErr, summarizeExecutionError(github.RedactDiagnostic(err.Error())))
	}
	if backend == config.BackendCodex {
		return name, prompt + "\nCall submit_review once for the frozen HEAD. Put your report and evidence in the tool. Chat replies are informational.\n", nil
	}
	bin, err := os.Executable()
	if err != nil {
		return "", "", errors.New("Reviewing: cannot locate review command")
	}
	// The Reviewer has no Lead controller or worker socket. Use the executable
	// behind cv-worker directly and the receipt frozen in this continuation.
	cmd := "'" + strings.ReplaceAll(bin, "'", "'\\''") + "' worker review "
	return name, prompt + "\n\nSubmit the decision once in the review directory:\n" +
		cmd + "<approve|changes|wait> --to " + name + " --head <reviewed SHA> --message-file <report.md> --brief <rationale>\n" +
		"For approve include --breaker NORMAL|RELEASED and --scope-audit NOT_REQUIRED|COMPLETE according to your review. " +
		"Write the full Chinese report as ordinary Markdown. For each issue use --finding, --blocking or --critical followed by its summary and optional --path PATH --line N. " +
		"Repeat --verify 'check and result' as needed. For manual evidence use --evidence NAME --command CMD --result RESULT --url URL. " +
		"Your final chat reply is free text. Only a successful command submits a decision.\n", nil
}

func createReviewDecisionFile(scratchDir string) (string, error) {
	f, err := os.CreateTemp(scratchDir, review.DecisionPattern)
	if err != nil {
		return "", fmt.Errorf("create review decision file: %w", err)
	}
	path := f.Name()
	name := filepath.Base(path)
	chmodErr := f.Chmod(0600)
	closeErr := f.Close()
	if err := errors.Join(chmodErr, closeErr); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	if err := validateReviewDecisionName(name); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return name, nil
}

func validateReviewDecisionName(name string) error {
	if !review.ValidDecisionName(name) {
		return errors.New("review decision file must be a single scratch basename in the daemon-owned namespace")
	}
	return nil
}

func readReviewDecisionFile(scratchDir, name string) ([]byte, error) {
	if err := validateReviewDecisionName(name); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(scratchDir)
	if err != nil {
		return nil, errors.New("review scratch directory is unavailable")
	}
	defer root.Close()
	info, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("formal reviewer decision file %s is missing", name)
		}
		return nil, fmt.Errorf("inspect formal reviewer decision file %s: %w", name, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("formal reviewer decision file %s is not a regular file", name)
	}
	if info.Size() > maxReviewDecisionBytes {
		return nil, fmt.Errorf("formal reviewer decision file %s exceeds %d bytes", name, maxReviewDecisionBytes)
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open formal reviewer decision file %s: %w", name, err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat open formal reviewer decision file %s: %w", name, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("formal reviewer decision file %s changed while opening", name)
	}
	if opened.Size() > maxReviewDecisionBytes {
		return nil, fmt.Errorf("formal reviewer decision file %s exceeds %d bytes", name, maxReviewDecisionBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxReviewDecisionBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read formal reviewer decision file %s: %w", name, err)
	}
	if len(data) > maxReviewDecisionBytes {
		return nil, fmt.Errorf("formal reviewer decision file %s exceeds %d bytes", name, maxReviewDecisionBytes)
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil, fmt.Errorf("formal reviewer decision file %s is empty", name)
	}
	return data, nil
}

// resolveSubmission is for a newly finished detached turn only. Previously
// saved decisions replay through storedVerdict, even for legacy bindings.
func (b reviewContinuation) resolveSubmission(scratchDir, body string) (*review.Verdict, string, error) {
	if b.Backend == config.BackendClaude && !b.StructuredOutput {
		return nil, "", errMissingReviewChannel
	}
	return resolveReviewSubmission(scratchDir, b.DecisionFile, b.Backend, body)
}

var errMissingReviewChannel = errors.New("Reviewing: legacy turn has no formal submission channel. Restart the review to submit a decision.")

// resolveReviewSubmission consumes an explicit receipt or Claude native structured output.
func resolveReviewSubmission(scratchDir, decisionFile, backend, body string) (*review.Verdict, string, error) {
	text := body
	if reviewerUsesDecisionFile(backend) {
		if decisionFile == "" {
			return nil, "", errMissingReviewChannel
		}
		data, err := readReviewDecisionFile(scratchDir, decisionFile)
		if err != nil {
			return nil, "", fmt.Errorf("%s: read formal reviewer decision: %s",
				reviewSubmissionPhaseErr, summarizeExecutionError(github.RedactDiagnostic(err.Error())))
		}
		text = string(data)
	}
	verdict, err := review.Parse(text)
	if err != nil {
		return nil, "", err
	}
	return verdict, text, nil
}

// submitReviewTool runs with the driver's lock held. A second identical
// delivery after reconnecting is harmless. A competing verdict is rejected.
func (d *stdioDriver) submitReviewTool(params json.RawMessage) map[string]any {
	reply := func(ok bool, message string) map[string]any {
		return map[string]any{"success": ok, "contentItems": []map[string]string{{"type": "inputText", "text": message}}}
	}
	var c struct {
		ThreadID, TurnID, Tool string
		Namespace              *string
		Arguments              json.RawMessage
	}
	if json.Unmarshal(params, &c) != nil || c.Tool != "submit_review" || c.Namespace != nil || c.ThreadID == "" || c.ThreadID != d.session || d.turn == nil || c.TurnID == "" || c.TurnID != d.turn.id {
		return reply(false, "Review tool is unavailable for this turn")
	}
	if err := review.SaveDecision(d.config.WorkDir, d.config.reviewDecisionFile, c.Arguments, true); err != nil {
		return reply(false, "Reviewing: "+summarizeExecutionError(github.RedactDiagnostic(err.Error())))
	}
	return reply(true, "Review submitted")
}
