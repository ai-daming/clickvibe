package main

// Production SIGHUP wiring for the Git merge queue, publish admission and
// feedback authorization: one real daemon process serves the whole scenario
// on the same PID. A seeded ready-to-merge queue task waits on human
// approval; an invalid joint reload is rejected with the old values active;
// a valid reload grants a responder, whose /approve then settles through the
// live authorization snapshot and submits the reviewed change into the real
// queue against a temporary bare remote. While the integration check blocks
// on a sentinel, a further reload publishes a new check command; releasing
// the sentinel proves the exact prepared candidate is revalidated under the
// current command and then lands on the remote, after which the daemon
// closes the source issue.
//
// The protection tightening scenario reuses the same real wiring for the
// other half of the hot contract: a previously reviewed candidate enters the
// managed queue with no merge approval under the auto-if-green startup
// snapshot, a SIGHUP publishes a tightened protected-branch rule while the
// candidate's integration check blocks on the sentinel, and the publish
// admission must then block that candidate before any write, route the exact
// same candidate into the existing ready_to_merge approval flow with the
// protected-branch evidence, and land it exactly once only after one exact
// approval settles under the tightened snapshot.
//
// The in-package suites (mergequeue queue_live_test, runner
// publication_protection_test, hitl github_reload_test) exhaustively cover
// the boundary variants — cap directions across lanes, batch boundaries,
// approval and unknown-write reconciliation — against stubs; this harness
// only asserts that the serve() wiring really reaches them end to end.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	liveQueueRepo   = "fixture/queue"
	liveQueueNode   = "live-queue-sighup"
	liveQueueBot    = "queue-bot"
	fakeGHHomeEnv   = "CLICKVIBE_TEST_FAKE_GH_HOME"
	liveSettleLimit = 150 * time.Second
	liveFastLimit   = 30 * time.Second
	// attentionMarkerPrefix opens the reserved last line of a prompt the
	// daemon posts (internal/hitl markerPrefix).
	attentionMarkerPrefix = "<!-- clickvibe:attention "
)

// Queue publication reads the actual PR identity and checks for each
// managed entry. Pin the fake response to the same local Git commits.
func seedQueuePR(t *testing.T, home, repo, branch, head, base string, number int) {
	t.Helper()
	pr := map[string]any{"number": number, "url": fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		"state": "OPEN", "headRefName": branch, "headRefOid": head, "baseRefName": "main", "baseRefOid": base,
		"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "isCrossRepository": false,
		"statusCheckRollup": []any{map[string]string{"name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"}}}
	if err := os.WriteFile(queuePRPath(home, repo, strconv.Itoa(number)), []byte(fakeGHJSON(pr)), 0600); err != nil {
		t.Fatal(err)
	}
}

func queuePRPath(home, repo, number string) string {
	return filepath.Join(home, strings.ReplaceAll(repo, "/", "_")+"-pr-"+number+".json")
}

// TestFakeGitHubAPI is the fake `gh` backend: every invocation parses one
// PR read or `gh api` request, records `METHOD path` in the state dir's calls.log and
// serves the fixture issue, its comments and the authenticated actor from
// small JSON files under the state dir. It returns immediately when spawned
// outside the fixture.
func TestFakeGitHubAPI(t *testing.T) {
	home := os.Getenv(fakeGHHomeEnv)
	if home == "" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) >= 5 && args[0] == "pr" && args[3] == "--repo" {
		data, err := os.ReadFile(queuePRPath(home, args[4], args[2]))
		if err != nil {
			fakeGHFail("read fixture PR: %v", err)
		}
		appendLine(filepath.Join(home, "calls.log"), strings.Join(args[:5], " "))
		switch args[1] {
		case "view":
			fmt.Println(string(data))
		case "checks":
			fmt.Println(`[{"name":"build","bucket":"pass","state":"SUCCESS"}]`)
		default:
			fakeGHFail("unsupported PR command %s", args[1])
		}
		os.Exit(0)
	}
	method, path := "GET", ""
	fields := map[string]string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "api", "--paginate", "--slurp":
		case "--hostname":
			i++
		case "--method", "-X":
			i++
			method = args[i]
		case "-f", "-F":
			i++
			key, value, _ := strings.Cut(args[i], "=")
			fields[key] = value
		default:
			if !strings.HasPrefix(arg, "-") && path == "" {
				path = arg
			}
		}
	}
	appendLine(filepath.Join(home, "calls.log"), method+" "+path)
	defer os.Exit(0) // leave before the testing framework prints its own PASS
	switch {
	case path == "user":
		fmt.Println(liveQueueBot)
	case path == "repos/"+liveQueueRepo+"/issues":
		fmt.Println("[]")
	case path == "repos/"+liveQueueRepo+"/labels", path == "repos/"+liveQueueRepo+"/issues/1/labels":
		fmt.Println("[]")
	case path == "repos/"+liveQueueRepo+"/issues/1":
		state, err := os.ReadFile(filepath.Join(home, "issue_state"))
		if err != nil {
			fakeGHFail("read issue state: %v", err)
		}
		if method == "PATCH" {
			if fields["state"] != "closed" {
				fakeGHFail("unsupported PATCH state %q", fields["state"])
			}
			if err := os.WriteFile(filepath.Join(home, "issue_state"), []byte("closed"), 0o600); err != nil {
				fakeGHFail("write issue state: %v", err)
			}
			state = []byte("closed")
		}
		fmt.Printf(`{"number":1,"title":"First queue change","body":"change stuff",`+
			`"state":%q,"created_at":"2026-01-01T00:00:00Z","labels":[],`+
			`"html_url":"https://github.com/`+liveQueueRepo+`/issues/1"}`+"\n", strings.TrimSpace(string(state)))
	case path == "repos/"+liveQueueRepo+"/issues/1/comments" && method == "GET":
		pages, err := fakeGHComments(home)
		if err != nil {
			fakeGHFail("list comments: %v", err)
		}
		fmt.Println(pages)
	case path == "repos/"+liveQueueRepo+"/issues/1/comments" && method == "POST":
		id, err := fakeGHNextCommentID(home)
		if err != nil {
			fakeGHFail("allocate comment id: %v", err)
		}
		comment := map[string]any{
			"id": id, "user": map[string]string{"login": liveQueueBot},
			"body": fields["body"], "created_at": time.Now().UTC().Format(time.RFC3339),
		}
		if err := fakeGHSaveComment(home, id, comment); err != nil {
			fakeGHFail("save comment: %v", err)
		}
		fmt.Println(fakeGHJSON(comment))
	default:
		fakeGHFail("unsupported %s %s", method, path)
	}
}

