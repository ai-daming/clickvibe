package protocol

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// PlatformVerifyStatus is the authoritative view returned to the original
// Team for one request. Applicable is false with StaleReason once the binding
// no longer matches the current claim/candidate/baseline/requirement; the
// historical result stays readable but must not be used as current evidence.
// Untested names every command without an accepted passed/failed result, so a
// missing environment or interrupted execution stays explicit.
type PlatformVerifyStatus struct {
	Request     PlatformVerifyRequest  `json:"request"`
	State       string                 `json:"state"`
	Deadline    time.Time              `json:"deadline,omitzero"`
	Attempt     int                    `json:"attempt,omitempty"`
	LeaseUntil  *time.Time             `json:"lease_until,omitempty"`
	Receipt     *PlatformVerifyReceipt `json:"receipt,omitempty"`
	Untested    []string               `json:"untested,omitempty"`
	Reason      string                 `json:"reason,omitempty"`
	Applicable  bool                   `json:"applicable"`
	StaleReason string                 `json:"stale_reason,omitempty"`
	UpdatedAt   time.Time              `json:"updated_at,omitzero"`
}

func platformVerifyUntestedNames(commands []PlatformVerifyCommandResult) []string {
	var names []string
	for _, c := range commands {
		if c.Outcome == PlatformVerifyUntested {
			names = append(names, c.Name)
		}
	}
	return names
}

func platformVerifyAllNames(commands []PlatformVerifyCommand) []string {
	names := make([]string, len(commands))
	for i, c := range commands {
		names[i] = c.Name
	}
	return names
}

func (s PlatformVerifyStatus) Validate() error {
	if err := s.Request.Validate(); err != nil {
		return err
	}
	switch s.State {
	case PlatformVerifyPending, PlatformVerifyClaimed, PlatformVerifyPassed, PlatformVerifyFailed, PlatformVerifyUntested:
	default:
		return fmt.Errorf("platform verify: unknown status state %q", s.State)
	}
	if s.Deadline.IsZero() {
		return errors.New("platform verify: status requires a deadline")
	}
	if s.Applicable {
		if s.StaleReason != "" {
			return errors.New("platform verify: applicable status cannot carry a stale reason")
		}
	} else if !validPlatformVerifyID(s.StaleReason) {
		return errors.New("platform verify: non-applicable status requires a stale reason")
	}
	if s.Reason != "" && !validPlatformVerifyText(s.Reason, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid status reason")
	}
	validNames := map[string]bool{}
	for _, c := range s.Request.Commands {
		validNames[c.Name] = true
	}
	for _, name := range s.Untested {
		if !validNames[name] {
			return fmt.Errorf("platform verify: untested item %q is not a requested command", name)
		}
	}
	switch s.State {
	case PlatformVerifyPending:
		if s.Receipt != nil || s.LeaseUntil != nil || len(s.Untested) != 0 {
			return errors.New("platform verify: pending status carries no receipt, lease or untested result")
		}
	case PlatformVerifyClaimed:
		if s.Receipt != nil || s.Attempt < 1 || s.LeaseUntil == nil || s.LeaseUntil.IsZero() || len(s.Untested) != 0 {
			return errors.New("platform verify: claimed status requires an attempt and lease expiry, without a result")
		}
	case PlatformVerifyPassed, PlatformVerifyFailed:
		if s.Receipt == nil || s.LeaseUntil != nil {
			return errors.New("platform verify: terminal result requires a receipt and no active lease")
		}
		if s.Attempt != s.Receipt.Attempt {
			return errors.New("platform verify: status attempt differs from its receipt")
		}
		// The state is the effective acceptance, not the command execution
		// outcome: required Go cases without a passed fact keep the status at
		// failed or untested even when every command exited zero (#1190).
		if effective := PlatformVerifyEffectiveOutcome(s.Request, s.Receipt.Commands); effective != s.State {
			return fmt.Errorf("platform verify: status state %q differs from the effective acceptance %q", s.State, effective)
		}
		if err := s.Receipt.ValidateFor(s.Request, s.Attempt); err != nil {
			return err
		}
		if !slices.Equal(s.Untested, platformVerifyUntestedNames(s.Receipt.Commands)) {
			return errors.New("platform verify: untested commands must match the receipt")
		}
		if s.State == PlatformVerifyPassed && len(s.Untested) != 0 {
			return errors.New("platform verify: a passed status cannot contain untested commands")
		}
	case PlatformVerifyUntested:
		if s.LeaseUntil != nil {
			return errors.New("platform verify: untested status has no active lease")
		}
		if s.Receipt != nil {
			if s.Attempt != s.Receipt.Attempt {
				return errors.New("platform verify: untested status receipt attempt mismatch")
			}
			if effective := PlatformVerifyEffectiveOutcome(s.Request, s.Receipt.Commands); effective != PlatformVerifyUntested {
				return fmt.Errorf("platform verify: untested status receipt is effectively %q", effective)
			}
			if err := s.Receipt.ValidateFor(s.Request, s.Attempt); err != nil {
				return err
			}
			if !slices.Equal(s.Untested, platformVerifyUntestedNames(s.Receipt.Commands)) {
				return errors.New("platform verify: untested commands must match the receipt")
			}
		} else {
			if !validPlatformVerifyText(s.Reason, PlatformVerifyMaxCauseRunes) {
				return errors.New("platform verify: untested status must state why no result exists")
			}
			if !slices.Equal(s.Untested, platformVerifyAllNames(s.Request.Commands)) {
				return errors.New("platform verify: untested status must list every requested command")
			}
		}
	}
	return nil
}

// PlatformVerifyReceiptAck is the receipt endpoint's answer. Accepted and
// duplicate carry the resulting status; stale and conflict keep the current
// status untouched and explain why the receipt was not applied.
type PlatformVerifyReceiptAck struct {
	Outcome string               `json:"outcome"`
	Reason  string               `json:"reason,omitempty"`
	Status  PlatformVerifyStatus `json:"status"`
}

func (a PlatformVerifyReceiptAck) Validate() error {
	switch a.Outcome {
	case PlatformVerifyReceiptAccepted, PlatformVerifyReceiptDuplicate, PlatformVerifyReceiptStale, PlatformVerifyReceiptConflict:
	default:
		return fmt.Errorf("platform verify: unknown receipt acknowledgement %q", a.Outcome)
	}
	if a.Reason != "" && !validPlatformVerifyText(a.Reason, PlatformVerifyMaxCauseRunes) {
		return errors.New("platform verify: invalid acknowledgement reason")
	}
	if (a.Outcome == PlatformVerifyReceiptStale || a.Outcome == PlatformVerifyReceiptConflict) &&
		strings.TrimSpace(a.Reason) == "" {
		return errors.New("platform verify: rejected receipt requires a reason")
	}
	return a.Status.Validate()
}
