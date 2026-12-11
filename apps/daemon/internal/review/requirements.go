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
	// DeclarationWithheld distinguishes suppressed text from an empty declaration.
	DeclarationWithheld bool `json:"-"`
	// CommandFromEvidence and Description are kept only so requirements
	// persisted while free-text Verification created synthetic manual
	// requirements still decode with their original JSON shape.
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

// Requirements extracts the explicit CI and Manual declarations from the
// Issue Verification section. Remaining Verification prose is reviewer
// guidance and creates no requirement. Lines outside the section, inside
// fences, or inside HTML comments are ignored, and exact duplicate
// declarations are reported once.
func Requirements(body string) []Requirement {
	var requirements []Requirement
	seen := map[Requirement]bool{}
	level := 0
	fence := ""
	for _, line := range strings.Split(htmlComment.ReplaceAllString(body, ""), "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if marker := fenceMarker.FindString(line); strings.HasPrefix(marker, fence) && strings.TrimSpace(line[len(marker):]) == "" {
				fence = ""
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
		case requirement.DeclarationWithheld:
			item.Deficit = "Verification declaration was withheld. Use a short plain-text name and, for Manual, a short command without credentials in the Issue."
		case requirement.Name == "" || (requirement.Kind == Manual && requirement.Command == ""):
			item.Deficit = "correct the malformed Verification requirement in the Issue"
		case requirement.Kind == NamedCI:
			if head == "" || checkedHead != head {
				item.Deficit = "requires a fresh CI snapshot showing a successful matching job on this candidate"
			} else {
				item.Complete = slices.Contains(successfulJobs, requirement.Name)
				item.Deficit = "requires a successful matching CI job on this candidate"
			}
		case requirement.Kind == Manual:
			item.Deficit = manualEvidenceDeficit(requirement, head, evidence)
			item.Complete = item.Deficit == ""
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

// manualEvidenceDeficit returns "" when one record matches the declared manual
// gate exactly: the declared name and command, a passing result, and a valid
// HTTPS evidence URL, all on the exact candidate. Invalid unrelated records
// do not affect the match. Otherwise it names the constant redacted reason
// for the farthest record that partially matches.
func manualEvidenceDeficit(requirement Requirement, head string, evidence []ManualEvidence) string {
	const (
		stageMissing = iota
		stageOtherCandidate
		stageCommand
		stageResult
		stageEvidenceURL
	)
	if head == "" {
		return "requires manual evidence recorded on the exact reviewed candidate"
	}
	stage := stageMissing
	for _, result := range evidence {
		if result.Name != requirement.Name {
			continue
		}
		if result.CandidateSHA != head {
			stage = max(stage, stageOtherCandidate)
			continue
		}
		if result.Command != requirement.Command {
			stage = max(stage, stageCommand)
			continue
		}
		if result.Result != "pass" {
			stage = max(stage, stageResult)
			continue
		}
		if !validEvidenceURL(result.EvidenceURL) {
			stage = max(stage, stageEvidenceURL)
			continue
		}
		return ""
	}
	switch stage {
	case stageOtherCandidate:
		return "the manual evidence record with the declared name is recorded on a different candidate; rerun it on this candidate"
	case stageCommand:
		return "the manual evidence record on this candidate must match the declared command with a passing result and a valid HTTPS evidence URL"
	case stageResult:
		return "the manual evidence record on this candidate must report a passing result with a valid HTTPS evidence URL"
	case stageEvidenceURL:
		return "the manual evidence record on this candidate requires a valid HTTPS evidence URL"
	default:
		return "requires a manual evidence record with the declared name on this candidate"
	}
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
