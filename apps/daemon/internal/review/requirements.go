package review

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	NamedCI = "ci"
	Manual  = "manual"
)

type Requirement struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Command string `json:"command,omitempty"`
}

type ManualEvidence struct {
	Name         string `json:"name"`
	CandidateSHA string `json:"candidate_sha"`
	Command      string `json:"command"`
	Result       string `json:"result"`
	EvidenceURL  string `json:"evidence_url"`
}

type RequirementStatus struct {
	Requirement
	Complete bool   `json:"complete"`
	Deficit  string `json:"deficit,omitempty"`
}

var verificationHeading = regexp.MustCompile(`(?i)^#{1,6}[ \t]+(?:verification|验证)[ \t]*#*[ \t]*$`)
var heading = regexp.MustCompile(`^#{1,6}[ \t]+`)

// Requirements reads only explicitly declared evidence requirements in Verification.
func Requirements(body string) []Requirement {
	var requirements []Requirement
	seen := map[Requirement]bool{}
	section := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if heading.MatchString(line) {
			section = verificationHeading.MatchString(line)
		}
		if !section {
			continue
		}
		var requirement Requirement
		switch {
		case strings.HasPrefix(line, "- CI:"):
			requirement = Requirement{Kind: NamedCI, Name: strings.TrimSpace(strings.TrimPrefix(line, "- CI:"))}
		case strings.HasPrefix(line, "- Manual:"):
			name, command, _ := strings.Cut(strings.TrimPrefix(line, "- Manual:"), " | ")
			requirement = Requirement{Kind: Manual, Name: strings.TrimSpace(name), Command: strings.TrimSpace(command)}
		default:
			continue
		}
		if !seen[requirement] {
			seen[requirement] = true
			requirements = append(requirements, requirement)
		}
	}
	return requirements
}

// EvaluateRequirements uses the checks from the live PR snapshot and exact-candidate
// measured results. An unavailable PR snapshot leaves CI requirements outstanding.
func EvaluateRequirements(requirements []Requirement, head, checkedHead string, successfulJobs []string, evidence []ManualEvidence) []RequirementStatus {
	status := make([]RequirementStatus, 0, len(requirements))
	for _, requirement := range requirements {
		item := RequirementStatus{Requirement: requirement}
		switch {
		case requirement.Name == "" || (requirement.Kind == Manual && requirement.Command == ""):
			item.Deficit = "correct the malformed Verification requirement in the Issue"
		case requirement.Kind == NamedCI:
			item.Complete = head != "" && checkedHead == head && slices.Contains(successfulJobs, requirement.Name)
			item.Deficit = "requires a successful matching CI job on this candidate"
		case requirement.Kind == Manual:
			for _, result := range evidence {
				if result.Name == requirement.Name && result.CandidateSHA == head && head != "" &&
					result.Command == requirement.Command && result.Result == "pass" && validEvidenceURL(result.EvidenceURL) {
					item.Complete = true
					break
				}
			}
			item.Deficit = "requires the specified command, a passing result, and an evidence URL for this candidate"
		default:
			item.Deficit = "unknown Verification requirement"
		}
		if item.Complete {
			item.Deficit = ""
		}
		status = append(status, item)
	}
	return status
}

func validEvidenceURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func RequirementsComplete(status []RequirementStatus) bool {
	for _, item := range status {
		if !item.Complete {
			return false
		}
	}
	return true
}
