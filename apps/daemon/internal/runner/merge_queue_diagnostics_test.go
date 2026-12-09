package runner

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestNativeQueueCheckDiagnostic(t *testing.T) {
	const failedCase = "TestExample"
	const assertion = "got 0, want 1"
	const secret = "fixture-sensitive-value"
	const compilerError = "broken.go:3:9: undefined: missingSymbol"
	const compilerBuild = "FAIL example.test/pkg [build failed]"
	const missingImport = "missing.go:3:8: no required module provides package example.invalid/missing; to add it:"
	const missingHint = "\tgo get example.invalid/missing"
	const missingSetup = "FAIL broken.test/pkg [setup failed]"
	const brokerUser = "fixture-broker-user"
	const brokerPassword = "fixture-broker-password"
	const broker = "@broker.example.test:5671/jobs"
	const connectionCause = "error: could not connect to amqps://"
	const safeConnection = connectionCause + "[REDACTED]" + broker
	hasSafeConnection := func(text string) bool {
		return strings.Contains(text, safeConnection) &&
			!strings.Contains(text, brokerUser) &&
			!strings.Contains(text, brokerPassword)
	}
	hasFailureDetail := func(mode, text string) bool {
		switch mode {
		case "compiler":
			return strings.Contains(text, mergequeue.ErrCheckFailed.Error()+": "+compilerError)
		case "missing":
			return strings.Contains(text, mergequeue.ErrCheckFailed.Error()+": "+missingImport)
		case "connection":
			return strings.Contains(text, mergequeue.ErrCheckFailed.Error()+": "+connectionCause)
		}
		return strings.Contains(text, failedCase) || strings.Contains(text, assertion)
	}
	for _, tc := range []struct {
		name       string
		exhausted  bool
		failWrite  bool
		removeFile bool
		mode       string
	}{
		{name: "mailbox"},
		{name: "mailbox write failure", failWrite: true},
		{name: "mailbox missing file", removeFile: true},
		{name: "exhausted", exhausted: true},
		{name: "exhausted write failure", exhausted: true, failWrite: true},
		{name: "exhausted missing file", exhausted: true, removeFile: true},
		{name: "compiler mailbox", mode: "compiler"},
		{name: "compiler mailbox write failure", mode: "compiler", failWrite: true},
		{name: "compiler mailbox missing file", mode: "compiler", removeFile: true},
		{name: "compiler exhausted", mode: "compiler", exhausted: true},
		{name: "compiler exhausted write failure", mode: "compiler", exhausted: true, failWrite: true},
		{name: "compiler exhausted missing file", mode: "compiler", exhausted: true, removeFile: true},
		{name: "missing import mailbox", mode: "missing"},
		{name: "missing import mailbox write failure", mode: "missing", failWrite: true},
		{name: "missing import mailbox missing file", mode: "missing", removeFile: true},
		{name: "missing import exhausted", mode: "missing", exhausted: true},
		{name: "missing import exhausted write failure", mode: "missing", exhausted: true, failWrite: true},
		{name: "missing import exhausted missing file", mode: "missing", exhausted: true, removeFile: true},
		{name: "connection mailbox", mode: "connection"},
		{name: "connection exhausted", mode: "connection", exhausted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CHECK_PASSWORD", secret)
			f := newQueueFixture(t, "auto-if-green")
			f.repo.MaxCIRepairRounds = 1
			root := t.TempDir()
			source := filepath.Join(root, "source")
			logs := filepath.Join(root, "logs")
			scratch := filepath.Join(root, "candidates")
			task := f.seedMergingTask(true)
			f.seedLeadActor(task)

			git := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(f.ctx, "git", args...)
				cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-q", "-b", "main", source)
			commit := func(message string) string {
				t.Helper()
				git("-C", source, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", message, "--allow-empty")
				return git("-C", source, "rev-parse", "HEAD")
			}
			base := commit("base")
			git("-C", source, "switch", "-qc", task.Branch)
			head := commit("reviewed change")
			git("-C", source, "switch", "-qc", "speculative", "main")
			if err := os.WriteFile(filepath.Join(source, "speculative.txt"), []byte("other change"), 0600); err != nil {
				t.Fatal(err)
			}
			git("-C", source, "add", "speculative.txt")
			speculative := commit("second change")
			var err error
			task, err = f.db.UpdateTask(f.ctx, task.ID, store.Merging, func(current *store.Task) error {
				current.ReviewedSHA, current.ApprovedSHA, current.ReviewedBaseSHA = head, head, base
				if tc.exhausted {
					current.CIRepairRounds = f.repo.MaxCIRepairRounds
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			f.repo.GitMergeQueue.Remote = source
			f.repo.GitMergeQueue.ParallelChecks = 1
			// The failure follows enough output to fill the diagnostic window.
			check := `
printf '%s\n' 'check prologue begins'
i=0
while [ "$i" -lt 2500 ]; do
	printf 'ok dependency %s\n' "$i"
	i=$((i+1))
done
if test -e speculative.txt; then printf 'error: speculative batch only\n'; exit 9; fi
printf 'Authorization: Bearer %s\n' "$CHECK_PASSWORD"
`
			switch tc.mode {
			case "compiler":
				// Match the compiler and package lines from the Git.Check regression.
				check += "printf '%s\\n' '" + compilerError + "' '" + compilerBuild + "'\n"
			case "missing":
				// Match the missing import diagnostic, its tab-indented hint, and
				// the package rollup from the Git.Check regression.
				check += "printf '%s\\n' '" + missingImport + "' '" + missingHint + "' '" + missingSetup + "'\n"
			case "connection":
				check += "printf '%s\\n' '" + connectionCause + brokerUser + ":" + brokerPassword + broker + "' 'FAIL'\n"
			default:
				check += `
printf '%s\n' '--- FAIL: TestExample (0.00s)' '    example_test.go:42: got 0, want 1' 'FAIL'
printf 'FAIL\texample.test/pkg\t0.010s\n'
`
			}
			f.repo.GitMergeQueue.CheckCommand = check + "exit 3"
			if tc.failWrite {
				// A file in place of a directory fails even as root.
				if err := os.WriteFile(logs, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			f.engine.LogRoot = logs
			newQueue := func() *mergequeue.Queue {
				queue := mergequeue.New(f.db, mergequeue.Git{Root: scratch}, 1)
				queue.LogRoot = logs
				return queue
			}
			req := queueRequest(f.repo, &task)
			if _, err := f.db.EnqueueMerge(f.ctx, store.MergeQueueEntry{
				Lane: req.Lane, TaskID: task.ID, Ref: req.Ref, Head: req.Head, Managed: true,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.EnqueueMerge(f.ctx, store.MergeQueueEntry{
				Lane: req.Lane, TaskID: "standalone", Ref: "refs/heads/speculative", Head: speculative,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := newQueue().Submit(f.ctx, req); !errors.Is(err, mergequeue.ErrNeedsRepair) {
				t.Fatalf("isolated check failure: %v", err)
			}
			if dirs, err := os.ReadDir(scratch); err != nil || len(dirs) != 0 {
				t.Fatalf("candidate scratch remains: %v, %v", dirs, err)
			}
			row, err := f.db.MergeQueueEntry(f.ctx, req.Lane, task.ID)
			if err != nil || row.State != store.MergeRepair || row.Head != req.Head ||
				!hasFailureDetail(tc.mode, row.Reason) || strings.Contains(row.Reason, secret) ||
				strings.ContainsAny(row.Reason, "\r\n") {
				t.Fatalf("unexpected repair row: %+v, %v", row, err)
			}
			if tc.mode == "connection" && !hasSafeConnection(row.Reason) {
				t.Error("SQLite reason lost the redacted connection cause or retained synthetic userinfo")
			}
			path := runlog.MergeCheckDiagnosticPath(logs, task.ID, row.DiagnosticID)
			if tc.failWrite {
				if path != "" || row.DiagnosticID != "" {
					t.Fatalf("unusable diagnostic persisted: %+v", row)
				}
			} else {
				output, err := os.ReadFile(path)
				log := string(output)
				failureLine, statusLine := failedCase, assertion
				switch tc.mode {
				case "compiler":
					failureLine, statusLine = compilerError, compilerBuild
				case "missing":
					failureLine, statusLine = missingImport, missingSetup
				case "connection":
					failureLine, statusLine = connectionCause, "FAIL"
					if !hasSafeConnection(log) {
						t.Error("check log lost the redacted connection cause or retained synthetic userinfo")
					}
				}
				if err != nil || len(output) > runlog.MergeCheckDiagnosticLimit ||
					!strings.Contains(log, failureLine) || !strings.Contains(log, statusLine) ||
					!strings.Contains(log, "[REDACTED]") ||
					strings.Contains(log, secret) || strings.Contains(log, "speculative batch only") ||
					strings.Contains(log, "check prologue begins") {
					t.Fatalf("unexpected check log: %d bytes, %v", len(output), err)
				}
				files, err := os.ReadDir(filepath.Dir(path))
				if err != nil || len(files) != 1 {
					t.Fatalf("speculative batch allocated a file: %v, %v", files, err)
				}
			}
			if tc.removeFile {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				path = ""
			}
			// A new coordinator reads the committed row and routes through
			// the same engine entry point as a resumed merge.
			f.engine.MergeQueue = newQueue()
			if err := f.engine.merge(f.ctx, &task, f.repo); err != nil {
				t.Fatal(err)
			}
			if tc.exhausted {
				attention, err := f.db.OpenAttention(f.ctx, task.ID)
				if err != nil || task.State != store.NeedsInput || !hasFailureDetail(tc.mode, attention.Prompt) ||
					strings.Contains(attention.Prompt, secret) {
					t.Fatalf("unexpected exhausted repair Attention: %+v, %v", attention, err)
				}
				if tc.mode == "connection" && !hasSafeConnection(attention.Prompt) {
					t.Error("Attention lost the redacted connection cause or retained synthetic userinfo")
				}
				if (path == "" && strings.Contains(attention.Prompt, "检查日志：")) ||
					(path != "" && !strings.Contains(attention.Prompt, path)) {
					t.Fatalf("wrong optional Attention diagnostic: %q, want path %q", attention.Prompt, path)
				}
				return
			}
			if task.State != store.Queued || task.ResumeState != store.Running {
				t.Fatalf("repair did not requeue the Lead: %+v", task)
			}
			err = f.db.Change(f.ctx, func(tx *store.Tx) error {
				msgs, err := tx.PendingActorMessages(task.ID, store.LeadActorID(task.ID))
				if err != nil {
					return err
				}
				if len(msgs) != 1 || msgs[0].Kind != mailboxGitQueueRepair {
					t.Fatalf("expected one repair event, got %+v", msgs)
				}
				var event gitQueueRepairEvent
				if err := json.Unmarshal(msgs[0].Payload, &event); err != nil {
					return err
				}
				if !hasFailureDetail(tc.mode, event.Summary) || strings.Contains(event.Summary, secret) ||
					event.Lane != req.Lane || event.Ref != req.Ref || event.Head != req.Head {
					t.Fatalf("wrong repair event: %+v", event)
				}
				if tc.mode == "connection" && !hasSafeConnection(event.Summary) {
					t.Error("Lead mailbox lost the redacted connection cause or retained synthetic userinfo")
				}
				if (path == "" && event.Diagnostic != nil) || (path != "" && (event.Diagnostic == nil || event.Diagnostic.Path != path)) {
					t.Fatalf("wrong optional mailbox diagnostic: %+v, want %q", event.Diagnostic, path)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGitQueueRepairEventDecodesLegacyPayload(t *testing.T) {
	var event gitQueueRepairEvent
	if err := json.Unmarshal([]byte(`{"lane":"lane","summary":"legacy failure"}`), &event); err != nil ||
		event.Lane != "lane" || event.Summary != "legacy failure" || event.Diagnostic != nil {
		t.Fatalf("legacy event: %+v, %v", event, err)
	}
}
