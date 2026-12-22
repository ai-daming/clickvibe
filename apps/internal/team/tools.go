package team

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func toolsFor(role string, board, reply bool) []modeltools.Definition {
	var defs []modeltools.Definition
	add := func(name, description string, fields ...string) {
		props := map[string]any{}
		required := []string{}
		for _, raw := range fields {
			key := strings.TrimSuffix(raw, "?")
			if raw == key {
				required = append(required, key)
			}
			switch key {
			case "assignments":
				props[key] = map[string]any{"type": "array", "minItems": 1, "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"id", "task"},
					"properties": map[string]any{"id": map[string]string{"type": "string"}, "task": map[string]string{"type": "string"}, "specialist": map[string]string{"type": "string"}}}}
			case "offset":
				props[key] = map[string]any{"type": "integer"}
			case "limit":
				props[key] = map[string]any{"type": "integer", "minimum": 1, "maximum": protocol.BoardMaxLimit, "default": protocol.BoardDefaultLimit}
			case "mine":
				props[key] = map[string]any{"type": "boolean"}
			case "quotes", "integrate":
				props[key] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
			case "carry":
				props[key] = map[string]any{"type": "boolean"}
			case "reviewers":
				props[key] = map[string]any{"type": "array", "minItems": 1, "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"id"},
					"properties": map[string]any{
						"id":         map[string]string{"type": "string", "description": "this reviewer's own team member id"},
						"kind":       map[string]string{"type": "string", "description": "empty for the delivery review that can publish, specialist for a formal scope review the delivery must satisfy, consult for an advisory opinion that never gates"},
						"specialist": map[string]string{"type": "string", "description": "specialist definition ID this reviewer runs with"},
						"scope":      map[string]string{"type": "string", "description": "what this reviewer formally judges"},
					}}}
			case "findings":
				props[key] = map[string]any{"type": "array", "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"severity", "title"},
					"properties": map[string]any{
						"id":       map[string]string{"type": "string", "description": "tracker ID of an existing finding; omit for a new one"},
						"severity": map[string]string{"type": "string", "description": "blocker, suggestion, gap (only missing evidence the current Runner or an authorized environment could supply), or reset for a systemic defect — the same business rule failing across entry points, where patching the current case is not the fix"},
						"title":    map[string]string{"type": "string"},
						"detail":   map[string]string{"type": "string", "description": "location, trigger, impact, reproduction basis"},
						"status":   map[string]string{"type": "string", "description": "open, resolved or overturned"},
						"basis":    map[string]string{"type": "string", "description": "evidence behind this round's judgment"},
					}}}
			default:
				props[key] = map[string]string{"type": "string"}
			}
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false})
		defs = append(defs, modeltools.Definition{Name: "cv_" + name, Description: description, Schema: schema})
	}
	add("team", "See the team, roles, availability and worker capacity. Pass member to see a teammate's task, status, latest completed result and shared files. Pass member and artifact with an optional byte offset to read a page of a file from a member's shared artifacts directory; repeated calls with the returned offset page through large or UTF-8 text, and binary files come back as base64. Pass artifact and digest to read the exact archived version, including files published by a previous Team.", "member?", "artifact?", "offset?", "digest?")
	add("talk", "Send a private, free-form message to a teammate by ID (including lead and review). A Lead message can resume a worker's checkout. A message alone never delivers changes.", "to", "message")
	add("inbox", "Read your new messages.")
	if board {
		readDesc := "Read public posts newest first across managed projects. Filter by query (text), project, issue or mine. Pass next_before as before with the same filters to continue. Posts include quoted excerpts."
		readFields := []string{"query?", "project?", "issue?", "before?", "mine?", "limit?"}
		if role == "lead" {
			readDesc += " Use worker for a stable Worker profile ID in this project. Omit mine when using worker."
			readFields = append(readFields, "worker?")
		}
		add("board_read", readDesc, readFields...)
		add("board_post", "Publish a public message (up to 64 KiB) and return its ID. Optionally cite up to 20 posts by ID in quotes.", "message", "quotes?")
	}
	if reply {
		return defs
	}
	switch role {
	case "lead":
		add("assign", "Delegate tasks to one or more workers in isolated checkouts. Each assignment needs a unique member ID and a task; a new member may also name an available specialist definition by ID in specialist (members of one specialty are distinguished by their IDs). Busy workers receive follow-ups in order, continuing serially if the current handoff is sealed. Supply the plan in spec if the project requires it.", "assignments", "spec?")
		add("stop", "Stop a worker and withdraw its unintegrated result. Integrated code stays.", "to", "summary?")
		add("wait", "Wait for a message or a worker result.")
		add("integrate", "Refresh the target branch and merge finished work. Select worker IDs, omit integrate for all finished work, or pass [] to sync only.", "integrate?")
		add("review", "Run checks and independent review, or organize a real review roster. Select finished workers to review now, or omit integrate to wait for all. reviewers invites one or more named reviewers in parallel, and the whole roster is recorded as one atomic invitation event before any session starts, each reviewer with its own member id and independent workspace: kind specialist marks a formal scope review the delivery must satisfy — declare a scope only from the confirmed user request, the project rules, or your own explicit decision to include it in this delivery —, kind consult an advisory opinion that never adds a delivery gate, and an empty kind (or omitting reviewers) is the delivery review that can publish. A roster with no unkinded reviewer records its conclusions but runs no delivery: request a delivery review when the complete candidate should be judged. The same invited reviewer may be re-invited with a different kind for a later review — its expertise stays frozen, its member id can never cross into the worker role, and a formal scope already invited stays in the recorded history until satisfied. object names a shared archived artifact (published through CV_ARTIFACT_DIR) to review instead of the candidate: designs and partial results review without any Git change, bound to the content digest, and never publish — pass integrate [] to review now. Supply or update the plan in spec as needed. After fresh human comments, pass carry=true only when they merely asked about progress and nothing else changed: the standing approval of the unchanged candidate is then repeated without re-running checks or review; with reviewers present the review always runs, and the carry is refused when the recorded history no longer supports delivery on its own — a real change request needs new work and a fresh review.", "integrate?", "summary?", "spec?", "carry?", "object?", "reviewers?")
		add("reset", "Record a design reset or its progress: when the same business rule fails across entry points and patching the current case is not the fix, open the systematic rework — state the trigger reason, the affected scope and the current progress in summary, and the reset finding itself in findings (severity reset; omit the id for a new finding, restate an existing reset finding by id and keep it open). The record binds the current candidate and blocks every delivery until a formal review settles it; it organizes nobody by itself. Ordinary talk never records one, and the record can never settle the reset it states.", "summary", "findings")
		add("needs_input", "Ask the human a question on the comment channel. Write in plain business language the human can understand: do not rely on internal review IDs (such as F3/F6), commit SHAs, or low-level infrastructure terms, and do not ask for a real-device acceptance environment or test endpoints by default. Converge the question into 1–3 actionable options with your recommendation and the risks and trade-offs; when an external environment limitation genuinely needs a human decision, include the option to ship on existing automated verification and verify after deployment. The run pauses here until a human reply arrives. To change the Issue body itself, pass proposed_title and proposed_body (the complete new text) together with the reason in summary; the Server binds the proposal to the current body version and only applies it after the original proposer explicitly accepts it on their channel. Never claim or accept a body change yourself: only the proposer's explicit confirmation entry counts, and ordinary replies or progress questions never authorize it.", "summary", "proposed_title?", "proposed_body?")
		add("comment", "Post a comment to the human without waiting for a reply. Write in plain business language a non-engineer can act on: do not rely on internal review IDs (such as F3/F6), commit SHAs, or low-level infrastructure terms, and do not ask for a real-device acceptance environment or test endpoints by default.", "message")
		add("no_changes", "Report that the original target already satisfies the request.", "summary")
	case "worker":
		add("done", "Submit your work and describe the result and checks. The harness records the commits. A reply to a follow-up question without edits can use cv_talk alone.", "summary")
	case "reviewer":
		reviewFields := func(required ...string) []string {
			return append(required, "scope?", "acceptance?", "evidence?", "architecture?", "object?", "object_digest?", "findings?")
		}
		add("approve", "Formally approve the inspected candidate. State in scope what you actually reviewed, the acceptance situation, the evidence and architecture judgments your approval rests on, and any non-blocking suggestions. Reference every open blocker and evidence gap by id, resolved or overturned with this round's basis: silence never closes a finding and an approval cannot stand on one. ClickVibe has no real-device acceptance environment by default: a gap may name only missing evidence the current Runner or an authorized environment could supply; when equivalent in-environment automated, sample, double, or failure-path verification is sufficient, list verification depending on production permissions, real devices, unconfigured or unauthorized external credentials, or observation only after deployment as post-deployment verification items and residual risk in the conclusion, not as open gaps, never report unexecuted checks as passed, and allow approval and delivery when requirements are otherwise met (exception: the user explicitly required pre-merge real-device testing and provided a usable environment). A simple task may carry only the summary.", reviewFields("summary")...)
		add("changes", "Return findings and request changes. Report each defect as a finding — severity blocker for what must be fixed, suggestion for an improvement, gap only for missing evidence the current Runner or an authorized environment could supply — with location, trigger, impact and reproduction basis. Do not use gap for verification that depends on production permissions, real devices, unconfigured or unauthorized external credentials, or observation only after deployment when equivalent in-environment verification is sufficient; record those unexecuted items, the post-deployment checklist and residual risk in the conclusion instead, never as passed, and do not let them block approval or delivery (exception: the user explicitly required pre-merge real-device testing and provided a usable environment). Re-judge tracked findings by id with their new status and basis. State in scope what you actually reviewed and the acceptance situation.", reviewFields("summary")...)
		add("wait", "Identify missing evidence that prevents a decision and that the current Runner or an authorized environment could supply. Report each unknown as a finding with severity gap, naming what is missing, the facts already established and a workable next step. Do not use cv_wait for post-deployment verification (production permissions, real devices, unconfigured or unauthorized external credentials, or observation only after deployment) when equivalent in-environment automated, sample, double, or failure-path verification is sufficient: record the unexecuted items, post-deployment checklist and residual risk in the conclusion instead, never as passed, and do not block delivery (exception: the user explicitly required pre-merge real-device testing and provided a usable environment). State in scope what you actually reviewed so far.", reviewFields("summary")...)
	}
	return defs
}

