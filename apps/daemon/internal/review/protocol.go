package review

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	Approve         = "APPROVE"
	ChangesRequired = "CHANGES_REQUIRED"
	Wait            = "WAIT"
)

type Verdict struct {
	Decision           string   `json:"decision"`
	Baseline           string   `json:"baseline"`
	BreakerState       string   `json:"breakerState"`
	ScopeAudit         string   `json:"scopeAudit"`
	Summary            string   `json:"summary"`
	DecisionBrief      string   `json:"decisionBrief"`
	Findings           []string `json:"findings"`
	StructuredFindings []struct {
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Blocking bool   `json:"blocking"`
	} `json:"structuredFindings"`
}

type reviewFinding struct {
	Summary  string `json:"summary"`
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Blocking bool   `json:"blocking"`
	Location string `json:"location"`
	Impact   string `json:"impact"`
	Fact     string `json:"fact"`
}

type findingList []reviewFinding

func (findings *findingList) UnmarshalJSON(raw []byte) error {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		return errors.New("findings must be an array")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return err
	}
	decoded := make(findingList, len(entries))
	for i, entry := range entries {
		if err := decoded[i].unmarshalEntry(entry); err != nil {
			return fmt.Errorf("findings[%d]: %w", i, err)
		}
	}
	*findings = decoded
	return nil
}

func (f *reviewFinding) unmarshalEntry(raw json.RawMessage) error {
	switch raw[0] {
	case '"':
		return json.Unmarshal(raw, &f.Summary)
	case '{':
		if err := json.Unmarshal(raw, f); err != nil {
			return err
		}
	default:
		return errors.New("expected a string or an object")
	}
	if strings.TrimSpace(f.Summary) != "" {
		return nil
	}
	var parts []string
	for _, value := range []string{f.ID, f.Severity, f.Location, f.Impact, f.Fact} {
		if text := strings.TrimSpace(value); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) != 0 {
		f.Summary = strings.Join(parts, " · ")
		return nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return err
	}
	f.Summary = compact.String()
	return nil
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
	// Keep the caller-facing Findings as text while checking the structured
	// metadata from reviewers that put objects directly in that field.
	var reply struct {
		Verdict
		Findings findingList     `json:"findings"`
		Passed   json.RawMessage `json:"passed"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		return nil, fmt.Errorf("invalid review verdict: %w", err)
	}
	verdict := &reply.Verdict
	if reply.Passed != nil {
		return nil, errors.New("review verdict must use decision")
	}
	switch verdict.Decision {
	case Approve, ChangesRequired, Wait:
	default:
		return nil, fmt.Errorf("invalid review decision %q", verdict.Decision)
	}
	if strings.TrimSpace(verdict.Summary) == "" || strings.TrimSpace(verdict.Baseline) == "" {
		return nil, errors.New("review verdict requires a decision, summary, and reviewed HEAD")
	}
	if verdict.Decision == Approve {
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
			if finding.Blocking {
				return nil, errors.New("reviewer approved despite a blocking finding")
			}
		}
		for _, finding := range reply.Findings {
			if strings.EqualFold(strings.TrimSpace(finding.Severity), "CRITICAL") {
				return nil, errors.New("reviewer approved despite a critical finding")
			}
			if finding.Blocking {
				return nil, errors.New("reviewer approved despite a blocking finding")
			}
		}
	}
	if reply.Findings != nil {
		verdict.Findings = make([]string, len(reply.Findings))
		for i, finding := range reply.Findings {
			verdict.Findings[i] = finding.Summary
		}
	}
	return verdict, nil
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
