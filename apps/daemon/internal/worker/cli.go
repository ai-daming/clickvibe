package worker

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Each Lead receives its own private endpoint and request context.
const (
	envEndpoint = "CLICKVIBE_WORKER_ENDPOINT"
	envToken    = "CLICKVIBE_WORKER_CONTEXT"

	defaultTail      = 100
	maxTail          = 500
	maxTaskFileBytes = 4 << 20 // 4 MiB local read bound; path validation is server-side
	maxResponseBytes = 16 << 20
)

const helpText = `Usage: cv-worker <command> [arguments]

  run --label LABEL --task-file PATH [--files a,b]
  start --label LABEL --task-file PATH [--files a,b]
  wait RUN_ID [RUN_ID...]
  status RUN_ID
  logs RUN_ID [--tail N] [--type TYPE[,TYPE...]]
  logs RUN_ID --raw [--offset BYTES]
  resume --session SESSION_ID --prompt TEXT
  stop RUN_ID
`

func CLI(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("worker: missing command; use cv-worker help")
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := io.WriteString(stdout, helpText)
		return err
	}
	req, err := cliRequest(args[0], args[1:])
	if errors.Is(err, flag.ErrHelp) {
		_, err = io.WriteString(stdout, helpText)
		return err
	}
	if err != nil {
		return err
	}
	resp, err := post(ctx, req)
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("worker: %s", resp.Error)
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
	return emitResults(stdout, resp, req.Op == "wait" && len(req.IDs) > 1)
}

func cliRequest(op string, args []string) (Request, error) {
	req := Request{Op: op}
	flags := flag.NewFlagSet(op, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	switch op {
	case "run", "start":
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
	case "resume":
		flags.StringVar(&req.Session, "session", "", "original worker session ID")
		flags.StringVar(&req.Prompt, "prompt", "", "revision instructions")
		if err := flags.Parse(args); err != nil {
			return req, err
		}
		req.Session = strings.TrimSpace(req.Session)
		if flags.NArg() != 0 || req.Session == "" || strings.TrimSpace(req.Prompt) == "" {
			return req, errors.New("worker: --session and --prompt are required")
		}
	case "logs":
		flags.IntVar(&req.Tail, "tail", defaultTail, "recent log entries")
		logTypes := flags.String("type", "", "comma-separated event types")
		flags.BoolVar(&req.Raw, "raw", false, "read a bounded chunk of original NDJSON")
		flags.Int64Var(&req.Offset, "offset", 0, "byte offset for raw log reads")
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			first := args[0]
			args = append(append([]string{}, args[1:]...), first)
		}
		if err := flags.Parse(args); err != nil {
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
		ids, err := cliRunIDs(flags.Args(), false)
		req.IDs = ids
		return req, err
	case "wait", "status", "stop":
		if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
			return req, flag.ErrHelp
		}
		ids, err := cliRunIDs(args, op == "wait")
		req.IDs = ids
		return req, err
	default:
		return req, fmt.Errorf("worker: unknown command %q", op)
	}
	return req, nil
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

func cliRunIDs(args []string, multiple bool) ([]int64, error) {
	if len(args) == 0 || (!multiple && len(args) != 1) {
		return nil, errors.New("worker: wrong number of run IDs")
	}
	ids := make([]int64, 0, len(args))
	for _, raw := range args {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 1 {
			return nil, fmt.Errorf("worker: invalid run ID %q", raw)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func emitResults(stdout io.Writer, resp Response, asArray bool) error {
	if resp.Error != "" {
		return fmt.Errorf("worker: %s", resp.Error)
	}
	if len(resp.Results) == 0 {
		return errors.New("worker: daemon returned no result")
	}
	enc := json.NewEncoder(stdout)
	if asArray {
		return enc.Encode(resp.Results)
	}
	return enc.Encode(resp.Results[0])
}
