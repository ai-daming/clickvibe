package review

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

const (
	Approve         = "APPROVE"
	ChangesRequired = "CHANGES_REQUIRED"
	Wait            = "WAIT"
)

// FindingLocation holds a candidate anchor on the reviewed HEAD side of the diff.
type FindingLocation struct {
	Path string
	Line int
}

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
	// FindingLocations aligns exactly with Findings by index; findings with
	// missing or invalid optional location data keep the zero location.
	FindingLocations []FindingLocation `json:"-"`
	// Verification carries optional command or CI check results.
	Verification   []string         `json:"verification,omitempty"`
	ManualEvidence []ManualEvidence `json:"manual_evidence,omitempty"`
}

type reviewFinding struct {
	Summary  string `json:"summary"`
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Blocking bool   `json:"blocking"`
	Location string `json:"location"`
	// RawPath and RawLine decode permissively so invalid optional location
	// data cannot reject the whole verdict.
	RawPath json.RawMessage `json:"path"`
	RawLine json.RawMessage `json:"line"`
	Impact  string          `json:"impact"`
	Fact    string          `json:"fact"`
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

// parseVerification keeps usable entries from the optional evidence array.
func parseVerification(raw json.RawMessage) []string {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var results []string
	for _, entry := range entries {
		var result string
		if json.Unmarshal(entry, &result) == nil && strings.TrimSpace(result) != "" {
			results = append(results, result)
		}
	}
	return results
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

func (f reviewFinding) resolveLocation() FindingLocation {
	var path string
	var line int
	if f.RawPath == nil && f.RawLine == nil {
		// A single colon followed by a decimal line also accepts legacy reports.
		var lineText string
		path, lineText, _ = strings.Cut(f.Location, ":")
		parsed, err := strconv.Atoi(lineText)
		if err != nil || strings.HasPrefix(lineText, "+") {
			return FindingLocation{}
		}
		line = parsed
	} else if json.Unmarshal(f.RawPath, &path) != nil || json.Unmarshal(f.RawLine, &line) != nil {
		return FindingLocation{}
	}
	if line <= 0 || !fs.ValidPath(path) || path == "." || strings.TrimSpace(path) == "" ||
		strings.ContainsAny(path, "\x00\r\n") {
		return FindingLocation{}
	}
	return FindingLocation{Path: path, Line: line}
}

func Parse(raw string) (*Verdict, error) {
	raw = strings.TrimSpace(raw)
	// Some reviewers lead with prose before their verdict. Only use a
	// final JSON block, and keep bare JSON on the strict decoder path.
	if !strings.HasPrefix(raw, "{") {
		if _, body, fenced := strings.Cut("\n"+raw, "\n```json\n"); fenced {
			payload, tail, closed := strings.Cut(body, "\n```")
			if !closed {
				return nil, errors.New("review verdict has an unclosed code block")
			}
			if tail != "" {
				return nil, errors.New("review verdict must end with a single JSON code block")
			}
			raw = payload
		}
	}
	// Keep the caller-facing Findings as text while checking the structured
	// metadata from reviewers that put objects directly in that field.
	var reply struct {
		Verdict
		Findings     findingList     `json:"findings"`
		Verification json.RawMessage `json:"verification"`
		Passed       json.RawMessage `json:"passed"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		return nil, fmt.Errorf("invalid review verdict: %w", err)
	}
	verdict := &reply.Verdict
	verdict.Verification = parseVerification(reply.Verification)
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
		verdict.FindingLocations = make([]FindingLocation, len(reply.Findings))
		for i, finding := range reply.Findings {
			verdict.Findings[i] = finding.Summary
			verdict.FindingLocations[i] = finding.resolveLocation()
		}
	}
	return verdict, nil
}
