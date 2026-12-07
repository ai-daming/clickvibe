package worker

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/browserqa"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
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

  spawn --label LABEL --task-file PATH [--files a,b]
  send WORKER_ID (--message TEXT | --message-file PATH) [--interrupt]
  abort WORKER_ID
  close WORKER_ID
  list
  status WORKER_ID
  logs WORKER_ID [--tail N] [--type TYPE[,TYPE...]]
  logs WORKER_ID --raw [--offset BYTES]
  reply-recap --turn ID --message-file PATH
  ci-diagnose --head SHA
  browser-qa --scenario PATH [--timeout 1m]
`

func CLI(ctx context.Context, args []string, stdout io.Writer) error {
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
	resp, err := post(ctx, req)
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("worker: %s", resp.Error)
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
	case ciDiagnoseOp:
		flags.StringVar(&req.Head, "head", "", "full candidate HEAD SHA")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		if flags.NArg() != 0 || !github.ValidCandidateSHA(req.Head) {
			return req, errors.New("worker: ci-diagnose requires --head with a full candidate HEAD SHA")
		}
	case "spawn":
		taskFile := flags.String("task-file", "", "worker instructions file")
		files := flags.String("files", "", "comma-separated target files")
		flags.StringVar(&req.Label, "label", "", "label")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		req.Label = strings.TrimSpace(req.Label)
		if flags.NArg() != 0 || req.Label == "" || *taskFile == "" {
			return req, errors.New("worker: --label and --task-file are required")
		}
		prompt, err := readTaskFile(*taskFile)
		if err != nil {
			return req, err
		}
		req.Prompt = prompt
		if *files != "" {
			req.Files = strings.Split(*files, ",")
			for i, name := range req.Files {
				req.Files[i] = strings.TrimSpace(name)
			}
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
	case "logs":
		flags.IntVar(&req.Tail, "tail", defaultTail, "recent log entries")
		logTypes := flags.String("type", "", "comma-separated event types")
		flags.BoolVar(&req.Raw, "raw", false, "read a bounded chunk of original NDJSON")
		flags.Int64Var(&req.Offset, "offset", 0, "byte offset for raw log reads")
		if err := flags.Parse(flagsFirst(args)); err != nil {
			return req, err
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

func cliWorkerID(args []string) (string, error) {
	if len(args) != 1 || !strings.HasPrefix(args[0], "w-") || len(args[0]) <= 2 {
		return "", errors.New("worker: one worker ID is required")
	}
	return args[0], nil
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
