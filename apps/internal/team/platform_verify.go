package team

// Origin-Team side of the cross-platform verification contract (#828).
//
// cv_platform_verify lets the Lead ask an authorized idle Runner that
// actually runs a missing target platform to re-run named acceptance
// commands on the exact uploaded candidate this Team already holds. The
// capability hangs off one optional seam asserted on the raw sink — exactly
// like the ProgressSaver seam — so an older Server or Runner without it
// degrades to an explicit "platform re-verify unavailable" and an ordinary
// single-platform delivery never depends on it. The request binds the
// claim's current candidate head, baseline, requirement digest and session,
// so a changed candidate, baseline or requirement makes an earlier result
// explicitly non-applicable instead of silently reused.
//
// This step delivers the seam, the tool and its bounded wait; the
// classified outcome feeds the shared EvidenceJournal and the Reviewer
// handoff in platform_verify_evidence.go.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// PlatformVerifyOrigin is the optional origin-Team half of the #828 wire
// contract: exactly the method set the Runner-side client exposes, so the
// concrete *node.Client satisfies the seam structurally and team tests run
// against a fake (platform_verify_test.go) instead of a real Runner or
// Server. The signatures must stay identical to the client's methods in
// apps/internal/node/platform_verify_origin.go.
type PlatformVerifyOrigin interface {
	// PlatformVerifyBinding pins the claim's Server-confirmed uploaded
	// progress for head/base into a wire binding for this Job.
	PlatformVerifyBinding(ctx context.Context, job protocol.Job, head, base string) (protocol.PlatformVerifyBinding, error)
	// RequestPlatformVerify posts one bounded verification request under the
	// original claim; RequestID is the idempotency key.
	RequestPlatformVerify(ctx context.Context, req protocol.PlatformVerifyRequest) (protocol.PlatformVerifyStatus, error)
	// QueryPlatformVerify reads the current status of an earlier request.
	QueryPlatformVerify(ctx context.Context, q protocol.PlatformVerifyQuery) (protocol.PlatformVerifyStatus, error)
}

// platformVerifyUnsupportedText is the fixed phrase the Runner-side client
// wraps its not-supported sentinel with (an older Server answering 404). The
// team package cannot depend on the node package for errors.Is without
// taking a real-Runner dependency into its tests, so the degradation matches
// this exact phrase; moving that sentinel into the protocol package later
// turns the match into errors.Is without changing this call site's contract.
const platformVerifyUnsupportedText = "not supported by this Server"

func platformVerifyUnsupported(err error) bool {
	return err != nil && strings.Contains(err.Error(), platformVerifyUnsupportedText)
}

// Bounded waits for the tool. The request's own WaitDuration stays the
// authority on the Server; these bound only what one Lead turn spends.
var (
	platformVerifyBindWait = 30 * time.Second // confirmed-progress binding window
	platformVerifyPoll     = 5 * time.Second  // status query interval
	platformVerifyWaitCap  time.Duration      // positive: shortens the tool's synchronous wait (tests)
)

// platformVerifyCandidate returns the exact uploaded-candidate head and
// baseline whose progress save this claim last requested (or claimed at
// startup): the pair a verification request binds. An empty head means no
// uploaded candidate exists to verify.
func (t *team) platformVerifyCandidate() (string, string) {
	t.progressMu.Lock()
	defer t.progressMu.Unlock()
	return t.pvHead, t.pvBase
}

// platformVerifyRequestID derives the request's idempotency key from every
// fact being verified, so re-invoking the tool with unchanged arguments
// replays the same request — the Server's late/duplicate receipt isolation
// keys on it — while any changed fact names a fresh request.
func platformVerifyRequestID(req protocol.PlatformVerifyRequest) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00", req.Binding.Project, req.Binding.Issue,
		req.Binding.Head, req.Binding.Base, req.Binding.ProgressVersion)
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", req.Target.HostOS, req.Target.HostArch, req.Scope)
	for _, c := range req.Commands {
		fmt.Fprintf(h, "%s\x00%s\x00", c.Name, strings.Join(c.Argv, "\x00"))
		// #1190: the required-case spec is part of the request identity, in the
		// exact order declared. A command without required cases appends
		// nothing, so a legacy request (no cases anywhere) derives exactly the
		// same identity it did before the field existed.
		for _, gc := range c.Required {
			fmt.Fprintf(h, "%s\x00%s\x00", gc.Package, gc.Test)
		}
	}
	return "pv-" + hex.EncodeToString(h.Sum(nil)[:8])
}