func fakeGHFail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fake gh: "+format+"\n", args...)
	os.Exit(1)
}

func fakeGHJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		fakeGHFail("marshal json: %v", err)
	}
	return string(data)
}

func appendLine(path, line string) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fakeGHFail("append %s: %v", path, err)
	}
	defer file.Close()
	fmt.Fprintln(file, line)
}

func fakeGHComments(home string) (string, error) {
	entries, err := os.ReadDir(filepath.Join(home, "comments"))
	if err != nil {
		return "", err
	}
	ids := make([]int, 0, len(entries))
	for _, entry := range entries {
		id, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && fakeGHCommentKey(home, ids[j-1]) > fakeGHCommentKey(home, ids[j]); j-- {
			ids[j-1], ids[j] = ids[j], ids[j-1]
		}
	}
	bodies := make([]string, 0, len(ids))
	for _, id := range ids {
		data, err := os.ReadFile(filepath.Join(home, "comments", strconv.Itoa(id)+".json"))
		if err != nil {
			return "", err
		}
		bodies = append(bodies, string(data))
	}
	return "[[" + strings.Join(bodies, ",") + "]]", nil
}

// fakeGHCommentKey sorts by (created_at, id) the way the daemon does.
func fakeGHCommentKey(home string, id int) string {
	data, err := os.ReadFile(filepath.Join(home, "comments", strconv.Itoa(id)+".json"))
	if err != nil {
		fakeGHFail("read comment %d: %v", id, err)
	}
	var comment struct {
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.Unmarshal(data, &comment); err != nil {
		fakeGHFail("decode comment %d: %v", id, err)
	}
	return comment.CreatedAt.Format(time.RFC3339Nano) + "|" + strconv.Itoa(id)
}

func fakeGHNextCommentID(home string) (int64, error) {
	path := filepath.Join(home, "next_id")
	raw, err := os.ReadFile(path)
	next := int64(2000)
	if err == nil {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			next = parsed
		}
	} else if !os.IsNotExist(err) {
		return 0, err
	}
	if err := os.WriteFile(path, []byte(strconv.FormatInt(next+1, 10)), 0o600); err != nil {
		return 0, err
	}
	return next, nil
}

func fakeGHSaveComment(home string, id int64, comment map[string]any) error {
	return os.WriteFile(filepath.Join(home, "comments", strconv.FormatInt(id, 10)+".json"),
		[]byte(fakeGHJSON(comment)), 0o600)
}

// liveQueueFixture carries every path the assertions need.
type liveQueueFixture struct {
	smokeConfig
	root, ghHome, callLog, sentinel string
	origin, baseSHA, headSHA        string
}

