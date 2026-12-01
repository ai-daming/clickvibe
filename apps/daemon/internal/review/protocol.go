package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Verdict struct {
	Passed             *bool    `json:"passed"`
	Baseline           string   `json:"baseline"`
	BreakerState       string   `json:"breakerState"`
	ScopeAudit         string   `json:"scopeAudit"`
	Summary            string   `json:"summary"`
	DecisionBrief      string   `json:"decisionBrief"`
	Findings           []string `json:"findings"`
	StructuredFindings []struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
	} `json:"structuredFindings"`
}

func Parse(raw string) (*Verdict, error) {
	raw = strings.TrimSpace(raw)
	if body, ok := strings.CutPrefix(raw, "```json\n"); ok {
		var closed bool
		raw, closed = strings.CutSuffix(body, "\n```")
		if !closed {
			return nil, errors.New("review verdict has an unclosed code block")
		}
	}
	var verdict Verdict
	if err := json.Unmarshal([]byte(raw), &verdict); err != nil {
		return nil, fmt.Errorf("invalid review verdict: %w", err)
	}
	if verdict.Passed == nil || strings.TrimSpace(verdict.Summary) == "" || verdict.Baseline == "" {
		return nil, errors.New("review verdict requires a decision, summary, and reviewed HEAD")
	}
	if *verdict.Passed {
		if verdict.BreakerState != "NORMAL" && verdict.BreakerState != "RELEASED" {
			return nil, errors.New("reviewer approved while the circuit breaker was unresolved")
		}
		if verdict.ScopeAudit != "NOT_REQUIRED" && verdict.ScopeAudit != "COMPLETE" {
			return nil, errors.New("reviewer approved without a completed scope audit")
		}
		for _, finding := range verdict.StructuredFindings {
			if strings.EqualFold(strings.TrimSpace(finding.Severity), "CRITICAL") {
				return nil, errors.New("reviewer approved despite a critical finding")
			}
		}
	}
	return &verdict, nil
}

var skillReference = regexp.MustCompile(`references/[a-zA-Z0-9_-]+\.md`)

func LoadSkill(skillsDir string) (string, error) {
	dir := filepath.Join(skillsDir, "clickvibe-pr-analyze")
	protocol, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		return "", fmt.Errorf("load reviewer skill: %w", err)
	}
	var output strings.Builder
	output.Write(protocol)
	loaded := make(map[string]bool)
	for _, name := range skillReference.FindAllString(string(protocol), -1) {
		if loaded[name] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			return "", fmt.Errorf("load reviewer skill reference %s: %w", name, err)
		}
		fmt.Fprintf(&output, "\n\n--- %s ---\n%s", name, data)
		loaded[name] = true
	}
	return output.String(), nil
}
