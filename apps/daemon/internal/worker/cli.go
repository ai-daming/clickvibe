package worker

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/browserqa"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
	"github.com/google/uuid"
)

// Each task has a private endpoint for its Lead.
const (
	envEndpoint = "CLICKVIBE_WORKER_ENDPOINT"
	envSocket   = "CLICKVIBE_WORKER_SOCKET"
	envToken    = "CLICKVIBE_WORKER_CONTEXT"

	defaultTail      = 100
	maxTail          = 500
	maxTaskFileBytes = 4 << 20 // 4 MiB maximum worker assignment or steering message
	maxResponseBytes = 16 << 20
)

const helpText = `Usage: cv-worker <command> [arguments]

  spawn --label LABEL [--task TEXT | --task-file PATH] [--identity ID]
    Workers receive the Issue automatically. Use --task to narrow the assignment.
  roster [FILTERS]       Lead: available Workers, latest matching assignment in this project
  profile ID_OR_NAME     Lead: public profile
  history [ID_OR_NAME] [FILTERS]    Worker: own index; Lead: project resume by ID or name
  history show ASSIGNMENT           Worker: assignment summary
  session list [FILTERS]            Worker: my session turns with run IDs
  session log RUN_ID [--offset BYTES]    Worker: raw log page; continuation on stderr
  FILTERS: --repo OWNER/REPO --issue N --search TEXT --assignment ID --since DATE --until DATE --offset N
    Newest first, 20 rows per page. Dates: YYYY-MM-DD (UTC, inclusive) or RFC3339 (end exclusive).
  recommend ID --reason TEXT        Lead: recommend a collaborating intern for human approval
  name NAME                         Worker: choose your name once approved
  intro TEXT                        Named Worker: update your public introduction (empty clears it)
  send WORKER_ID (--message TEXT | --message-file PATH) [--interrupt]
  talk RECIPIENT (--message TEXT | --message-file PATH)
    Use lead, a w-* worker ID, or a unique label from cv-worker team.
  team
  abort WORKER_ID
  close WORKER_ID
  list
  status WORKER_ID
  logs WORKER_ID [--tail N] [--type TYPE[,TYPE...]] [--run-id ID]
  logs WORKER_ID --raw [--offset BYTES]
  decide STATUS --turn ID --message-file PATH
    answer: [--continue-work] [--take-over] [--github-authorization FIELD ... | --clear-github-authorization]
            [--delivery-decision partial|complete] [--deferred-evidence NAME ...]
    done: [--pr-body-file PATH] [--remaining-file PATH] [--github-edits-file PATH]
    needs_input: [--option TEXT ...]
    review, no_changes: the message explains the decision
  reply-recap --turn ID --message-file PATH
  ci-diagnose --head SHA
  browser-qa --scenario PATH [--timeout 1m]
  record (--name NAME | --identifier NAME) --command CMD --result pass|fail --head SHA --scope PATH [--scope PATH]... [--artifact-index TEXT]

    Record verification evidence under this worker's own registration.
    Commit clean first (no staged, unstaged or untracked changes), then
    take the full HEAD SHA, run the exact command, and report it from
    that same HEAD: the daemon binds the evidence to that HEAD and
    rejects dirty worktrees or a HEAD that changed between run and report.
  artifact-put --path PATH --name NAME

    Retain one regular file from this worker's own worktree as managed
    task evidence under the daemon's run-log store and print its managed
    reference (cv-artifact:v1:TASK:WORKER:TURN:SIZE:PUB-ID:NAME). Works
    for failed and successful turns; run it before finishing so the
    reference binds to the exact current turn, then pass the reference
    as record --artifact-index (or cite it in the finish/failure text).
    Content itself never crosses the IPC.
  artifact-get --ref REF [--offset N] [--length M]

    Lead-authorized bounded range read of one managed artifact entry
    (at most 64 KiB per request). Page through large evidence with
    repeated --offset reads; the exact artifact bytes, and nothing
    else, are written to stdout with no added terminator, and the
    paging continuation notice goes to stderr so stdout redirection
    and concatenation stay byte-exact. A missing, unreadable or
    size-mismatched entry is reported as missing evidence, never as
    proof.
  artifacts WORKER_ID --run-id RUN_ID [--offset N]

    Lead-authorized bounded page (at most 16 entries) of the managed
    artifacts retained by one exact run of this task. Continue a
    truncated page with repeated --offset entry indexes; listing is
    metadata only and never reads artifact content.
`

