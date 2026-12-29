package team

// Native tool evidence (#642) lives beside the command observer: the Pi
// extension reports CLI-visible native tool calls over the modeltools
// endpoint, and this file turns each into a shared-contract evidence
// record (kind tool) without changing the tool's return or progress.

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Native tool evidence (#642). Every non-cv_* tool execution the Pi
// extension reports over the tool endpoint records one shared-contract
// evidence record (kind tool): the tool name and CLI call id, the actual
// CLI-visible arguments and raw result, a file-operation summary the
// arguments directly name, the checkout observation before and after as
// the change proxy, and the correlation to the member's actual CLI launch
// and role definition version. The record opens at the started report, so
// an interrupted execution leaves an attributable, salvageable spool — the
// launch journal's own recovery settles it, never re-running the tool —
// and a completed record's bodies become digest-bound originals exactly as
// a launch's streams do. Observation stays fail-open: no evidence failure
// ever changes a tool return or the member's progress display. cv_*
// calls, including cv_exec, are recorded by the Team tool handler itself
// and are skipped here so the same call never has two producers.

// nativeCheckoutSnapshot is the best-effort checkout state at one moment. An
// unreadable checkout is a bounded cause, never a tool failure.
type nativeCheckoutSnapshot struct {
	Head      string `json:"head,omitempty"`
	Status    string `json:"status,omitempty"` // git status --porcelain, the file-operation proxy
	HeadErr   string `json:"head_error,omitempty"`
	StatusErr string `json:"status_error,omitempty"`
}

// nativeCheckoutObservation describes the checkout at one moment: its HEAD and
// porcelain status, as close as observation gets to the files a tool call
// touched.
func nativeCheckoutObservation(ctx context.Context, wt string) nativeCheckoutSnapshot {
	head, err := privateGit(ctx, wt, "", "rev-parse", "HEAD")
	snap := nativeCheckoutSnapshot{Head: strings.TrimSpace(head)}
	if err != nil {
		snap.HeadErr = protocol.Diagnostic(oneLine(err.Error()))
	}
	status, err := privateGit(ctx, wt, "", "status", "--porcelain")
	snap.Status = strings.TrimSpace(status)
	if err != nil {
		snap.StatusErr = protocol.Diagnostic(oneLine(err.Error()))
	}
	return snap
}

// nativeToolCorrelation is the association body carried by every tool evidence
// record. It reuses the existing dispatch and launch identities (session,
// member, delegation, launch sequence/attempt, CLI, secret-safe argv key,
// role guidance version) and never carries a raw argv, a credential or the
// claim-scoped absolute worktree path.
type nativeToolCorrelation struct {
	Source          string `json:"source,omitempty"`
	Tool            string `json:"tool,omitempty"`
	CallID          string `json:"call_id,omitempty"`
	ParentCallID    string `json:"parent_call_id,omitempty"`
	MemberLaunch    int    `json:"member_launch"`
	LaunchAttempt   int    `json:"launch_attempt,omitempty"`
	CLI             string `json:"cli,omitempty"`
	Model           string `json:"model,omitempty"`
	ArgvKey         string `json:"argv_key,omitempty"`
	Wrapper         string `json:"wrapper,omitempty"`
	ExecDir         string `json:"exec_dir,omitempty"`
	GuidanceID      string `json:"guidance_id,omitempty"`
	GuidanceVersion string `json:"guidance_version,omitempty"`
	IsError         *bool  `json:"is_error,omitempty"`
	DurationMS      *int64 `json:"duration_ms,omitempty"`
	DurationSource  string `json:"duration_source,omitempty"`
}

// nativeToolTrace follows one CLI-reported tool call from its started report to
// its completed or failed report. Calls carrying the CLI's call id pair by
// that id even when same-name tools overlap or finish out of order; calls
// without an id fall back to a per-session FIFO by tool name.
type nativeToolTrace struct {
	ident   EvidenceIdent
	tool    string
	callID  string
	args    json.RawMessage
	gaps    []string
	corr    nativeToolCorrelation
	started time.Time
}

var (
	nativeToolTraceMu sync.Mutex
	nativeToolTraces  = map[*toolSession][]*nativeToolTrace{}
)

func nativeQueueToolTrace(s *toolSession, tr *nativeToolTrace) {
	nativeToolTraceMu.Lock()
	nativeToolTraces[s] = append(nativeToolTraces[s], tr)
	nativeToolTraceMu.Unlock()
}

func nativeTakeToolTrace(s *toolSession, callID, tool string) *nativeToolTrace {
	nativeToolTraceMu.Lock()
	defer nativeToolTraceMu.Unlock()
	pending := nativeToolTraces[s]
	pick := -1
	if callID != "" {
		for i, tr := range pending {
			if tr.callID == callID {
				pick = i
				break
			}
		}
		if pick < 0 {
			// An older/limit case: a start report arrived without a call
			// id, while the completion carries one. Only a matching
			// id-less pending call of the same tool may be paired; a
			// completion for an untracked id is recorded as unmatched.
			for i, tr := range pending {
				if tr.callID == "" && tr.tool == tool {
					pick = i
					break
				}
			}
		}
	} else {
		for i, tr := range pending {
			if tr.tool == tool {
				pick = i
				break
			}
		}
		if pick < 0 && len(pending) > 0 {
			pick = 0
		}
	}
	if pick < 0 {
		return nil
	}
	tr := pending[pick]
	rest := append(append([]*nativeToolTrace(nil), pending[:pick]...), pending[pick+1:]...)
	if len(rest) == 0 {
		delete(nativeToolTraces, s)
	} else {
		nativeToolTraces[s] = rest
	}
	return tr
}

// nativeToolEvidence returns the shared evidence journal and this run instance's
// scope, or nil when the run opted out of capture entirely.
func (t *team) nativeToolEvidence() (EvidenceJournal, string) {
	if t.launch == nil {
		return nil, ""
	}
	ej, ok := t.launch.(EvidenceJournal)
	if !ok {
		return nil, ""
	}
	inst := ""
	if dj, ok := t.launch.(interface{ journalInstance() string }); ok {
		inst = dj.journalInstance()
	}
	return ej, inst
}

// nativeToolScrubClaimPath removes the claim-scoped absolute path (the claim
// directory's name carries the credential) from tool evidence bytes. The
// claim-relative execution directory and exact checkout state remain.
func (t *team) nativeToolScrubClaimPath(s string) string {
	if t.dir == "" {
		return s
	}
	s = strings.ReplaceAll(s, t.dir, "[claim]")
	if slash := filepath.ToSlash(t.dir); slash != t.dir {
		s = strings.ReplaceAll(s, slash, "[claim]")
	}
	return s
}

// nativeToolWorktreeLabel is the claim-relative display label of a member worktree.
// A checkout outside the team directory keeps its basename rather than a
// credential-bearing absolute path.
func (t *team) nativeToolWorktreeLabel(wt string) string {
	if wt == "" {
		return ""
	}
	if t.dir != "" {
		if rel, err := filepath.Rel(t.dir, wt); err == nil && rel != "." && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
		if strings.HasPrefix(wt, t.dir) {
			return "[claim]" + filepath.ToSlash(strings.TrimPrefix(wt, t.dir))
		}
		return filepath.Base(wt)
	}
	return wt
}

// nativeNextToolIdent allocates the member's next tool-evidence identity under
// the team mutex and snapshots the association facts (member launch, CLI,
// role guidance) for the record's correlation body.
func (t *team) nativeNextToolIdent(m *member, inst string) (EvidenceIdent, nativeToolCorrelation) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// One shared per-kind per-member ledger with cv_* tool evidence: any
	// mix of native and cv_* calls keeps one 1-based sequence each, so
	// identities never collide and identical commands stay pairable across
	// producers.
	if t.evdSeq == nil {
		t.evdSeq = map[string]int{}
	}
	key := EvidenceTool + "\x00" + m.id
	t.evdSeq[key]++
	id := EvidenceIdent{Kind: EvidenceTool, Session: t.session, Member: m.id,
		Role: m.role, Deleg: m.deleg, Seq: t.evdSeq[key], Inst: inst}
	lr := m.lastLaunch
	if lr.Seq == 0 {
		lr.Seq = m.launchSeq
	}
	wrapper := lr.Wrapper
	if wrapper == "" && len(m.argv) > 0 {
		wrapper = filepath.Base(m.argv[0])
	}
	guidanceID, guidanceVersion := "builtin", defaultVersion(m.role, m.argv)
	if m.prof != nil {
		guidanceID, guidanceVersion = m.prof.def.ID, m.prof.version
	}
	execDir := ""
	if m.wt != "" {
		if rel, err := filepath.Rel(t.dir, m.wt); err == nil && rel != "." && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			execDir = filepath.ToSlash(rel)
		} else {
			execDir = filepath.Base(m.wt)
		}
	}
	corr := nativeToolCorrelation{
		MemberLaunch:    lr.Seq,
		LaunchAttempt:   lr.Attempt,
		CLI:             redactSecrets(lr.CLI),
		Model:           redactSecrets(lr.Model),
		ArgvKey:         lr.ArgvKey,
		Wrapper:         redactSecrets(wrapper),
		ExecDir:         execDir,
		GuidanceID:      guidanceID,
		GuidanceVersion: guidanceVersion,
	}
	return id, corr
}