type toolSession struct {
	resumedWorker bool
	inboxSuffix   string // only the appended message part of a cv_exec result
	ctx           context.Context
	team          *team
	me            *member
	defs          []modeltools.Definition
	prog          *progressTracker // tool-call activity signal for the member watchdog
	gen           int              // the member history generation this session was born in
	cand          string           // the reviewer candidate this session judges
	reply         bool
	mb            *sessionMailbox // ordered claim window over the member's inbox (#735)
	initial       []msg           // batches this session's model actually saw; received-logged at CLI start
	mu            sync.Mutex
	receipts      map[string]receipt
	next          operation
	used          bool
	closed        bool
	attempt       int         // 1-based attempt within this member round (fallback order); set by the round loop
	launch        *launchSpan // one actual CLI launch; nil without an attached journal
	answeredLead  bool        // this session sent a private message to the lead
}
type receipt struct {
	key    string
	result modeltools.Result
}

// memberTools returns the tool definitions one member is offered for a
// round: the role set, the shell fallback when its command opts in, then
// the specialist allowlist narrowing. Prompt rendering and the tool session
// both derive from this one declaration, so no prompt invites a tool the
// member cannot call.
func memberTools(t *team, m *member, reply bool) []modeltools.Definition {
	return memberToolsForArgv(t, m, m.argv, reply)
}