// CLI runs one worker command and writes its primary output to stdout.
// It is the compatibility adapter over CLIStreams for existing callers;
// diagnostics such as the artifact-get continuation notice go to the
// process stderr.
func CLI(ctx context.Context, args []string, stdout io.Writer) error {
	return CLIStreams(ctx, args, stdout, os.Stderr)
}

// CLIStreams runs one worker command with explicit output streams. Data
// channels write only their payload to stdout; auxiliary notices and
// continuations go to stderr so stdout redirection stays byte-exact.
func CLIStreams(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("worker: missing command; use cv-worker help")
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := io.WriteString(stdout, helpText)
		return err
	}
	if args[0] == "browser-qa" {
		return browserqa.CLI(ctx, args[1:], stdout)
	}
	req, err := cliRequest(args[0], args[1:])
	if errors.Is(err, flag.ErrHelp) {
		_, err = io.WriteString(stdout, helpText)
		return err
	}
	if err != nil {
		if args[0] == recordOp {
			return recordDiagnostic("arguments", err.Error())
		}
		return err
	}
	// One stable UUID per CLI operation, replayed across transport
	// switches and retries so the daemon can deduplicate safely.
	req.RequestID = uuid.NewString()
	if req.Op == replyRecapOp {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp, err := post(ctx, req)
		if err != nil {
			return replyRecapTransportDiagnostic(err)
		}
		if resp.Error != "" {
			return replyRecapServerDiagnostic(resp.Error)
		}
		return nil
	}
	if req.Op == talkOp && isTalkLabel(req.WorkerID) {
		if err := resolveTalkRecipient(ctx, &req, post); err != nil {
			return err
		}
	}
	resp, err := post(ctx, req)
	if req.Op == recordOp {
		switch {
		case err != nil:
			return recordDiagnostic("IPC", err.Error())
		case resp.Error != "":
			return recordDiagnostic("recording", resp.Error)
		case resp.VerificationID <= 0:
			return recordDiagnostic("IPC", "daemon returned no verification record")
		default:
			_, err := fmt.Fprintf(stdout, "verification evidence recorded as entry %d\n", resp.VerificationID)
			return err
		}
	}
	if req.Op == artifactPutOp {
		switch {
		case err != nil:
			return artifactDiagnostic("retention", err.Error())
		case resp.Error != "":
			return artifactDiagnostic("retention", resp.Error)
		case resp.Artifact == nil || resp.Artifact.Reference == "":
			return artifactDiagnostic("IPC", "daemon returned no artifact reference")
		default:
			return json.NewEncoder(stdout).Encode(resp.Artifact)
		}
	}
	if req.Op == artifactGetOp {
		switch {
		case err != nil:
			return artifactDiagnostic("read", err.Error())
		case resp.Error != "":
			return artifactDiagnostic("read", resp.Error)
		default:
			// stdout carries exactly the requested artifact byte range,
			// binary-safe and without any added terminator; the paging
			// continuation is a diagnostic on stderr so redirection and
			// concatenation of stdout reassemble the artifact exactly.
			if _, err := stdout.Write(resp.ArtifactData); err != nil {
				return err
			}
			if resp.LogNotice != "" {
				_, err := fmt.Fprintln(stderr, resp.LogNotice)
				return err
			}
			return nil
		}
	}
	if req.Op == artifactsOp {
		switch {
		case err != nil:
			return artifactDiagnostic("listing", err.Error())
		case resp.Error != "":
			return artifactDiagnostic("listing", resp.Error)
		default:
			if _, err := stdout.Write(resp.ArtifactData); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
			if resp.LogNotice != "" {
				_, err := fmt.Fprintln(stdout, resp.LogNotice)
				return err
			}
			return nil
		}
	}
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("worker: %s", resp.Error)
	}
	switch req.Op {
	case profileOp:
		return json.NewEncoder(stdout).Encode(resp.Profile)
	case nameOp, introOp, recommendOp, "decide":
		return json.NewEncoder(stdout).Encode(map[string]bool{"ok": true})
	case sessionsOp:
		if req.TurnID > 0 {
			if _, err := io.WriteString(stdout, resp.RawLog); err != nil {
				return err
			}
			if resp.LogNotice != "" {
				_, err = fmt.Fprintln(stderr, resp.LogNotice)
			}
			return err
		}
		if resp.Sessions == nil {
			resp.Sessions = []store.WorkerSession{}
		}
		return json.NewEncoder(stdout).Encode(resp.Sessions)
	case historyOp, rosterOp, resumeOp:
		if len(resp.Assignments) == 0 {
			_, err := fmt.Fprintln(stdout, "[]")
			return err
		}
		return json.NewEncoder(stdout).Encode(resp.Assignments)
	case talkOp:
		if resp.Talk == nil {
			return errors.New("worker: daemon returned no talk result")
		}
		return json.NewEncoder(stdout).Encode(resp.Talk)
	case teamOp:
		if resp.Team == nil {
			return errors.New("worker: daemon returned no team result")
		}
		return json.NewEncoder(stdout).Encode(resp.Team)
	}
	if req.Op == ciDiagnoseOp {
		if resp.CIDiagnostics == "" {
			return errors.New("worker: daemon returned no CI diagnostics")
		}
		_, err := io.WriteString(stdout, resp.CIDiagnostics)
		return err
	}
	if req.Op == "logs" {
		if req.Raw {
			if _, err := io.WriteString(stdout, resp.RawLog); err != nil {
				return err
			}
			if resp.LogNotice != "" && !strings.HasSuffix(resp.RawLog, "\n") {
				if _, err := io.WriteString(stdout, "\n"); err != nil {
					return err
				}
			}
		}
		for _, line := range resp.Logs {
			if _, err := fmt.Fprintln(stdout, line); err != nil {
				return err
			}
		}
		if resp.LogNotice != "" {
			_, err := fmt.Fprintln(stdout, resp.LogNotice)
			return err
		}
		return nil
	}
	return emitResults(stdout, resp, req.Op == "list")
}

