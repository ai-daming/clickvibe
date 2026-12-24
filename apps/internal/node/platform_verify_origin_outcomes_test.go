package node

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// platformVerifyCommandResult builds one executed (or untested) command
// result for a receipt fixture.
func platformVerifyCommandResult(req p.PlatformVerifyRequest, name, outcome, cause string) p.PlatformVerifyCommandResult {
	result := p.PlatformVerifyCommandResult{Name: name, Outcome: outcome, Cause: cause}
	for _, c := range req.Commands {
		if c.Name == name {
			result.Argv = c.Argv
			break
		}
	}
	if outcome != p.PlatformVerifyUntested {
		start := time.Now().Add(-time.Minute)
		result.StartedAt, result.EndedAt = start, start.Add(10*time.Second)
		if outcome == p.PlatformVerifyFailed {
			exit := 1
			result.ExitCode = &exit
		}
	}
	return result
}

// platformVerifyReceiptFor builds a valid receipt answering req with the
// per-command outcomes, so a status built on it passes protocol validation.
func platformVerifyReceiptFor(t *testing.T, req p.PlatformVerifyRequest, attempt int, outcomes map[string]string) p.PlatformVerifyReceipt {
	t.Helper()
	now := time.Now()
	receipt := p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   attempt,
		Actual:    p.PlatformTarget{HostOS: req.Target.HostOS, HostArch: "arm64"},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		StartedAt: now.Add(-time.Minute),
		EndedAt:   now,
	}
	for _, c := range req.Commands {
		receipt.Commands = append(receipt.Commands,
			platformVerifyCommandResult(req, c.Name, outcomes[c.Name], "fixture cause"))
	}
	receipt.Outcome = p.PlatformVerifyOutcome(receipt.Commands)
	if receipt.Outcome != p.PlatformVerifyPassed {
		receipt.Cause = "fixture receipt cause"
	}
	if err := receipt.ValidateFor(req, attempt); err != nil {
		t.Fatalf("fixture receipt invalid: %v", err)
	}
	return receipt
}