// platformVerifyTerminal reports whether a status carries an outcome the
// current wait cannot improve on.
func platformVerifyTerminal(state string) bool {
	switch state {
	case protocol.PlatformVerifyPassed, protocol.PlatformVerifyFailed, protocol.PlatformVerifyUntested:
		return true
	}
	return false
}

// invokePlatformVerify runs the Lead's cv_platform_verify: bind the claim's
// current uploaded candidate, post one bounded cross-platform verification
// request and wait — inside the request's own bound — for the outcome. Every
// verification outcome is a normal result naming its evidence — untested (no
// match or no candidate), running, passed, failed, unknown (interrupted
// echo) or unavailable (a legacy end without the capability) — and only a
// misuse of the tool itself is an error.
func (s *toolSession) invokePlatformVerify(args json.RawMessage) (string, error) {
	var in struct {
		GOOS     string        `json:"goos"`
		GOARCH   string        `json:"goarch"`
		Commands [][]string    `json:"commands"`
		GoCases  []pvGoCaseArg `json:"go_cases"`
		Scope    string        `json:"scope"`
	}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return "", fmt.Errorf("tool arguments: %w", err)
	}
	if in.GOOS == "" || strings.TrimSpace(in.Scope) == "" {
		return "", errors.New("platform verify: goos and scope are required")
	}
	if len(in.Commands) == 0 {
		return "", errors.New("platform verify: at least one acceptance command is required")
	}
	target := protocol.PlatformTarget{HostOS: in.GOOS, HostArch: in.GOARCH}
	commands := make([]protocol.PlatformVerifyCommand, len(in.Commands))
	for i, argv := range in.Commands {
		commands[i] = protocol.PlatformVerifyCommand{Name: fmt.Sprintf("cmd%d", i+1), Argv: argv}
	}
	// #1190: explicit required Go test cases, each bound to one requested
	// command by 1-based index or generated name. The argv vectors keep their
	// old shape; go_cases is purely additive and the declaration is exact —
	// package import path plus full test/subtest name, no pattern, no
	// implicit parsing of the scope prose.
	required := make([][]protocol.PlatformVerifyGoCase, len(commands))
	for _, gc := range in.GoCases {
		idx, err := pvCommandIndex(gc.Command, commands)
		if err != nil {
			return "", err
		}
		decl := protocol.PlatformVerifyGoCase{Package: gc.Package, Test: gc.Test}
		if err := decl.Validate(); err != nil {
			return "", fmt.Errorf("platform verify: go_cases entry for %s: %w", commands[idx].Name, err)
		}
		for _, prev := range required[idx] {
			if prev == decl {
				return "", fmt.Errorf("platform verify: duplicate required case %s %s on %s", decl.Package, decl.Test, commands[idx].Name)
			}
		}
		required[idx] = append(required[idx], decl)
	}
	for i := range commands {
		commands[i].Required = required[i]
	}
	if err := target.Validate(); err != nil {
		return "", err
	}
	for _, c := range commands {
		if err := c.Validate(); err != nil {
			return "", err
		}
	}
	// The acceptance argv is the only material this Team hands the executing
	// Runner — no environment, token or claim travels with the request. An
	// argument that already carries something the project classifies as a
	// credential is refused here instead of shipped to another machine.
	for _, c := range commands {
		for _, a := range c.Argv {
			if redactSecrets(a) != a {
				return "", fmt.Errorf("platform verify: command %s carries sensitive credential material; restate it without credentials", c.Name)
			}
		}
	}
	t := s.team
	startedAt := time.Now()
	// Every classified outcome — passed, failed, untested, unknown or the
	// unavailable degradation — lands once in the shared EvidenceJournal and
	// once in the Reviewer handoff window before the tool text returns;
	// finish records fail-open and returns the text unchanged.
	finish := func(outcome, cause string, req *protocol.PlatformVerifyRequest, st *protocol.PlatformVerifyStatus, text string) string {
		s.platformVerifyEvidence(outcome, cause, startedAt, req, st, text)
		return text
	}
	// The seam is asserted once at run start, before any member session can
	// run, so the read needs no lock.
	if t.platformVerify == nil {
		return finish(pvOutcomeUnavailable, "the execution channel does not expose the platform re-verify capability", nil, nil,
			platformVerifyUnavailableResult("this Runner's execution channel does not expose the capability")), nil
	}
	head, base := t.platformVerifyCandidate()
	if head == "" {
		return finish(pvOutcomeUntested, "this claim holds no uploaded candidate progress to bind", nil, nil,
			"Platform verify untested: this claim holds no uploaded candidate progress to bind. Integrate work first; nothing was requested."), nil
	}
	bctx, bcancel := context.WithTimeout(s.ctx, platformVerifyBindWait)
	binding, err := t.platformVerify.PlatformVerifyBinding(bctx, t.job, head, base)
	bcancel()
	if err != nil {
		if platformVerifyUnsupported(err) {
			return finish(pvOutcomeUnavailable, err.Error(), nil, nil, platformVerifyUnavailableResult(protocol.Diagnostic(err.Error()))), nil
		}
		text := fmt.Sprintf("Platform verify untested: the current candidate %s could not be bound to a request: %s. Nothing was requested.",
			short(head), oneLine(protocol.Diagnostic(err.Error())))
		return finish(pvOutcomeUntested, err.Error(), nil, nil, text), nil
	}
	request := protocol.PlatformVerifyRequest{Binding: binding, Target: target, Scope: in.Scope, Commands: commands}
	request.RequestID = platformVerifyRequestID(request)
	if err := request.Validate(); err != nil {
		return "", err
	}
	status, err := t.platformVerify.RequestPlatformVerify(s.ctx, request)
	if err != nil {
		if platformVerifyUnsupported(err) {
			return finish(pvOutcomeUnavailable, err.Error(), &request, nil, platformVerifyUnavailableResult(protocol.Diagnostic(err.Error()))), nil
		}
		// A non-definitive write leaves the request's fate unknown: it may
		// have landed, and a matching Runner may already be executing it.
		// Reconcile once through a bounded query before reporting an
		// unknown echo.
		qctx, qcancel := context.WithTimeout(s.ctx, platformVerifyBindWait)
		status, err = t.platformVerify.QueryPlatformVerify(qctx, protocol.PlatformVerifyQuery{RequestID: request.RequestID})
		qcancel()
		if err != nil {
			if platformVerifyUnsupported(err) {
				return finish(pvOutcomeUnavailable, err.Error(), &request, nil, platformVerifyUnavailableResult(protocol.Diagnostic(err.Error()))), nil
			}
			return finish(pvOutcomeUnknown, err.Error(), &request, nil, platformVerifyUnknownResult(request, status, err)), nil
		}
	}
	// Bounded wait for a terminal outcome. The request's own WaitDuration is
	// the ceiling; the test-only cap shortens it without touching the wire.
	wait := request.WaitDuration()
	if platformVerifyWaitCap > 0 && platformVerifyWaitCap < wait {
		wait = platformVerifyWaitCap
	}
	deadline := time.Now().Add(wait)
	var queryErr error
	for !platformVerifyTerminal(status.State) {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		interval := platformVerifyPoll
		if interval > left {
			interval = left
		}
		timer := time.NewTimer(interval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return finish(pvOutcomeUnknown, s.ctx.Err().Error(), &request, nil, platformVerifyUnknownResult(request, status, s.ctx.Err())), nil
		case <-timer.C:
		}
		qctx, qcancel := context.WithTimeout(s.ctx, 3*platformVerifyPoll)
		st, qerr := t.platformVerify.QueryPlatformVerify(qctx, protocol.PlatformVerifyQuery{RequestID: request.RequestID})
		qcancel()
		if qerr != nil {
			if platformVerifyUnsupported(qerr) {
				return finish(pvOutcomeUnavailable, qerr.Error(), &request, nil, platformVerifyUnavailableResult(protocol.Diagnostic(qerr.Error()))), nil
			}
			// One broken query is not a verdict: the wait bound, not the
			// echo, ends this and the last known status stays named.
			queryErr = qerr
			continue
		}
		status, queryErr = st, nil
	}
	if queryErr != nil {
		return finish(pvOutcomeUnknown, queryErr.Error(), &request, nil, platformVerifyUnknownResult(request, status, queryErr)), nil
	}
	return finish(pvOutcomeForState(status.State), statusCause(status), &request, &status, bound(platformVerifyReport(request, status))), nil
}

