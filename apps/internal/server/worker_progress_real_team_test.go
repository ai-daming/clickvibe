package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// TestWorkerProgressUnfinishedCommitRealServerClaim closes the gap between
// the Server's own progress save/claim logic and a real Runner/Team: a
// Worker commits through cv_exec before cv_done, the real Team progress
// sender persists that unfinished snapshot in the real httptest Server, the
// original claim expires, and a second Runner with an empty runtime cache
// obtains the Server-generated unfinished summary plus the committed code
// through an ordinary v2 claim.
//
// The test deliberately uses no hand-built Job, WorkerProgressSummary or
// progress protocol request: everything travels through setup, the real
// Server handler, node.Client's ordinary work claim and node.Execute with
// minimal Team model scripts.
func TestWorkerProgressUnfinishedCommitRealServerClaim(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	bin := progressTeamModelBin(t)
	httpd := httptest.NewServer(acc639Handler(t, s))
	defer httpd.Close()
	ctx := t.Context()

	const (
		member      = "w"
		task        = "implement the unfinished slice"
		sliceFile   = "worker-slice.txt"
		sliceBody   = "unfinished-slice-content"
		secretToken = "exec-secret"
	)

	call := func(name string, args map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	assignment := func(id, text string) string {
		return call("cv_assign", map[string]any{
			"assignments": []map[string]any{{"id": id, "task": text}},
		})
	}

	// ---- first Runner: ordinary claim, Worker commits before cv_done ----
	clientA := node.NewClient(httpd.URL, secretToken, "", filepath.Join(t.TempDir(), "claimer-a"))
	jobA, err := clientA.Claim(ctx, p.ClaimWork, true)
	if err != nil || jobA.Claim == "" {
		t.Fatalf("first ordinary claim: %+v %v", jobA, err)
	}
	if jobA.ProgressFormat != p.ProgressFormatV2 {
		t.Fatalf("first ordinary claim negotiated progress format %q, want %q", jobA.ProgressFormat, p.ProgressFormatV2)
	}

	commitCommand := fmt.Sprintf("printf %s > %s && git add %s && git -c user.name=w -c user.email=w@example.org -c commit.gpgsign=false commit -qm unfinished-slice",
		sliceBody, sliceFile, sliceFile)
	leadA := writeProgressTeamModel(t, bin, "lead-a", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(assignment(member, task)),
		shellSingleQuote(call("cv_no_changes", map[string]any{"summary": "worker did not finish"}))))
	workerA := writeProgressTeamModel(t, bin, "worker-a", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(call("cv_exec", map[string]any{"command": commitCommand}))))
	modelsA := p.Models{
		Lead: []string{leadA}, Worker: []string{workerA}, Reviewer: []string{"/bin/true"},
		MaxWorkers: 2, TimeoutSeconds: 90, ShellFallback: []string{workerA},
	}
	runtimeA := filepath.Join(t.TempDir(), "runner-a")
	if err := os.MkdirAll(runtimeA, 0700); err != nil {
		t.Fatal(err)
	}
	ctxA, cancelA := context.WithCancel(ctx)
	var (
		errA     error
		errChA   = make(chan error, 1)
		doneA    = make(chan struct{})
		stopOnce sync.Once
	)
	go func() {
		errChA <- node.Execute(ctxA, node.Config{Server: httpd.URL, Runtime: runtimeA, Models: modelsA}, secretToken, jobA, team.Dispatch)
		close(doneA)
	}()
	stopA := func() error {
		stopOnce.Do(func() {
			cancelA()
			select {
			case errA = <-errChA:
			case <-time.After(30 * time.Second):
				errA = errors.New("timed out waiting for first Runner teardown")
			}
		})
		return errA
	}
	defer func() { _ = stopA(); cancelA() }()

	progressRef, err := p.ProgressRef(jobA.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	var (
		versionA string
		metaA    p.ProgressCommitMeta
	)
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case <-doneA:
			t.Fatalf("first Runner ended before its unfinished Worker progress was accepted: %v", stopA())
		default:
		}
		version, readErr := readProgressRef(ctx, pr.Path, progressRef)
		if readErr == nil && version != "" {
			meta, parseErr := parseProgressCommit(ctx, pr.Path, version)
			if parseErr == nil && len(meta.Workers) == 1 && meta.Workers[0].Member == member &&
				meta.Workers[0].Head != "" && meta.Workers[0].Head != jobA.Base {
				versionA, metaA = version, meta
				break
			}
		}
		if time.Now().After(deadline) {
			events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
			t.Fatalf("timed out waiting for the real Server to accept unfinished Worker progress (ref=%q, events=%d, last=%s)",
				version, len(events), progressEventTail(events, 8))
		}
		time.Sleep(50 * time.Millisecond)
	}
	workerAProgress := metaA.Workers[0]
	wantSource := workerAProgress.Source()
	if metaA.Start != jobA.Base || metaA.Base != jobA.Base || metaA.Candidate != "" || metaA.Digest != jobA.Digest {
		t.Fatalf("accepted unfinished snapshot metadata = %+v, want base/start %s with no candidate", metaA, jobA.Base)
	}
	if wantSource.Session != p.RunSession(jobA.Claim) || wantSource.Member != member || wantSource.Delegation != 1 ||
		workerAProgress.Start != jobA.Base || workerAProgress.HandedBack || workerAProgress.AdoptedBy != "" {
		t.Fatalf("accepted unfinished Worker entry = %+v", workerAProgress)
	}
	if got := gitTest(t, pr.Path, "show", workerAProgress.Head+":"+sliceFile); got != sliceBody {
		t.Fatalf("Server repository lost the unfinished Worker code: %q", got)
	}
	eventsA, err := s.Logs(ctx, pr.Name, jobA.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	assignedA := false
	for _, event := range eventsA {
		if event.Kind == "done" {
			t.Fatalf("Worker progress was accepted only after cv_done: %+v", event)
		}
		if event.Kind == "assign" && event.To == member {
			assignedA = true
		}
	}
	if !assignedA {
		t.Fatal("Server log has no assign evidence for the unfinished Worker")
	}
	if err := stopA(); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Runner after cancellation = %v, want context.Canceled", err)
	}

	// The original lease is gone; the next ordinary claim must reclaim it.
	s.leases.Lock()
	original := s.active[jobA.Claim]
	if original == nil || original.Released {
		s.leases.Unlock()
		t.Fatalf("original claim %s is not live before expiry", p.RunSession(jobA.Claim))
	}
	original.Until = s.now().Add(-time.Second)
	s.leases.Unlock()

	// ---- second Runner: empty cache, ordinary claim, real summary + code ----
	clientB := node.NewClient(httpd.URL, secretToken, "", filepath.Join(t.TempDir(), "claimer-b"))
	jobB, err := clientB.Claim(ctx, p.ClaimWork, true)
	if err != nil || jobB.Claim == "" {
		t.Fatalf("second ordinary claim: %+v %v", jobB, err)
	}
	if jobB.Claim == jobA.Claim || jobB.Issue.ID != jobA.Issue.ID {
		t.Fatalf("second claim = %+v, want a fresh claim for issue %s", jobB, jobA.Issue.ID)
	}
	if jobB.ProgressFormat != p.ProgressFormatV2 {
		t.Fatalf("second ordinary claim negotiated progress format %q, want %q", jobB.ProgressFormat, p.ProgressFormatV2)
	}
	if jobB.Progress == nil || jobB.Progress.Version != versionA ||
		jobB.Progress.Start != metaA.Start || jobB.Progress.Candidate != "" ||
		jobB.Progress.Base != metaA.Base || jobB.Progress.Digest != metaA.Digest {
		t.Fatalf("second claim progress block = %+v, want accepted version %s", jobB.Progress, versionA)
	}
	summary, ok := jobB.WorkerProgressFor(versionA, wantSource)
	wantSummary := p.WorkerProgressSummary{Source: wantSource, Task: task}
	if !ok || summary != wantSummary {
		t.Fatalf("Server-generated unfinished summary = %+v (%t), want %+v", summary, ok, wantSummary)
	}
	if len(jobB.WorkerProgress) != 1 {
		t.Fatalf("Server-generated Worker summaries = %+v, want exactly the unfinished Worker", jobB.WorkerProgress)
	}

	// Run a fresh Runner through node.Execute so Team restores the saved
	// commit into its worker checkout; the script only verifies and hands
	// back, preserving evidence of the exact SHA and file it saw.
	marker := filepath.Join(bin, "worker-b.verified")
	leadB := writeProgressTeamModel(t, bin, "lead-b", fmt.Sprintf(`
if [ "$n" = 1 ]; then
  call %s
else
  sleep 300
fi
`, shellSingleQuote(assignment(member, "verify the saved slice"))))
	workerB := writeProgressTeamModel(t, bin, "worker-b", fmt.Sprintf(`
test -f %s || exit 41
[ "$(cat %s)" = %s ] || exit 42
git merge-base --is-ancestor %s HEAD || exit 43
printf '%%s\n%%s\n' "$(git rev-parse HEAD)" "$(cat %s)" > %s.tmp || exit 45
mv %s.tmp %s || exit 46
sleep 300
`, shellSingleQuote(sliceFile), shellSingleQuote(sliceFile), shellSingleQuote(sliceBody),
		workerAProgress.Head, shellSingleQuote(sliceFile), shellSingleQuote(marker),
		shellSingleQuote(marker), shellSingleQuote(marker)))
	modelsB := p.Models{
		Lead: []string{leadB}, Worker: []string{workerB}, Reviewer: []string{"/bin/true"},
		MaxWorkers: 2, TimeoutSeconds: 90,
	}
	runtimeB := filepath.Join(t.TempDir(), "runner-b")
	if err := os.MkdirAll(runtimeB, 0700); err != nil {
		t.Fatal(err)
	}
	ctxB, cancelB := context.WithCancel(ctx)
	defer cancelB()
	var (
		errB  error
		doneB = make(chan struct{})
	)
	go func() {
		errB = node.Execute(ctxB, node.Config{Server: httpd.URL, Runtime: runtimeB, Models: modelsB}, secretToken, jobB, team.Dispatch)
		close(doneB)
	}()
	deadline = time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-doneB:
			t.Fatalf("second Runner ended before verifying the saved code: %v", errB)
		default:
		}
		if time.Now().After(deadline) {
			events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
			t.Fatalf("second Runner did not verify the saved code in its worker checkout (events: %s)", progressEventTail(events, 12))
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancelB()
	select {
	case <-doneB:
		if !errors.Is(errB, context.Canceled) {
			t.Fatalf("second Runner after cancellation = %v, want context.Canceled", errB)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("second Runner did not stop after cancellation")
	}
	verified, err := os.ReadFile(marker)
	if err != nil {
		events, _ := s.Logs(ctx, pr.Name, jobA.Issue.ID)
		t.Fatalf("second Runner did not verify the saved code in its worker checkout: %v (events: %s)", err, progressEventTail(events, 12))
	}
	lines := strings.Split(strings.TrimSpace(string(verified)), "\n")
	if len(lines) != 2 || lines[0] != workerAProgress.Head || lines[1] != sliceBody {
		t.Fatalf("second Runner worker checkout saw head/content %q, want %q/%q", string(verified), workerAProgress.Head, sliceBody)
	}
}

func progressTeamModelBin(t *testing.T) string {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("GOCACHE", cache)
	useTeamSandboxStandin(t)
	return filepath.Join(cache, "bin")
}

func writeProgressTeamModel(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	script := fmt.Sprintf(`#!/bin/sh
counter=%q
n=$(cat "$counter.n" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$counter.n" || exit 21
mcp() {
  cids=$((cids+1))
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$cids,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP"
}
call() {
  out=$(mcp "$1") || exit 23
  case "$out" in *'"isError":true'*) echo "$out" >&2; exit 29 ;; esac
}
%s
`, path, body)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func progressEventTail(events []p.Event, limit int) string {
	if len(events) > limit {
		events = events[len(events)-limit:]
	}
	parts := make([]string, 0, len(events))
	for _, event := range events {
		parts = append(parts, fmt.Sprintf("%s/%s/%s", event.Kind, event.Agent, event.To))
	}
	return strings.Join(parts, ", ")
}
