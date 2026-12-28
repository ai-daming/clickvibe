package team

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRecheckChild(t *testing.T) {
	sep := -1
	for i, arg := range os.Args {
		if arg == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || len(os.Args) < sep+3 {
		return
	}
	role, bin := os.Args[sep+1], os.Args[sep+2]
	if role == "check" {
		data, err := os.ReadFile("feature.txt")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println(headSHA(t, "."))
		content := strings.TrimSpace(string(data))
		if content == "red" {
			fmt.Fprintln(os.Stderr, "missing-green")
			os.Exit(2)
		}
		if content != "green" {
			t.Fatalf("unexpected feature.txt: %q", content)
		}
		return
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	switch role {
	case "lead":
		params := []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"implement"}],"spec":"feature"}}`,
			`{"name":"cv_review","arguments":{}}`,
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"fix","task":"repair"}]}}`,
			`{"name":"cv_review","arguments":{}}`,
		}
		countPath := filepath.Join(bin, "lead-count")
		n := 0
		if data, err := os.ReadFile(countPath); err == nil {
			n, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		if n < 0 || n >= len(params) {
			t.Fatalf("unexpected lead call %d", n+1)
		}
		if n == 2 && !strings.Contains(string(in), "missing-green") {
			t.Fatal("third lead input lacks missing-green")
		}
		if err := os.WriteFile(countPath, []byte(strconv.Itoa(n+1)), 0644); err != nil {
			t.Fatal(err)
		}
		postCall(t, params[n])
	case "worker":
		path := "feature.txt"
		data, _ := os.ReadFile(path)
		next := "red"
		if strings.Contains(string(data), "red") {
			next = "green"
		}
		if err := os.WriteFile(path, []byte(next), 0644); err != nil {
			t.Fatal(err)
		}
		postCall(t, `{"name":"cv_done","arguments":{"summary":"changed feature"}}`)
	case "review":
		data, err := os.ReadFile("feature.txt")
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(data)) != "green" {
			t.Fatal("feature.txt is not green")
		}
		headPath := filepath.Join(bin, "review-head")
		if err := os.WriteFile(headPath, []byte(headSHA(t, ".")), 0644); err != nil {
			t.Fatal(err)
		}
		postCall(t, `{"name":"cv_approve","arguments":{"summary":"verified green"}}`)
	default:
		t.Fatalf("unknown role %q", role)
	}
}

// checkResultEvents returns the kind:"check" events that carry an actual
// check result. Since issue #1020 each check also emits a preceding
// checkenv environment-fact line on the same channel; those derivation
// lines are not check results and must not enter this count.
func checkResultEvents(t *testing.T, sink *memSink) []protocol.Event {
	t.Helper()
	var out []protocol.Event
	for _, ev := range eventsOfKind(t, sink, "check") {
		if strings.HasPrefix(ev.Text, "checkenv ") {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func TestFailedChecksRecheckRepairedCandidate(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/recheck"
	job.Digest = "digest-recheck"
	cmd := func(role string) []string {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		return []string{exe, "-test.run=^TestRecheckChild$", "--", role, bin}
	}
	job.Project.Checks = [][]string{cmd("check")}
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           cmd("lead"),
		Worker:         cmd("worker"),
		Reviewer:       cmd("review"),
		TimeoutSeconds: 30,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status = %q, want ready", res.Status)
	}
	candidates := eventsOfKind(t, sink, "candidate")
	if len(candidates) != 2 {
		t.Fatalf("candidate events = %d, want 2", len(candidates))
	}
	first, second := candidates[0].Text, candidates[1].Text
	if first == "" || second == "" || first == second {
		t.Fatalf("candidate SHAs = %q, %q, want two distinct SHAs", first, second)
	}
	checks := checkResultEvents(t, sink)
	if len(checks) != 2 {
		t.Fatalf("check events = %d, want 2", len(checks))
	}
	if !strings.Contains(checks[0].Text, first) ||
		!strings.Contains(checks[0].Text, "failed") ||
		!strings.Contains(checks[0].Text, "missing-green") {
		t.Fatalf("first check event = %q, want SHA %q with failed and missing-green", checks[0].Text, first)
	}
	if !strings.Contains(checks[1].Text, second) ||
		!strings.Contains(checks[1].Text, "passed") {
		t.Fatalf("second check event = %q, want SHA %q with passed", checks[1].Text, second)
	}
	if len(sink.reviewRounds) != 1 {
		t.Fatalf("review rounds = %d, want 1", len(sink.reviewRounds))
	}
	round := sink.reviewRounds[0]
	if round.Decision != "approve" {
		t.Fatalf("review decision = %q, want approve", round.Decision)
	}
	if round.Head != second {
		t.Fatalf("review head = %q, want second candidate %q", round.Head, second)
	}
	if round.Base != job.Base {
		t.Fatalf("review base = %q, want %q", round.Base, job.Base)
	}
	if round.Digest != job.Digest {
		t.Fatalf("review digest = %q, want %q", round.Digest, job.Digest)
	}
	reviewHead, err := os.ReadFile(filepath.Join(bin, "review-head"))
	if err != nil {
		t.Fatalf("read review-head: %v", err)
	}
	if got := strings.TrimSpace(string(reviewHead)); got != res.Head || got != second {
		t.Fatalf("review-head = %q, res.Head = %q, second candidate = %q", got, res.Head, second)
	}
	pub := publishes(sink)
	if len(pub) != 1 || !strings.Contains(pub[0].Text, second) {
		t.Fatalf("publishes = %+v, want one publication containing %q", pub, second)
	}
	if got := strings.TrimSpace(privateGitTestRun(t, repo, "show", job.Branch+":feature.txt")); got != "green" {
		t.Fatalf("branch feature.txt = %q, want green", got)
	}
}

func postCall(t *testing.T, params string) {
	endpoint := os.Getenv("CLICKVIBE_MCP")
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("CLICKVIBE_MCP must use loopback HTTP")
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + params + `}`
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal("build POST request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal("POST failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("POST status %d", resp.StatusCode)
	}
}