// statusCause names the bounded diagnostic a terminal status carries: the
// classification reason when the item stayed untested, otherwise the
// receipt's cause.
// pvGoCaseArg is one Lead-declared required Go test case in the tool
// arguments (#1190). Command binds it to a requested command by 1-based
// index or generated name; the declaration itself is the exact package
// import path plus the full test/subtest name.
type pvGoCaseArg struct {
	Command any    `json:"command"`
	Package string `json:"package"`
	Test    string `json:"test"`
}

// pvCommandIndex resolves a go_cases binding to a requested command's
// 0-based index. A JSON number is the 1-based position in commands; a
// string is either the generated name ("cmd2") or that same position as a
// decimal string. Anything else, out of range or unresolvable is a tool
// misuse, refused before anything is bound or shipped.
func pvCommandIndex(binding any, commands []protocol.PlatformVerifyCommand) (int, error) {
	fail := func() (int, error) {
		return 0, fmt.Errorf("platform verify: go_cases command must be a 1-based command index or a command name (cmd1..cmd%d), got %v", len(commands), binding)
	}
	switch v := binding.(type) {
	case float64:
		i := int(v)
		if float64(i) != v || i < 1 || i > len(commands) {
			return fail()
		}
		return i - 1, nil
	case string:
		if strings.HasPrefix(v, "cmd") {
			for i := range commands {
				if commands[i].Name == v {
					return i, nil
				}
			}
			return fail()
		}
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil || fmt.Sprint(n) != v || n < 1 || n > len(commands) {
			return fail()
		}
		return n - 1, nil
	default:
		return fail()
	}
}