// observeTool is the modeltools Handler Tool callback: one native tool
// lifecycle report from the Pi extension. Shell tools keep the existing
// concise command progress display; every native call records evidence
// under its own identity and call id. A failure in evidence capture never
// changes the tool's return or the pending-inbox signal.
func (s *toolSession) observeTool(report modeltools.ToolReport) bool {
	m, t := s.me, s.team
	stage := strings.TrimSpace(report.Stage)
	switch stage {
	case "started", "completed", "failed":
	default:
		return false
	}
	report.Stage = stage
	report.Tool = nativeToolName(report.Tool)
	tool := report.Tool
	// cv_* calls (including cv_exec) are the Team tool handler's evidence
	// producer; the native observer only keeps their progress signal.
	if strings.HasPrefix(tool, "cv_") {
		s.prog.touch()
		t.mu.Lock()
		pending := hasDirectInput(t.inbox[m.id], m.id)
		t.mu.Unlock()
		return pending
	}
	if tool == "bash" || tool == "powershell" {
		activityID := "native:" + report.CallID
		command := headCut(nativeToolArgsCommand(report.Args), 2048)
		if stage == "started" {
			snap := nativeCheckoutObservation(s.ctx, m.wt)
			pending := s.observeCommandSnap(activityID, command, stage, "", &snap)
			s.nativeToolStartedReport(report, snap)
			return pending
		}
		output := tailCut(nativeToolResultText(report.Result), 2048)
		pending := s.observeCommandSnap(activityID, command, stage, output, nil)
		s.finishNativeToolReport(report)
		return pending
	}
	s.prog.touch()
	t.mu.Lock()
	pending := hasDirectInput(t.inbox[m.id], m.id)
	t.mu.Unlock()
	if stage == "started" {
		if ej, _ := t.nativeToolEvidence(); ej != nil {
			snap := nativeCheckoutObservation(s.ctx, m.wt)
			s.nativeToolStartedReport(report, snap)
		}
	} else {
		s.finishNativeToolReport(report)
	}
	return pending
}

