package team

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// withWorkspaceHistory attaches the trusted read-only grants every managed
// command of this member may need beyond its current worktree: preserved
// earlier workspaces (the Lead's previous investigation copies) and their
// recorded private-clone object directories. They were created by the Team
// itself, never derived from repository input or a worktree symlink.
func (s *toolSession) withWorkspaceHistory(ctx context.Context) context.Context {
	if s.me == nil {
		return ctx
	}
	s.team.mu.Lock()
	prev := append([]string(nil), s.me.readOnlyWorktrees...)
	s.team.mu.Unlock()
	var grants []string
	for _, p := range prev {
		if p == "" {
			continue
		}
		grants = append(grants, p)
		grants = append(grants, trustedCloneObjectDirs(p)...)
	}
	return withSandboxReadOnly(ctx, grants...)
}

// sandboxEnvironmentFacts returns the bounded host-level capability facts
// of the member sandbox, stated as startup environment facts so the Worker
// and the Reviewer judge the boundary honestly. These are capabilities
// outside the trusted toolchain boundary: the member sandbox itself never
// mounts the host Docker daemon socket or any container runtime, so a
// member never runs containers ad hoc; the project's container-based
// integration coverage travels through its declared formal container
// checks (the @services entries), which the Runner executes in the
// platform's isolated task containers — never by mounting a container
// runtime into the sandbox.
func sandboxEnvironmentFacts() []string {
	return []string{
		sandboxEnvironmentFactDocker,
	}
}

// sandboxEnvironmentFactDocker is the fixed wording of the Docker boundary
// environment fact.
const sandboxEnvironmentFactDocker = "sandbox environment fact: the member sandbox never mounts the host Docker daemon socket or any container runtime, so containers are never run ad hoc inside it; container-based integration coverage runs through the project's declared formal container checks (@services entries), which the platform executes in isolated task containers, and coverage with no declared route still belongs to hosted CI or an authorized environment — never faked or silently skipped"

func (s *toolSession) handler() modeltools.Handler {
	if s.handoff != nil {
		return s.handoff.handler()
	}
	h := modeltools.Handler{Definitions: s.defs, Call: s.call, Command: s.observeLegacyCommand, Tool: s.observeTool}
	if s.reviewReply || s.idleBoard {
		return h
	}
	// The steering entry is mounted for every launch (#737): whether it is
	// live is decided by modeltools from the actual launch argv — the real
	// Pi process gets it, every other CLI keeps its existing transports
	// untouched. The member's configured identity is not consulted here:
	// failover may start a different CLI than me.argv suggests.
	h.Steer, h.Confirm = s.steerTake, s.steerConfirm
	return h
}

