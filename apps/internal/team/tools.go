package team

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var commentTool = modeltools.Definition{
	Name:        "cv_comment",
	Description: "Post a comment to the human without waiting for a reply. Write in plain business language a non-engineer can act on: do not rely on internal review IDs (such as F3/F6), commit SHAs, or low-level infrastructure terms, and do not ask for a real-device acceptance environment or test endpoints by default.",
	Schema:      json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}},"required":["message"],"additionalProperties":false}`),
}

func toolsFor(role string, board, reply bool) []modeltools.Definition {
	return toolsForBound(role, board, reply, "")
}

// toolsForBound renders the model-visible definitions for one member: an
// invitation that binds a shared object hides both object and object_digest
// from the Reviewer's formal tools because the program records the invited
// name and digest itself, while a whole-candidate invitation keeps object
// for an explicit partial conclusion and never exposes object_digest (the
// program resolves and locks it). Historical explicit object/object_digest
// arguments are still accepted by invoke and reach the handoff validation.
func toolsForBound(role string, board, reply bool, mustObject string) []modeltools.Definition {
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
			case "offset", "delegation":
				props[key] = map[string]any{"type": "integer"}
			case "limit":
				props[key] = map[string]any{"type": "integer", "minimum": 1, "maximum": protocol.BoardMaxLimit, "default": protocol.BoardDefaultLimit}
			case "mine", "pinned", "archive":
				props[key] = map[string]any{"type": "boolean"}
			case "sort":
				props[key] = map[string]any{
					"type":        "string",
					"enum":        []string{protocol.BoardSortNewest, protocol.BoardSortQuoted},
					"description": "newest for strict chronological order; quoted for most-cited visible posts first (cannot be combined with before); omit for pinned posts first then newest",
				}
			case "quotes", "integrate", "options", "mentions":
				props[key] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
			case "commands":
				props[key] = map[string]any{"type": "array", "minItems": 1, "items": map[string]any{
					"type": "array", "minItems": 1, "items": map[string]string{"type": "string"}}}
			case "go_cases":
				props[key] = map[string]any{"type": "array", "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"command", "package", "test"},
					"properties": map[string]any{
						"command": map[string]any{"type": "integer", "minimum": 1, "description": "1-based index of the command in commands this required case binds to"},
						"package": map[string]string{"type": "string", "description": "exact Go package import path of the required test case"},
						"test":    map[string]string{"type": "string", "description": "full test/subtest name exactly as the test framework reports it, segments joined by /"},
					}}}
			case "carry":
				props[key] = map[string]any{"type": "boolean"}
			case "capability":
				props[key] = map[string]any{"type": "object", "additionalProperties": false,
					"required": []string{"kind", "id"},
					"properties": map[string]any{
						"kind": map[string]any{"type": "string", "enum": []string{protocol.CapabilityKindModelLogin, protocol.CapabilityKindEntry},
							"description": "model-login for one provider's ready login, entry for one usable entry point"},
						"id": map[string]string{"type": "string", "description": "restricted provider or entry identifier (lowercase letters, digits, interior hyphens), e.g. zhipu or intake"},
					}}
			case "reviewers":
				props[key] = map[string]any{"type": "array", "minItems": 1, "items": map[string]any{
					"type": "object", "additionalProperties": false, "required": []string{"id"},
					"properties": map[string]any{
						"id":         map[string]string{"type": "string", "description": "this reviewer's own team member id"},
						"kind":       map[string]string{"type": "string", "description": "empty for the delivery review that can publish, specialist for a formal scope review the delivery must satisfy, consult for an advisory opinion that never gates"},
						"specialist": map[string]string{"type": "string", "description": "specialist definition ID this reviewer runs with"},
						"scope":      map[string]string{"type": "string", "description": "what this reviewer formally judges"},
					}}}
			case "object":
				if role == "reviewer" {
					props[key] = map[string]string{"type": "string", "description": "Only for an explicit partial conclusion: name one shared archived report (published through CV_ARTIFACT_DIR) to judge instead of the whole candidate. The program resolves and records its archived content digest; an approval of that object is a partial pass and never publishes the candidate."}
				} else {
					props[key] = map[string]string{"type": "string"}
				}
			case "evidence":
				props[key] = map[string]string{"type": "string", "description": "verification basis of this conclusion; record never-filed already-fixed background facts here so they stay in the evidence without becoming tracked findings"}
			case "findings":
				props[key] = map[string]any{"type": "array", "items": map[string]any{
					"type": "object", "additionalProperties": false,
					"properties": map[string]any{
						"id":       map[string]string{"type": "string", "description": "tracker ID of an existing finding; omit for a new one"},
						"severity": map[string]string{"type": "string", "description": "blocker, suggestion, gap (only missing evidence the current Runner or an authorized environment could supply), or reset for a systemic defect — the same business rule failing across entry points, where patching the current case is not the fix. Required for a new finding; an existing finding referenced by id carries its recorded severity — state it only to repeat it, a different severity is refused"},
						"title":    map[string]string{"type": "string", "description": "Required for a new finding. An existing finding referenced by id keeps its recorded title when omitted; state it only to restate the subject"},
						"detail":   map[string]string{"type": "string", "description": "location, trigger, impact, reproduction basis"},
						"status":   map[string]string{"type": "string", "description": "Use open for a new finding. To mark a finding resolved or overturned, supply its recorded id and this round's basis; the recorded title and severity are filled in from the review history when omitted."},
						"basis":    map[string]string{"type": "string", "description": "evidence behind this round's judgment"},
					}}}
			default:
				props[key] = map[string]string{"type": "string"}
			}
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false})
		defs = append(defs, modeltools.Definition{Name: "cv_" + name, Description: description, Schema: schema})
	}
	add("team", "See the team, roles, availability and worker capacity. Pass member to see a teammate's task, status, latest completed result and shared files. Recovered Workers are listed with a selector you can pass as member to inspect prior work. Pass member and artifact with an optional byte offset to read a page of a file from a member's shared artifacts directory; repeated calls with the returned offset page through large or UTF-8 text, and binary files come back as base64. Pass artifact and digest to read the exact archived version, including files published by a previous Team. Pass archive:true to list shared archive publications, including historical members. Filter by member, exact artifact path, session or delegation, and pass next_before as before for more. Each item identifies its publication and any historical review of that version. Pass ref and optional offset to read the referenced bytes.", "member?", "artifact?", "offset?", "digest?", "archive?", "ref?", "session?", "delegation?", "before?")
	add("talk", "Send a message to a teammate by ID (including lead and review), or to the whole team with to: \"all\". A to:\"all\" post is a group message every non-stopped member sees in its inbox; pass mentions (array of member IDs, e.g. [\"lead\"]) to @ specific members: only mentioned members are woken for a discussion-only reply, and the Lead wakes from cv_wait only when at-marked as \"lead\". A plain group post wakes nobody. A Lead private message can resume a worker's checkout; a group @ never resumes work or delivers changes. mentions only apply to to:\"all\". A message alone never delivers changes.", "to", "message", "mentions?")
	add("inbox", "Read your new messages.")
	if board {
		readDesc := "Read public posts across managed projects (pinned posts first then newest by default), or fetch one post by exact id. Filter by query (text), project, issue, mine, or pinned. Use sort \"quoted\" to discover the most-cited visible posts (cannot be combined with before) or \"newest\" for strict chronological order. id cannot be combined with other filters except limit. Pass next_before as before with the same filters to continue. Posts include id, pinned, pin_expires_at when an active time-limited pin applies, quote_count, and quoted excerpts."
		readFields := []string{"id?", "query?", "project?", "issue?", "before?", "mine?", "sort?", "pinned?", "limit?"}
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
		add("assign", "Delegate tasks to one or more workers in isolated checkouts. Each assignment needs a unique member ID and a task; a new member may also name an available specialist definition by ID in specialist (members of one specialty are distinguished by their IDs). Use a recovered Worker selector as the id to continue its saved work. Busy workers receive follow-ups in order, continuing serially if the current handoff is sealed. Supply the plan in spec if the project requires it.", "assignments", "spec?")
		add("stop", "Stop a worker or withdraw a recovered result using its selector. Integrated code stays.", "to", "summary?")
		add("wait", "Wait for a message or a worker result. For a native Team check that isolated platform verification cannot perform, set platform to the required different goos/goarch and summary to the required check after saving work. This releases the session for preferred reassignment. For a check that needs a model login or entry the current Runner lacks, instead set capability to {kind,id} (kind model-login or entry, id the restricted provider or entry identifier such as zhipu or intake) with summary naming the required check; platform may stay empty to match any platform that passes the normal gates, or narrow the search to one goos/goarch. The result reports the live online capability view in bounded categories (counts and states, never Runner IDs): a measured match, a verified absence only when every online Runner including this one is known unavailable (fleet-wide only without a platform narrowing), or no verified matching Runner with availability unknown — unknown never claims absence. If this Runner already reports the capability ready for the accepted platform, cv_wait returns an actionable note to use this Runner or narrow to another platform instead of recording a wait. The wait is a durable structured result; ordinary infrastructure gaps never become questions to the human.", "platform?", "summary?", "capability?")
		add("integrate", "Refresh the target branch and merge finished work. Select worker IDs or recovered Worker selectors, omit integrate for all finished work, or pass [] to sync only.", "integrate?")
		add("review", "Run checks and independent review, or organize a real review roster. Select finished workers by ID or recovered Worker selector to review now, or omit integrate to wait for all. reviewers invites one or more named reviewers in parallel, and the whole roster is recorded as one atomic invitation event before any session starts, each reviewer with its own member id and independent workspace: kind specialist marks a formal scope review the delivery must satisfy — declare a scope only from the confirmed user request, the project rules, or your own explicit decision to include it in this delivery —, kind consult an advisory opinion that never adds a delivery gate, and an empty kind (or omitting reviewers) is the delivery review that can publish. A roster with no unkinded reviewer records its conclusions but runs no delivery: request a delivery review when the complete candidate should be judged. The same invited reviewer may be re-invited with a different kind for a later review — its expertise stays frozen, its member id can never cross into the worker role, and a formal scope already invited stays in the recorded history until satisfied. object names a shared archived artifact (published through CV_ARTIFACT_DIR) to review instead of the candidate: designs and partial results review without any Git change, bound to the content digest, and never publish — pass integrate [] to review now. Supply or update the plan in spec as needed. After fresh human comments, pass carry=true only when the conversation does not affect delivery and the approved work is unchanged: the standing approval of the unchanged candidate is then repeated without re-running checks or review; with reviewers present the review always runs, and the carry is refused when the recorded history no longer supports delivery on its own — a request that changes delivery needs to be handled before a fresh review.", "integrate?", "summary?", "spec?", "carry?", "object?", "reviewers?")
		add("reset", "Record a design reset or its progress: when the same business rule fails across entry points and patching the current case is not the fix, open the systematic rework — state the trigger reason, the affected scope and the current progress in summary, and the reset finding itself in findings (severity reset; omit the id for a new finding, restate an existing reset finding by id and keep it open). The record binds the current candidate and blocks every delivery until a formal review settles it; it organizes nobody by itself. Ordinary talk never records one, and the record can never settle the reset it states.", "summary", "findings")
		add("withdraw_proposal", "Withdraw your pending Issue body proposal when you no longer recommend it. Keeps the current Issue unchanged and continues this turn without asking the human to reject it.")
		add("needs_input", "Ask only for an unresolved decision, information or authorization the human can supply. Check earlier answers and explain what the reply will unblock. Report infrastructure failures through cv_comment instead of asking for permission to retry. Write in plain business language the human can understand: do not rely on internal review IDs (such as F3/F6), commit SHAs, or low-level infrastructure terms, and do not ask for a real-device acceptance environment or test endpoints by default. Converge the question into 1–3 actionable options with your recommendation and the risks and trade-offs; only when deferral is permitted by the agreed acceptance criteria and an external environment limitation genuinely needs a human decision, include the option to ship on existing automated verification and verify after deployment. When the question has explicit answer choices, pass only the real choices in options as an array of strings the human can pick verbatim, and name the one choice you recommend in recommended_option (it must match one option verbatim; omit it for an ordinary free-form question). Options and the recommendation must stay plain, everyday wording a human can act on directly; omit options for an ordinary free-form question. The run pauses here until a human reply arrives. To change the Issue body itself, pass proposed_title and proposed_body (the complete new text) together with the reason in summary; the Server binds the proposal to the current body version and only applies it after the original proposer explicitly accepts it on their channel. Never claim or accept a body change yourself: only the proposer's explicit confirmation entry counts, and ordinary replies or progress questions never authorize it.", "summary", "options?", "recommended_option?", "proposed_title?", "proposed_body?")
		defs = append(defs, commentTool)
		add("no_changes", "Report that the original target already satisfies the request.", "summary")
		add("platform_verify", "Request one bounded cross-platform acceptance re-run of the current uploaded candidate on an authorized idle Runner that actually runs the target platform, when this issue explicitly needs multi-platform acceptance this environment cannot provide. goos names the target GOOS (goarch optionally narrows the architecture); commands are concrete acceptance argv vectors, never a shell string and never credentials; scope declares what the run covers in prose (required cases are never parsed from it). Optionally pass go_cases to name the Go test cases that must actually run and pass: each entry binds command (1-based index into commands), package (exact import path) and test (full test/subtest name); a command's exit status never proves a required case passed — each case is shown with its own passed, failed, skipped or no-result fact in the result, the durable evidence and the Reviewer handoff. The request binds the exact current candidate, baseline and requirement, waits one bounded window, and reports passed or failed with the actual executing platform, entry and per-command evidence, or an explicit untested, still-running or unknown-echo status — never a fabricated pass. When no matching Runner is available or the end lacks the capability, it reports platform re-verify unavailable and the ordinary review, checks and delivery continue without it. Invoke again with identical arguments to re-query an open request or an earlier result without rerunning; when required-case evidence is incomplete, a recovery request listing only the still-missing cases (or an identical case set with a new scope) names a fresh request, and a changed candidate makes earlier results explicitly non-applicable.", "goos", "goarch?", "commands", "scope", "go_cases?")
	case "worker":
		add("done", "Submit your work and describe the result and checks. The harness records the commits. A reply to a follow-up question without edits can use cv_talk alone.", "summary")
		add("sync", "Merge the team's latest integration baseline one-way into your own private checkout. Call it when the Lead has integrated finished teammate work with cv_integrate and your checkout needs that new code. Takes no arguments. Reports the sync status as-is: the merge is skipped as already up to date when the baseline has not advanced; a dirty worktree or a merge conflict aborts cleanly and keeps your uncommitted changes and branch exactly as they were, with the cause and conflicting paths in the error. Your checkout never gains a writable remote.")
	case "reviewer":
		bound := mustObject != ""
		reviewFields := func(required ...string) []string {
			fields := append(required, "scope?", "acceptance?", "evidence?", "architecture?")
			if !bound {
				fields = append(fields, "object?")
			}
			return append(fields, "findings?")
		}
		objectNote := " By default this conclusion judges the whole candidate. Pass object only to explicitly limit it to one shared archived report instead of the candidate; the program resolves and records its content digest, and a conclusion naming an object never publishes the candidate."
		if bound {
			objectNote = " This invitation is bound to one shared archived object; the program already binds its name and content digest, so state the conclusion without naming an object or digest."
		}
		// The three formal review tools keep their own duty and only a short
		// pointer to the environment boundary (#878): the complete rule is
		// stated once in the reviewer role prompt, which a custom reviewer
		// definition cannot replace, so a single real request no longer
		// carries the full rule four times.
		const boundaryPointer = " Follow the environment boundary in your role instructions when judging gaps and waits."
		add("approve", "Formally approve the inspected candidate. State in scope what you actually reviewed, the acceptance situation, the evidence and architecture judgments your approval rests on, and any non-blocking suggestions. Reference every open blocker and evidence gap by id, resolved or overturned with this round's basis (the recorded title and severity are carried over from the history automatically; only the judgment and basis are yours to state): silence never closes a finding and an approval cannot stand on one. State honestly what was verified here and what remains unexecuted."+boundaryPointer+" A simple task may carry only the summary."+objectNote, reviewFields("summary")...)
		add("changes", "Return findings and request changes. Report each defect as a finding — severity blocker for what must be fixed, suggestion for an improvement, gap only for missing evidence the current Runner or an authorized environment could supply — with location, trigger, impact and reproduction basis."+boundaryPointer+" Re-judge tracked findings by id with their new status and basis — the recorded title and severity are carried over from the history automatically; a different severity is refused. State in scope what you actually reviewed and the acceptance situation."+objectNote, reviewFields("summary")...)
		add("wait", "Identify missing evidence that prevents a decision and that the current Runner or an authorized environment could supply. Report each unknown as a finding with severity gap, naming what is missing, the facts already established and a workable next step."+boundaryPointer+" State in scope what you actually reviewed so far."+objectNote, reviewFields("summary")...)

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
	reviewReply   bool
	idleBoard     bool
	readOnlyDir   bool
	boardVisit    *idleBoardRecord
	mb            *sessionMailbox // ordered claim window over the member's inbox (#735)
	initial       []msg           // batches this session's model actually saw; received-logged at CLI start
	mu            sync.Mutex
	receipts      map[string]receipt
	next          operation
	used          bool
	closed        bool
	attempt       int               // 1-based attempt within this member round (fallback order); set by the round loop
	sw            launchSwitch      // the fallback switch this attempt follows; zero on the first candidate (#645)
	launch        *launchSpan       // one actual CLI launch; nil without an attached journal
	answeredLead  bool              // this session sent a private message to the lead
	execIdent     EvidenceIdent     // cv_exec's preallocated evidence identity; Kind empty otherwise
	conclIdent    EvidenceIdent     // the formal conclusion record's preallocated identity; Seq 0 otherwise
	execBodies    map[string]string // cv_exec's run bodies (exit report, full stdout); nil otherwise
	execGaps      []string          // cv_exec's capture gaps (version, start, interruption, drain); nil otherwise

	// The launch's assembled member environment (member base plus the
	// declared-toolchain additions) and its selections. Written once in run
	// before the model process starts and only read by the tool handler
	// afterwards, so concurrent cv_exec calls are read-only safe; both are
	// per-launch values that die with the session — the next member turn
	// reassembles from the current declarations. nil without launch
	// assembly (handoff, idle board, review reply).
	memberLaunchEnv  []string
	memberLaunchSels []execprep.Selection

	handoff         *memberHandoffCapture
	contextLaunch   memberContextLaunch
	native          *memberSession
	nativeEpoch     int
	nativeFacts     memberSessionFacts
	codexBeforeExec map[string]bool
}
type receipt struct {
	key    string
	result modeltools.Result
}

// ---- #642 evidence producers (member lifecycle, messages, cv_* tools) ----
//
// Every cv_* invocation, every message send or refusal and every recorded
// handoff closes one record through the shared evidence contract: one
// pre-allocated per-member sequence pairs concurrent same-name commands and
// duplicate messages one-to-one with their records, the arguments, message
// text and full available output travel as digest-bound originals, and no
// emission ever changes the tool's return or the team's decisions. Capture
// is fail-open: a missing journal (nil in direct calls and tests) or a failed
// spool is a named gap or a note, never a member-visible error.

const evidenceBodyCap = 512 * 1024

// evidenceJournalOf returns the run's shared evidence contract, nil when no
// journal is attached (direct calls and tests) or the attached journal lacks
// the evidence half.
func (t *team) evidenceJournalOf() EvidenceJournal {
	j, _ := t.launch.(EvidenceJournal)
	return j
}

// evidenceInstance exposes the run instance that scopes evidence spool
// names, so a resumed claim never writes into a dead run's spool.
func (t *team) evidenceInstance() string {
	if ji, ok := t.launch.(interface{ journalInstance() string }); ok {
		return ji.journalInstance()
	}
	return ""
}

// evidenceIdent snapshots one record's dispatch identity under the team
// lock: member, role, delegation round and the run instance.
func (t *team) evidenceIdent(kind string, m *member) EvidenceIdent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return EvidenceIdent{Kind: kind, Session: t.session, Member: m.id,
		Role: m.role, Deleg: m.deleg, Inst: t.evidenceInstance()}
}

// emitEvidence closes one evidence record for m, allocating the producer's
// own 1-based per-member sequence. Exactly one sequence per record is what
// lets two identical commands or two identical messages be told apart and
// paired with their own arguments, outcome and times afterwards.
func (t *team) emitEvidence(m *member, rec EvidenceRecord) {
	j := t.evidenceJournalOf()
	if j == nil {
		return
	}
	// The sequence is preallocated by streaming producers (cv_exec) that
	// need the attributable spool open while their source is live; every
	// other record takes the next one here.
	t.mu.Lock()
	seq := rec.Ident.Seq
	if seq == 0 {
		seq = t.nextEvidenceSeqLocked(rec.Ident.Kind, m.id)
	}
	if rec.Ident.Member == "" || rec.Ident.Deleg < 0 {
		rec.Ident.Member, rec.Ident.Deleg = m.id, m.deleg
	}
	inst, session, role := t.evidenceInstance(), t.session, m.role
	t.mu.Unlock()
	if rec.Ident.Member == "" {
		rec.Ident.Member = m.id
	}
	if rec.Ident.Session == "" {
		rec.Ident.Session = session
	}
	if rec.Ident.Role == "" {
		rec.Ident.Role = role
	}
	if rec.Ident.Inst == "" {
		rec.Ident.Inst = inst
	}
	rec.Ident.Seq = seq
	j.EvidenceRecord(rec)
}

// nextEvidenceSeq allocates one 1-based per-kind per-member sequence from
// the team's shared evidence ledger, so a streaming producer can open its
// attributable spool before its source runs and the closed record pairs
// with exactly that sequence.
func (t *team) nextEvidenceSeq(kind, member string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.nextEvidenceSeqLocked(kind, member)
}

func (t *team) nextEvidenceSeqLocked(kind, member string) int {
	if t.evdSeq == nil {
		t.evdSeq = map[string]int{}
	}
	key := kind + "\x00" + member
	t.evdSeq[key]++
	return t.evdSeq[key]
}

// endWorktreeSnapshot records the member workspace while it is still alive
// at a normal end: the actual working directory, HEAD and the dirty state
// including untracked files. It reuses the pre-exec check snapshot reads, so
// every worker — checked or not, native tools or not — gets the same one
// snapshot; after the run cleans the worktree the record still shows what
// the worker actually left. A read failure names a gap instead of guessing
// a clean tree or fabricating a commit.
func (t *team) endWorktreeSnapshot(ctx context.Context, wt string) map[string]string {
	bodies := map[string]string{"bodies/cwd.txt": t.nativeToolWorktreeLabel(wt)}
	commit, dirty, status, gaps := t.checkVersionSnapshot(ctx, wt)
	if commit != "" {
		bodies["bodies/head.txt"] = commit
	}
	switch {
	case dirty == nil:
		// the status read failed; the gap below names the cause
	case status != "":
		body, _ := t.evidenceBody(status)
		bodies["bodies/dirty.txt"] = body
	default:
		bodies["bodies/dirty.txt"] = "clean"
	}
	if len(gaps) > 0 {
		bodies["bodies/gaps.txt"] = strings.Join(gaps, "; ")
	}
	return bodies
}

// emitLifecycle closes one lifecycle record about m: one recorded state
// change of the member's run — dispatched, queued, running, done, failed,
// withdrawn, invited. Fail-open like every emission: no journal or a failed
// spool is a note, never a state change refused.
func (t *team) emitLifecycle(m *member, outcome, cause string, bodies map[string]string) {
	if m == nil || t.evidenceJournalOf() == nil {
		return
	}
	t.emitEvidence(m, EvidenceRecord{Ident: t.evidenceIdent(EvidenceLifecycle, m),
		Outcome: outcome, Cause: cause, StartedAt: time.Now(), EndedAt: time.Now(),
		Bodies: bodies})
}

// evidenceBody keeps a secret-free body within the archive cap while the
// middle of an over-long output stays checkable: the head and the tail are
// kept, the cut is named. The archive-boundary exact replacements run first
// — the claim-scoped absolute path and its realpath, the standalone claim
// key (the claim directory's name is the credential), and configured
// credential environment values, each also in JSON-escaped form — so a
// message, tool argument, result or lifecycle body never carries them;
// redactSecrets runs before the cut, so a credential is never written even
// fragmentarily.
func (t *team) evidenceBody(s string) (string, bool) {
	s = sanitizeUTF8(redactSecrets(t.archiveScrubText(s)))
	if len(s) <= evidenceBodyCap {
		return s, false
	}
	return headCut(s, evidenceBodyCap) + "\n…[middle truncated]…\n" + s[len(s)-evidenceBodyCap:], true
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
	defs := toolsForBound(m.role, t.job.Board, reply, m.mustObject)
	// A wrapper must explicitly opt in. Native CLI restrictions are never a
	// reason to offer a second path to the shell.
	if len(argv) > 0 && slices.Contains(t.models.ShellFallback, argv[0]) && nativeCLIFor(argv) == "" {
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
	gen, nativeEpoch := m.histGen, m.nativeEpoch
	mb := newSessionMailbox()
	m.mbActive = mb
	waiting := hasDirectInput(t.inbox[m.id], m.id)
	t.mu.Unlock()
	if waiting {
		mb.ping()
	}
	return &toolSession{ctx: ctx, team: t, me: m, gen: gen, nativeEpoch: nativeEpoch, reply: reply, defs: memberTools(t, m, reply), prog: newProgressTracker(), receipts: map[string]receipt{}, mb: mb}
}

// execEnv returns the member environment cv_exec runs under. A session
// that launched with declared-toolchain assembly reuses the environment
// already assembled for that launch — the same PATH/JAVA_HOME/GOTOOLCHAIN
// additions and selected read-only grants the member process sees — without
// re-resolving, re-probing or re-provisioning anything (#1164): an earlier
// per-command memberEnv call rebuilt the base environment and silently
// dropped the launch additions. Sessions without launch assembly keep the
// plain member base environment.
func (s *toolSession) execEnv() ([]string, error) {
	if s.memberLaunchEnv != nil {
		return s.memberLaunchEnv, nil
	}
	return s.team.memberEnv(s.me)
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
	label := protocol.SafeActivity(name)
	s.setActivity(label)
	s.prog.setActiveTool("team:call", label)
	defer s.prog.setActiveTool("team:call", "")
	// cv_exec streams its dual output into the record's spool while the
	// command is live, so its attributable identity and sequence are
	// allocated before the run and pair the record afterwards.
	if name == "cv_exec" {
		s.execIdent = t.evidenceIdent(EvidenceTool, m)
		s.execIdent.Seq = t.nextEvidenceSeq(EvidenceTool, m.id)
	}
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
	if err := t.logEvent(s.logContext(), call); err != nil {
		return modeltools.Reply("", err)
	}
	// A reviewer's formal conclusion tool call is itself review evidence:
	// preallocate the tool record's identity before acceptance, so the
	// approval snapshot binds exactly the summary this call emits. Without
	// a journal no record is emitted and nothing may be bound.
	if m.role == "reviewer" && t.evidenceJournalOf() != nil &&
		(name == "cv_approve" || name == "cv_changes" || name == "cv_wait") {
		s.conclIdent = t.evidenceIdent(EvidenceTool, m)
		s.conclIdent.Seq = t.nextEvidenceSeq(EvidenceTool, m.id)
	}
	started := time.Now()
	text, err := s.invoke(name, args)
	if err == nil && name == "cv_assign" {
		s.next.assignID = call.ID
		text = fmt.Sprintf("Request %s recorded, not dispatched yet. Dispatch starts when this turn returns.", call.ID)
	}
	reply := modeltools.Reply(text, err)
	s.receipts[id] = receipt{key, reply}
	// One evidence record per invocation, paired with it by the
	// pre-allocated sequence: the redacted arguments, the result and — for
	// cv_exec — the full output before the reply bound.
	outcome, cause := "ok", ""
	if err != nil {
		outcome, cause = "error", oneLine(protocol.Diagnostic(err.Error()))
	}
	argsBody, argsCut := t.evidenceBody(string(args))
	resultBody, resultCut := t.evidenceBody(reply.Content[0]["text"])
	bodies := map[string]string{"bodies/arguments.json": argsBody, "bodies/result.txt": resultBody}
	var gaps []string
	if argsCut {
		gaps = append(gaps, "bodies/arguments.json truncated at the archive cap")
	}
	if resultCut {
		gaps = append(gaps, "bodies/result.txt truncated at the archive cap")
	}
	kind := EvidenceTool
	ident := s.execIdent
	switch {
	case s.conclIdent.Seq > 0:
		// The formal conclusion's record pairs with the identity its
		// approval snapshot already bound: same sequence, same standing IDs.
		ident, s.conclIdent = s.conclIdent, EvidenceIdent{}
	case name != "cv_exec":
		ident = t.evidenceIdent(kind, m)
	default:
		// The exec run's structured exit facts and the complete redacted
		// stdout join the arguments and result in the same record: exactly
		// one record per invocation, no duplicated archive.
		for rel, body := range s.execBodies {
			bodies[rel] = body
		}
		s.execBodies = nil
		gaps = append(gaps, s.execGaps...)
		s.execGaps = nil
	}
	s.team.emitEvidence(s.me, EvidenceRecord{Ident: ident,
		Outcome: outcome, Cause: cause, StartedAt: started, EndedAt: time.Now(),
		Bodies: bodies, Gaps: gaps})
	kind2 := "tool_result"
	if err != nil {
		kind2 = "tool_error"
	}
	t.logf(s.logContext(), m.id, m.role, kind2, name, reply.Content[0]["text"])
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
	if !s.idleBoard {
		t.rememberCurrent(m, s.gen, name+" → "+history)
	}
	if err == nil {
		s.next.commentOnly = name == commentTool.Name && (!s.used || s.next.commentOnly)
		s.used = true
	}
	// #803: a tool returned — success or failure alike — and the member may
	// have committed in its own checkout. Observe the executing worker's
	// clone once per return after the evidence record closed; discussion and
	// verification reply rounds never sync. The observation is synchronous
	// only through the enqueue point, never waits for the upload, stays
	// fail-open, and never changes this result. Receipt replays return above
	// without observing twice.
	s.observeWorkerToolReturn()
	return reply
}

// legacyReviewerField reports the Reviewer's historical whole-object
// arguments. They are no longer shown in every invitation's schema (the
// bound invitation hides both, and the whole-candidate invitation never
// shows object_digest), but an older client that still sends them must have
// them decoded and passed to the handoff validation rather than silently
// dropped or refused as an unknown argument.
func legacyReviewerField(role, tool, key string) bool {
	if role != "reviewer" {
		return false
	}
	switch tool {
	case "cv_approve", "cv_changes", "cv_wait":
		return key == "object" || key == "object_digest"
	}
	return false
}

func (s *toolSession) invoke(name string, args json.RawMessage) (string, error) {
	// The board is independent of the pending operation. Keep the input
	// seal intact so a later assignment still belongs to the next round.
	board := slices.Contains(boardTools, name)
	if s.next.Action != "" && !board {
		return "", fmt.Errorf("handoff already recorded")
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
		if schema.Properties[k] == nil && !legacyReviewerField(s.me.role, name, k) {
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
	var talkMentionsPresent bool
	var talkMentions []string
	if name == "cv_talk" {
		var err error
		talkMentionsPresent, talkMentions, err = parseTalkMentions(fields)
		if err != nil {
			return "", err
		}
	}
	if board {
		return s.invokeBoard(name, args)
	}
	if name == "cv_exec" {
		var cmd string
		if err := json.Unmarshal(fields["command"], &cmd); err != nil {
			return "", err
		}
		env, err := s.execEnv()
		if err != nil {
			return "", err
		}
		// The launch's declared-toolchain selections travel as explicit
		// read grants again, so a command touching a selected managed
		// release passes the default-deny read boundary exactly like the
		// member process does (#1164).
		execCtx := withMemberToolReadGrants(s.withWorkspaceHistory(s.ctx), s.memberLaunchSels)
		// cv_exec's identity was preallocated by the handler before invoke,
		// so the streaming spool opens under the sequence that pairs the
		// closed record.
		execIdent := s.execIdent
		s.observeCommand(cmd, "started", "")
		// The command is a subprocess of this claim too: record its group for
		// the crash sweep, like every model session — a fallback shell, a
		// build or a test run left behind by a crash is reaped the same way.
		// The evidence half streams the redacted dual output into the record's
		// spool while the command is live and writes the structured exit
		// facts; the sandbox, watchdog tap, whole-stdout return and error
		// wording are exactly the old runIsolatedNotify path's.
		out, execBodies, execGaps, err := s.team.runExecEvidence(execCtx, []string{"sh", "-c", cmd}, s.me.wt, env,
			s.team.evidenceJournalOf(), execIdent, cmd, s.team.recordSession, s.prog.touch)
		s.execBodies = execBodies
		s.execGaps = execGaps
		// The reply stays bounded: the full redacted output lives in the
		// record's bodies/stdout.raw, the bound contracts keep their bytes.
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
			Member     string `json:"member"`
			Artifact   string `json:"artifact"`
			Digest     string `json:"digest"`
			Offset     *int64 `json:"offset"`
			Archive    bool   `json:"archive"`
			Ref        string `json:"ref"`
			Session    string `json:"session"`
			Delegation *int   `json:"delegation"`
			Before     string `json:"before"`
		}
		decoder := json.NewDecoder(bytes.NewReader(args))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			return "", fmt.Errorf("tool arguments: %w", err)
		}
		if req.Archive {
			if req.Ref != "" || req.Digest != "" || req.Offset != nil {
				return "", errors.New("archive listing takes only member, artifact path, session, delegation and before filters")
			}
			return s.team.listArchivedArtifacts(s.ctx, protocol.ArchivedArtifactQuery{Member: req.Member, Path: req.Artifact,
				Session: req.Session, Delegation: req.Delegation, Before: req.Before})
		}
		if req.Session != "" || req.Delegation != nil || req.Before != "" {
			return "", errors.New("session, delegation and before filters require archive:true")
		}
		if req.Ref != "" {
			if req.Member != "" || req.Artifact != "" || req.Digest != "" {
				return "", errors.New("an archive reference takes only an optional byte offset")
			}
			return s.team.readArchiveReference(s.ctx, req.Ref, req.Offset)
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
	if name == "cv_sync" {
		// The worker-owned baseline sync is a direct call, not a recorded
		// handoff: it changes only the member's own checkout and returns the
		// sync status string as-is. Only a worker's non-reply session reaches
		// here — the reply set returns before the role switch offers it, and
		// the reviewer role never declares it.
		return s.team.syncBaseline(s.ctx, s.me)
	}
	if name == "cv_platform_verify" {
		// The Lead's cross-platform re-verify is a direct call too: it must
		// return the outcome and its evidence inside this turn, and it never
		// records a handoff — ordinary review and delivery stay untouched.
		return s.invokePlatformVerify(args)
	}
	var op operation
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&op); err != nil {
		return "", fmt.Errorf("tool arguments: %w", err)
	}
	op.Action = strings.TrimPrefix(name, "cv_")
	if name == "cv_talk" {
		if talkMentionsPresent {
			op.Mentions = talkMentions
		} else {
			op.Mentions = nil
		}
	}
	t, m := s.team, s.me
	// A refused reviewer handoff records only the redacted arguments in the
	// member's own history, so the correction in the next call restates the
	// exact input; every other request keeps its normal summary line.
	refusedArgs := ""
	defer func() {
		if refusedArgs != "" {
			t.rememberCurrent(m, s.gen, name+" request — "+refusedArgs)
			return
		}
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
			if a.ID == "all" {
				return "", fmt.Errorf("all is a reserved team name and cannot be a worker ID")
			}
		}
	case "inbox":
		// Claim through the session mailbox instead of a bare drain: the
		// batch stays attributable until the round's decision covers it or a
		// failure releases it back in order (#735). Each confirmed message
		// closes one received evidence record in the mailbox confirmation.
		return s.claimNow(), nil
	case "talk":
		if op.To == "reviewer" {
			op.To = "review"
		}
		if op.To == "all" {
			// deliverGroup validates mentions atomically before anything is
			// queued, so a refused call records no delivered event anywhere.
			// A reply round delivers like any other round: the group @ wake
			// always runs the answer in its own async goroutine, so it never
			// nests inside this tool call or ping-pong synchronously.
			err := t.deliverGroup(s.ctx, m.id, op.Message, op.Mentions)
			if err != nil {
				outcome, cause := "undelivered", oneLine(protocol.Diagnostic(err.Error()))
				msgBody, _ := t.evidenceBody(op.Message)
				t.emitEvidence(m, EvidenceRecord{Ident: t.evidenceIdent(EvidenceMessage, m),
					Outcome: outcome, Cause: cause, StartedAt: time.Now(), EndedAt: time.Now(),
					Bodies: map[string]string{"bodies/to.txt": op.To, "bodies/message.txt": msgBody}})
				return "", err
			}
			msgBody, _ := t.evidenceBody(op.Message)
			t.emitEvidence(m, EvidenceRecord{Ident: t.evidenceIdent(EvidenceMessage, m),
				Outcome: "delivered", StartedAt: time.Now(), EndedAt: time.Now(),
				Bodies: map[string]string{"bodies/to.txt": op.To, "bodies/message.txt": msgBody}})
			if s.idleBoard && s.boardVisit != nil {
				s.boardVisit.recordTalk(op.To)
			}
			return "Message sent.", nil
		}
		if talkMentionsPresent || len(op.Mentions) > 0 {
			return "", fmt.Errorf("mentions only apply to a group post with to:\"all\"; send a private message without them")
		}
		t.mu.Lock()
		target := t.members[op.To]
		valid := op.To == "review" || target != nil
		t.mu.Unlock()
		if !valid || op.To == m.id {
			return "", fmt.Errorf("unknown teammate or self")
		}
		// queueMessage/deliver are the authoritative delivery check — a
		// member withdrawn between this validity check and the append is
		// refused there, and the refusal is the "undelivered" record below.
		var err error
		resumed := false
		if s.reply {
			err = t.queueMessage(s.logContext(), m.id, op.To, op.Message)
		} else {
			resumed, err = t.deliver(s.ctx, m.id, op.To, op.Message)
		}
		// One send-record per cv_talk invocation: a refusal — an already
		// withdrawn member's closed inbox — is "undelivered" with its cause,
		// never a silent loss or a delivered message.
		outcome, cause := "delivered", ""
		if err != nil {
			outcome, cause = "undelivered", oneLine(protocol.Diagnostic(err.Error()))
		}
		msgBody, _ := t.evidenceBody(op.Message)
		t.emitEvidence(m, EvidenceRecord{Ident: t.evidenceIdent(EvidenceMessage, m),
			Outcome: outcome, Cause: cause, StartedAt: time.Now(), EndedAt: time.Now(),
			Bodies: map[string]string{"bodies/to.txt": op.To, "bodies/message.txt": msgBody}})
		if err != nil {
			return "", err
		}
		if !s.reply {
			s.resumedWorker = s.resumedWorker || resumed
		}
		if op.To == "lead" {
			s.answeredLead = true
		}
		if s.idleBoard && s.boardVisit != nil {
			s.boardVisit.recordTalk(op.To)
		}
		return "Message sent.", nil
	case "withdraw_proposal":
		return t.withdrawProposal(s.ctx)
	case "comment":
		if s.reviewReply {
			s.next = op
			return "Reply prepared. The team will post it on the Issue after this turn.", nil
		}
		if err := t.sink.Comment(s.ctx, protocol.Comment{RequestID: rand.Text(), Role: m.role, Text: op.Message}); err != nil {
			return "", fmt.Errorf("post comment: %s", protocol.Diagnostic(err.Error()))
		}
		t.logf(s.logContext(), m.id, m.role, "comment", "", op.Message)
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
				refusedArgs = redactSecrets(string(args))
				// A refused handoff is not a formal round and not a record
				// failure: the Lead learns no conclusion exists, and the
				// reviewer restates the complete corrected handoff here.
				t.note("lead", fmt.Sprintf("%s's formal %s handoff was refused and nothing was recorded: %s. Text before an accepted handoff is not a formal receipt.", m.id, op.Action, protocol.Diagnostic(err.Error())))
				return "", fmt.Errorf("%v Refused — nothing was recorded; correct and restate the whole handoff in this session.", err)
			}
			if err := t.acceptReviewConclusion(s.ctx, m, &op, s.cand, s.conclIdent); err != nil {
				if op.recordErr != nil || op.recordGap != nil {
					s.next = op // stop this session: the attempted conclusion is settled (failed gap or fatal gap)
				}
				return "", err
			}
			s.sealInput()
			s.next = op
			return fmt.Sprintf("Formal review round %d recorded (%s).", op.recorded.Round, op.Action), nil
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
			return fmt.Sprintf("Design reset round %d recorded.", op.recorded.Round), nil
		}
	case "review":
		for i := range op.Reviewers {
			if op.Reviewers[i].ID == "" {
				return "", fmt.Errorf("reviewer %d needs a member id", i+1)
			}
			if op.Reviewers[i].ID == "all" {
				return "", fmt.Errorf("all is a reserved team name and cannot be a reviewer ID")
			}
		}
		if op.Object != "" {
			if err := t.validateReviewObjectInput(s.ctx, m, op.Object); err != nil {
				return "", err
			}
		}
	}
	s.sealInput() // sealed before the handoff lands: unread pending is not covered
	// One lifecycle record per recorded handoff: the action and its full
	// redacted arguments — a re-review invitation's whole roster, a
	// withdrawal request, a Lead wait — are the original the state change
	// later reads back.
	outcome := "handoff"
	switch op.Action {
	case "wait":
		outcome = "wait"
	case "stop":
		outcome = "withdraw"
	case "review":
		outcome = "review"
	}
	if b, merr := json.Marshal(op); merr == nil {
		body, _ := t.evidenceBody(string(b))
		t.emitEvidence(m, EvidenceRecord{Ident: t.evidenceIdent(EvidenceLifecycle, m),
			Outcome: outcome, StartedAt: time.Now(), EndedAt: time.Now(),
			Bodies: map[string]string{"bodies/handoff.json": body}})
	}
	s.next = op
	return "Handoff received. The team will process it on return.", nil
}

func (t *team) roster() string {
	t.mu.Lock()
	now := time.Now()
	lines := []string{fmt.Sprintf("lead (lead), review (reviewer), workers active: %d, capacity: %d", t.active, t.models.MaxWorkers)}
	for _, id := range []string{"lead", "review"} {
		if m := t.members[id]; m != nil {
			state := t.memberStatusLocked(id)
			if activity := liveActivitySuffix(m, state, now); activity != "" {
				lines = append(lines, fmt.Sprintf("%s (%s, %s)%s", id, m.role, state, activity))
			}
		}
	}
	for _, id := range t.order {
		m := t.members[id]
		spec := ""
		state := t.memberStatusLocked(id)
		activity := ""
		if m != nil {
			if m.prof != nil {
				spec = ", specialist " + m.prof.def.ID
			}
			activity = liveActivitySuffix(m, state, now)
		}
		lines = append(lines, fmt.Sprintf("%s (worker, %s%s)%s", id, state, spec, activity))
	}
	for _, id := range t.revOrder {
		if id == "review" {
			continue // already named in the header line
		}
		m := t.members[id]
		if m == nil {
			continue
		}
		state := t.memberStatusLocked(id)
		desc := state
		if m.prof != nil {
			desc += ", specialist " + m.prof.def.ID
		}
		if m.kind != "" {
			desc += ", " + m.kind + " review"
		}
		lines = append(lines, fmt.Sprintf("%s (reviewer, %s)%s", id, desc, liveActivitySuffix(m, state, now)))
	}
	lines = append(lines, t.recoveredRosterLocked(false)...)
	t.mu.Unlock()
	if defs := specialistList(t.models); len(defs) > 0 {
		lines = append(lines, "available specialists:")
		lines = append(lines, defs...)
	}
	return strings.Join(lines, "\n")
}
