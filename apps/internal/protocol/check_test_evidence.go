package protocol

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// CheckEvidenceConfig adds project-authored test evidence to an existing
// configured check. The plan command and results format are independent.
type CheckEvidenceConfig struct {
	Plan    []string `json:"plan,omitempty"`
	Results bool     `json:"results,omitempty"`
}

// CheckTestPlan describes the tests selected before the check ran. IDs are
// interpreted only for exact correspondence at the project's chosen scope.
type CheckTestPlan struct {
	RunID   string              `json:"run_id"`
	Reason  string              `json:"reason"`
	Items   []CheckTestPlanItem `json:"items"`
	Unknown []string            `json:"unknown,omitempty"`
}

type CheckTestPlanItem struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// CheckTestResults lists the conclusions reported by this check invocation.
// The source points into the same archived check record.
type CheckTestResults struct {
	RunID string                `json:"run_id"`
	Items []CheckTestResultItem `json:"items"`
}

type CheckTestResultItem struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Source string `json:"source"`
}

// CheckTestEvidence is the runner's reconciliation of both project reports.
// The command's observed execution and exit code remain separate facts.
type CheckTestEvidence struct {
	Plan    *CheckTestPlan    `json:"plan,omitempty"`
	Results *CheckTestResults `json:"results,omitempty"`
	Gaps    []string          `json:"gaps,omitempty"`
}

func (e *CheckTestEvidence) Scope() string {
	switch {
	case e == nil:
		return "command_only"
	case len(e.Gaps) > 0:
		return "gap"
	case e.Plan == nil:
		return "results_only"
	case e.Results == nil:
		return "plan_only"
	case len(e.Plan.Items) == 0:
		return "zero"
	default:
		return "matched"
	}
}

// ValidateCheckEvidence prevents an erroneous index or empty declaration
// from silently dropping the evidence the configuration requested.
func (p Project) ValidateCheckEvidence() error {
	indexes := make([]int, 0, len(p.CheckEvidence))
	for idx := range p.CheckEvidence {
		indexes = append(indexes, idx)
	}
	slices.Sort(indexes)
	for _, idx := range indexes {
		cfg := p.CheckEvidence[idx]
		if idx < 0 || idx >= len(p.Checks) || len(p.Checks[idx]) == 0 || strings.TrimSpace(p.Checks[idx][0]) == "" {
			return fmt.Errorf("check_evidence[%d]: no corresponding check command", idx)
		}
		if len(cfg.Plan) > 0 && strings.TrimSpace(cfg.Plan[0]) == "" {
			return fmt.Errorf("check_evidence[%d]: plan command is empty", idx)
		}
		if len(cfg.Plan) == 0 && !cfg.Results {
			return fmt.Errorf("check_evidence[%d]: configure a plan or results", idx)
		}
	}
	return nil
}

// CheckFingerprint binds the configured argv, its evidence inputs and the
// declared task services: the marker's check image and program live in the
// argv while the service set they run against lives beside it, so a changed
// declaration must invalidate reused results. Projects without services
// keep their existing fingerprint.
func (p Project) CheckFingerprint() string {
	commands := CheckSet(p.Checks)
	if len(p.CheckEvidence) == 0 && len(p.Services) == 0 {
		return commands
	}
	data, _ := json.Marshal(p.CheckEvidence)
	input := commands + "\n" + string(data)
	if len(p.Services) > 0 {
		services, _ := json.Marshal(p.Services)
		input += "\n" + string(services)
	}
	return FeedbackDigest(input)
}