func recordDiagnostic(phase, cause string) error {
	return errors.New(github.SummarizeDiagnostic("Worker verification " + phase + ": " + redactToken(cause, os.Getenv(envToken))))
}

func artifactDiagnostic(phase, cause string) error {
	return errors.New(github.SummarizeDiagnostic("Worker artifact " + phase + ": " + redactToken(cause, os.Getenv(envToken))))
}

func replyRecapTransportDiagnostic(err error) error {
	// Transport errors can contain local paths and endpoint credentials.
	// Wrap the safe cause where one is known.
	label := "worker: reply recap transport failed"
	if errors.Is(err, errRecapReplyLost) {
		label += " (publication outcome unknown)"
	}
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: %w", label, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err):
		return fmt.Errorf("%s: %w", label, context.DeadlineExceeded)
	case isPermissionError(err):
		return fmt.Errorf("%s: endpoint access denied: %w", label, os.ErrPermission)
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("%s: endpoint unavailable", label)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return fmt.Errorf("%s: incomplete daemon reply: %w", label, io.ErrUnexpectedEOF)
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%s: daemon disconnected: %w", label, io.EOF)
	default:
		return fmt.Errorf("%s: worker endpoint or IPC response unavailable", label)
	}
}

func replyRecapServerDiagnostic(detail string) error {
	// Unknown replies may contain journal paths or other private error text.
	// Only allow known messages through to the CLI.
	var message string
	switch detail {
	case errUnauthorized.Error():
		message = "reply recap authentication rejected"
	case runlog.ErrReplyRecapClaim.Error(), runlog.ErrReplyRecapPersistence.Error():
		message = detail
	case "invalid reply recap", "reply recap is unavailable for this turn", "task controller is closed":
		message = "reply recap rejected: " + detail
	default:
		message = "reply recap rejected by the daemon"
	}
	return errors.New(github.SummarizeDiagnostic(redactToken("worker: "+message, os.Getenv(envToken))))
}