// finishNativeToolReport captures one end checkout snapshot for a completed or
// failed native tool report and shares it between the evidence record and the
// #803 incremental progress observation, so the clone is read once no matter
// whether the evidence journal is attached.
func (s *toolSession) finishNativeToolReport(report modeltools.ToolReport) {
	end := nativeCheckoutObservation(s.ctx, s.me.wt)
	s.nativeToolFinishedReport(report, end)
	s.observeWorkerToolReturn(&end)
}

// observeWorkerToolReturn carries the #803 incremental progress observation
// across every non-reply tool return this session reports: a worker's own
// native shell or native file edit can commit, and the observation must fire
// on completed and failed returns alike. Discussion and verification reply
// rounds never sync. The optional end snapshot is reused from the evidence
// path when one was already captured. The observation is synchronous through
// the enqueue point but never waits for the upload to finish, stays fail-open,
// and never changes the tool's return or the pending-inbox signal.
func (s *toolSession) observeWorkerToolReturn(snaps ...*nativeCheckoutSnapshot) {
	if s.reply {
		return
	}
	s.team.observeWorkerTool(s.ctx, s.me, snaps...)
}

func nativeToolName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "unknown"
	}
	return headCut(name, 128)
}

func nativeReportSource(source string) string {
	source = strings.TrimSpace(source)
	if source == "" {
		return "unknown"
	}
	return headCut(source, 64)
}