// statusCause names the bounded diagnostic a terminal status carries: the
// classification reason when the item stayed untested, otherwise the
// receipt's cause.
func statusCause(st protocol.PlatformVerifyStatus) string {
	if st.Reason != "" {
		return st.Reason
	}
	if r := st.Receipt; r != nil && r.Cause != "" {
		return r.Cause
	}
	return ""
}

// platformVerifyUnavailableResult is the explicit degradation: the platform
// item stays untested and the ordinary flow continues without it.
func platformVerifyUnavailableResult(cause string) string {
	return "Platform re-verify unavailable: " + cause +
		". The missing-platform item stays explicitly untested; the ordinary review, checks and delivery continue without it."
}

// platformVerifyUnknownResult reports an outcome that cannot be classified:
// the status echo interrupted while the request was live. It names the
// request and the last known state so a later re-invocation can reconcile,
// and never reads as a pass.
func platformVerifyUnknownResult(req protocol.PlatformVerifyRequest, last protocol.PlatformVerifyStatus, err error) string {
	state := last.State
	if state == "" {
		state = "not yet observed"
	}
	return fmt.Sprintf("Platform verify unknown: the status echo interrupted while the request was live (last known state %s): %s. Request %s may still be executing or its receipt may arrive late; invoke cv_platform_verify again with identical arguments to re-query. Never treat this as passed.",
		state, oneLine(protocol.Diagnostic(err.Error())), req.RequestID)
}