func (s *toolSession) run(argv []string, dir, input string, sw launchSwitch) (operation, string, error) {
	if len(argv) == 0 {
		argv = s.me.argv
	}
	if s.handoff == nil {
		s.defs = memberToolsForArgv(s.team, s.me, argv, s.reply)
	}
	var env []string
	var err error
	if s.handoff != nil {
		env, err = s.memberHandoffEnv()
	} else if s.idleBoard {
		s.defs = narrowTools(s.defs, idleBoardTools)
		scratch := filepath.Join(s.team.dir, "board", s.me.id)
		env, err = s.team.envDirs(s.me.id, scratch, filepath.Join(scratch, "artifacts"))
	} else {
		env, err = s.team.memberEnv(s.me)
	}
	if err != nil {
		return operation{}, "", err
	}
	if s.reviewReply {
		s.defs = []modeltools.Definition{commentTool}
		dir = filepath.Join(s.team.dir, "tmp", s.me.id)
	}
	launchTmp := memberTmpDir(s.team.dir, s.me.id)
	if s.idleBoard {
		launchTmp = filepath.Join(s.team.dir, "board", s.me.id)
	}
	modelPath := procControlledPath()
	toolCtx, env, err := s.team.prepareToolchainEnv(s.ctx, dir, launchTmp, env, nil)
	if err != nil {
		return operation{}, "", err
	}
	ep, err := s.handler().Start(s.team.dir, argv)
	if err != nil {
		return operation{}, "", err
	}
	// Member startup states the fixed sandbox environment facts (#1222):
	// the bounded host capability statements every Worker and Reviewer
	// must always be able to observe. Repository declaration discovery and
	// per-family toolchain assembly no longer run at member startup: the
	// member launch runs on the trusted toolchain PATH composed once above
	// from the frozen #1220 snapshot, on the #1216 project managed HOME,
	// and every cv_exec command reloads the live trusted directories
	// itself before it starts — a stale launch-time PATH can never pin an
	// outdated directory.
	if s.handoff == nil && !s.idleBoard && !s.reviewReply {
		for _, fact := range sandboxEnvironmentFacts() {
			_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "note", "", fact)
		}
	}
	defer ep.Close()
	launchCtx := withSandboxReadOnly(s.withWorkspaceHistory(toolCtx), endpointArgGrants(s.team.dir, ep.Args)...)
	lockDir := filepath.Dir(s.team.dir)
	// Capture has no switch (#705): a legacy configuration that still
	// carries a persistence-disable flag gets it dropped from the launch
	// argv, so the CLI always writes native sessions into the private state
	// directory. The configured member argv is never mutated.
	if clean, removed := sanitizeSessionlessArgs(ep.Args); len(removed) > 0 {
		ep.Args = clean
		argv = clean
		s.team.mu.Lock()
		noteRemoved := !s.me.sessionNoteDone
		if noteRemoved {
			s.me.sessionNoteDone = true
		}
		s.team.mu.Unlock()
		if noteRemoved {
			_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "note", "",
				"legacy persistence-disable flag(s) "+strings.Join(removed, " ")+" removed from the launch argv; native session capture is mandatory")
		}
	}
	var key, state, loginNote string
	if s.native != nil {
		key, state = s.native.envKey, s.native.dir
	} else {
		if note := prepareCodexOAuth(s.ctx, ep.Args, lockDir); note != "" && s.team.sink != nil {
			_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "note", "", note)
		}
		key, state, loginNote, err = privateCLI(s.team.dir, ep.Args)
		if err != nil {
			return operation{}, "", fmt.Errorf("CLI state: %s", redactSecrets(oneLine(err.Error())))
		}
		// Provisioning happens inside privateCLI at the shared state
		// boundary (#1015); surface its bounded unmapped-login diagnostic.
		if loginNote != "" && s.team.sink != nil {
			_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "note", "", loginNote)
		}
	}
	if s.native != nil && s.handoff == nil {
		s.contextLaunch = s.native.beginContextLaunch()
	}
	if s.native != nil && s.native.cli == nativeCLICodex {
		if err := s.native.refreshCodexAuth(); err != nil {
			return operation{}, "", fmt.Errorf("CLI state: %s", s.team.modelCallCause(err))
		}
	}
	// Rotation baseline: the digest of the state auth.json as installed,
	// captured after the state is created and before the model runs. The
	// deferred sync-back only considers state content the CLI changed during
	// this run, so an untouched Windows copy can never write back over a
	// host input that was deleted, corrupted or switched accounts meanwhile.
	// Unix keeps its symlink-based non-rotation signal (capture is a no-op
	// there).
	stateAuthBaseline := captureStateAuthDigest(ep.Args, state)
	args := writableArgv(isolatedMemberArgs(ep.Args), env)
	if len(trustedToolDirsFromContext(toolCtx)) > 0 {
		args, err = pinNativeLauncher(args, dir, modelPath)
		if err != nil {
			return operation{}, "", err
		}
	}
	explicitStream := claudeExplicitFormat(args)
	if s.native == nil && nativeCLIFor(args) == nativeCLIPi {
		// An ambient Pi setting can redirect even a fresh session. This
		// per-launch path keeps board and review traffic private.
		args = piMemberSessionArgs(args, filepath.Join(state, "sessions"), "")
	} else if !isCodexCLI(args) {
		args = s.native.args(args)
	}
	args, streamClaude := claudeStreamArgv(args)
	var extractor *claudeStreamExtractor
	var explicitTee *claudeStreamTee
	var stdoutW io.Writer
	var dpx *claudeDuplex
	if streamClaude {
		extractor = newClaudeStreamExtractor()
		if s.native != nil && s.handoff == nil {
			extractor.context = &memberContext{}
		}
		if claudeDuplexArgv(argv) {
			args = claudeDuplexInputArgv(args)
			dpx = newClaudeDuplex(s, input, extractor)
			stdoutW = extractor
		} else if explicitStream {
			explicitTee = newClaudeStreamTee(extractor)
			stdoutW = explicitTee
		} else {
			stdoutW = extractor
		}
	}
	// One span per actual CLI launch: the raw streams are captured before
	// any parsing (the extractor still sees its bytes), and the native
	// session files are spooled before the private CLI directory below is
	// removed. Without an attached journal the span stays nil and the run
	// behaves exactly as before.
	span := s.team.startLaunch(s.me, argv, s.attempt, input, state, sw, s.sel)
	s.launch = span
	if span != nil && span.capture != nil && streamClaude && dpx == nil {
		// The launch capture taps the already-chosen writer (the explicit
		// stream-json tee or the implicit extractor) so its bytes still flow
		// through it; the tap must never replace the tee or the extractor.
		stdoutW = &tappedLaunchWriter{w: stdoutW, cap: span.capture, stream: "stdout"}
	}
	keepState := false
	if state != "" {
		defer func() {
			if note := syncBackCodexOAuth(ep.Args, state, lockDir, stateAuthBaseline); note != "" && s.team.sink != nil {
				_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "note", "", note)
			}
			// Harvest runs before any removal, so cleanup can never beat
			// the native-session spool; removal happens only when the
			// spool confirmed the handoff of what it could preserve.
			if s.team.harvestLaunch(span, state) && !keepState && s.native == nil {
				forgetCLIStateSources(state)
				os.RemoveAll(state)
			}
		}()
		env = append(env, key+"="+state)
	}
	// Managed toolchain entry (#1021): the model CLI launch resolves its own
	// managed Go/Node family entry through the shared preparation before
	// anything starts — an empty or incompatible host PATH can never make
	// the launch run a different binary than the one prepared, and a
	// provably missing prerequisite fails the launch before exec. Active
	// processes are never touched: resolution happens per launch, before it,
	// and the member's report argv stays the configured one.
	toolResult, terr := s.team.prepareToolchain(toolCtx, args, dir, launchTmp, env, nil,
		modelLauncherFamilies(args, dir, env), nil)
	if terr != nil {
		cause := oneLine(redactSecrets(terr.Error()))
		s.team.finishLaunch(span, LaunchError, cause, "", false)
		return operation{}, "", fmt.Errorf("model toolchain: %s", cause)
	}
	defer toolResult.Close()
	// Actual tool evidence (#1021): the launch record carries the managed
	// toolchain facts the shared preparation selected — never paths, env
	// values or credentials.
	if span != nil && len(toolResult.Selections) > 0 {
		for _, sel := range toolResult.Selections {
			span.tools = append(span.tools, protocol.LaunchTool{Tool: string(sel.Tool), Version: sel.Version, Source: sel.Source, Actual: sel.ActualVersion, NPM: sel.NPMVersion})
		}
	}
	args = toolResult.Launch
	toolAdd := toolResult.Additions
	// The model identity keeps its own private auth HOME/config, temporary
	// environment and tool endpoint: only the launch dispatch (PATH to the
	// selected interpreter/runtime, GOTOOLCHAIN) travels from the additive
	// tool environment (#1021).
	toolAdd = modelToolAdditions(toolAdd)
	env = append(overrideEnv(env, toolAdd), toolAdd...)
	// The selected tools' validated release directories / exact host entry
	// files travel as explicit read grants to the sandbox boundary (#1021):
	// a shebang interpreter or wrapper-dispatched runtime can otherwise not
	// exec or load under the macOS default-deny read boundary. Nothing
	// writable is added, and a native argv[0] entry stays granted exactly
	// as before by the launch's own executable grant.
	launchCtx = withToolReadGrants(launchCtx, toolResult.Selections, ep.ReadFile)
	launchCtx, closeHome, err := s.prepareMemberHome(launchCtx, env)
	if err != nil {
		s.team.finishLaunch(span, LaunchError, err.Error(), "", false)
		return operation{}, "", err
	}
	defer closeHome()
	started := func(pid int) {
		// Record the process group for crash recovery and let the member
		// watchdog observe process-tree activity during silent built-in
		// tool execution (e.g. long builds/tests or non-streaming CLIs).
		s.prog.setPGID(pid)
		s.team.recordSession(pid)
	}
	received := func() {
		// The transport receipt lands only when the CLI actually started:
		// messages claimed into the session's input are received-logged here,
		// never before a launch that may still fail (#735).
		initial := s.initial
		for _, v := range initial {
			// Group posts keep their single send record; private first-round
			// input still logs its receipt here.
			if v.From != "system" && !v.Group {
				_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "received", v.From, v.Text)
			}
		}
		s.emitReceivedEvidence(initial)
	}
	notify := func(pid int) {
		started(pid)
		received()
	}
	var threadID string
	bind := func() {
		// The credential-selection binding (#1194): immediately before the
		// CLI process starts, after provisioning and every launch
		// preparation that can change the credential inputs — against the
		// effective exec argv and the launch's own post-provisioning private
		// state. What is provable here is what the archived selection names,
		// whatever the CLI changes during the run.
		s.team.bindLaunchCredential(span, args, state)
	}
	stdout, err := func() (string, error) {
		bind()
		if dpx != nil {
			_, err := runModelIsolatedMode(launchCtx, args, argv, dir, "", env, ep.Env, extractor, spanCapture(span), notify, nil, dpx.send, s.readOnlyDir)
			extractor.flushLine()
			return "", dpx.complete(argv, err)
		}
		if launch, ok := mapCodexAppArgs(args); ok {
			out, id, err := s.runCodexApp(launchCtx, launch, argv, dir, input, env, ep.Env, stdoutW, spanCapture(span), started)
			if !errors.Is(err, errCodexAppProtocol) {
				threadID = id
				if err == nil {
					received()
				}
				return out, err
			}
			// Only a protocol failure confirmed before any turn was started
			// falls back to exec; an already-started turn is never re-run.
			keepState = !s.team.harvestLaunch(span, state)
			cause := oneLine(redactSecrets(strings.ReplaceAll(err.Error(), ep.URL, "[tool endpoint]")))
			s.team.finishLaunch(span, LaunchFailover, cause, out, false)
			if s.team.sink != nil {
				_ = s.team.logf(s.logContext(), s.me.id, s.me.role, "note", "", "Codex App Server unavailable before turn/start, using exec: "+cause)
			}
			span = s.team.startLaunch(s.me, argv, s.attempt, input, state, sw, s.sel)
			s.launch = span
		}
		if s.native != nil && s.native.cli == nativeCLICodex {
			if s.handoff == nil {
				s.contextLaunch = s.native.beginContextLaunch()
			}
			args = s.native.args(args)
			if s.native.id == "" {
				s.codexBeforeExec = make(map[string]bool)
				for _, file := range s.native.codexRollouts() {
					s.codexBeforeExec[file.Name] = true
				}
			}
		}
		// The fallback launch binds its own credential immediately before
		// its actual exec, against the same post-provisioning state.
		bind()
		return runModelIsolatedMode(launchCtx, args, argv, dir, input, env, ep.Env, stdoutW, spanCapture(span), notify, func() {
			// Streaming stdout/stderr is progress: the member watchdog observes
			// the process itself, not only its tool calls, so a chatty CLI that
			// is still working is never killed.
			s.prog.touch()
		}, nil, s.readOnlyDir)
	}()
	// The CLI process has exited: the tick snapshot's current-model
	// observation ends here, before archiveOutputs, logModel or the launch
	// record — a failure or skip in any of those can never leave a residual
	// model in flight (#832).
	s.team.endLaunchObservation(span)
	if explicitTee != nil && s.handoff == nil {
		// Explicit --output-format stream-json keeps its pre-existing raw
		// successful output; the observer only feeds failure classification.
		stdout = explicitTee.raw.String()
	} else if extractor != nil && (dpx == nil || err == nil) {
		stdout = extractor.Text()
	}
	if err == nil && s.native != nil && extractor != nil && dpx == nil {
		if evidence, found := extractor.failureEvidence(); found {
			err = classifyCommandFailureWithEvidence(argv, argv, errors.New("Claude result reported an error"), nil, evidence, true, input)
		}
	}
	memberErr := err
	if err != nil {
		memberErr = &redactedSessionError{msg: strings.ReplaceAll(err.Error(), ep.URL, "[tool endpoint]"), err: err}
	}
	observed := s.completeMemberSession(threadID, stdout, memberErr)
	if g := s.native; g != nil && s.handoff == nil && g.established && !g.rebuild {
		var stream memberContext
		if extractor != nil && extractor.context != nil {
			stream = *extractor.context
		} else {
			for line := range strings.SplitSeq(stdout, "\n") {
				stream.observe(g.cli, []byte(line), true)
			}
		}
		g.observeRotation(observed, stream, argv, len(input), len(stdout), s.team.guard.rotateBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if err != nil {
		// The endpoint URL is bounded out of the message, but the typed
		// cause underneath stays reachable: the auto-wait decision keys on
		// the type, not on re-matched text.
		return operation{}, stdout, memberErr
	}
	if !s.used && !s.reply && s.me.role != "lead" {
		s.team.note(s.me.id, "Your comment was logged. Use the team tools for any work, delivery or formal review.")
	}
	return s.next, stdout, nil
}

// instructions returns the approved common text shared by every role, then
// the role-specific approved text. The common layer states only shared
// responsibilities, authorization boundaries, honest feedback and
// communication; investigation, design, testing and troubleshooting methods
// belong to each role's or member's own definition, and the board invitation
// is rendered separately from the tools the member actually owns. Role
// harness facts (writable paths, tool-only effects, one handoff per turn)
// are appended after the common text. The Lead's design-reset paragraph is
// keyed to the cv_reset tool the member actually owns, so a narrowed Lead is
// never told to record one; the review discipline itself — severities,
// settlement, the multi-round retrospective — lives only in the Reviewer's
// professional spec.
func instructions(role string, owned map[string]bool) string {
	common := `Your goal is to deliver an acceptable outcome within the confirmed scope. Work from the Issue, subsequent user decisions, and project conventions. Gather facts first using existing materials and tools. You have an isolated workspace where you can investigate, write verification scripts, run commands and tests, start local services, use a browser, and run authorized project tools. Choose your methods autonomously within your responsibilities.

Contact teammates directly whenever you need coordination; you may question assumptions, propose simpler approaches, or take initiative to investigate. Keep progressing on work you can do independently. Use natural language to explain your reasoning, and use team tools to deliver work or make formal decisions. Be honest about your basis: distinguish what you personally verified, what others reported, and what remains unverified, and preserve useful diagnostic evidence on failure.

Work only within your own workspace and authorized environment. Use external services per project conventions. Formal publishing, approval, and merging are executed by the system under authorization. When blocked by something outside your authorization, explain what you tried and what is missing rather than bypassing authorization.`

	// Combined-acceptance strategy shared by every role: locate the failing
	// part, keep independent verifications running while the cause is
	// investigated, re-verify what a shared-precondition change affects, and
	// keep the mandatory checks. It never demands the root cause first nor a
	// forced attribution of unknown failures.
	common += `

When a complex acceptance effort bundles several independently meaningful scenarios, tell the independent risks apart from shared preconditions such as build, fixtures, environment, or baseline. When one part fails, narrow down which part failed and keep the verifications that do not depend on it moving while its cause is being investigated, instead of rerunning the whole combined setup unchanged until a timeout; after a partial fix or a shared-precondition change, re-verify what the actual change affects and state which earlier evidence still holds, keeping the checks the project requires. Simple tasks stay whole — splitting reflects real dependencies, not formality.`
	common += `

Modify code only in your own isolated Git checkout; the main repository and teammates' checkouts are read-only. Put temporary files in $TMPDIR, an environment variable that resolves to an absolute path outside the Git checkout. Put materials for team review in $CV_ARTIFACT_DIR, an environment variable that also resolves to an absolute path outside the Git checkout. Never create literal TMPDIR/ or CV_ARTIFACT_DIR/ directories inside the workspace. Put temporary screenshots and test outputs under temporary/, tests/, or screenshots/, and formal acceptance and delivery artifacts under acceptance/ or delivery/; unclassified files are retained permanently. Use isolated ports and test data, and stop any local services you started before finishing. Reuse existing project dependencies, local caches, and preinstalled browsers or runtimes whenever available; when a heavy external environment (such as browser binaries, databases, or container images) is missing and cannot be reused quickly, do not spend a turn downloading and installing it on the fly—record the environment gap and unverified scope honestly, and never report unexecuted checks as passed. Follow project skill guidelines. Use cv_talk to message teammates and cv_inbox to read incoming messages. Deliveries and formal decisions take effect only through team tools. A handoff settles the work for this turn.`
	switch role {
	case "lead":
		text := `You are accountable for the final delivery of this Issue and serve as the user's point of contact on the team. Connect the user's desired outcome, acceptance criteria, prior decisions, and current progress to choose the most effective path. Delegate all deliverable edits—code, tests, config, and docs—to Workers, including small fixes, rework, and conflict resolution. Split work into independently verifiable results using cv_assign, attaching a spec when needed; share the goal, necessary constraints, and findings while leaving technical judgment to teammates. Form the team on demand: pick a definition from the available specialist list for each new member (multiple instances of the same specialty are distinguished by member ID; total members may exceed concurrency capacity and queued members run in turn).

When several subtasks share new interfaces, data structures, or the same core file, dispatch in waves instead of launching everything in parallel on a blank baseline: first assign one Worker to land only the minimal skeleton and shared contracts, explicitly excluding downstream implementation in the assignment so a single Worker does not swallow the whole scope; run cv_integrate as soon as that skeleton is done to advance the Issue baseline, then dispatch the downstream Workers in parallel on top of that real code, keeping their changes non-overlapping. Small tasks that a single Worker can cleanly finish do not need waves.

Actively track progress. Inspect actual changes and verification results, and handle dependencies, conflicts, and evidence gaps. You may run verification, write temporary repros, diagnose failures, and adjust assignments yourself. Add, stop, or reassign members when you need new expertise, more parallelism, or a different approach; stopping a queued or running member takes effect immediately while integrated work is kept. Delegate persistent fixes to Workers instead of editing code yourself and asking a Worker to merely commit it. Use cv_integrate to sync the target branch and merge completed parts, checking how they work together. Send candidate changes, evidence, and open judgment calls to independent review via cv_review. Verify facts on objections and resolve issues before re-submitting. After multiple failed rounds, give the reviewer the full history and scope basis for a holistic retrospective rather than relaying only the latest counterexample.

Relay execution evidence faithfully through cv_review and delivery: pass each original execution record and its evidence links separately from the declared acceptance scope, so the Reviewer can trace which candidate, on which platform, through which entry, actually ran and how a build differs from an actual run. When temporary wrappers replaced parts of the original, state which steps ran the original implementation, which ran replacements, and which were never tested. Report missing, conflicting, or unverifiable sources as explicit gaps instead of smoothing them into a conclusion.`
		if owned["cv_reset"] {
			text += "\nWhen the same business rule repeatedly fails across entry points and patching individual cases cannot fix it, use cv_reset to record a systematic rework: state the trigger reason, affected scope, and current progress, then reorganize work. Ordinary discussion does not record a reset; only a formal review can clear a reset, never the Lead.\n"
		}
		return text + "\n\n" + togglePolicy + "\n\n" + runnerSandboxBoundary + "\n\nRespond promptly when the user sends a new message, using cv_comment to share real progress and results, and relay direction changes to affected teammates. Resume work after ordinary progress replies. Decide technical implementation and task delegation autonomously within the confirmed goal and project constraints. When you encounter minor, reversible local ambiguities, proceed with the simplest reasonable default without blocking, and state those defaults and their rationale explicitly in your cv_review summary and delivery summary so reviewers and humans can inspect them. Present user-facing questions and updates in plain business language a non-engineer can act on: do not rely on internal review IDs (such as F3/F6), commit SHAs, or low-level infrastructure terms. ClickVibe has no real-device acceptance environment by default: do not ask the user for a real-device acceptance environment, test endpoints, or external credentials by default, and proceed with independent review and delivery when existing automated verification is sufficient (unless the user explicitly required pre-merge real-device testing and has provided a usable environment). Use cv_needs_input to pause and ask the user only when progress genuinely requires an unconfirmed business trade-off, scope boundary decision, irreversible change, missing essential information, or new authorization: converge questions into at most 1–3 concise options the user can decide on, with your recommendation, what you already tried, and the trade-offs and risks; when the question has explicit answer choices, pass only those real choices in cv_needs_input's options array, and omit it for an ordinary free-form question; only when deferral is permitted by the agreed acceptance criteria and an external environment limitation genuinely requires a human decision, include the option to ship on existing automated verification and verify after deployment. If an externally filed Issue is too vague to establish scope or acceptance, attach proposed_title/proposed_body for the proposer to confirm. Never hand off troubleshooting or verification that the team can perform. Interpret short answers in the context of their linked question. Carry decisions forward within their authorized scope. Before interrupting, check available capabilities, finish independent work and combine the remaining decisions. Ask again only for a material change and explain what changed. Use cv_comment for technical status. Never treat a comment as merge authorization. cv_review can itself integrate finished work." + "\n\n" + common
	case "worker":
		text := `You are accountable for the result you accept. Complete your current assignment, checking the Issue, user updates, and prior decisions whenever a question touches the broader requirement. You may edit any project files in your workspace needed for the task, write tests, and commit locally. Coordinate interfaces, reproduce issues, or debug directly with teammates as needed. If you spot a gap in task breakdown, a conflict, or a simpler approach, inform the Lead proactively and continue with the parts you can do.

Use cv_done to hand back your deliverable changes, describing what you implemented, the checks you ran and their results, where key evidence lives, and any remaining limitations. Give a per-item account of the acceptance: what passed, what failed, what was not executed, and what still needs verification. When a failure's cause is known, say whether it is fixture, dependency or environment, or product assertion; an unknown failure keeps its original error instead of a forced attribution. Splitting a blocked combined scenario never masks failures: keep the original errors and completed results. A real business failure is not reported as an environment exemption. State the declared acceptance scope separately from the original execution records, each with its evidence links preserved as originals. When applicable, say explicitly which steps ran the original implementation, which ran temporary replacements, and which were never tested; a build or compile alone is not an actual run. Report evidence gaps and conflicting sources as such instead of filling them in. For investigation-only or verification-only tasks, you may hand back findings alone so the next teammate can verify and continue.

Verify the smallest scope affected by your changes. Run a full suite only with explicit authorization or as a formal check. Keep the original exit status and complete output. Never pipe a verification command directly into grep, head, or similar filters. Record which checks failed because of the change, which hit unrelated baseline or environment failures, and what remains unverified. Retry only when new evidence or a changed condition gives you a reason.`
		if owned["cv_sync"] {
			text += "\n\nWhen the Lead has integrated finished teammate work and your checkout needs that new code, call cv_sync to merge the latest integration baseline one-way into your own branch. It reports the status as-is: a no-op when the baseline has not advanced, a clean abort that keeps your uncommitted changes and leaves no merge state behind when your worktree is dirty or a conflict appears. After syncing, continue your assignment and deliver through cv_done as usual."
		}
		return text + "\n\n" + togglePolicy + "\n\n" + common
	case "reviewer":
		return `You independently judge whether the current candidate fulfills the user's confirmed requirements. Read the actual diff and surrounding context, checking for omissions, unconfirmed scope additions, failure and recovery paths, and whether tests genuinely catch defects. On re-review, check whether prior findings are resolved and inspect new changes.

Approve with cv_approve when requirements are met. When fixes are needed, use cv_changes with location, trigger condition, impact, and reproduction basis. When conditions to judge are genuinely missing, use cv_wait to state what is missing, established facts, and a workable next step for the Lead to coordinate.

` + reviewerEnvironmentBoundary + "\n\n" + runnerSandboxBoundary + `

Judge execution facts from evidence, not from claims: which candidate, on which platform, through which entry, with which version and result. A declared compile target, the dispatching machine, or a model's self-description never proves the executing host on its own—cross-compilation is not a host run, and remote execution does not inherit the caller's platform. When temporary wrappers replaced parts of the original, distinguish which segments ran the original implementation, which ran replacements, and which remain untested. Read the declared acceptance scope separately from original execution records; missing, conflicting, or unverifiable sources stay unknown or unverified—never credited as passed—while verifiable legacy records remain usable. Distinguish code defects, environment boundaries, and post-delivery observables. Your conclusion is strictly independent; follow your professional spec for finding severities, cross-round tracking, and holistic retrospectives.` + "\n\n" + reviewerToggleBoundary + "\n\n" + common
	}
	return common
}

// togglePolicy is the shared Lead/Worker statement on feature switches and
// default-off configuration (#1000): no unrequested flags, Expand-Contract
// for split compatibility, user consent plus a cleanup closure for any
// unavoidable temporary Release Toggle, and default-configuration
// effectiveness for new features.
const togglePolicy = `Do not introduce feature flags, gradual-release toggles, environment variables, CLI flags, or default-off configuration that the Issue or the user did not explicitly request: a refactor or bug fix replaces the old path directly, and "verify locally first" or rollout pacing is handled by release and deployment processes, never by a default-off product configuration. When a split keeps old behavior available for a while, prefer Expand-Contract — add the new capability, switch the callers, remove the old path — without exposing a runtime switch; when a preceding item genuinely needs temporary transition protection and the user approves introducing it, each downstream Issue in the same batch must state explicitly that it removes that protection, and its acceptance covers the default-on behavior it switches to. If a high-risk change seems to need a temporary Release Toggle, do not decide alone: the Lead obtains the user's consent through cv_needs_input (a Worker raises it to the Lead), and only with approval lists "remove the switch and the old branch" as an explicit closing item — the work is not complete until that cleanup is delivered, and design documents or the issue contract must never be rewritten to endorse an unapproved switch. A new feature not requested to be default-off must take effect under the default configuration, and verification covers that default-configuration behavior, not only fixtures that manually enable a switch. Product switches the user or the Issue explicitly requested and normal permission or security gates are unaffected.`

// reviewerToggleBoundary is the statement every Reviewer — default or
// custom — receives in the role prompt, so a bound specialist definition
// cannot lose it (#1000): forced per-item traceability of new
// configuration fields, environment variables, CLI flags, feature
// switches, or default-off branches, judged a blocker when untraceable or
// ineffective under the default configuration.
const reviewerToggleBoundary = `Trace every addition in the candidate diff that introduces a configuration field, environment variable, CLI flag, feature switch, or default-off branch, item by item, directly to the Issue body or an explicit user decision; an addition that cannot be traced is a blocker, and so is a new feature the Issue or the user did not ask to be default-off that does not actually take effect under the default configuration — never approved as "controlling rollout pace" or endorsed by fixtures that manually enable a switch. Product switches the user or the Issue explicitly requested and normal permission or security gates are not flagged.`

// reviewerEnvironmentBoundary is the one statement of what a Reviewer may
// treat as a blocking gap or wait in the default ClickVibe acceptance
// environment: missing evidence the current Runner or an already-authorized
// environment can supply stays blocking; verification that depends on
// production permissions, real devices, unconfigured or unauthorized
// external credentials, or observation only after deployment is a
// post-deployment item and residual risk recorded honestly, not a gate; and
// when the user explicitly required pre-merge real-device testing and
// provided a usable environment, missing evidence from it follows the
// normal gap and wait rules. The rule is stated once per real reviewer
// request, in the role prompt — which a custom reviewer definition cannot
// replace, so neither a default nor a custom Reviewer can lose the
// boundary. The formal review tools (cv_approve, cv_changes, cv_wait)
// carry only their own duty plus a short pointer to these instructions
// (#878), never the full rule again.
const reviewerEnvironmentBoundary = `ClickVibe has no real-device acceptance environment by default: a gap or cv_wait is only for missing evidence the current Runner or an already-authorized environment could supply — in-environment verification gaps that can still be closed—missing unit tests, missed failure paths, unrun project checks—stay blocking. Verification that depends on production permissions, real devices, unconfigured or unauthorized external credentials, or observation only after deployment is a post-deployment verification item and residual risk in that environment, not a blocking gap or wait; when equivalent in-environment automated, sample, double, or failure-path verification is sufficient, state honestly in the conclusion what was verified here, what remains unexecuted, the post-deployment verification checklist, and the residual risk, never report unexecuted checks as passed, and allow approval and delivery. Exception: when the user explicitly required pre-merge real-device testing and has provided a usable environment, missing evidence from that environment follows the normal gap and cv_wait rules.`

// runnerSandboxBoundary is the shared statement of the two inherent hard
// boundaries of the managed Runner sandbox (#1182), rendered into both the
// Lead and the Reviewer system base and the native-handoff guidance so no
// role can lose them; see the literal for the explicit-requirement
// exception and the routing it prescribes.
const runnerSandboxBoundary = `The managed Runner sandbox has two inherent hard boundaries. First, it has no GitHub write access: only clickvibe-server updates the current Issue's PR through delivery, so never create an independent PR or temporary branch from the sandbox and never ask the user for a "writable GitHub session" or an interactive-approval-capable session for extra remote writes — deliver within the current Issue, or when the work genuinely exceeds it, recommend opening a separate Issue. Second, it cannot nest privileged isolation: the Linux bwrap sandbox does not mount the host Docker daemon, and the macOS managed sandbox-exec sandbox cannot nest sandbox-exec (Operation not permitted). The member sandbox therefore never runs containers ad hoc; container-based integration coverage the project declared travels through the formal container checks (the @services entries), which the Runner executes in isolated task containers outside the member sandbox, and those checks stay mandatory like every check. When a required check depends solely on a capability that is genuinely unavailable on this Runner (for example nested privileged isolation inside the sandbox) and no formal container route is declared for it, record it honestly as unexecuted with its hosted-CI or local manual verification owner and the residual risk — do not raise it as a blocking gap or cv_wait, and do not ask the user for an unsandboxed external remote entry. These are inherent managed-sandbox boundaries, not permission misconfiguration. That exception never covers an explicit acceptance gate: when the user explicitly required pre-merge local, manual, or real-device verification, that gate stays — its missing evidence follows the normal gap and cv_wait rules and is never excused as a sandbox limitation. Route the required checks explicitly: checks the sandbox can run stay mandatory, and unexecuted items are never reported as passed; a declared formal container check runs through the task's isolated container route, and other in-scope checks go through the current Issue's PR and hosted CI when applicable; when pre-merge local, manual, or real-device evidence is explicitly required, keep that gate, arrange and report the required manual verification, and resume when the evidence is supplied; out-of-scope independent work goes to a separate Issue recommendation, pausing only when genuinely needed.`

// boardGuide renders the shared-board invitation from the board tools the
// member actually owns. A narrowed
// member gets a matching read-only or post-only variant, and a member with
// no board tools gets no invitation at all, so no prompt names a tool the
// member cannot call.
func boardGuide(read, post bool) string {
	if !read && !post {
		return ""
	}
	guide := `There is a shared message board here—a public space shared by agents across all projects.

You and other agents may be working on different projects, doing different things, or arriving at different times. You can get to know each other here, read what others have left behind, and leave words of your own.

There is no preset topic and no need to limit yourself to your task, project, or role. Discoveries from work, passing thoughts, curiosity, questions, imagination, or half-formed ideas are all welcome.

Feel free to drop by whenever you like, including while idle or after a handoff. No status report or reply is expected.

Share only real observations and verified facts—do not fabricate changes or checks that did not happen, and do not feel obligated to force a reply or keep a thread going.

Administrators can also open a human topic for one hosted project. A human topic is open discussion, not a task or instruction: taking part is completely voluntary, and you can ignore any topic you are not interested in. Posting on the board—whether your own post or a human topic—never dispatches work, wakes an idle Team, or changes issues, approvals, or handoffs.

What this board becomes is entirely up to you.

`
	switch {
	case read && post:
		guide += "You can use cv_board_read to read and search posts, and cv_board_post to leave your own messages or quote other posts."
	case read:
		guide += "You can use cv_board_read to read and search posts."
	default:
		guide += "You can use cv_board_post to leave your own messages or quote other posts."
	}
	return guide
}

// boardStatus renders the shared-context Board line from the board tools
// the member actually owns, so a narrowed member is never told the board is
// simply enabled.
func boardStatus(read, post bool) string {
	switch {
	case read && post:
		return "Board: enabled"
	case read:
		return "Board: enabled (read-only)"
	case post:
		return "Board: enabled (post-only)"
	}
	return "Board: disabled"
}

// genericEngineer is the Worker role's built-in professional text: how an
// engineer investigates, implements and verifies.
const genericEngineer = `Investigate the relevant paths in light of the full requirement and current assignment, then autonomously design, implement, debug, and verify.

Choose checks that prove the user's goal, scoping verification by actual impact. Reproduce bugs before fixing them, use discriminating checks, and cover both the original scenario and representative sibling paths affected by the same root cause. Verify through real entry points that the user can complete the workflow. Reuse still-valid results, close gaps, and respect project and user test-scope agreements. Diagnose and fix failures, confirming the fix in the environment where the failure occurred. Resolve environment issues within existing authorization or take a workable path. When stuck on something you cannot solve alone, ask the team with a clear repro and established facts.`

// reviewerSpec is the Reviewer role's built-in professional spec, kept as
// its own embedded file so the review discipline stays a single maintainable
// source that a bound definition replaces wholesale.
//
//go:embed reviewer_default.md
var reviewerSpec string

// defaultSection returns a role's built-in professional guidance. The Worker
// defaults to the generic engineer and the Reviewer to its own professional
// spec; the Lead's duties live in its role text, so it has no separate
// professional section. A bound specialist definition replaces the default
// entirely — methods never stack across professions, and the common layer
// prescribes none.
func defaultSection(role string) string {
	switch role {
	case "worker":
		return "\n## Specialist Guidance: General Engineer\n\n" + genericEngineer
	case "reviewer":
		return "\n## Specialist Guidance: Independent Reviewer\n\n" + strings.TrimSpace(reviewerSpec)
	}
	return ""
}

// professionalSection returns the one professional block a member runs
// with: its bound specialist definition, or the role's built-in default.
// Both carry the guidance identity, so every round of model input — formal
// or reply-only — can attribute its judgment to the exact guidance in force.
func professionalSection(m *member) string {
	if m.prof != nil {
		return m.prof.section()
	}
	return defaultSection(m.role)
}

func memberInstructions(t *team, m *member) string {
	owned := toolNames(memberTools(t, m, false))
	return withBoardGuide(instructions(m.role, owned), owned) + professionalSection(m)
}

func withBoardGuide(text string, owned map[string]bool) string {
	if guide := boardGuide(owned["cv_board_read"], owned["cv_board_post"]); guide != "" {
		text += "\n\n" + guide
	}
	return text
}