func cliRequest(op string, args []string) (Request, error) {
	req := Request{Op: op}
	flags := flag.NewFlagSet(op, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	switch op {
	case "decide":
		return decideRequest(args)
	case replyRecapOp:
		flags.Int64Var(&req.TurnID, "turn", 0, "current Lead turn reference from the prompt")
		path := flags.String("message-file", "", "file containing the public recap")
		if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
			return req, err
		} else if err != nil || flags.NArg() != 0 || req.TurnID <= 0 || *path == "" {
			return req, errors.New("worker: reply-recap requires --turn and --message-file")
		}
		message, err := readRecapFile(*path)
		if err != nil {
			return req, err
		}
		req.Prompt = runlog.PublicReplyRecap(redactToken(message, os.Getenv(envToken)))
	case recordOp:
		nameFlag := flags.String("name", "", "verification identifier")
		identifierFlag := flags.String("identifier", "", "verification identifier (alias of --name)")
		command := flags.String("command", "", "exact verification command")
		result := flags.String("result", "", "verification result: pass or fail")
		var scopes repeatStrings
		flags.Var(&scopes, "scope", "repository-relative scope path (repeatable)")
		artifact := flags.String("artifact-index", "", "optional artifact index")
		head := flags.String("head", "", "full HEAD SHA the command was run at")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 {
			return req, errors.New("worker: record does not accept positional arguments")
		}
		if (*nameFlag == "") == (*identifierFlag == "") {
			return req, errors.New("worker: supply exactly one of --name and --identifier")
		}
		identifier := *nameFlag
		if identifier == "" {
			identifier = *identifierFlag
		}
		if strings.TrimSpace(identifier) == "" {
			return req, errors.New("worker: record requires a nonempty verification identifier")
		}
		if strings.TrimSpace(*command) == "" {
			return req, errors.New("worker: record requires --command with the exact verification command")
		}
		switch *result {
		case "pass", "fail":
		default:
			return req, errors.New("worker: record requires --result pass or --result fail")
		}
		if len(scopes) == 0 {
			return req, errors.New("worker: record requires at least one --scope repository-relative path")
		}
		for _, scope := range scopes {
			if strings.TrimSpace(scope) == "" {
				return req, errors.New("worker: --scope requires a repository-relative path")
			}
		}
		*head = strings.ToLower(strings.TrimSpace(*head))
		if !validHeadAssertion(*head) {
			return req, errors.New("worker: record requires --head with a full commit SHA")
		}
		req.Verification = &runner.WorkerVerification{
			Identifier: identifier, Command: *command, Result: verification.Result(*result),
			Scopes: []string(scopes), ArtifactIndex: *artifact, ExpectedHead: *head,
		}
		return req, nil
	case artifactPutOp:
		path := flags.String("path", "", "regular file inside this worker's own worktree")
		name := flags.String("name", "", "artifact file name for the managed reference")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 || *path == "" || !runlog.ValidArtifactName(*name) {
			return req, errors.New("worker: artifact-put requires --path and --name with a safe artifact file name")
		}
		req.Path, req.Name = *path, *name
		return req, nil
	case artifactGetOp:
		ref := flags.String("ref", "", "managed artifact reference (cv-artifact:v1:...)")
		flags.Int64Var(&req.Offset, "offset", 0, "byte offset into the artifact")
		length := flags.Int64("length", runlog.DefaultArtifactReadLength, "maximum bytes per bounded read")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 || *ref == "" || req.Offset < 0 || *length < 1 || *length > runlog.MaxArtifactReadLength {
			return req, fmt.Errorf("worker: artifact-get requires --ref, a non-negative --offset and --length between 1 and %d", runlog.MaxArtifactReadLength)
		}
		req.Ref, req.Length = *ref, *length
		return req, nil
	case artifactsOp:
		flags.Int64Var(&req.TurnID, "run-id", 0, "exact completed run ID from the completion event")
		flags.Int64Var(&req.Offset, "offset", 0, "entry index where the listing page starts")
		if err := flags.Parse(flagsFirst(args)); err != nil {
			return req, err
		}
		id, err := cliWorkerID(flags.Args())
		if err != nil {
			return req, err
		}
		if req.TurnID <= 0 || req.Offset < 0 {
			return req, fmt.Errorf("worker: artifacts requires --run-id with a positive run ID and a non-negative --offset")
		}
		req.WorkerID = id
		return req, nil
	case ciDiagnoseOp:
		flags.StringVar(&req.Head, "head", "", "full candidate HEAD SHA")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 || !github.ValidCandidateSHA(req.Head) {
			return req, errors.New("worker: ci-diagnose requires --head with a full candidate HEAD SHA")
		}
	case "spawn":
		task := flags.String("task", "", "worker instructions text")
		taskFile := flags.String("task-file", "", "worker instructions file")
		flags.Func("identity", "returning Worker identity", func(value string) error {
			req.Identity = strings.TrimSpace(value)
			if req.Identity == "" {
				return errors.New("identity must not be empty")
			}
			return nil
		})
		flags.StringVar(&req.Label, "label", "", "label")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		var taskSet, taskFileSet bool
		flags.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "task":
				taskSet = true
			case "task-file":
				taskFileSet = true
			}
		})
		req.Label = strings.TrimSpace(req.Label)
		if flags.NArg() != 0 || req.Label == "" {
			return req, errors.New("worker: --label is required")
		}
		if taskSet && taskFileSet {
			return req, errors.New("worker: supply only one of --task and --task-file")
		}
		switch {
		case taskSet:
			if strings.TrimSpace(*task) == "" {
				return req, errors.New("worker: --task must not be empty")
			}
			if len(*task) > maxTaskFileBytes {
				return req, errors.New("worker: task exceeds 4 MiB")
			}
			req.Prompt = *task
		case taskFileSet:
			if strings.TrimSpace(*taskFile) == "" {
				return req, errors.New("worker: --task-file must not be empty")
			}
			prompt, err := readTaskFile(*taskFile)
			if err != nil {
				return req, err
			}
			req.Prompt = prompt
		}
	case "send":
		message := flags.String("message", "", "worker instructions")
		messageFile := flags.String("message-file", "", "file containing worker instructions")
		flags.BoolVar(&req.Interrupt, "interrupt", false, "replace the active turn")
		if err := flags.Parse(flagsFirst(args)); err != nil {
			return req, err
		}
		var messages int
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "message" || f.Name == "message-file" {
				messages++
			}
		})
		if messages != 1 || (strings.TrimSpace(*message) == "" && *messageFile == "") {
			return req, errors.New("worker: supply exactly one of --message and --message-file")
		}
		id, err := cliWorkerID(flags.Args())
		if err != nil {
			return req, err
		}
		req.WorkerID, req.Prompt = id, *message
		if *messageFile != "" {
			req.Prompt, err = readTaskFile(*messageFile)
			return req, err
		}
	case talkOp:
		message := flags.String("message", "", "chat message to the recipient")
		messageFile := flags.String("message-file", "", "file containing the chat message")
		if err := flags.Parse(flagsFirst(args)); err != nil {
			return req, err
		}
		var messages int
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "message" || f.Name == "message-file" {
				messages++
			}
		})
		if messages != 1 || (strings.TrimSpace(*message) == "" && *messageFile == "") {
			return req, errors.New("worker: supply exactly one of --message and --message-file")
		}
		positional := flags.Args()
		if len(positional) != 1 || strings.TrimSpace(positional[0]) == "" || positional[0] == "w-" {
			return req, errors.New("worker: supply one talk recipient from cv-worker team")
		}
		req.WorkerID, req.Prompt = positional[0], *message
		if *messageFile != "" {
			content, err := readTaskFile(*messageFile)
			req.Prompt = content
			return req, err
		}
	case teamOp:
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 {
			return req, errors.New("worker: team does not accept arguments")
		}
	case "logs":
		flags.IntVar(&req.Tail, "tail", defaultTail, "recent log entries")
		logTypes := flags.String("type", "", "comma-separated event types")
		flags.BoolVar(&req.Raw, "raw", false, "read a bounded chunk of original NDJSON")
		flags.Int64Var(&req.Offset, "offset", 0, "byte offset for raw log reads")
		// --run-id selects an exact completed run (the run_id carried by the
		// worker completion event) instead of the worker's current turn.
		flags.Int64Var(&req.TurnID, "run-id", 0, "explicit completed run ID from the completion event")
		if err := flags.Parse(flagsFirst(args)); err != nil {
			return req, err
		}
		if req.TurnID < 0 {
			return req, errors.New("worker: --run-id must be a positive run ID")
		}
		if req.Tail < 1 || req.Tail > maxTail {
			return req, fmt.Errorf("worker: --tail must be between 1 and %d", maxTail)
		}
		if *logTypes != "" {
			for _, kind := range strings.Split(*logTypes, ",") {
				req.Types = append(req.Types, strings.TrimSpace(kind))
			}
		}
		if req.Offset < 0 || (!req.Raw && req.Offset != 0) || (req.Raw && len(req.Types) != 0) {
			return req, errors.New("worker: --offset requires --raw and --type selects summarized events")
		}
		id, err := cliWorkerID(flags.Args())
		req.WorkerID = id
		return req, err
	case "status", "abort", "close":
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		id, err := cliWorkerID(flags.Args())
		req.WorkerID = id
		return req, err
	case nameOp, introOp, profileOp:
		if len(args) != 1 || (op != introOp && strings.TrimSpace(args[0]) == "") {
			return req, fmt.Errorf("worker: %s requires one argument", op)
		}
		if op == profileOp {
			req.Identity = args[0]
		} else {
			req.Prompt = args[0]
		}
	case recommendOp:
		if len(args) != 3 || args[1] != "--reason" || strings.TrimSpace(args[2]) == "" {
			return req, errors.New("worker: use recommend ID --reason TEXT")
		}
		req.Identity, req.Prompt = args[0], args[2]
	case historyOp, rosterOp, sessionsOp:
		if op == sessionsOp {
			if len(args) >= 2 && args[0] == "log" {
				runID, err := strconv.ParseInt(args[1], 10, 64)
				flags.Int64Var(&req.Offset, "offset", 0, "byte offset")
				if err != nil || runID <= 0 || flags.Parse(args[2:]) != nil || flags.NArg() != 0 || req.Offset < 0 {
					return req, errors.New("worker: use session log RUN_ID [--offset BYTES]")
				}
				req.TurnID = runID
				return req, nil
			}
			if len(args) == 0 || args[0] != "list" {
				return req, errors.New("worker: use session list or session log RUN_ID")
			}
			args = args[1:]
		}
		filter := &store.WorkerFilter{}
		req.Filter = filter
		if op == historyOp && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			if args[0] == "show" && len(args) == 2 && args[1] != "" {
				filter.Assignment = args[1]
				return req, nil
			}
			req.Op, req.Identity, args = resumeOp, args[0], args[1:]
		}
		flags.Int64Var(&filter.Offset, "offset", 0, "entries to skip")
		flags.StringVar(&filter.Repo, "repo", "", "project")
		flags.IntVar(&filter.Issue, "issue", 0, "issue number")
		flags.StringVar(&filter.Search, "search", "", "text")
		flags.StringVar(&filter.Assignment, "assignment", "", "assignment")
		flags.StringVar(&filter.Since, "since", "", "start date")
		flags.StringVar(&filter.Until, "until", "", "end date")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 || filter.Offset < 0 || filter.Issue < 0 {
			return req, fmt.Errorf("worker: invalid %s filters", op)
		}
	case "list":
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 {
			return req, errors.New("worker: list does not accept arguments")
		}
	default:
		return req, fmt.Errorf("worker: unknown command %q", op)
	}
	return req, nil
}

