package protocol

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// PlatformVerifyCommandResult records what actually happened for one
// requested command. An untested command did not start (no timestamps, no
// exit code) and must name its cause; a passed or failed command must carry
// its real start/end window. A failed command must carry its bounded, redacted
// cause. A summary outcome is never inferred for an unexecuted command.
type PlatformVerifyCommandResult struct {
	Name      string    `json:"name"`
	Argv      []string  `json:"argv"`
	Outcome   string    `json:"outcome"` // passed, failed or untested
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Cause     string    `json:"cause,omitempty"`
	// Tools records the actually selected toolchain facts for this command
	// (#1021): the bounded sanitized target and probed actual versions, the
	// host/managed source and the absolute executable that really launched.
	// Optional evidence: an absent list keeps older receipts byte-compatible.
	Tools []PlatformVerifyToolEvidence `json:"tools,omitempty"`
	// Restore records the real outcome of the one locked dependency restore
	// that ran before this command (#1021). It is separate from the
	// command's own outcome: a restore that ran and failed (or ran and the
	// bound elapsed before the original started) leaves the command untested
	// while the restore's real window and exit stay visible here.
	Restore *PlatformVerifyRestoreEvidence `json:"restore,omitempty"`
	// GoCases records the observed fact for each required Go test case of
	// this command (#1190), matched by exact package import path and full
	// test/subtest name. Optional evidence: an absent list keeps older
	// receipts byte-compatible, but absence never counts as a pass — the
	// acceptance verdict treats a required case without a passed fact as
	// untested. A skipped or zero-matched case is untested with its reason;
	// a genuinely failed case is failed with its bounded cause.
	GoCases []PlatformVerifyGoCaseResult `json:"go_cases,omitempty"`
	// GoCasesIncomplete marks that the case evidence stream for this
	// command was known to be incomplete: corrupt or unparseable lines, a
	// dangling fragment, an exceeded parse bound, or a package whose own
	// terminal event never arrived. It is bounded, single-line and
	// redacted by the producer. Optional evidence: an absent field keeps
	// older receipts byte-compatible. Per-case facts proven before the
	// defect stay as observed — a failed case still fails — but the
	// acceptance verdict treats a command carrying this note as at best
	// untested, so an apparent all-pass over an incomplete stream can
	// never promote a request to passed.
	GoCasesIncomplete string `json:"go_cases_incomplete,omitempty"`
}

// PlatformVerifyMaxTools bounds the per-command selected-tool evidence list
// (one managed family plus any extra caller-proven families).
const PlatformVerifyMaxTools = 8

// PlatformVerifyToolEvidence records one selected toolchain fact as executed
// evidence: the tool family, the chosen target release, the probed actual
// version of the binary that really launched, the companion npm actual when
// applicable, the host/managed source of the selection and the absolute
// entry that actually launches. Strings are bounded, single-line and
// sanitized by the producer; an unverified actual stays empty rather than
// copying the target.
type PlatformVerifyToolEvidence struct {
	Tool    string `json:"tool"`
	Version string `json:"version"`
	Actual  string `json:"actual,omitempty"`
	NPM     string `json:"npm,omitempty"`
	Source  string `json:"source"` // host or managed
	Entry   string `json:"entry"`
}

func (t PlatformVerifyToolEvidence) validate() error {
	if !validPlatformVerifyID(t.Tool) {
		return errors.New("platform verify: invalid tool evidence name")
	}
	if t.Source != "host" && t.Source != "managed" {
		return fmt.Errorf("platform verify: unknown tool evidence source %q", t.Source)
	}
	if !validPlatformVerifyText(t.Version, PlatformVerifyMaxCauseRunes) ||
		(t.Actual != "" && !validPlatformVerifyText(t.Actual, PlatformVerifyMaxCauseRunes)) ||
		(t.NPM != "" && !validPlatformVerifyText(t.NPM, PlatformVerifyMaxCauseRunes)) {
		return errors.New("platform verify: invalid tool evidence version")
	}
	if !validPlatformVerifyText(t.Entry, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid tool evidence entry")
	}
	return nil
}