// newLiveQueueRoot prepares the shared fixture directories, the temporary
// bare remote with the base branch and the reviewed change, and the fake gh
// backend state. The caller seeds its task, writes the startup config and
// installs the fake gh on PATH.
func newLiveQueueRoot(t *testing.T) liveQueueFixture {
	t.Helper()
	root := t.TempDir()
	fixture := liveQueueFixture{
		smokeConfig: smokeConfig{
			path: filepath.Join(root, "config.json"), database: filepath.Join(root, "state", "daemon.sqlite"),
			nodeID: liveQueueNode,
		},
		root:     root,
		ghHome:   filepath.Join(root, "ghhome"),
		callLog:  filepath.Join(root, "checks.log"),
		sentinel: filepath.Join(root, "sentinel"),
		origin:   filepath.Join(root, "origin.git"),
	}
	if err := os.MkdirAll(filepath.Join(fixture.ghHome, "comments"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.ghHome, "issue_state"), []byte("open"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The temporary bare remote carries the base branch and the reviewed
	// change the seeded task submits.
	source := filepath.Join(root, "src")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, root, "init", "--bare", fixture.origin)
	runTestGit(t, source, "init", "-b", "main")
	runTestGit(t, source, "config", "user.name", "ClickVibe Test")
	runTestGit(t, source, "config", "user.email", "clickvibe-test@example.invalid")
	runTestGit(t, source, "commit", "--allow-empty", "-m", "base")
	runTestGit(t, source, "push", fixture.origin, "main")
	fixture.baseSHA = runTestGit(t, source, "rev-parse", "HEAD")
	runTestGit(t, source, "checkout", "-b", "reviewed")
	if err := os.WriteFile(filepath.Join(source, "verified.txt"), []byte("approved change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, source, "add", "verified.txt")
	runTestGit(t, source, "commit", "-m", "reviewed change")
	runTestGit(t, source, "push", fixture.origin, "reviewed")
	fixture.headSHA = runTestGit(t, source, "rev-parse", "HEAD")
	seedQueuePR(t, fixture.ghHome, liveQueueRepo, "reviewed", fixture.headSHA, fixture.baseSHA, 21)
	return fixture
}

func newLiveQueueFixture(t *testing.T) liveQueueFixture {
	t.Helper()
	fixture := newLiveQueueRoot(t)
	fixture.seedTask(t)
	fixture.writeConfig(t)
	fixture.installFakeGH(t)
	return fixture
}

// newLiveProtectionFixture seeds the same reviewed change without any merge
// approval and parks it for the daemon-owned merge phase: under the startup
// auto-if-green snapshot with empty protection lists the exact reviewed HEAD
// alone carries the queue submit, so the test can tighten the branch rule
// while the candidate sits in the managed queue before its publish admission.
func newLiveProtectionFixture(t *testing.T) liveQueueFixture {
	t.Helper()
	fixture := newLiveQueueRoot(t)
	fixture.seedUnapprovedQueueTask(t)
	fixture.writeConfigPolicy(t, "auto-if-green", "maintainer")
	fixture.installFakeGH(t)
	return fixture
}

// seedTask commits the reviewed queue change as a ready-to-merge task with
// its open attention already bound to the pre-seeded prompt comment, so the
// daemon's first feedback pass can settle an approval without waiting for
// the prompt POST.
func (f liveQueueFixture) seedTask(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(f.database), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(f.database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Second)
	if _, err := db.GetOrStartCursor(ctx, liveQueueRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, liveQueueRepo, now, []store.Task{{
		IssueKey: liveQueueRepo + "#1", Repo: liveQueueRepo, IssueNumber: 1,
		Title: "First queue change", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	promptAt := now.Add(time.Second)
	var attention store.Attention
	err = db.Change(ctx, func(tx *store.Tx) error {
		sum := sha256.Sum256([]byte(strings.ToLower(liveQueueRepo + "#1")))
		id := fmt.Sprintf("t-%x", sum[:16])
		task, err := tx.Task(id)
		if err != nil {
			return err
		}
		task.PRNumber, task.ReviewedBaseSHA = 21, f.baseSHA
		task.State, task.Branch, task.ReviewedSHA = store.ReadyToMerge, "reviewed", f.headSHA
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		if err := tx.NewAttention(task, hitl.KindReadyToMerge, "Approve the merge?"); err != nil {
			return err
		}
		attention, err = tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		// Bind the prompt comment ref exactly like the daemon does after its
		// own POST, so the poller settles replies against this prompt.
		raw, err := json.Marshal(map[string]string{store.AttentionCommentRef: "1001"})
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE attentions SET external_refs_json=? WHERE id=? AND status='open'",
			string(raw), attention.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("<!-- clickvibe:attention id=%d rev=%d kind=%s -->",
		attention.ID, attention.Revision, hitl.KindReadyToMerge)
	f.writeComment(t, 1001, liveQueueBot,
		"Approve the merge?\n\nReply with `/approve` or `/merge` to approve.\n\n"+marker, promptAt)
	// An unauthorized /approve must never settle, before or after the
	// invalid reload; the authorized responder below settles only once a
	// reload grants them.
	f.writeComment(t, 1002, "intruder", "/approve", promptAt.Add(time.Second))
	f.writeComment(t, 1003, "approver", "/approve", promptAt.Add(2*time.Second))
}

// seedUnapprovedQueueTask parks the same reviewed change for the merge phase
// with no approval evidence and no attention: the daemon claims the queued
// merge hand-off, submits the exact reviewed HEAD into the managed queue and
// holds it on the sentinel check before any publish admission.
func (f liveQueueFixture) seedUnapprovedQueueTask(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(f.database), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(f.database, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Second)
	if _, err := db.GetOrStartCursor(ctx, liveQueueRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, liveQueueRepo, now, []store.Task{{
		IssueKey: liveQueueRepo + "#1", Repo: liveQueueRepo, IssueNumber: 1,
		Title: "First queue change", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		task, err := tx.Task(liveQueueTaskID())
		if err != nil {
			return err
		}
		task.State, task.ResumeState = store.Queued, store.Merging
		task.PRNumber = 21
		task.Branch, task.ReviewedSHA, task.ReviewedBaseSHA = "reviewed", f.headSHA, f.baseSHA
		return tx.SaveTask(&task)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (f liveQueueFixture) writeComment(t *testing.T, id int64, author, body string, at time.Time) {
	t.Helper()
	comment := map[string]any{
		"id": id, "user": map[string]string{"login": author},
		"body": body, "created_at": at.Format(time.RFC3339),
	}
	path := filepath.Join(f.ghHome, "comments", strconv.FormatInt(id, 10)+".json")
	if err := os.WriteFile(path, []byte(fakeGHJSON(comment)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// checkV1 records its admission and blocks on the sentinel, so the test can
// publish a new check command while the check is running.
func (f liveQueueFixture) checkV1() string {
	return fmt.Sprintf(`printf 'v1-start\n' >> %s
while [ ! -f %s ]; do sleep 0.1; done
printf 'v1-ok\n' >> %s`, f.callLog, f.sentinel, f.callLog)
}

func (f liveQueueFixture) checkV2() string {
	return fmt.Sprintf(`printf 'v2-start\n' >> %s
printf 'v2-ok\n' >> %s`, f.callLog, f.callLog)
}

func (f *liveQueueFixture) writeConfig(t *testing.T) {
	t.Helper()
	f.writeConfigPolicy(t, "manual", "maintainer")
}

// writeConfigPolicy persists the shared fixture config with the given merge
// policy and startup responder; every queue member stays identical so the
// tightening reload below can change only the protection list.
func (f *liveQueueFixture) writeConfigPolicy(t *testing.T, policy, responder string) {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	f.baseURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	data, err := json.Marshal(map[string]any{
		"node_id": liveQueueNode, "state_dir": filepath.Dir(f.database),
		"max_concurrent_tasks": 1, "git_merge_queue_max_checks": 2,
		"listen": fmt.Sprintf("127.0.0.1:%d", port),
		"repos": []any{map[string]any{
			"repo": liveQueueRepo, "enabled": true, "base_branch": "main",
			"merge_policy": policy, "github_comment_feedback": true,
			"authorized_responders": []string{responder},
			"git_merge_queue": map[string]any{
				"remote": f.origin, "check_command": f.checkV1(),
				"batch_size": 4, "parallel_checks": 2,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f liveQueueFixture) installFakeGH(t *testing.T) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fakebin := filepath.Join(f.root, "fakebin")
	if err := os.MkdirAll(fakebin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestFakeGitHubAPI$ -- \"$@\"\n", executable)
	if err := os.WriteFile(filepath.Join(fakebin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakebin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeGHHomeEnv, f.ghHome)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

// liveReload atomically rewrites the daemon's config file and raises SIGHUP
// on the unchanged child process.
func liveReload(t *testing.T, child *smokeChild, configPath, document string) {
	t.Helper()
	next := configPath + ".reload"
	if err := os.WriteFile(next, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, configPath); err != nil {
		t.Fatal(err)
	}
	if err := child.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
}

func (child *smokeChild) exited() bool {
	select {
	case <-child.done:
		return true
	default:
		return false
	}
}

// liveAwait polls until cond holds and reports the child log otherwise.
func liveAwait(t *testing.T, child *smokeChild, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if child.exited() {
			log, _ := os.ReadFile(child.log)
			t.Fatalf("%s: daemon exited early\n%s", what, log)
		}
		time.Sleep(50 * time.Millisecond)
	}
	log, _ := os.ReadFile(child.log)
	t.Fatalf("%s did not happen within %s\n%s", what, within, log)
}

func liveLogHas(t *testing.T, child *smokeChild, needle string) bool {
	return liveLogCount(t, child, needle) > 0
}

func liveLogCount(t *testing.T, child *smokeChild, needle string) int {
	t.Helper()
	log, err := os.ReadFile(child.log)
	if err != nil {
		return 0
	}
	return bytes.Count(log, []byte(needle))
}

// liveSkippedReloadLine returns the single bounded diagnostic line for the
// last skipped reload naming the given field, or "".
func liveSkippedReloadLine(t *testing.T, child *smokeChild, field string) string {
	t.Helper()
	log, err := os.ReadFile(child.log)
	if err != nil {
		return ""
	}
	for _, line := range bytes.Split(log, []byte("\n")) {
		if bytes.Contains(line, []byte("config reload skipped")) && bytes.Contains(line, []byte(field)) {
			return string(line)
		}
	}
	return ""
}

func liveNodeCapacity(ctx context.Context, baseURL string) int {
	response, err := smokeGET(ctx, baseURL+"/api/v1/node/info", smokeToken)
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	var node struct {
		Slots struct {
			Capacity int `json:"capacity"`
		} `json:"slots"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&node) != nil {
		return 0
	}
	return node.Slots.Capacity
}

// liveRepoConfig reads the effective repository configuration the daemon
// currently serves.
func liveRepoConfig(t *testing.T, ctx context.Context, baseURL string) map[string]json.RawMessage {
	t.Helper()
	response, err := smokeGET(ctx, baseURL+"/api/v1/repos/"+liveQueueRepo+"/config", smokeToken)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("repo config GET: status %d, err %v, body %s", response.StatusCode, err, body)
	}
	var payload struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("repo config decode: %v\n%s", err, body)
	}
	return payload.Config
}

func liveQueueConfig(t *testing.T, config map[string]json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var queue map[string]json.RawMessage
	if err := json.Unmarshal(config["git_merge_queue"], &queue); err != nil {
		t.Fatalf("git_merge_queue decode: %v\n%s", err, string(config["git_merge_queue"]))
	}
	return queue
}

// liveQueueInt decodes an integer member of the served queue config.
func liveQueueInt(t *testing.T, queue map[string]json.RawMessage, field string) int {
	t.Helper()
	var value int
	if err := json.Unmarshal(queue[field], &value); err != nil {
		t.Fatalf("%s decode: %v\n%s", field, err, string(queue[field]))
	}
	return value
}

// liveJSONList decodes a served string list leniently, reporting nil while
// the member is absent, so polling can wait for a tightened protection list
// to publish.
func liveJSONList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var value []string
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

func liveJSONStrings(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var value []string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode %s: %v", string(raw), err)
	}
	return value
}

// liveQueueTaskID derives the seeded fixture task's stable identity.
func liveQueueTaskID() string {
	sum := sha256.Sum256([]byte(strings.ToLower(liveQueueRepo + "#1")))
	return fmt.Sprintf("t-%x", sum[:16])
}

// liveTaskRow reads the seeded task's full row from the store while the
// daemon serves it.
func liveTaskRow(t *testing.T, ctx context.Context, database string) store.Task {
	t.Helper()
	db, err := store.OpenReadOnly(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(ctx, liveQueueTaskID())
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// liveOpenAttention reads the seeded task's open attention, reporting false
// while no approval flow is engaged for it.
func liveOpenAttention(t *testing.T, ctx context.Context, database string) (store.Attention, bool) {
	t.Helper()
	db, err := store.OpenReadOnly(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	attention, err := db.OpenAttention(ctx, liveQueueTaskID())
	if errors.Is(err, store.ErrNotFound) {
		return store.Attention{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return attention, true
}

// liveQueueEntry reads the seeded task's managed queue row on the fixture
// lane, reporting false while the task has not been enqueued yet.
func liveQueueEntry(t *testing.T, ctx context.Context, database, lane string) (store.MergeQueueEntry, bool) {
	t.Helper()
	db, err := store.OpenReadOnly(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entry, err := db.MergeQueueEntry(ctx, lane, liveQueueTaskID())
	if errors.Is(err, store.ErrNotFound) {
		return store.MergeQueueEntry{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return entry, true
}

// liveLatestPromptAt returns the creation time of the newest attention prompt
// the fake gh has persisted for the bot, so a test-written reply sorts
// strictly after every daemon-posted prompt. The call log names a POST before
// the comment exists, so it cannot stand in for the prompt: a reply timed
// from a still-empty comment directory sorts before the prompt and is never
// polled as a response. A comment still being written is skipped; the second
// result is false while no prompt has been persisted.
func liveLatestPromptAt(ghHome string) (time.Time, bool) {
	entries, err := os.ReadDir(filepath.Join(ghHome, "comments"))
	if err != nil {
		return time.Time{}, false
	}
	var latest time.Time
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(ghHome, "comments", entry.Name()))
		if err != nil {
			continue
		}
		var comment struct {
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
		}
		if json.Unmarshal(data, &comment) != nil || comment.User.Login != liveQueueBot {
			continue
		}
		body := strings.TrimSpace(comment.Body)
		if !strings.HasPrefix(strings.TrimSpace(body[strings.LastIndex(body, "\n")+1:]), attentionMarkerPrefix) {
			continue
		}
		if comment.CreatedAt.After(latest) {
			latest = comment.CreatedAt
		}
	}
	return latest, !latest.IsZero()
}

// liveTaskState reads the seeded task's state from the store while the
// daemon serves it.
func liveTaskState(t *testing.T, ctx context.Context, database string) string {
	t.Helper()
	return liveTaskRow(t, ctx, database).State
}

// runTestGitQuiet reports "" instead of failing, for polling git state.
func runTestGitQuiet(dir string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// runTestGitAncestor reports whether git exits 0 for the arguments —
// merge-base --is-ancestor prints nothing on success.
func runTestGitOK(dir string, args ...string) bool {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd.Run() == nil
}

func TestDaemonSIGHUPReachesQueuePublishAndAuthorization(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture := newLiveQueueFixture(t)
	child := startSmokeChild(t, "daemon", "--config", fixture.path)
	pid := child.cmd.Process.Pid
	child.await(t, func(context.Context) bool {
		return fixtureNodeReady(ctx, fixture.baseURL, smokeToken, liveQueueNode)
	})
	alive := func() bool {
		return !child.exited() && syscall.Kill(pid, 0) == nil
	}

	// The daemon's first feedback pass observed the issue comments, and the
	// seeded ready-to-merge task stays paused: no responder comment settles
	// under the startup snapshot.
	liveAwait(t, child, "first feedback poll", liveFastLimit, func() bool {
		data, err := os.ReadFile(filepath.Join(fixture.ghHome, "calls.log"))
		return err == nil && bytes.Contains(data, []byte("GET repos/"+liveQueueRepo+"/issues/1/comments"))
	})
	liveAwait(t, child, "unauthorized approval stays unsettled", liveFastLimit, func() bool {
		return alive() && liveTaskState(t, ctx, fixture.database) == store.ReadyToMerge
	})

	// A joint reload with a valid capacity but an out-of-range queue budget
	// is rejected as a whole: a bounded single-line diagnostic names the
	// field, and the prior capacity and responders stay active.
	liveReload(t, child, fixture.path, `{"max_concurrent_tasks":2,"git_merge_queue_max_checks":0}`)
	liveAwait(t, child, "invalid queue budget rejects the reload", liveFastLimit, func() bool {
		line := liveSkippedReloadLine(t, child, "git_merge_queue_max_checks")
		return alive() && line != "" && len(line) < 300 && strings.Contains(line, "between 1 and 256")
	})
	if capacity := liveNodeCapacity(ctx, fixture.baseURL); capacity != 1 {
		t.Fatalf("invalid reload changed capacity to %d, want 1", capacity)
	}
	startConfig := liveRepoConfig(t, ctx, fixture.baseURL)
	if responders := liveJSONStrings(t, startConfig["authorized_responders"]); len(responders) != 1 || responders[0] != "maintainer" {
		t.Fatalf("invalid reload changed responders to %v, want [maintainer]", responders)
	}
	liveAwait(t, child, "approval stays unsettled after invalid reload", liveFastLimit, func() bool {
		return alive() && liveTaskState(t, ctx, fixture.database) == store.ReadyToMerge
	})

	// The valid reload grants the responder, raises the capacity and the
	// node queue budget, and pins the queue remote against the file's
	// attempt to repoint it.
	other := filepath.Join(fixture.root, "other.git")
	liveReload(t, child, fixture.path, fmt.Sprintf(`{"max_concurrent_tasks":2,"git_merge_queue_max_checks":4,
		"repos":[{"repo":%q,"git_merge_queue":{"remote":%q}}],
		"defaults":{"authorized_responders":["approver"]}}`, liveQueueRepo, other))
	liveAwait(t, child, "valid grant reload applies", liveFastLimit, func() bool {
		return alive() && liveNodeCapacity(ctx, fixture.baseURL) == 2 &&
			liveLogHas(t, child, "config reload applied")
	})
	granted := liveRepoConfig(t, ctx, fixture.baseURL)
	if responders := liveJSONStrings(t, granted["authorized_responders"]); len(responders) != 1 || responders[0] != "approver" {
		t.Fatalf("grant reload left responders %v, want [approver]", responders)
	}
	queue := liveQueueConfig(t, granted)
	if _, present := queue["batch_size"]; !present || liveQueueInt(t, queue, "parallel_checks") != 2 {
		t.Fatalf("sparse remote-only edit disturbed the queue tuning: %s", string(granted["git_merge_queue"]))
	}
	// The served config redacts remote and check_command, so the pinned
	// remote is asserted behaviorally: the later submit still integrates
	// through the original bare remote although the reload file pointed at
	// the nonexistent other.git.

	// On its next feedback pass the daemon settles the granted /approve and
	// re-dispatches the task into the queue, where the integration check
	// blocks on the sentinel under the live v1 command.
	liveAwait(t, child, "granted approval settles and the check starts", liveSettleLimit, func() bool {
		data, err := os.ReadFile(fixture.callLog)
		return alive() && err == nil && bytes.Contains(data, []byte("v1-start"))
	})
	if state := liveTaskState(t, ctx, fixture.database); state != store.Merging {
		t.Fatalf("submitted task state = %s, want merging while the check runs", state)
	}

	// While the check is blocked, a second reload publishes the new check
	// command. Releasing the sentinel must finish the stale v1 check and
	// force the queue's publish admission to revalidate the exact prepared
	// candidate under v2 before the landing. The reload also raises the
	// capacity to 3, so the await below cannot pass before the snapshot is
	// actually published.
	liveReload(t, child, fixture.path, fmt.Sprintf(`{"max_concurrent_tasks":3,"git_merge_queue_max_checks":4,
		"repos":[{"repo":%q,"git_merge_queue":{"check_command":%q,"batch_size":4,"parallel_checks":2}}],
		"defaults":{"authorized_responders":["approver"]}}`, liveQueueRepo, fixture.checkV2()))
	liveAwait(t, child, "command reload applies", liveFastLimit, func() bool {
		config := liveRepoConfig(t, ctx, fixture.baseURL)
		queue := liveQueueConfig(t, config)
		return alive() && liveNodeCapacity(ctx, fixture.baseURL) == 3 &&
			liveLogCount(t, child, "config reload applied") >= 2 &&
			liveQueueInt(t, queue, "parallel_checks") == 2 && liveQueueInt(t, queue, "batch_size") == 4
	})
	if err := os.WriteFile(fixture.sentinel, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveAwait(t, child, "candidate revalidates under the new command", liveFastLimit, func() bool {
		data, err := os.ReadFile(fixture.callLog)
		return alive() && err == nil && bytes.Contains(data, []byte("v2-start"))
	})

	// The landing: the queue pushes the merge candidate onto the temporary
	// bare remote, the task merges and the daemon closes the source issue.
	liveAwait(t, child, "queue lands the candidate", liveSettleLimit, func() bool {
		tip := runTestGitQuiet(fixture.origin, "rev-parse", "refs/heads/main")
		return alive() && tip != "" && tip != fixture.baseSHA
	})
	tip := runTestGitQuiet(fixture.origin, "rev-parse", "refs/heads/main")
	if !runTestGitOK(fixture.origin, "merge-base", "--is-ancestor", fixture.headSHA, tip) {
		t.Fatalf("landed tip %s does not contain the reviewed head %s", tip, fixture.headSHA)
	}
	liveAwait(t, child, "task merges", liveSettleLimit, func() bool {
		return alive() && liveTaskState(t, ctx, fixture.database) == store.Merged
	})
	liveAwait(t, child, "source issue closes", liveFastLimit, func() bool {
		state, err := os.ReadFile(filepath.Join(fixture.ghHome, "issue_state"))
		return alive() && err == nil && strings.TrimSpace(string(state)) == "closed"
	})
	if syscall.Kill(pid, 0) != nil {
		t.Fatalf("daemon %d did not serve the whole scenario on one PID", pid)
	}
	if !liveLogHas(t, child, "queue_landing_observed") {
		t.Fatal("daemon log lacks the queue landing observation")
	}

	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	child.wait(t)
	if child.err != nil {
		t.Fatalf("daemon exit: %v", child.err)
	}
}

// TestDaemonSIGHUPTightensQueueProtectionBeforePublish proves on one real
// daemon PID that a SIGHUP-published protected-branch rule blocks a
// previously reviewed candidate after its integration check but before the
// managed queue's publish admission. The exact same candidate then waits in
// the existing ready_to_merge approval flow with the protected-branch
// evidence and an unchanged target tip, and exactly one exact approval of
// the reviewed HEAD settles under the tightened snapshot and lands the
// identical candidate exactly once, after which the daemon closes the source
// issue. Unlike the reload scenarios above, the reload here never touches
// responders, tuning or the check command: the protection list is the only
// changed input.
func TestDaemonSIGHUPTightensQueueProtectionBeforePublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture := newLiveProtectionFixture(t)
	child := startSmokeChild(t, "daemon", "--config", fixture.path)
	pid := child.cmd.Process.Pid
	child.await(t, func(context.Context) bool {
		return fixtureNodeReady(ctx, fixture.baseURL, smokeToken, liveQueueNode)
	})
	alive := func() bool {
		return !child.exited() && syscall.Kill(pid, 0) == nil
	}
	targetTip := func() string {
		return runTestGitQuiet(fixture.origin, "rev-parse", "refs/heads/main")
	}
	lane := mergequeue.Lane(liveQueueRepo, "main", fixture.origin)

	// The startup snapshot carries no branch protection, so the reviewed
	// candidate runs unguarded: the served config exposes no
	// protected_branches member and keeps the sole authorized responder.
	startConfig := liveRepoConfig(t, ctx, fixture.baseURL)
	if _, present := startConfig["protected_branches"]; present {
		t.Fatalf("startup snapshot already protects branches: %s", string(startConfig["protected_branches"]))
	}
	if responders := liveJSONStrings(t, startConfig["authorized_responders"]); len(responders) != 1 || responders[0] != "maintainer" {
		t.Fatalf("startup responders = %v, want [maintainer]", responders)
	}

	// The parked merge hand-off enters the managed queue on its own and the
	// integration check blocks on the sentinel before any publish admission;
	// the target still carries only the base commit.
	liveAwait(t, child, "the queued check starts under the startup snapshot", liveSettleLimit, func() bool {
		data, err := os.ReadFile(fixture.callLog)
		return alive() && err == nil && bytes.Contains(data, []byte("v1-start"))
	})
	if tip := targetTip(); tip != fixture.baseSHA {
		t.Fatalf("target moved before the tighten reload: tip %s, base %s", tip, fixture.baseSHA)
	}

	// A SIGHUP reload tightens the branch protection around the already
	// queued candidate and nothing else; the served config proves the
	// tightened rule is live while the responders stay authorized.
	liveReload(t, child, fixture.path, fmt.Sprintf(`{"max_concurrent_tasks":1,"git_merge_queue_max_checks":2,
		"repos":[{"repo":%q,"protected_branches":["main"]}],
		"defaults":{"authorized_responders":["maintainer"]}}`, liveQueueRepo))
	liveAwait(t, child, "the tighten reload applies", liveFastLimit, func() bool {
		config := liveRepoConfig(t, ctx, fixture.baseURL)
		branches, responders := liveJSONList(config["protected_branches"]), liveJSONList(config["authorized_responders"])
		return alive() && liveLogHas(t, child, "config reload applied") &&
			len(branches) == 1 && branches[0] == "main" &&
			len(responders) == 1 && responders[0] == "maintainer"
	})

	// Releasing the sentinel finishes the check under the unchanged command;
	// the publish admission must now reevaluate the tightened rule, block the
	// previously reviewed candidate before any write, and route the exact
	// candidate into the existing ready_to_merge approval flow instead.
	if err := os.WriteFile(fixture.sentinel, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	landed := false
	liveAwait(t, child, "the tightened rule blocks the candidate before publication", liveSettleLimit, func() bool {
		if liveTaskRow(t, ctx, fixture.database).State == store.ReadyToMerge {
			return alive()
		}
		if tip := targetTip(); tip != fixture.baseSHA {
			landed = true
			return true
		}
		return false
	})
	if landed {
		t.Fatalf("the tightened branch rule failed to block the reviewed candidate: target tip %s landed instead of routing the task to approval", targetTip())
	}
	task := liveTaskRow(t, ctx, fixture.database)
	if task.State != store.ReadyToMerge || task.ApprovedSHA != "" || task.ReviewedSHA != fixture.headSHA {
		t.Fatalf("blocked task row drifted: state %s, approved %q, reviewed %q", task.State, task.ApprovedSHA, task.ReviewedSHA)
	}
	if tip := targetTip(); tip != fixture.baseSHA {
		t.Fatalf("the target moved while the approval was pending: tip %s, base %s", tip, fixture.baseSHA)
	}
	attention, open := liveOpenAttention(t, ctx, fixture.database)
	if !open || attention.Kind != store.AttentionReadyToMerge || attention.ExternalRefs["protected_branch"] != "main" {
		t.Fatalf("the blocked candidate lacks the approval flow evidence: open=%v attention=%+v", open, attention)
	}
	if entry, queued := liveQueueEntry(t, ctx, fixture.database, lane); !queued || entry.Head != fixture.headSHA || entry.State != store.MergeQueued {
		t.Fatalf("the blocked candidate's queue row is not parked on the reviewed head: queued=%v entry=%+v", queued, entry)
	}

	// The daemon prompts the existing approval flow on the source issue;
	// one exact /approve from the still-authorized responder settles it.
	var promptAt time.Time
	liveAwait(t, child, "the approval prompt is posted", liveSettleLimit, func() bool {
		var posted bool
		promptAt, posted = liveLatestPromptAt(fixture.ghHome)
		return alive() && posted
	})
	fixture.writeComment(t, 3000, "maintainer", "/approve", promptAt.Add(time.Second))

	// The exact approval re-dispatches the identical candidate; the queue
	// re-checks it under the unchanged command (the released sentinel lets
	// the re-run pass) and the publish admission now sees the exact approval
	// of the current reviewed HEAD.
	liveAwait(t, child, "the exact approval settles and re-dispatches the same candidate", liveSettleLimit, func() bool {
		task := liveTaskRow(t, ctx, fixture.database)
		return alive() && task.ApprovedSHA == fixture.headSHA &&
			(task.State == store.Merging || (task.State == store.Queued && task.ResumeState == store.Merging))
	})
	liveAwait(t, child, "the unchanged check re-run completes", liveSettleLimit, func() bool {
		data, err := os.ReadFile(fixture.callLog)
		return alive() && err == nil && bytes.Count(data, []byte("v1-ok")) >= 2
	})

	// The landing: the same candidate lands exactly once on the temporary
	// bare remote, the task merges and the daemon closes the source issue.
	liveAwait(t, child, "the queue lands the approved candidate", liveSettleLimit, func() bool {
		return alive() && targetTip() != fixture.baseSHA
	})
	tip := targetTip()
	firstParent := runTestGit(t, fixture.origin, "rev-parse", tip+"^1")
	secondParent := runTestGit(t, fixture.origin, "rev-parse", tip+"^2")
	commits := runTestGit(t, fixture.origin, "rev-list", "--count", fixture.baseSHA+".."+tip)
	content := runTestGit(t, fixture.origin, "show", tip+":verified.txt")
	if firstParent != fixture.baseSHA || secondParent != fixture.headSHA || commits != "2" || content != "approved change" {
		t.Fatalf("the landing is not the single reviewed candidate: tip %s parents %s/%s commits %s content %q",
			tip, firstParent, secondParent, commits, content)
	}
	// The remote ref becomes visible while Submit is still settling: the
	// published-candidate readback and the durable MergeMerged row both
	// precede the runner's landing observation log, so the tip await above
	// can win that race. Synchronize with the daemon's asynchronous
	// settlement observation before counting; the exactly-once assertion
	// below stays the negative control against duplicate landings.
	liveAwait(t, child, "the daemon observes the queue landing", liveSettleLimit, func() bool {
		return alive() && liveLogCount(t, child, "queue_landing_observed") >= 1
	})
	if landings := liveLogCount(t, child, "queue_landing_observed"); landings != 1 {
		t.Fatalf("the daemon observed %d queue landings, want exactly one", landings)
	}
	entry, queued := liveQueueEntry(t, ctx, fixture.database, lane)
	if !queued || entry.State != store.MergeMerged || entry.Head != fixture.headSHA || entry.Candidate != tip || !entry.Managed {
		t.Fatalf("the landed queue row lost the candidate identity: queued=%v entry=%+v tip=%s", queued, entry, tip)
	}
	liveAwait(t, child, "the task merges", liveSettleLimit, func() bool {
		return alive() && liveTaskRow(t, ctx, fixture.database).State == store.Merged
	})
	liveAwait(t, child, "the source issue closes", liveFastLimit, func() bool {
		state, err := os.ReadFile(filepath.Join(fixture.ghHome, "issue_state"))
		return alive() && err == nil && strings.TrimSpace(string(state)) == "closed"
	})
	if syscall.Kill(pid, 0) != nil {
		t.Fatalf("daemon %d did not serve the whole scenario on one PID", pid)
	}

	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	child.wait(t)
	if child.err != nil {
		t.Fatalf("daemon exit: %v", child.err)
	}
}