func memberToolsForArgv(t *team, m *member, argv []string, reply bool) []modeltools.Definition {
	defs := toolsFor(m.role, t.job.Board, reply)
	// A wrapper must explicitly opt in. Native CLI restrictions are never a
	// reason to offer a second path to the shell.
	if len(argv) > 0 && slices.Contains(t.models.ShellFallback, argv[0]) && !slices.Contains([]string{"codex", "pi", "claude"}, filepath.Base(argv[0])) {
		defs = append(defs, modeltools.Definition{Name: "cv_exec", Description: "Run a shell command in your own checkout. Use the project's authorized environment and tools.", Schema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}`)})
	}
	// A specialist's allowlist narrows what this instance may call, applied
	// last so it covers the board tools, cv_exec and the reply rounds alike.
	// Narrowing can only remove capabilities; validation at Team start already
	// rejected allowlists that strip the role's formal handoffs or name tools
	// the role is never offered.
	if m.prof != nil && len(m.prof.def.Tools) > 0 {
		defs = narrowTools(defs, m.prof.def.Tools)
	}
	return defs
}

func newSession(ctx context.Context, t *team, m *member, reply bool) *toolSession {
	// The session is born into one history generation: a rotation that
	// lands while this session runs must not receive its stale output.
	// The live-session binding happens under the team lock: direct messages
	// queued from here on reach this claim window, and a queued non-system
	// inbox already waiting is pinged immediately (#735).
	t.mu.Lock()
	gen := m.histGen
	mb := newSessionMailbox()
	m.mbActive = mb
	waiting := t.inbox[m.id]
	t.mu.Unlock()
	for _, v := range waiting {
		if v.From != "system" {
			mb.ping()
			break
		}
	}
	return &toolSession{ctx: ctx, team: t, me: m, gen: gen, reply: reply, defs: memberTools(t, m, reply), prog: newProgressTracker(), receipts: map[string]receipt{}, mb: mb}
}

func (s *toolSession) call(id, name string, args json.RawMessage) modeltools.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A tool call is the session's visible work: mark it in flight so the
	// watchdog spares a member running a long command, and mark the event
	// on both ends.
	s.prog.begin()
	defer s.prog.end()
	if s.closed || s.ctx.Err() != nil {
		return modeltools.Reply("", fmt.Errorf("turn ended"))
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	key := name + " " + string(args)
	if rec, ok := s.receipts[id]; ok {
		if rec.key != key {
			return modeltools.Reply("", fmt.Errorf("tool request ID conflict"))
		}
		return rec.result
	}
	t, m := s.team, s.me
	// The snapshot carries only a recognized fixed tool label; the raw
	// arguments — and an unrecognized name — never leave the team.
	s.setActivity(protocol.SafeActivity(name))
	request := string(args)
	if name == "cv_exec" {
		request = redactSecrets(request)
	}
	call := protocol.Event{Agent: m.id, Role: m.role, Kind: "tool_call", To: name, Text: request}
	if name == "cv_assign" {
		// A dispatch request is its own record: pre-allocate the event ID so
		// the receipt can bind the accepted handoff to this exact request,
		// and the replay contract stays decidable without reading bodies.
		call.ID = t.newEventID()
	}
	if err := t.logEvent(s.ctx, call); err != nil {
		return modeltools.Reply("", err)
	}
	text, err := s.invoke(name, args)
	if err == nil && name == "cv_assign" {
		s.next.assignID = call.ID
		text = fmt.Sprintf("Request %s recorded, not dispatched yet. Finish this turn for the team to process it.", call.ID)
	}
	reply := modeltools.Reply(text, err)
	s.receipts[id] = receipt{key, reply}
	kind := "tool_result"
	if err != nil {
		kind = "tool_error"
	}
	t.logf(s.ctx, m.id, m.role, kind, name, reply.Content[0]["text"])
	history := reply.Content[0]["text"]
	if err == nil && !s.reply && m.role == "worker" {
		// The active delegation already carries the message bodies across
		// calls. Store only the tool activity and its own output in chat.
		switch name {
		case "cv_inbox":
			history = "inbox checked"
		case "cv_exec":
			history = strings.TrimSuffix(history, s.inboxSuffix)
		}
	}
	t.rememberCurrent(m, s.gen, name+" → "+history)
	if err == nil {
		s.used = true
	}
	return reply
}

func (s *toolSession) invoke(name string, args json.RawMessage) (string, error) {
	if s.next.Action != "" {
		return "", fmt.Errorf("handoff already recorded, finish this turn")
	}
	var def *modeltools.Definition
	for i := range s.defs {
		if s.defs[i].Name == name {
			def = &s.defs[i]
			break
		}
	}
	if def == nil {
		return "", fmt.Errorf("tool unavailable for this role")
	}
	var schema struct {
		Properties map[string]json.RawMessage
		Required   []string
	}
	if err := json.Unmarshal(def.Schema, &schema); err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields == nil {
		return "", fmt.Errorf("tool arguments must be an object")
	}
	for k := range fields {
		if schema.Properties[k] == nil {
			return "", fmt.Errorf("unexpected tool argument %q", k)
		}
	}
	for _, k := range schema.Required {
		raw := fields[k]
		if len(raw) == 0 || string(raw) == "null" || string(raw) == "[]" {
			return "", fmt.Errorf("missing %s", k)
		}
		if raw[0] == '"' {
			var v string
			_ = json.Unmarshal(raw, &v)
			if strings.TrimSpace(v) == "" {
				return "", fmt.Errorf("empty %s", k)
			}
		}
	}
	if name == "cv_board_read" || name == "cv_board_post" {
		return s.invokeBoard(name, args)
	}
	if name == "cv_exec" {
		var cmd string
		if err := json.Unmarshal(fields["command"], &cmd); err != nil {
			return "", err
		}
		env, err := s.team.memberEnv(s.me)
		if err != nil {
			return "", err
		}
		s.observeCommand(cmd, "started", "")
		// The command is a subprocess of this claim too: record its group for
		// the crash sweep, like every model session — a fallback shell, a
		// build or a test run left behind by a crash is reaped the same way.
		out, err := runIsolatedNotify(s.ctx, []string{"sh", "-c", cmd}, s.me.wt, "", env, nil, s.team.recordSession, s.prog.touch)
		out = bound(redactSecrets(out))
		if err != nil {
			err = fmt.Errorf("%w %s", err, oneLine(out))
			if s.observeCommand(cmd, "failed", err.Error()) {
				err = fmt.Errorf("[Team] New messages in cv_inbox. %w", err)
			}
			return "", err
		}
		s.observeCommand(cmd, "completed", out)
		// A completed command is a natural delivery point: claim whatever is
		// pending through the same ordered mailbox cv_inbox uses, so a one-shot
		// command carries the body without a proactive inbox read (#735).
		s.inboxSuffix = ""
		if body := s.claimNow(); body != "" {
			s.inboxSuffix = "\n[Team] New messages:\n" + body
			out += s.inboxSuffix
		}
		return out, nil
	}
	if name == "cv_team" {
		var req struct {
			Member   string `json:"member"`
			Artifact string `json:"artifact"`
			Digest   string `json:"digest"`
			Offset   *int64 `json:"offset"`
		}
		decoder := json.NewDecoder(bytes.NewReader(args))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			return "", fmt.Errorf("tool arguments: %w", err)
		}
		if req.Digest != "" || (req.Artifact != "" && req.Artifact == s.me.mustObject) {
			digest := req.Digest
			if req.Artifact == s.me.mustObject && s.me.mustObjectDigest != "" {
				if digest != "" && digest != s.me.mustObjectDigest {
					return "", errors.New("digest differs from the invited review object")
				}
				digest = s.me.mustObjectDigest
			}
			return s.team.readArchivedArtifactPage(s.ctx, req.Artifact, digest, req.Offset)
		}
		if req.Member == "" && req.Artifact == "" && req.Offset == nil {
			return s.team.roster(), nil
		}
		id := req.Member
		if id == "" {
			id = s.me.id
		}
		return s.team.queryTeam(id, req.Artifact, req.Offset)
	}
	var op operation
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&op); err != nil {
		return "", fmt.Errorf("tool arguments: %w", err)
	}
	op.Action = strings.TrimPrefix(name, "cv_")
	t, m := s.team, s.me
	defer func() {
		var details []string
		for _, a := range op.Assignments {
			details = append(details, a.ID+" — "+a.Task)
		}
		details = append(details, op.Spec, strings.Join(op.Integrate, ", "), op.Summary, op.To, op.Message, op.ProposedTitle, op.ProposedBody)
		for _, f := range op.Findings {
			details = append(details, f.ID+" "+f.Severity+" "+f.Title)
		}
		if line := strings.TrimSpace(strings.Join(details, " ")); line != "" {
			t.rememberCurrent(m, s.gen, name+" request — "+line)
		}
	}()
	switch op.Action {
	case "assign":
		if len(op.Assignments) == 0 {
			return "", fmt.Errorf("no assignments")
		}
		for _, a := range op.Assignments {
			if strings.TrimSpace(a.Task) == "" || a.ID == "" {
				return "", fmt.Errorf("each assignment needs a worker ID and task")
			}
		}
	case "inbox":
		// Claim through the session mailbox instead of a bare drain: the
		// batch stays attributable until the round's decision covers it or a
		// failure releases it back in order (#735).
		return s.claimNow(), nil
	case "talk":
		if op.To == "reviewer" {
			op.To = "review"
		}
		t.mu.Lock()
		target := t.members[op.To]
		valid := op.To == "review" || target != nil
		stopped := target != nil && target.stopped
		t.mu.Unlock()
		if !valid || op.To == m.id {
			return "", fmt.Errorf("unknown teammate or self")
		}
		if stopped {
			return "", stoppedMemberMsg(op.To)
		}
		if s.reply {
			if err := t.queueMessage(s.ctx, m.id, op.To, op.Message); err != nil {
				return "", err
			}
		} else {
			resumed, err := t.deliver(s.ctx, m.id, op.To, op.Message)
			if err != nil {
				return "", err
			}
			s.resumedWorker = s.resumedWorker || resumed
		}
		if op.To == "lead" {
			s.answeredLead = true
		}
		return "Message sent. Check your inbox for replies.", nil
	case "comment":
		if err := t.sink.Comment(s.ctx, protocol.Comment{RequestID: rand.Text(), Role: m.role, Text: op.Message}); err != nil {
			return "", fmt.Errorf("post comment: %s", protocol.Diagnostic(err.Error()))
		}
		t.logf(s.ctx, m.id, m.role, "comment", "", op.Message)
		return "Comment sent to the human.", nil
	case "approve", "changes", "wait":
		if m.role == "reviewer" {
			// Validate the structured contract at the tool boundary, before
			// any handoff is recorded: the reviewer gets the diagnosis and
			// can restate it in this session or the next turn. The
			// program-resolved object digest is locked into the accepted
			// handoff. Acceptance and persistence are the same boundary:
			// the record is confirmed on the Server (or found already
			// recorded there) before the Reviewer is told its conclusion
			// was accepted. An unconfirmed write is a tool error and a
			// visible gap, never an accepted conclusion kept only in this
			// process for a later claim to guess at.
			if err := t.validateReviewHandoff(m, &op); err != nil {
				return "", err
			}
			if err := t.acceptReviewConclusion(s.ctx, m, &op, s.cand); err != nil {
				if op.recordErr != nil || op.recordGap != nil {
					s.next = op // stop this session: the attempted conclusion is settled (failed gap or fatal gap)
				}
				return "", err
			}
			s.sealInput()
			s.next = op
			return fmt.Sprintf("Formal review round %d recorded (%s). Finish this turn.", op.recorded.Round, op.Action), nil
		}
	case "reset":
		if m.role == "lead" {
			// The Lead's design-reset record is validated and persisted at
			// the tool boundary for the same reason: the diagnosis reaches
			// the Lead's session, and acceptance means the exact reset
			// record is durable on the Server, not merely held here.
			if err := t.validateResetHandoff(&op); err != nil {
				return "", err
			}
			if err := t.acceptResetRecord(s.ctx, &op); err != nil {
				if op.recordErr != nil || op.recordGap != nil {
					s.next = op
				}
				return "", err
			}
			s.sealInput()
			s.next = op
			return fmt.Sprintf("Design reset round %d recorded. Finish this turn.", op.recorded.Round), nil
		}
	case "review":
		for i := range op.Reviewers {
			if op.Reviewers[i].ID == "" {
				return "", fmt.Errorf("reviewer %d needs a member id", i+1)
			}
		}
	}
	s.sealInput() // sealed before the handoff lands: unread pending is not covered
	s.next = op
	return "Handoff received. Finish this turn. The team will process it on return.", nil
}

func (t *team) roster() string {
	t.mu.Lock()
	lines := []string{fmt.Sprintf("lead (lead), review (reviewer), workers active: %d, capacity: %d", t.active, t.models.MaxWorkers)}
	for _, id := range t.order {
		m := t.members[id]
		spec := ""
		if m != nil && m.prof != nil {
			spec = ", specialist " + m.prof.def.ID
		}
		lines = append(lines, fmt.Sprintf("%s (worker, %s%s)", id, memberState(m, t.busy[id]), spec))
	}
	for _, id := range t.revOrder {
		if id == "review" {
			continue // already named in the header line
		}
		m := t.members[id]
		if m == nil {
			continue
		}
		desc := memberState(m, t.busy[id])
		if m.prof != nil {
			desc += ", specialist " + m.prof.def.ID
		}
		if m.kind != "" {
			desc += ", " + m.kind + " review"
		}
		lines = append(lines, fmt.Sprintf("%s (reviewer, %s)", id, desc))
	}
	t.mu.Unlock()
	if defs := specialistList(t.models); len(defs) > 0 {
		lines = append(lines, "available specialists:")
		lines = append(lines, defs...)
	}
	return strings.Join(lines, "\n")
}
