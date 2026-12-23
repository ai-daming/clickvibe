package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestWorkerSyncJourney exercises the full #691 journey through the real
// tool surface, following the wave flow the Issue prescribes:
//
//	Worker A cv_done → Lead cv_integrate([A]) → in-flight Worker B cv_sync
//	→ Worker B cv_done → Lead cv_integrate([B])
//
// Assertions, in journey order:
//
//   - Boundary before integration without knowing any SHA (#627): in-flight
//     B calls cv_sync while the Lead has not integrated anything yet. The
//     call must be an up-to-date no-op that names no baseline SHA and
//     reveals nothing about A's still-private work — B's own tree and the
//     team baseline are unchanged by it.
//   - After the Lead integrates A, B's cv_sync brings A's real code into
//     B's private worktree: B reads a.txt and continues.
//   - B's own pre-sync edit and post-sync edit survive the journey exactly
//     once each, and Lead integrate [B] adopts them without duplicates or
//     lost commits.
//   - Isolation: B's private clone never has an origin or any remote ref,
//     and the shared repository gains no ref writes beyond the published
//     delivery branch (no cv_sync-driven shared ref movement anywhere).
//   - Withdrawal: cv_stop still cleanly withdraws an un-integrated in-flight
//     worker while the sync journey completes around it.
//
// Until the implementation wave lands, cv_sync is the skeleton stub: the
// tool is not offered, so the two sync calls return "tool unavailable" and
// the journey assertions fail by design. The test is expected to turn
// green when tools.go/team.go/worker_sync.go are integrated; the
// isolation, delivery and withdrawal assertions already hold today.
func TestWorkerSyncJourney(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	syncPre := filepath.Join(bin, "b.sync-pre.json")
	syncPost := filepath.Join(bin, "b.sync-post.json")
	syncPreDone := filepath.Join(bin, "b.syncpre.done")
	gate := filepath.Join(bin, "b.go")
	bDone := filepath.Join(bin, "b.done")
	aSeen := filepath.Join(bin, "b.a-seen.txt")
	remoteOut := filepath.Join(bin, "b.remotes.txt")
	remoteRefs := filepath.Join(bin, "b.remote-refs.txt")
	branch := "clickvibe/journeysync"

	// One worker script for the whole pool: each member derives its slice
	// from its own dispatched id, exactly like slowFastWorker.
	// Worker A finishes first; worker B works through the journey (own edit,
	// pre-integration boundary sync, gated post-integration sync, read of A's
	// code, second edit, cv_done); worker z stays in flight on a gate that
	// never opens so the Lead withdraws it with cv_stop mid-journey.
	wScript := filepath.Join(bin, "worker")
	never := filepath.Join(bin, "z.never")
	wSh := fmt.Sprintf(`#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
case "$id" in
a)
  echo from-A > a.txt
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"A landed"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'A finished this turn.' ;;
b)
  echo pre-b > b-pre.txt
  # isolation facts collected from inside the private clone
  git remote > %q
  git for-each-ref refs/remotes > %q
  # boundary: sync before the Lead integrates anything, without knowing any SHA
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_sync","arguments":{}}}' "$CLICKVIBE_MCP" > %q || exit 23
  touch %q
  i=0; while [ ! -f %q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %q ] || exit 24
  # the Lead has integrated A: sync the advanced baseline and read A's code
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_sync","arguments":{}}}' "$CLICKVIBE_MCP" > %q || exit 23
  cat a.txt > %q 2>%q.a-err
  [ "$(cat b-pre.txt)" = "pre-b" ] || exit 26
  echo post-b > b-post.txt
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"B landed on the synced baseline"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  touch %q
  echo 'B finished this turn.' ;;
z)
  echo z > z.txt
  i=0; while [ ! -f %q ] && [ $i -lt 1800 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %q ] || exit 24
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"z landed"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'z finished this turn.' ;;
esac
`, remoteOut, remoteRefs, syncPre, syncPreDone, gate, gate, syncPost, aSeen, aSeen, bDone, never, never)
	if err := os.WriteFile(wScript, []byte(wSh), 0o755); err != nil {
		t.Fatal(err)
	}

	// The Lead drives the journey in fixed action order. Each turn's guard
	// pins the cross-member ordering the journey requires: turn 2 waits for
	// B's pre-integration sync (so the boundary is proven before any
	// integration exists), turn 3 opens B's gate and waits for B's done, so
	// integrate [b] always sees B's synced result.
	leadPre := fmt.Sprintf(`case "$n" in
2) i=0; while [ ! -f %q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done; [ -f %q ] || exit 24 ;;
3) touch %q
   i=0; while [ ! -f %q ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done; [ -f %q ] || exit 24 ;;
esac`, syncPreDone, syncPreDone, gate, bDone, bDone)
	lead := fakeModelIn(t, bin, "lead", leadPre, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"slice a"},{"id":"b","task":"slice b"},{"id":"z","task":"maybe z"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["a"]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["b"]}}`,
		`{"name":"cv_stop","arguments":{"to":"z","summary":"not needed"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", `test -f a.txt && test -f b-pre.txt && test -f b-post.txt && test ! -e z.txt || exit 21`, []string{
		`{"name":"cv_approve","arguments":{"summary":"journey verified"}}`,
	})

	models := protocol.Models{Lead: lead, Worker: []string{wScript}, Reviewer: reviewer, TimeoutSeconds: 90}
	job := baseJob(repo)
	job.Base = base
	job.Branch = branch
	sink := &memSink{repo: repo}
	before := sharedRefs(t, repo)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v\nlast events:\n%s", err, eventTail(t, sink, 120))
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v\nlast events:\n%s", res, eventTail(t, sink, 120))
	}

	// --- boundary before integration, without knowing any SHA ---
	pre := readFile(t, syncPre)
	low := strings.ToLower(pre)
	if !strings.Contains(low, "up to date") {
		t.Fatalf("pre-integration cv_sync must report the up-to-date no-op, got: %s", pre)
	}
	if strings.Contains(low, "unavailable") {
		t.Fatalf("pre-integration cv_sync rejected as unavailable: %s", pre)
	}
	// The no-op reveals nothing about A's still-private work and moves
	// nothing: no baseline SHA handout, no A file in B's tree.
	if strings.Contains(pre, "from-A") || strings.Contains(pre, "a.txt") {
		t.Fatalf("pre-integration cv_sync leaked unintegrated work: %s", pre)
	}
	if _, err := os.Stat(filepath.Join(bin, "b.go")); !os.IsNotExist(err) {
		t.Fatal("pre-integration cv_sync opened the post-integration gate")
	}

	// --- after integration, B reads A's real code ---
	post := readFile(t, syncPost)
	if strings.Contains(strings.ToLower(post), "unavailable") {
		t.Fatalf("post-integration cv_sync rejected as unavailable: %s", post)
	}
	if got := strings.TrimSpace(readFile(t, aSeen)); got != "from-A" {
		t.Fatalf("worker B did not read A's integrated code after cv_sync: %q", got)
	}

	// --- isolation: no origin, no remote refs in the private clone ---
	if out := strings.TrimSpace(readFile(t, remoteOut)); out != "" {
		t.Fatalf("worker clone kept a remote (origin must never return): %q", out)
	}
	if out := strings.TrimSpace(readFile(t, remoteRefs)); out != "" {
		t.Fatalf("worker clone kept remote refs: %q", out)
	}

	// --- delivery: A's and B's slices each exactly once, z withdrawn ---
	after := sharedRefs(t, repo)
	if diff := refsDiff(before, after, "refs/heads/"+branch); diff != "" {
		t.Fatalf("cv_sync journey wrote shared refs outside the delivery branch:\n%s", diff)
	}
	if head := headSHA(t, repo); head != base {
		t.Fatalf("shared repo HEAD moved during the journey: %s -> %s", base, head)
	}
	for name, want := range map[string]string{"a.txt": "from-A\n", "b-pre.txt": "pre-b\n", "b-post.txt": "post-b\n"} {
		out, err := exec.Command("git", "-C", repo, "show", "refs/heads/"+branch+":"+name).Output()
		if err != nil || string(out) != want {
			t.Fatalf("published branch lacks %s (%q content %q): %v", name, want, out, err)
		}
		n, err := countCommits(t, repo, branch, name)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("%s was packed %d times on the published branch, want exactly once", name, n)
		}
	}
	if out, err := exec.Command("git", "-C", repo, "show", "refs/heads/"+branch+":z.txt").Output(); err == nil {
		t.Fatalf("withdrawn worker z leaked into the published branch: %q", out)
	}

	// --- withdrawal: the stop decision and its effect reached the Lead ---
	if !sink.hasEvent("stop", "not needed") {
		t.Fatalf("cv_stop decision not logged: %v", sink.kinds())
	}
	if !sink.hasEvent("note", "worker z failed: stopped while running") {
		t.Fatalf("in-flight withdrawal not reported to the Lead: %v", sink.kinds())
	}
}