// platformVerifyReport renders one classified outcome with its evidence:
// which platform actually executed, through which entry, which commands
// passed, failed or stayed untested, and why. A non-applicable status is
// history only — the platform item stays untested for the current
// candidate, and the report says so instead of reusing the old conclusion.
func platformVerifyReport(req protocol.PlatformVerifyRequest, st protocol.PlatformVerifyStatus) string {
	var b strings.Builder
	if !st.Applicable {
		fmt.Fprintf(&b, "Platform verify: the recorded result no longer applies (%s); it stays history, not current evidence, and the platform item remains untested for the current candidate.\n", st.StaleReason)
	}
	target := req.Target.HostOS
	if req.Target.HostArch != "" {
		target += "/" + req.Target.HostArch
	}
	actual, entry, window := "", "", ""
	if r := st.Receipt; r != nil {
		actual, entry = r.Actual.HostOS+"/"+r.Actual.HostArch, r.Entry
		if !r.StartedAt.IsZero() {
			window = fmt.Sprintf(", ran %s → %s", r.StartedAt.Format(time.TimeOnly), r.EndedAt.Format(time.TimeOnly))
		}
	}
	switch st.State {
	case protocol.PlatformVerifyPassed:
		fmt.Fprintf(&b, "Platform verify passed on %s", actual)
	case protocol.PlatformVerifyFailed:
		fmt.Fprintf(&b, "Platform verify failed on %s", actual)
	case protocol.PlatformVerifyUntested:
		fmt.Fprintf(&b, "Platform verify untested for target %s", target)
	case protocol.PlatformVerifyClaimed:
		lease := ""
		if st.LeaseUntil != nil {
			lease = " (a matching Runner holds the lease until " + st.LeaseUntil.Format(time.TimeOnly) + ")"
		}
		fmt.Fprintf(&b, "Platform verify still running for target %s%s", target, lease)
	case protocol.PlatformVerifyPending:
		fmt.Fprintf(&b, "Platform verify still running for target %s (no matching Runner has claimed it yet)", target)
	default:
		fmt.Fprintf(&b, "Platform verify state %s for target %s", st.State, target)
	}
	fmt.Fprintf(&b, " for candidate %s on baseline %s (request %s", short(req.Binding.Head), short(req.Binding.Base), req.RequestID)
	if actual != "" {
		fmt.Fprintf(&b, ", actual %s", actual)
	}
	if entry != "" {
		fmt.Fprintf(&b, ", entry %s", entry)
	}
	if st.Attempt > 0 {
		fmt.Fprintf(&b, ", attempt %d", st.Attempt)
	}
	fmt.Fprintf(&b, ")%s.\n", window)
	if st.Reason != "" {
		fmt.Fprintf(&b, "Reason: %s\n", st.Reason)
	}
	if r := st.Receipt; r != nil && r.Cause != "" {
		fmt.Fprintf(&b, "Cause: %s\n", r.Cause)
	}
	if st.State == protocol.PlatformVerifyUntested && st.Reason == protocol.PlatformVerifyReasonNoMatchingRunner {
		b.WriteString("No independent Runner on the target platform claimed this request: the origin Runner cannot claim its own verification request, and this reason does not by itself prove the platform is offline. If the work-start capability context hint was available, it is only a start-time observation of other online platform(s) excluding this Runner, not later confirmation. A Runner name or SSH alias cannot route the request; do not retry against this Runner's own machine. Replay the identical request only after an independent matching Runner is later confirmed online; otherwise record the commands below as untested with post-deployment checks and residual risks — missing evidence is never a pass.\n")
	}
	fmt.Fprintf(&b, "Scope: %s\n", req.Scope)
	if len(st.Untested) > 0 {
		fmt.Fprintf(&b, "Untested: %s\n", strings.Join(st.Untested, ", "))
	}
	b.WriteString("Commands:\n")
	results := map[string]protocol.PlatformVerifyCommandResult{}
	if r := st.Receipt; r != nil {
		for _, c := range r.Commands {
			results[c.Name] = c
		}
	}
	caseBudget := platformVerifyReportCaseKeep
	missing := 0
	requiredTotal := 0
	omitted := 0
	incomplete := 0
	for _, c := range req.Commands {
		r, ok := results[c.Name]
		if !ok {
			fmt.Fprintf(&b, "- %s [%s]: no result\n", c.Name, strings.Join(c.Argv, " "))
			m, o := writeCaseLines(&b, c.Name, c.Required, nil, &caseBudget)
			missing, omitted = missing+m, omitted+o
			requiredTotal += len(c.Required)
			continue
		}
		line := r.Outcome
		if r.ExitCode != nil {
			line += fmt.Sprintf(" (exit %d)", *r.ExitCode)
		}
		if r.Cause != "" {
			line += ": " + r.Cause
		}
		fmt.Fprintf(&b, "- %s [%s]: %s\n", c.Name, strings.Join(c.Argv, " "), line)
		if r.GoCasesIncomplete != "" {
			fmt.Fprintf(&b, "  case evidence: %s\n", oneLine(r.GoCasesIncomplete))
		}
		m, o := writeCaseLines(&b, c.Name, c.Required, r.GoCases, &caseBudget)
		missing, omitted = missing+m, omitted+o
		requiredTotal += len(c.Required)
		if r.GoCasesIncomplete != "" {
			incomplete++
		}
		for _, t := range r.Tools {
			fact := fmt.Sprintf("%s %s (actual %s", t.Tool, t.Version, t.Actual)
			if t.NPM != "" {
				fact += ", npm " + t.NPM
			}
			fact += fmt.Sprintf(", %s, entry %s)", t.Source, t.Entry)
			fmt.Fprintf(&b, "  tools: %s\n", fact)
		}
		if r.Restore != nil {
			line := r.Restore.Outcome
			if r.Restore.ExitCode != nil {
				line += fmt.Sprintf(" (exit %d)", *r.Restore.ExitCode)
			}
			if r.Restore.Cause != "" {
				line += ": " + r.Restore.Cause
			}
			fmt.Fprintf(&b, "  restore [%s]: %s\n", strings.Join(r.Restore.Argv, " "), line)
		}
	}
	if r := st.Receipt; r != nil && len(r.Gaps) > 0 {
		fmt.Fprintf(&b, "Gaps: %s\n", strings.Join(r.Gaps, "; "))
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "Required case lines omitted from this view to stay bounded: %d — every required case above still counted; the durable journal record and Reviewer handoff carry the full per-case list.\n", omitted)
	}
	// #1190 recovery: a required case without a passed fact keeps the whole
	// item unverified. The bound status — never the exit code — drives this,
	// and the note names how a Lead requests recovery without erasing the
	// prior records or triggering a default rerun.
	if missing > 0 && st.Applicable {
		fmt.Fprintf(&b, "Required case evidence incomplete (%d of %d required cases without a passed fact): those items stay unverified and the command's exit status does not prove them. To recover, invoke cv_platform_verify again with identical arguments to re-query the recorded result without rerunning; for fresh evidence post a recovery request bound to the same commands — list only the still-missing cases in go_cases (the required-case spec is part of the request identity, so a subset names a new request), or keep the identical case set and restate a new scope. Earlier records stay in the evidence and the Reviewer handoff; nothing reruns automatically.\n", missing, requiredTotal)
	}
	// #1190: an incomplete case stream can leave a request nonpassing even
	// when every observed required case fact passed — the command exit and
	// the per-case passes never prove what the stream could not carry. Such
	// an applicable request joins the recovery guidance too, naming that a
	// subset is pointless here because no case is missing: fresh evidence
	// needs the identical case set under a new scope.
	if missing == 0 && incomplete > 0 && st.Applicable {
		fmt.Fprintf(&b, "Case evidence stream incomplete on %d command(s): every observed required case passed, but the evidence stream ended before the executing Runner could prove them all, so the outcome stays untested and the command's exit status does not prove them. To recover, invoke cv_platform_verify again with identical arguments to re-query the recorded result without rerunning; for fresh evidence post a recovery request bound to the same commands and keep the identical case set under a new scope (no case is missing, so listing a subset names a different request without adding evidence). Earlier records stay in the evidence and the Reviewer handoff; nothing reruns automatically.\n", incomplete)
	}
	switch st.State {
	case protocol.PlatformVerifyPending, protocol.PlatformVerifyClaimed:
		fmt.Fprintf(&b, "The request stays open until %s; invoke cv_platform_verify again with identical arguments to re-query.", st.Deadline.Format(time.TimeOnly))
	}
	return strings.TrimRight(b.String(), "\n")
}