func nativeReportLabel(t *team, value string, max int) string {
	value = strings.TrimSpace(t.nativeToolScrubClaimPath(redactSecrets(value)))
	return headCut(value, max)
}

func nativeToolArgsCommand(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var args struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(raw, &args) != nil {
		return ""
	}
	return args.Command
}

func nativeToolResultText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var payload struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(trimmed, &payload) == nil {
		var parts []string
		for _, block := range payload.Content {
			if block.Type == "text" {
				parts = append(parts, block.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	var text string
	if json.Unmarshal(trimmed, &text) == nil {
		return text
	}
	return ""
}

// nativeJSONEscaped returns the form a value takes inside a JSON string
// literal as encoding/json emits it, or nil when it is identical to the raw
// form (no escaping needed).
func nativeJSONEscaped(v []byte) []byte {
	b, err := json.Marshal(string(v))
	if err != nil {
		return nil
	}
	s := string(b)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == string(v) {
		return nil
	}
	return []byte(s)
}

// nativeToolJSONBody is the archived JSON body for tool args and results.
// It runs the raw bytes through the same archive redactor as project checks:
// the claim path and the standalone claim key become [claim], known
// credential environment values and credential-shaped tokens become
// [redacted]. The JSON-escaped form of each exact secret is replaced too, so
// a credential quoted inside a JSON string cannot survive. Every other byte,
// ordinary text included, is kept exactly and the JSON stays parseable.
func nativeToolJSONBody(t *team, raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "null\n"
	}
	body := nativeToolRedactedText(t, string(raw))
	for _, sec := range checkArchiveSecrets(t) {
		if esc := nativeJSONEscaped(sec.old); esc != nil {
			body = strings.ReplaceAll(body, string(esc), string(sec.repl))
		}
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body
}

// nativeToolRedactedText scrubs plain tool-evidence text (the CLI-reported
// full output) through the same archive redactor as project checks; all other
// bytes are preserved exactly.
func nativeToolRedactedText(t *team, s string) string {
	if s == "" {
		return ""
	}
	return string(checkRedactedBytes(t, []byte(s)))
}

type nativeToolFileOp struct {
	Tool string `json:"tool"`
	Op   string `json:"op"`
	Path string `json:"path"`
}

// nativeToolFileOps lists the file operations the CLI-visible arguments directly
// name for the built-in read/write/edit tools. No shell parsing or guess:
// other tools are covered only by their raw args/result and the checkout
// status proxy.
func nativeToolFileOps(t *team, tool string, raw json.RawMessage) string {
	switch tool {
	case "read", "write", "edit":
	default:
		return ""
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var args struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Path) == "" {
		return ""
	}
	op := map[string]string{"read": "read", "write": "write", "edit": "edit"}[tool]
	body := struct {
		Source     string             `json:"source"`
		Operations []nativeToolFileOp `json:"operations"`
	}{Source: "tool-args", Operations: []nativeToolFileOp{{
		Tool: tool, Op: op, Path: t.nativeToolScrubClaimPath(args.Path),
	}}}
	b, err := json.Marshal(body)
	if err != nil {
		return ""
	}
	return string(b) + "\n"
}

func nativeCheckoutBody(snap nativeCheckoutSnapshot) string {
	b, err := json.Marshal(snap)
	if err != nil {
		return ""
	}
	return string(b) + "\n"
}

func nativeCorrelationBody(corr nativeToolCorrelation) string {
	b, err := json.Marshal(corr)
	if err != nil {
		return ""
	}
	return string(b) + "\n"
}

func nativeReportIsFailure(report modeltools.ToolReport) bool {
	return report.Stage == "failed" || (report.IsError != nil && *report.IsError)
}

// nativeToolOutcome never reports an execution with no observed result as a
// success: a completion that carried no result body is named incomplete,
// and an interruption is settled by recovery as interrupted.
func nativeToolOutcome(report modeltools.ToolReport, hasResult bool) string {
	if nativeReportIsFailure(report) {
		return "fail"
	}
	if !hasResult {
		return "incomplete"
	}
	return "ok"
}

// nativeToolFailureCause bounds and redacts the CLI-reported failure text for
// the summary; the raw result stays in its own body.
func nativeToolFailureCause(t *team, report modeltools.ToolReport) string {
	if !nativeReportIsFailure(report) {
		return ""
	}
	text := nativeToolResultText(report.Result)
	if text == "" {
		return "CLI reported the tool call failed without diagnostic text"
	}
	return protocol.Diagnostic(oneLine(nativeToolRedactedText(t, text)))
}

// nativeReportGaps bounds, redacts and claim-scrubs the gaps the reporter named.
func nativeReportGaps(t *team, report modeltools.ToolReport) []string {
	var out []string
	add := func(g string) {
		g = strings.TrimSpace(t.nativeToolScrubClaimPath(redactSecrets(g)))
		if g != "" {
			out = append(out, protocol.Diagnostic(g))
		}
	}
	for _, g := range report.Gaps {
		add(g)
	}
	if report.FullOutputError != "" {
		add("full output not captured: " + report.FullOutputError)
	}
	return out
}

// nativeToolCoverageGaps names, in words, what this observation cannot cover.
func nativeToolCoverageGaps() []string {
	return []string{
		"file operations are limited to what the CLI-visible tool arguments and result expose (bodies/args.json, bodies/result.json, and bodies/files.json for read/write/edit); the checkout status (HEAD and git status --porcelain) recorded before and after is the change proxy, and shell command internals are not parsed",
		"native tool telemetry comes from the Pi extension over the tool endpoint; tools hidden from the extension, CLI-side result truncation whose full output was not preserved, and non-Pi CLIs (codex/claude rely on their captured native session files) are not covered by this per-call stream",
	}
}

func nativeApplyToolFinishMeta(t *team, corr *nativeToolCorrelation, report modeltools.ToolReport) {
	if report.IsError != nil {
		v := *report.IsError
		corr.IsError = &v
	}
	if report.DurationMS != nil {
		v := *report.DurationMS
		corr.DurationMS = &v
	}
	if src := strings.TrimSpace(report.DurationSource); src != "" {
		corr.DurationSource = nativeReportLabel(t, src, 32)
	}
}

func (s *toolSession) nativeToolStartedReport(report modeltools.ToolReport, snap nativeCheckoutSnapshot) {
	ej, inst := s.team.nativeToolEvidence()
	if ej == nil {
		return
	}
	tool := nativeToolName(report.Tool)
	id, corr := s.team.nativeNextToolIdent(s.me, inst)
	corr.Source = nativeReportSource(report.Source)
	corr.Tool = tool
	corr.CallID = nativeReportLabel(s.team, report.CallID, 256)
	corr.ParentCallID = nativeReportLabel(s.team, report.ParentCallID, 256)
	if err := ej.EvidenceBegin(id); err != nil {
		_ = s.team.logf(context.Background(), s.me.id, s.me.role, "note", "",
			"tool evidence record not opened: "+protocol.Diagnostic(oneLine(s.team.failureCauseText(err.Error()))))
		return
	}
	args := report.Args
	nativeWriteToolFragment(s.team, id, "bodies/args.json", nativeToolJSONBody(s.team, args))
	if files := nativeToolFileOps(s.team, tool, args); files != "" {
		nativeWriteToolFragment(s.team, id, "bodies/files.json", files)
	}
	nativeWriteToolFragment(s.team, id, "bodies/checkout-start.json", nativeCheckoutBody(snap))
	nativeWriteToolFragment(s.team, id, "bodies/correlation.json", nativeCorrelationBody(corr))
	nativeQueueToolTrace(s, &nativeToolTrace{
		ident: id, tool: tool, callID: corr.CallID, args: args,
		gaps: append([]string(nil), report.Gaps...), corr: corr, started: time.Now(),
	})
}

func (s *toolSession) nativeToolFinishedReport(report modeltools.ToolReport, end nativeCheckoutSnapshot) {
	ej, inst := s.team.nativeToolEvidence()
	if ej == nil {
		return
	}
	tool := nativeToolName(report.Tool)
	gaps := nativeToolCoverageGaps()
	tr := nativeTakeToolTrace(s, strings.TrimSpace(report.CallID), tool)
	if tr == nil {
		id, corr := s.team.nativeNextToolIdent(s.me, inst)
		corr.Source = nativeReportSource(report.Source)
		corr.Tool = tool
		corr.CallID = nativeReportLabel(s.team, report.CallID, 256)
		corr.ParentCallID = nativeReportLabel(s.team, report.ParentCallID, 256)
		nativeApplyToolFinishMeta(s.team, &corr, report)
		bodies := map[string]string{
			"bodies/checkout-end.json": nativeCheckoutBody(end),
			"bodies/correlation.json":  nativeCorrelationBody(corr),
		}
		if len(bytes.TrimSpace(report.Args)) == 0 {
			gaps = append(gaps, "no tool arguments were reported for this completion")
		} else {
			bodies["bodies/args.json"] = nativeToolJSONBody(s.team, report.Args)
			if files := nativeToolFileOps(s.team, tool, report.Args); files != "" {
				bodies["bodies/files.json"] = files
			}
		}
		hasResult := len(bytes.TrimSpace(report.Result)) > 0
		if !hasResult {
			gaps = append(gaps, "the CLI reported no tool result body for this completion")
		} else {
			bodies["bodies/result.json"] = nativeToolJSONBody(s.team, report.Result)
		}
		if report.FullOutput != nil {
			bodies["bodies/full-output.txt"] = nativeToolRedactedText(s.team, *report.FullOutput)
		}
		gaps = append(gaps, nativeReportGaps(s.team, report)...)
		gaps = append(gaps, "no started report matched this completion; its start time, arguments and before-observation are unknown")
		now := time.Now()
		ej.EvidenceRecord(EvidenceRecord{
			Ident: id, Outcome: nativeToolOutcome(report, hasResult), Cause: nativeToolFailureCause(s.team, report),
			StartedAt: now, EndedAt: now, Bodies: bodies, Gaps: gaps,
		})
		return
	}
	corr := tr.corr
	nativeApplyToolFinishMeta(s.team, &corr, report)
	args := tr.args
	if len(bytes.TrimSpace(args)) == 0 && len(bytes.TrimSpace(report.Args)) > 0 {
		args = report.Args
	}
	bodies := map[string]string{
		"bodies/args.json":         nativeToolJSONBody(s.team, args),
		"bodies/checkout-end.json": nativeCheckoutBody(end),
		"bodies/correlation.json":  nativeCorrelationBody(corr),
	}
	if files := nativeToolFileOps(s.team, tr.tool, args); files != "" {
		bodies["bodies/files.json"] = files
	}
	hasResult := len(bytes.TrimSpace(report.Result)) > 0
	if !hasResult {
		gaps = append(gaps, "the CLI reported no tool result body for this completion")
	} else {
		bodies["bodies/result.json"] = nativeToolJSONBody(s.team, report.Result)
	}
	if report.FullOutput != nil {
		bodies["bodies/full-output.txt"] = nativeToolRedactedText(s.team, *report.FullOutput)
	}
	if len(tr.gaps) > 0 {
		extra := report
		extra.Gaps = tr.gaps
		extra.FullOutputError = ""
		gaps = append(gaps, nativeReportGaps(s.team, extra)...)
	}
	gaps = append(gaps, nativeReportGaps(s.team, report)...)
	ej.EvidenceRecord(EvidenceRecord{
		Ident: tr.ident, Outcome: nativeToolOutcome(report, hasResult), Cause: nativeToolFailureCause(s.team, report),
		StartedAt: tr.started, EndedAt: time.Now(), Bodies: bodies, Gaps: gaps,
	})
}

func nativeWriteToolFragment(t *team, id EvidenceIdent, rel, body string) {
	ej, _ := t.nativeToolEvidence()
	if ej == nil {
		return
	}
	if err := ej.EvidenceFragment(id, rel, []byte(body)); err != nil {
		_ = t.logf(context.Background(), id.Member, id.Role, "note", "",
			"tool evidence fragment "+rel+" not captured: "+protocol.Diagnostic(oneLine(t.failureCauseText(err.Error()))))
	}
}