// PlatformVerifyRestoreEvidence records the real outcome of one locked
// dependency restore that ran in the candidate checkout before the requested
// command. It carries its own execution window and exit so a preparation
// stage that actually started a process stays distinguishable from a command
// that never started, even though the command result itself is untested.
type PlatformVerifyRestoreEvidence struct {
	Argv      []string  `json:"argv"`
	Outcome   string    `json:"outcome"` // passed or failed
	StartedAt time.Time `json:"started_at,omitzero"`
	EndedAt   time.Time `json:"ended_at,omitzero"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Cause     string    `json:"cause,omitempty"`
}

func (r PlatformVerifyRestoreEvidence) Validate() error {
	if err := validatePlatformVerifyArgv(r.Argv); err != nil {
		return err
	}
	switch r.Outcome {
	case PlatformVerifyPassed, PlatformVerifyFailed:
	default:
		return fmt.Errorf("platform verify: unknown restore outcome %q", r.Outcome)
	}
	if r.StartedAt.IsZero() || r.EndedAt.IsZero() || r.EndedAt.Before(r.StartedAt) {
		return errors.New("platform verify: a run restore requires an ordered start/end window")
	}
	if r.Outcome == PlatformVerifyFailed && !validPlatformVerifyText(r.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: a failed restore must name its cause")
	}
	if r.Cause != "" && !validPlatformVerifyText(r.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid restore cause")
	}
	if r.Outcome == PlatformVerifyPassed && r.ExitCode != nil && *r.ExitCode != 0 {
		return errors.New("platform verify: a passed restore cannot carry a non-zero exit code")
	}
	return nil
}

func (c PlatformVerifyCommandResult) Validate() error {
	if !validPlatformVerifyID(c.Name) {
		return errors.New("platform verify: invalid result command name")
	}
	if err := validatePlatformVerifyArgv(c.Argv); err != nil {
		return err
	}
	switch c.Outcome {
	case PlatformVerifyPassed, PlatformVerifyFailed, PlatformVerifyUntested:
	default:
		return fmt.Errorf("platform verify: unknown command outcome %q", c.Outcome)
	}
	if c.Outcome == PlatformVerifyUntested {
		if !c.StartedAt.IsZero() || !c.EndedAt.IsZero() || c.ExitCode != nil {
			return errors.New("platform verify: an untested command records no execution window or exit code")
		}
		if !validPlatformVerifyText(c.Cause, PlatformVerifyMaxCauseRunes) {
			return errors.New("platform verify: an untested command must name its cause")
		}
		return nil
	}
	if c.StartedAt.IsZero() || c.EndedAt.IsZero() || c.EndedAt.Before(c.StartedAt) {
		return errors.New("platform verify: an executed command requires an ordered start/end window")
	}
	if c.Outcome == PlatformVerifyFailed && !validPlatformVerifyText(c.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: a failed command must name its cause")
	}
	if c.Cause != "" && !validPlatformVerifyText(c.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid command cause")
	}
	if c.Outcome == PlatformVerifyPassed && c.ExitCode != nil && *c.ExitCode != 0 {
		return errors.New("platform verify: a passed command cannot carry a non-zero exit code")
	}
	if len(c.Tools) > PlatformVerifyMaxTools {
		return fmt.Errorf("platform verify: more than %d tool evidence entries", PlatformVerifyMaxTools)
	}
	for _, t := range c.Tools {
		if err := t.validate(); err != nil {
			return err
		}
	}
	if c.Restore != nil {
		if err := c.Restore.Validate(); err != nil {
			return err
		}
	}
	if c.GoCasesIncomplete != "" && !validPlatformVerifyText(c.GoCasesIncomplete, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid incomplete case-evidence note")
	}
	caseNames := make([]PlatformVerifyGoCase, 0, len(c.GoCases))
	for _, fact := range c.GoCases {
		if err := fact.Validate(); err != nil {
			return err
		}
		caseNames = append(caseNames, PlatformVerifyGoCase{Package: fact.Package, Test: fact.Test})
	}
	return validatePlatformVerifyGoCaseList(caseNames)
}

// PlatformVerifyPreparationCause is the bounded cause prefix a Runner sets
// on an unexecuted command result when a preparation step (for example the
// dependency restore) actually ran before the requested command and failed.
// The original command still never started, so the result stays untested,
// but the attempt may have had effects: a replay must not treat it as a
// no-side-effect absence.
const PlatformVerifyPreparationCause = "preparation failed before start: "

// PlatformVerifyOutcome derives the overall result from its command results:
// any failed command makes the execution failed; otherwise any untested
// command makes it untested; only every command passed makes it passed.
// Empty or malformed input yields "" so a caller fails closed rather than
// reading an absent result as passed.
func PlatformVerifyOutcome(results []PlatformVerifyCommandResult) string {
	if len(results) == 0 {
		return ""
	}
	outcome := PlatformVerifyPassed
	for _, r := range results {
		switch r.Outcome {
		case PlatformVerifyPassed:
		case PlatformVerifyFailed:
			return PlatformVerifyFailed
		case PlatformVerifyUntested:
			outcome = PlatformVerifyUntested
		default:
			return ""
		}
	}
	return outcome
}

// PlatformVerifyReceipt is the Runner's execution receipt. It is bound to the
// exact request, binding and lease Attempt; Actual is the executing launcher
// process's own runtime platform, not a compile target or a declared label.
// Entry is the bounded entry word that actually launched the commands. The
// result list must account for every requested command exactly once, in
// order, marking unexecuted commands explicitly untested.
type PlatformVerifyReceipt struct {
	RequestID string                        `json:"request_id"`
	Binding   PlatformVerifyBinding         `json:"binding"`
	Attempt   int                           `json:"attempt"`
	Actual    PlatformTarget                `json:"actual"`
	Entry     string                        `json:"entry"`
	Scope     string                        `json:"scope"`
	Outcome   string                        `json:"outcome"` // passed, failed or untested
	StartedAt time.Time                     `json:"started_at,omitzero"`
	EndedAt   time.Time                     `json:"ended_at,omitzero"`
	Commands  []PlatformVerifyCommandResult `json:"commands"`
	Cause     string                        `json:"cause,omitempty"`
	Gaps      []string                      `json:"gaps,omitempty"`
}

func validatePlatformVerifyGaps(gaps []string) error {
	if len(gaps) > PlatformVerifyMaxGaps {
		return fmt.Errorf("platform verify: more than %d gaps", PlatformVerifyMaxGaps)
	}
	for _, gap := range gaps {
		if !validPlatformVerifyText(gap, PlatformVerifyMaxGapRunes) {
			return errors.New("platform verify: invalid gap description")
		}
	}
	return nil
}

func (r PlatformVerifyReceipt) Validate() error {
	if !validPlatformVerifyID(r.RequestID) {
		return errors.New("platform verify: invalid receipt request id")
	}
	if err := r.Binding.Validate(); err != nil {
		return err
	}
	if r.Attempt < 1 {
		return errors.New("platform verify: receipt attempt must be positive")
	}
	if err := r.Actual.validateComplete(); err != nil {
		return err
	}
	if !validPlatformVerifyID(r.Entry) {
		return errors.New("platform verify: receipt requires an execution entry word")
	}
	if !validPlatformVerifyText(r.Scope, PlatformVerifyMaxScopeRunes) {
		return errors.New("platform verify: receipt scope must be non-empty bounded text")
	}
	switch r.Outcome {
	case PlatformVerifyPassed, PlatformVerifyFailed, PlatformVerifyUntested:
	default:
		return fmt.Errorf("platform verify: unknown receipt outcome %q", r.Outcome)
	}
	if len(r.Commands) == 0 || len(r.Commands) > PlatformVerifyMaxCommands {
		return errors.New("platform verify: receipt requires bounded command results")
	}
	seen := make(map[string]bool, len(r.Commands))
	ranAny := false
	for _, c := range r.Commands {
		if err := c.Validate(); err != nil {
			return err
		}
		if seen[c.Name] {
			return fmt.Errorf("platform verify: duplicate result command name %q", c.Name)
		}
		seen[c.Name] = true
		if c.Outcome != PlatformVerifyUntested {
			ranAny = true
		}
	}
	if outcome := PlatformVerifyOutcome(r.Commands); outcome != r.Outcome {
		return fmt.Errorf("platform verify: receipt outcome %q disagrees with command results %q", r.Outcome, outcome)
	}
	if ranAny {
		if r.StartedAt.IsZero() || r.EndedAt.IsZero() || r.EndedAt.Before(r.StartedAt) {
			return errors.New("platform verify: receipt with executed commands requires an ordered start/end window")
		}
	} else if !r.StartedAt.IsZero() || !r.EndedAt.IsZero() {
		return errors.New("platform verify: an all-untested receipt records no execution window")
	}
	if r.Outcome != PlatformVerifyPassed {
		if !validPlatformVerifyText(r.Cause, PlatformVerifyMaxCauseRunes) {
			return errors.New("platform verify: a non-passing receipt must name its cause")
		}
	} else if r.Cause != "" && !validPlatformVerifyText(r.Cause, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid receipt cause")
	}
	return validatePlatformVerifyGaps(r.Gaps)
}

// ValidateFor checks that this receipt answers exactly req under its active
// lease generation attempt: same request, binding, scope, target platform,
// and the exact requested commands/argv in order. A mismatch is stale or
// conflicting and must never be accepted as current evidence.
func (r PlatformVerifyReceipt) ValidateFor(req PlatformVerifyRequest, activeAttempt int) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return err
	}
	if activeAttempt < 1 {
		return errors.New("platform verify: no active verification attempt")
	}
	if r.RequestID != req.RequestID {
		return errors.New("platform verify: receipt names another request")
	}
	if r.Binding != req.Binding {
		return errors.New("platform verify: receipt binding differs from the request")
	}
	if r.Attempt != activeAttempt {
		return errors.New("platform verify: receipt does not answer the active attempt")
	}
	if r.Scope != req.Scope {
		return errors.New("platform verify: receipt scope differs from the requested scope")
	}
	if !req.Target.Matches(r.Actual.HostOS, r.Actual.HostArch) {
		return errors.New("platform verify: receipt platform does not match the requested target")
	}
	if len(r.Commands) != len(req.Commands) {
		return errors.New("platform verify: receipt must account for every requested command")
	}
	for i, want := range req.Commands {
		got := r.Commands[i]
		if got.Name != want.Name || !slices.Equal(got.Argv, want.Argv) {
			return fmt.Errorf("platform verify: receipt command %d does not match the requested command", i)
		}
		// Case facts must name required cases of this exact command. A fact
		// for anything else cannot participate in this request's acceptance
		// and is a conflict, not silent extra evidence.
		for _, fact := range got.GoCases {
			key := PlatformVerifyGoCase{Package: fact.Package, Test: fact.Test}
			if !slices.Contains(want.Required, key) {
				return fmt.Errorf("platform verify: case fact %s %s is not required by command %q", fact.Package, fact.Test, want.Name)
			}
		}
	}
	return nil
}

func sameIntPointer(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (c PlatformVerifyCommandResult) Equal(o PlatformVerifyCommandResult) bool {
	return c.Name == o.Name && slices.Equal(c.Argv, o.Argv) && c.Outcome == o.Outcome &&
		c.StartedAt.Equal(o.StartedAt) && c.EndedAt.Equal(o.EndedAt) &&
		sameIntPointer(c.ExitCode, o.ExitCode) && c.Cause == o.Cause &&
		slices.Equal(c.Tools, o.Tools) && restoreEvidenceEqual(c.Restore, o.Restore) &&
		c.GoCasesIncomplete == o.GoCasesIncomplete &&
		slices.Equal(c.GoCases, o.GoCases)
}

func restoreEvidenceEqual(a, b *PlatformVerifyRestoreEvidence) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(a.Argv, b.Argv) && a.Outcome == b.Outcome &&
		a.StartedAt.Equal(b.StartedAt) && a.EndedAt.Equal(b.EndedAt) &&
		sameIntPointer(a.ExitCode, b.ExitCode) && a.Cause == b.Cause
}

// Equal recognizes an exact replay of one receipt. Any difference is not a
// duplicate and must not replace the accepted evidence.
func (r PlatformVerifyReceipt) Equal(o PlatformVerifyReceipt) bool {
	if r.RequestID != o.RequestID || r.Binding != o.Binding || r.Attempt != o.Attempt ||
		r.Actual != o.Actual || r.Entry != o.Entry || r.Scope != o.Scope || r.Outcome != o.Outcome ||
		!r.StartedAt.Equal(o.StartedAt) || !r.EndedAt.Equal(o.EndedAt) ||
		r.Cause != o.Cause || !slices.Equal(r.Gaps, o.Gaps) || len(r.Commands) != len(o.Commands) {
		return false
	}
	for i := range r.Commands {
		if !r.Commands[i].Equal(o.Commands[i]) {
			return false
		}
	}
	return true
}