func readRecapFile(path string) (string, error) {
	invalid := errors.New("worker: recap requires a readable, nonempty UTF-8 regular file of at most 4096 bytes")
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, runlog.MaxReplyRecapBytes+1))
	if err != nil || runlog.PublicReplyRecap(string(data)) == "" {
		return "", invalid
	}
	return string(data), nil
}

func readTaskFile(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", fmt.Errorf("worker: open task file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxTaskFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("worker: read task file: %w", err)
	}
	if len(data) > maxTaskFileBytes {
		return "", errors.New("worker: task file exceeds 4 MiB")
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", errors.New("worker: task file is empty")
	}
	return string(data), nil
}

func flagsFirst(args []string) []string {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return append(append([]string{}, args[1:]...), args[0])
	}
	return args
}

func isTalkLabel(recipient string) bool {
	return recipient != "lead" && !strings.HasPrefix(recipient, "w-")
}

func resolveTalkRecipient(ctx context.Context, req *Request, lookup func(context.Context, Request) (Response, error)) error {
	failure := func(cause string) error {
		return errors.New(github.SummarizeDiagnostic("Worker talk recipient lookup failed. Use cv-worker team for IDs. " + redactToken(cause, os.Getenv(envToken))))
	}
	resp, err := lookup(ctx, Request{Op: teamOp, RequestID: uuid.NewString()})
	if err != nil {
		return failure(err.Error())
	}
	if resp.Error != "" {
		return failure(resp.Error)
	}
	if resp.Team == nil {
		return failure("Missing team snapshot.")
	}
	var id string
	for _, member := range resp.Team.Workers {
		if member.Label != req.WorkerID {
			continue
		}
		if id != "" {
			return failure("Multiple Workers share that label.")
		}
		id = member.ActorID
	}
	if id == "" {
		return failure("No Worker has that label.")
	}
	req.WorkerID = id
	return nil
}

func cliWorkerID(args []string) (string, error) {
	if len(args) != 1 || !strings.HasPrefix(args[0], "w-") || len(args[0]) <= 2 {
		return "", errors.New("worker: one worker ID is required")
	}
	return args[0], nil
}

// repeatStrings collects one value per repeated flag occurrence so a
// record command can list scopes as --scope a --scope b.
type repeatStrings []string

func (r *repeatStrings) String() string { return strings.Join(*r, ",") }

func (r *repeatStrings) Set(value string) error {
	*r = append(*r, value)
	return nil
}

// validHeadAssertion mirrors the daemon's full commit ID shape: 40 or 64
// lowercase hex characters with a nonzero value.
func validHeadAssertion(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 || strings.Trim(sha, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

func emitResults(stdout io.Writer, resp Response, asArray bool) error {
	if resp.Error != "" {
		return fmt.Errorf("worker: %s", resp.Error)
	}
	if len(resp.Results) == 0 && !asArray {
		return errors.New("worker: daemon returned no result")
	}
	enc := json.NewEncoder(stdout)
	if asArray {
		if resp.Results == nil {
			return enc.Encode([]any{})
		}
		return enc.Encode(resp.Results)
	}
	return enc.Encode(resp.Results[0])
}
