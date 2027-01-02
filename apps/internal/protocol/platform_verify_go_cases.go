package protocol

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Required Go test-case contracts (#1190).
//
// A platform-verify request may name, per command, the Go test cases that
// must actually run and pass there: the exact package import path plus the
// full test/subtest name as Go itself reports it (segments joined by "/").
// The request spec is part of the request identity, so replaying or
// conflicting on a RequestID sees the same required cases.
//
// The command's exit status stays what it always was — the execution
// outcome. Case acceptance is a separate fact: a receipt may carry per-case
// results alongside the command result, and the overall acceptance is
// derived with failure dominance — any failed command or required case is a
// failure; any required case without a passed fact (missing, skipped,
// zero-match or an evidence stream that ended early) is untested — so a
// zero-exit command can never promote a request whose required evidence is
// absent.

const (
	// PlatformVerifyMaxGoCases bounds the required cases and the per-command
	// case-fact list. Both ends of the protocol stay small and printable.
	PlatformVerifyMaxGoCases = 32

	// PlatformVerifyMaxGoPkgBytes and PlatformVerifyMaxGoTestBytes bound one
	// package import path and one full test/subtest name. Import paths are
	// ASCII in practice; the test name keeps Unicode letters so rewritten
	// subtest names stay expressible.
	PlatformVerifyMaxGoPkgBytes  = 256
	PlatformVerifyMaxGoTestBytes = 256
)

// PlatformVerifyCaseEvidenceIncomplete is the bounded cause prefix on a case
// fact that reports no observed result: the evidence stream ended before the
// case, the stream could not be parsed, or the receipt never reported the
// case at all (an older Runner can only produce this shape). A cause that
// starts with this prefix never reads as a pass.
const PlatformVerifyCaseEvidenceIncomplete = "case evidence incomplete: "

// PlatformVerifyCaseNoFactCause completes the incomplete-evidence cause when
// no reason beyond the absence is known.
const PlatformVerifyCaseNoFactCause = PlatformVerifyCaseEvidenceIncomplete + "no case fact reported"

// PlatformVerifyGoCase names one required Go test case on one requested
// command: Package is the exact package import path and Test is the full
// test/subtest name exactly as the test framework reports it. Matching is
// exact on both fields — no prefix, pattern or package-level wildcard.
type PlatformVerifyGoCase struct {
	Package string `json:"package"`
	Test    string `json:"test"`
}

func validPlatformVerifyGoPackage(p string) bool {
	if p == "" || len(p) > PlatformVerifyMaxGoPkgBytes {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return false
	}
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '-' || r == '_' || r == '/' || r == '~') {
			return false
		}
	}
	return true
}

func validPlatformVerifyGoTestSegment(seg string) bool {
	if seg == "" {
		return false
	}
	for i, r := range seg {
		switch {
		case r == '_':
		case unicode.IsLetter(r):
		case i > 0 && (unicode.IsDigit(r) || r == '-'):
		default:
			return false
		}
	}
	return true
}

func validPlatformVerifyGoTestName(t string) bool {
	if t == "" || len(t) > PlatformVerifyMaxGoTestBytes {
		return false
	}
	for _, seg := range strings.Split(t, "/") {
		if !validPlatformVerifyGoTestSegment(seg) {
			return false
		}
	}
	return true
}

func (c PlatformVerifyGoCase) Validate() error {
	if !validPlatformVerifyGoPackage(c.Package) {
		return errors.New("platform verify: required case needs a valid package import path")
	}
	if !validPlatformVerifyGoTestName(c.Test) {
		return errors.New("platform verify: required case needs a full test/subtest name")
	}
	return nil
}

// validatePlatformVerifyGoCaseList checks one bounded, duplicate-free list of
// case names. It is shared by the request side (required cases) and the
// receipt side (case facts).
func validatePlatformVerifyGoCaseList(cases []PlatformVerifyGoCase) error {
	if len(cases) > PlatformVerifyMaxGoCases {
		return fmt.Errorf("platform verify: more than %d Go cases", PlatformVerifyMaxGoCases)
	}
	seen := make(map[PlatformVerifyGoCase]bool, len(cases))
	for _, c := range cases {
		if err := c.Validate(); err != nil {
			return err
		}
		if seen[c] {
			return fmt.Errorf("platform verify: duplicate Go case %s %s", c.Package, c.Test)
		}
		seen[c] = true
	}
	return nil
}

// PlatformVerifyGoCaseResult records the observed fact for one required Go
// test case on one command. The outcome reuses the shared terminal
// vocabulary: passed, failed, or untested — a skipped or zero-matched
// required case is untested with its reason, never a pass. A failed or
// untested fact must name its bounded cause.
type PlatformVerifyGoCaseResult struct {
	Package string `json:"package"`
	Test    string `json:"test"`
	Outcome string `json:"outcome"` // passed, failed or untested
	Cause   string `json:"cause,omitempty"`
}