// sharedRefs snapshots every ref of the shared repository so the test can
// prove the journey only ever writes the one published delivery branch.
func sharedRefs(t *testing.T, repo string) map[string]string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "for-each-ref", "--format=%(refname) %(objectname)").Output()
	if err != nil {
		t.Fatalf("for-each-ref: %v", err)
	}
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		refs[parts[0]] = parts[1]
	}
	return refs
}

// refsDiff reports every ref added, removed or moved between two snapshots,
// ignoring exactly one allowed ref: the published delivery branch.
func refsDiff(before, after map[string]string, allow string) string {
	var lines []string
	for name, sha := range after {
		old, ok := before[name]
		if name == allow {
			if ok && old == sha {
				lines = append(lines, name+" unchanged but still counted: "+sha)
			}
			continue
		}
		if !ok {
			lines = append(lines, "added "+name+" "+sha)
		} else if old != sha {
			lines = append(lines, "moved "+name+" "+old+" -> "+sha)
		}
	}
	for name, sha := range before {
		if _, ok := after[name]; !ok && name != allow {
			lines = append(lines, "removed "+name+" "+sha)
		}
	}
	return strings.Join(lines, "\n")
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func countCommits(t *testing.T, repo, branch, path string) (int, error) {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-list", "--count", "refs/heads/"+branch, "--", path).Output()
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}