// platformVerifyReportCaseKeep bounds how many required-case lines one
// report renders before the rest is summarized; the count of omitted lines
// is always stated, never silently dropped.
const platformVerifyReportCaseKeep = 24

// writeCaseLines renders each required Go case of one command from the
// receipt's bound case facts only: a fact shows its own outcome and cause,
// a required case without a fact shows no result with the bounded
// incomplete-evidence cause. The command's exit status and outcome are
// never consulted — the acceptance of a case is its own recorded fact.
// It returns the number of required cases without a passed fact and the
// number of case lines omitted because the report's case budget ran out.
func writeCaseLines(b *strings.Builder, cmdName string, required []protocol.PlatformVerifyGoCase, facts []protocol.PlatformVerifyGoCaseResult, budget *int) (missing, omitted int) {
	if len(required) == 0 {
		return 0, 0
	}
	byCase := make(map[protocol.PlatformVerifyGoCase]protocol.PlatformVerifyGoCaseResult, len(facts))
	for _, f := range facts {
		byCase[protocol.PlatformVerifyGoCase{Package: f.Package, Test: f.Test}] = f
	}
	missing, omitted = 0, 0
	for _, want := range required {
		fact, ok := byCase[want]
		if !ok || fact.Outcome != protocol.PlatformVerifyPassed {
			missing++
		}
		if *budget <= 0 {
			omitted++
			continue
		}
		*budget--
		name := want.Package + "/" + want.Test
		if !ok {
			fmt.Fprintf(b, "  required case %s on %s: no result: %s\n", name, cmdName, protocol.PlatformVerifyCaseNoFactCause)
			continue
		}
		line := "  required case " + name + " on " + cmdName + ": " + fact.Outcome
		if fact.Cause != "" {
			line += ": " + fact.Cause
		}
		b.WriteString(oneLine(line) + "\n")
	}
	return missing, omitted
}
