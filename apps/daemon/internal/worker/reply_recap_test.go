package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestReplyRecapCLIValidatesFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	file := "private-filename"
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"valid", "I'll check the scope.\nBearer opaqueFixtureSecret", "I'll check the scope. Bearer [REDACTED]"},
		{"empty", "\n\t", ""},
		{"invalid UTF-8", "\xff", ""},
		{"oversize", strings.Repeat("x", 4097), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			req, err := cliRequest(replyRecapOp, []string{"--turn", "42", "--message-file", file})
			if tc.want != "" {
				if err != nil || req.TurnID != 42 || req.Prompt != tc.want {
					t.Fatalf("CLI request = %+v, %v", req, err)
				}
			} else if err == nil || strings.Contains(err.Error(), file) {
				t.Fatalf("unsafe or missing validation error: %v", err)
			}
		})
	}
	if err := unix.Mkfifo("named-pipe", 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--turn", "42", "--message-file", "named-pipe"},
		{"--turn", "42", "--message-file", "."},
		{"--turn", "0", "--message-file", file},
		{"--message-file", file},
		{"--turn", "42", "--message-file", file, "unexpected"},
		{"--turn", "42", "--message", "private-argument"},
	} {
		if _, err := cliRequest(replyRecapOp, args); err == nil ||
			strings.Contains(err.Error(), "private-") {
			t.Fatalf("unsafe or missing argument error: %v", err)
		}
	}
}

func TestReplyRecapRequestRejectsSelectors(t *testing.T) {
	for _, selector := range []string{`"task_id":"other"`, `"worker_id":"other"`, `"other":true`} {
		var req Request
		data := []byte(`{"op":"reply-recap","turn_id":42,"prompt":"Public text",` + selector + `}`)
		if err := json.Unmarshal(data, &req); err == nil {
			t.Fatalf("recap accepted unbound selector %s", selector)
		}
	}
}

type recapControl struct {
	workerControl
	reports chan Request
}

func (c recapControl) ReportReplyRecap(_ context.Context, turnID int64, text string) error {
	c.reports <- Request{TurnID: turnID, Prompt: text}
	return nil
}

