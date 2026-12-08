package review

import (
	"fmt"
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
	Kind                string `json:"kind"`
	Name                string `json:"name"`
	Command             string `json:"command,omitempty"`
	CommandFromEvidence bool   `json:"command_from_evidence,omitempty"`
	Description         string `json:"description,omitempty"`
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
var heading = regexp.MustCompile(`^(#{1,6})[ \t]+`)
var fenceMarker = regexp.MustCompile("^(?:`{3,}|~{3,})")
var htmlComment = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)`)

// Requirements extracts declarations and keeps the remaining Verification text
// as a manual requirement whose command is supplied with the measured result.
func Requirements(body string) []Requirement {
	var requirements []Requirement
	var prose []string
	seen := map[Requirement]bool{}
	usedNames := map[string]bool{}
	level := 0
	fence := ""
	for _, line := range strings.Split(htmlComment.ReplaceAllString(body, ""), "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if marker := fenceMarker.FindString(line); strings.HasPrefix(marker, fence) && strings.TrimSpace(line[len(marker):]) == "" {
				fence = ""
			} else if level != 0 && line != "" {
				prose = append(prose, line)
			}
			continue
		}
		if marker := fenceMarker.FindString(line); marker != "" {
			fence = marker
			continue
		}
		if marks := heading.FindStringSubmatch(line); marks != nil {
			if verificationHeading.MatchString(line) {
				level = len(marks[1])
				continue
			}
			if len(marks[1]) <= level {
				level = 0
			} else if level != 0 {
				prose = append(prose, line)
			}
			continue
		}
		if level == 0 || line == "" {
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
			prose = append(prose, line)
			continue
		}
		if !seen[requirement] {
			seen[requirement] = true
			requirements = append(requirements, requirement)
			usedNames[requirement.Name] = true
		}
	}
	if len(prose) > 0 {
		const baseName = "free-text-verification"
		name := baseName
		for suffix := 2; usedNames[name]; suffix++ {
			name = fmt.Sprintf("%s-%d", baseName, suffix)
		}
		requirements = append(requirements, Requirement{
			Kind: Manual, Name: name, CommandFromEvidence: true, Description: strings.Join(prose, "\n"),
		})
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
		case requirement.Name == "" || (requirement.Kind == Manual && requirement.Command == "" && !requirement.CommandFromEvidence):
			item.Deficit = "correct the malformed Verification requirement in the Issue"
		case requirement.Kind == NamedCI:
			item.Complete = head != "" && checkedHead == head && slices.Contains(successfulJobs, requirement.Name)
			item.Deficit = "requires a successful matching CI job on this candidate"
		case requirement.Kind == Manual && requirement.CommandFromEvidence:
			item.Complete = freeTextEvidenceComplete(requirement.Name, head, evidence)
			item.Deficit = "requires the actual command, a passing result, and an HTTPS evidence URL covering the free-text Verification on this candidate"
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

func freeTextEvidenceComplete(name, head string, evidence []ManualEvidence) bool {
	if head == "" {
		return false
	}
	matches := 0
	valid := false
	for _, result := range evidence {
		if result.Name == name && result.CandidateSHA == head {
			matches++
			valid = strings.TrimSpace(result.Command) != "" && !strings.ContainsAny(result.Command, "\r\n\x00") &&
				result.Result == "pass" && validEvidenceURL(result.EvidenceURL)
		}
	}
	return matches == 1 && valid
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