func (r PlatformVerifyGoCaseResult) Validate() error {
	if !validPlatformVerifyGoPackage(r.Package) {
		return errors.New("platform verify: case fact needs a valid package import path")
	}
	if !validPlatformVerifyGoTestName(r.Test) {
		return errors.New("platform verify: case fact needs a full test/subtest name")
	}
	switch r.Outcome {
	case PlatformVerifyPassed, PlatformVerifyFailed, PlatformVerifyUntested:
	default:
		return fmt.Errorf("platform verify: unknown case fact outcome %q", r.Outcome)
	}
	if r.Outcome != PlatformVerifyPassed && !validPlatformVerifyText(r.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: a failed or untested case fact must name its cause")
	}
	if r.Cause != "" && !validPlatformVerifyText(r.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid case fact cause")
	}
	return nil
}

// PlatformVerifyEffectiveOutcome derives the acceptance verdict from the
// requested commands' required cases and the receipt's command results,
// preserving the command exit status as a separate fact. Failure dominates:
// any failed command or failed required case returns failed. Any required
// case without a passed fact — absent, skipped, zero-match or filled in by
// normalization — returns at best untested, so missing evidence never
// promotes a request to passed. A command whose receipt carries the
// GoCasesIncomplete note stays at best untested too: an apparent all-pass
// over an incomplete evidence stream is never accepted, while proven
// failures still dominate. A request without required cases derives
// exactly the execution outcome of its commands. Results that do not account
// for every requested command yield "" so a caller fails closed.
func PlatformVerifyEffectiveOutcome(req PlatformVerifyRequest, results []PlatformVerifyCommandResult) string {
	if len(results) != len(req.Commands) {
		return ""
	}
	outcome := PlatformVerifyPassed
	for i := range req.Commands {
		result := results[i]
		switch result.Outcome {
		case PlatformVerifyPassed:
		case PlatformVerifyFailed:
			return PlatformVerifyFailed
		case PlatformVerifyUntested:
			outcome = PlatformVerifyUntested
		default:
			return ""
		}
		facts := make(map[PlatformVerifyGoCase]string, len(result.GoCases))
		for _, fact := range result.GoCases {
			facts[PlatformVerifyGoCase{Package: fact.Package, Test: fact.Test}] = fact.Outcome
		}
		for _, want := range req.Commands[i].Required {
			switch facts[want] {
			case PlatformVerifyPassed:
			case PlatformVerifyFailed:
				return PlatformVerifyFailed
			default:
				outcome = PlatformVerifyUntested
			}
		}
		if result.GoCasesIncomplete != "" && outcome == PlatformVerifyPassed {
			outcome = PlatformVerifyUntested
		}
	}
	return outcome
}

// PlatformVerifyNormalizeResults returns a copy of the command results where
// every requested command carries exactly one fact per required case: facts
// the receipt reported are kept as-is (matched by exact package path and
// full test name), absent ones are appended as untested with the bounded
// PlatformVerifyCaseEvidenceIncomplete cause, and facts that name no
// required case are dropped because they cannot participate in the
// acceptance of this request. Known execution facts — outcome, window, exit
// code, cause — are never altered, so a Server can persist the normalized
// form as a terminal non-pass without discarding what an old or partial
// receipt actually reported. The result is deterministic, so an exact replay
// of the same receipt normalizes to an equal record. Results that do not
// account for every requested command return nil: callers validate identity
// first and fail closed.
func PlatformVerifyNormalizeResults(req PlatformVerifyRequest, results []PlatformVerifyCommandResult) []PlatformVerifyCommandResult {
	if len(results) != len(req.Commands) {
		return nil
	}
	normalized := make([]PlatformVerifyCommandResult, len(results))
	for i := range results {
		result := results[i]
		result.GoCases = nil
		required := req.Commands[i].Required
		if len(required) > 0 {
			result.GoCases = make([]PlatformVerifyGoCaseResult, 0, len(required))
			reported := make(map[PlatformVerifyGoCase]bool, len(required))
			for _, fact := range results[i].GoCases {
				key := PlatformVerifyGoCase{Package: fact.Package, Test: fact.Test}
				if reported[key] {
					continue
				}
				isRequired := false
				for _, want := range req.Commands[i].Required {
					if want == key {
						isRequired = true
						break
					}
				}
				if !isRequired {
					continue
				}
				reported[key] = true
				result.GoCases = append(result.GoCases, fact)
			}
			for _, want := range required {
				if reported[want] {
					continue
				}
				result.GoCases = append(result.GoCases, PlatformVerifyGoCaseResult{
					Package: want.Package,
					Test:    want.Test,
					Outcome: PlatformVerifyUntested,
					Cause:   PlatformVerifyCaseNoFactCause,
				})
			}
		}
		normalized[i] = result
	}
	return normalized
}