// TestQueryPlatformVerifyDistinguishableOutcomes pins the wire passthrough the
// Team's judgment depends on: no matching Runner, a real execution failure, an
// interrupted receipt still under lease, an explicitly unverified partial
// receipt and a stale historical result each come back through the client with
// their discriminating facts intact, so the caller can never read one as
// another or reuse a late result as current evidence.
func TestQueryPlatformVerifyDistinguishableOutcomes(t *testing.T) {
	token := "platform-verify-token"
	claim := strings.Repeat("56", 24)
	now := time.Now()

	cases := []struct {
		name   string
		status func(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus
		check  func(t *testing.T, got p.PlatformVerifyStatus)
	}{
		{
			name: "no matching runner",
			status: func(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
				t.Helper()
				st := p.PlatformVerifyStatus{
					Request:    req,
					State:      p.PlatformVerifyUntested,
					Deadline:   now.Add(-time.Minute),
					Reason:     p.PlatformVerifyReasonNoMatchingRunner,
					Untested:   []string{"build", "vet"},
					Applicable: true,
					UpdatedAt:  now,
				}
				if err := st.Validate(); err != nil {
					t.Fatalf("status invalid: %v", err)
				}
				return st
			},
			check: func(t *testing.T, got p.PlatformVerifyStatus) {
				t.Helper()
				if got.State != p.PlatformVerifyUntested || got.Reason != p.PlatformVerifyReasonNoMatchingRunner {
					t.Fatalf("no-runner status = state %s reason %q", got.State, got.Reason)
				}
				if got.Receipt != nil || len(got.Untested) != 2 {
					t.Fatalf("no-runner status must keep every command untested: %+v", got)
				}
			},
		},
		{
			name: "execution failure",
			status: func(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
				t.Helper()
				receipt := platformVerifyReceiptFor(t, req, 1, map[string]string{
					"build": p.PlatformVerifyPassed,
					"vet":   p.PlatformVerifyFailed,
				})
				st := p.PlatformVerifyStatus{
					Request:    req,
					State:      p.PlatformVerifyFailed,
					Deadline:   now.Add(time.Minute),
					Attempt:    1,
					Receipt:    &receipt,
					Applicable: true,
					UpdatedAt:  now,
				}
				if err := st.Validate(); err != nil {
					t.Fatalf("status invalid: %v", err)
				}
				return st
			},
			check: func(t *testing.T, got p.PlatformVerifyStatus) {
				t.Helper()
				if got.State != p.PlatformVerifyFailed || got.Receipt == nil {
					t.Fatalf("failure status = %+v", got)
				}
				if got.Receipt.Outcome != p.PlatformVerifyFailed || got.Receipt.Commands[1].ExitCode == nil {
					t.Fatalf("failure receipt = %+v", got.Receipt)
				}
				if len(got.Untested) != 0 {
					t.Fatalf("failure status cannot carry untested items: %+v", got)
				}
			},
		},
		{
			name: "interrupted receipt still under lease",
			status: func(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
				t.Helper()
				until := now.Add(time.Minute)
				st := p.PlatformVerifyStatus{
					Request:    req,
					State:      p.PlatformVerifyClaimed,
					Deadline:   now.Add(5 * time.Minute),
					Attempt:    2,
					LeaseUntil: &until,
					Applicable: true,
					UpdatedAt:  now,
				}
				if err := st.Validate(); err != nil {
					t.Fatalf("status invalid: %v", err)
				}
				return st
			},
			check: func(t *testing.T, got p.PlatformVerifyStatus) {
				t.Helper()
				if got.State != p.PlatformVerifyClaimed || got.Attempt != 2 || got.LeaseUntil == nil {
					t.Fatalf("claimed status = %+v", got)
				}
				if got.Receipt != nil || got.Reason != "" {
					t.Fatalf("claimed status carries no conclusion yet: %+v", got)
				}
			},
		},
		{
			name: "unverified partial receipt",
			status: func(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
				t.Helper()
				receipt := platformVerifyReceiptFor(t, req, 1, map[string]string{
					"build": p.PlatformVerifyPassed,
					"vet":   p.PlatformVerifyUntested,
				})
				st := p.PlatformVerifyStatus{
					Request:    req,
					State:      p.PlatformVerifyUntested,
					Deadline:   now,
					Attempt:    1,
					Receipt:    &receipt,
					Untested:   []string{"vet"},
					Applicable: true,
					UpdatedAt:  now,
				}
				if err := st.Validate(); err != nil {
					t.Fatalf("status invalid: %v", err)
				}
				return st
			},
			check: func(t *testing.T, got p.PlatformVerifyStatus) {
				t.Helper()
				if got.State != p.PlatformVerifyUntested || got.Receipt == nil {
					t.Fatalf("partial status = %+v", got)
				}
				if len(got.Untested) != 1 || got.Untested[0] != "vet" {
					t.Fatalf("partial status must name the unverified command: %+v", got)
				}
			},
		},
		{
			name: "stale result is historical only",
			status: func(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
				t.Helper()
				receipt := platformVerifyReceiptFor(t, req, 1, map[string]string{
					"build": p.PlatformVerifyPassed,
					"vet":   p.PlatformVerifyPassed,
				})
				st := p.PlatformVerifyStatus{
					Request:     req,
					State:       p.PlatformVerifyPassed,
					Deadline:    now.Add(-2 * time.Minute),
					Attempt:     1,
					Receipt:     &receipt,
					Applicable:  false,
					StaleReason: p.PlatformVerifyStaleCandidate,
					UpdatedAt:   now,
				}
				if err := st.Validate(); err != nil {
					t.Fatalf("status invalid: %v", err)
				}
				return st
			},
			check: func(t *testing.T, got p.PlatformVerifyStatus) {
				t.Helper()
				if got.State != p.PlatformVerifyPassed || got.Applicable || got.StaleReason != p.PlatformVerifyStaleCandidate {
					t.Fatalf("stale status = applicable %t stale %q state %s", got.Applicable, got.StaleReason, got.State)
				}
				if got.Receipt == nil {
					t.Fatalf("historical receipt must stay readable: %+v", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			binding := platformVerifySyntheticBinding(t, "689", p.RunSession(claim))
			req := platformVerifyTestRequest(t, binding, "req-"+strings.ReplaceAll(tc.name, " ", "-"))
			want := tc.status(t, req)
			pv := &platformVerifyRoutes{}
			srv := pv.newServer(t, token, claim, want)
			defer srv.Close()
			c := NewClient(srv.URL, token, claim, t.TempDir())
			got, err := c.QueryPlatformVerify(t.Context(), p.PlatformVerifyQuery{RequestID: req.RequestID})
			if err != nil {
				t.Fatalf("QueryPlatformVerify: %v", err)
			}
			if got.Request.RequestID != req.RequestID {
				t.Fatalf("status request id = %q", got.Request.RequestID)
			}
			tc.check(t, got)
			// The same shape must survive a request replay too, so a retry
			// after an unknown outcome can never flatten it either.
			pv.mu.Lock()
			pv.failNext = 1
			pv.mu.Unlock()
			replayed, err := c.RequestPlatformVerify(t.Context(), req)
			if err != nil {
				t.Fatalf("RequestPlatformVerify replay: %v", err)
			}
			tc.check(t, replayed)
		})
	}
}