func TestReplyRecapAuthenticatedTaskTransport(t *testing.T) {
	ctx := t.Context()
	// taskEnvironment requires a canonical worker root; macOS t.TempDir
	// paths live behind the /var -> /private/var symlink, so resolve it.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	manager, err := Listen(ctx, Options{Store: db, LogRoot: root, StateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	reports := make(chan Request, 2)
	env, cleanup, err := manager.taskEnvironment(ctx, store.Task{ID: "t-recap"},
		runner.Workspace{Dir: filepath.Join(root, "issue-1")}, recapControl{reports: reports})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	req := Request{Op: replyRecapOp, RequestID: uuid.NewString(), TurnID: 42,
		Prompt: "I will verify the change.\nBearer opaqueFixtureSecret " + env[envToken]}
	if response, err := postTo(ctx, env[envEndpoint], "wrong-credential", req); err == nil && response.Error == "" {
		t.Fatal("unauthenticated request was accepted")
	}
	select {
	case <-reports:
		t.Fatal("unauthenticated request reached the controller")
	default:
	}
	for range 2 {
		response, err := postTo(ctx, env[envEndpoint], env[envToken], req)
		if err != nil || response.Error != "" {
			t.Fatalf("report over authenticated mailbox: %+v %v", response, err)
		}
	}
	select {
	case report := <-reports:
		if report.TurnID != 42 || report.Prompt != "I will verify the change. Bearer [REDACTED] [redacted]" {
			t.Fatalf("controller request = %+v", report)
		}
	default:
		t.Fatal("authenticated report did not reach the task controller")
	}
	select {
	case <-reports:
		t.Fatal("the journal replay dispatched the same request twice")
	default:
	}

	for _, key := range []string{envEndpoint, envSocket, envToken} {
		t.Setenv(key, env[key])
	}
	file := filepath.Join(root, "recap.txt")
	if err := os.WriteFile(file, []byte(req.Prompt), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout strings.Builder
	args := []string{replyRecapOp, "--turn", "42", "--message-file", file}
	if err := CLI(ctx, args, &stdout); err != nil || stdout.Len() != 0 {
		t.Fatalf("authenticated CLI returned output or an error: %q %v", &stdout, err)
	}
	select {
	case report := <-reports:
		if report.TurnID != 42 || report.Prompt != "I will verify the change. Bearer [REDACTED] [redacted]" {
			t.Fatalf("controller request through CLI = %+v", report)
		}
	default:
		t.Fatal("CLI report did not reach the task controller")
	}
	t.Setenv(envToken, "wrong-credential")
	if err := CLI(ctx, args, &stdout); err == nil || err.Error() != "worker: reply recap authentication rejected" || stdout.Len() != 0 {
		t.Fatalf("unsafe or missing CLI failure: %q %v", &stdout, err)
	}
}

func TestReplyRecapCLIDiagnostics(t *testing.T) {
	const token = "opaque-context-value"
	const body = "Private recap body"
	const path = "/private/endpoint"
	const secret = "fixture-credential"
	t.Setenv(envSocket, path)
	t.Setenv(envToken, token)
	t.Setenv(envEndpoint, "")
	file := filepath.Join(t.TempDir(), "recap.txt")
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{replyRecapOp, "--turn", "42", "--message-file", file}
	originalDial := dialUnix
	t.Cleanup(func() { dialUnix = originalDial })
	private := body + "\nBearer " + secret + "\t" + token + " " + path + " " + strings.Repeat("长", 512)

	for _, tc := range []struct {
		name, want string
		server     *Response
		dialErr    error
		cause      error
	}{
		{name: "transport timeout", want: "worker: reply recap transport failed: context deadline exceeded",
			dialErr: &os.PathError{Op: private, Path: path, Err: os.ErrDeadlineExceeded}, cause: context.DeadlineExceeded},
		{name: "server rejection", want: "worker: reply recap rejected: invalid reply recap",
			server: &Response{Error: "invalid reply recap"}},
		{name: "turn claim", want: "worker: reply recap publication failed: turn claim",
			server: &Response{Error: runlog.ErrReplyRecapClaim.Error()}},
		{name: "persistence", want: "worker: reply recap publication failed: progress persistence",
			server: &Response{Error: runlog.ErrReplyRecapPersistence.Error()}},
		{name: "private server detail", want: "worker: reply recap rejected by the daemon",
			server: &Response{Error: "write journal: " + private}},
		{name: "lost reply", want: "worker: reply recap transport failed (publication outcome unknown): daemon disconnected: EOF",
			cause: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.dialErr != nil {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
			}
			var attempts int
			dialUnix = func(ctx context.Context, _ string) (net.Conn, error) {
				attempts++
				if attempts > 1 {
					return nil, errors.New("unexpected retry")
				}
				if tc.dialErr != nil {
					<-ctx.Done()
					return nil, tc.dialErr
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					var request requestEnvelope
					if err := json.NewDecoder(server).Decode(&request); err == nil && tc.server != nil {
						_ = json.NewEncoder(server).Encode(tc.server)
					}
				}()
				return client, nil
			}
			var stdout strings.Builder
			err := CLI(ctx, args, &stdout)
			if err == nil || err.Error() != tc.want || stdout.Len() != 0 || attempts != 1 {
				t.Fatalf("CLI output=%q error=%v attempts=%d, want %q and one attempt", &stdout, err, attempts, tc.want)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("missing safe wrapped cause: %v", err)
			}
			line := err.Error()
			if len([]rune(line)) > 243 || strings.ContainsAny(line, "\n\r\t") {
				t.Fatalf("unbounded or multiline error: %q", line)
			}
			for _, sensitive := range []string{token, body, secret, path} {
				if strings.Contains(line, sensitive) {
					t.Fatal("CLI diagnostic exposed private content")
				}
			}
		})
	}
}
