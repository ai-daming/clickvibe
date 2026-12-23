package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// The local host keeps the PR record independent of the task branch and
// performs real Git merges. Record writes by exact candidate while ciHost
// injects one hosted CI failure and a diagnosis for the failed head.
type queueCIHost struct {
	*ciHost
	mu        sync.Mutex
	publishes []p.PR
}

func (h *queueCIHost) Publish(ctx context.Context, issue p.Issue, branch, head, base, summary string) (p.PR, error) {
	h.mu.Lock()
	h.publishes = append(h.publishes, p.PR{Branch: branch, Head: head, Base: base})
	h.mu.Unlock()
	return h.Host.Publish(ctx, issue, branch, head, base, summary)
}

func (h *queueCIHost) publishCalls() []p.PR {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.publishes)
}

func TestQueueE2ECIReworkWithStandingPR(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	fixture := t.TempDir()
	pr := queueRepo(t, [][]string{{"sh", "-ec", "test -s feature.txt; git rev-parse HEAD"}}, false)
	local, err := host.Open(pr, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &queueCIHost{ciHost: &ciHost{Host: local, rootLog: "feature needs its CI fix"}}
	desk, err := server.New(t.TempDir(), []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	models := reviewRunnerModels(t, fixture, "", `
if test -f feature.txt; then
  echo 'CI fix' >> feature.txt
else
  echo feature > feature.txt
fi
`, "verified the feature")
	cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Models: models}
	issue, err := desk.Create(ctx, pr.Name, "repair hosted CI", "deliver feature.txt", "req-ci-queue")
	if err != nil {
		t.Fatal(err)
	}
	dispatchTeam, captured := captureTeamFiles(t, team.Dispatch, leadPromptFiles)
	run := func(phase string, wantLead int, checkJob func(p.Job), afterChecks func(p.Job, p.Result)) {
		t.Helper()
		before := len(captured[leadPromptFiles])
		called := false
		dispatch := func(ctx context.Context, j p.Job, models p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
			called = true
			if j.Issue.ID != issue.ID {
				t.Fatalf("Runner was dispatched another issue: %s", j.Issue.ID)
			}
			checkJob(j)
			r, err := dispatchTeam(ctx, j, models, dir, sink, opts...)
			if err == nil && afterChecks != nil {
				afterChecks(j, r)
			}
			return r, err
		}
		if err := node.Serve(ctx, cfg, "secret", "", true, dispatch); err != nil {
			t.Fatal(err)
		}
		if !called {
			t.Fatal("expected a Runner dispatch")
		}
		gotLead := len(captured[leadPromptFiles]) - before
		if gotLead != wantLead {
			t.Errorf("%s: Lead launched %d times, want %d", phase, gotLead, wantLead)
		} else {
			t.Logf("%s: Lead launched %d times", phase, gotLead)
		}
	}

	// Each ordinary round launches Lead for assignment and for the review request.
	var first p.Job
	run("initial delivery", 2, func(j p.Job) {
		first = j
		if j.Queue != nil || j.PriorPR.ID != "" {
			t.Fatalf("first delivery should be an ordinary round without a PR: %+v", j)
		}
	}, nil)
	failedHead, _ := h.head.Load().(string)
	standing, err := h.Lookup(ctx, issue.ID, first.Branch)
	if err != nil || failedHead == "" || standing.ID == "" || standing.Head != failedHead || standing.Merged || standing.Closed {
		t.Fatalf("hosted CI must fail on an open, published PR: %+v, failed head %q, %v", standing, failedHead, err)
	}
	firstPublish := p.PR{Branch: first.Branch, Head: failedHead, Base: first.Base}
	if calls := h.publishCalls(); !slices.Equal(calls, []p.PR{firstPublish}) {
		t.Fatalf("initial publish = %+v, want %+v", calls, firstPublish)
	}
	if got := git(t, pr.Path, "rev-parse", pr.Base); got != first.Base {
		t.Fatalf("failed CI moved the target to %s", got)
	}

	var repaired, baseOne, baseTwo string
	run("hosted CI repair", 2, func(j p.Job) {
		if j.Queue != nil || j.Branch != first.Branch || j.PriorPR.ID != standing.ID || j.PriorPR.Head != failedHead ||
			j.Handoff == nil || j.Handoff.CI == nil || j.Handoff.CI.Head != failedHead {
			t.Fatalf("CI repair must resume the original task and failed PR: %+v", j)
		}
	}, func(_ p.Job, r p.Result) {
		if r.Status != "ready" || r.Head == "" || r.Head == failedHead || r.Review.Head != r.Head || r.Review.Base != first.Base {
			t.Fatalf("expected an independently reviewed repair: %+v", r)
		}
		repaired = r.Head
		baseOne = queueAdvance(t, pr, "upstream-one.txt", "first advance\n")
	})

	taskRef := "refs/heads/" + first.Branch
	assertParked := func(target string) {
		t.Helper()
		item, err := desk.Item(ctx, pr.Name, issue.ID)
		if err != nil || item.Status != "queue" {
			t.Fatalf("repair should wait in the merge queue: %+v %v", item, err)
		}
		actual, err := h.Lookup(ctx, issue.ID, first.Branch)
		if err != nil || actual.ID != standing.ID || actual.Head != failedHead || actual.Merged || actual.Closed {
			t.Fatalf("hosted PR should remain at the CI-failed head: %+v %v", actual, err)
		}
		if tip := git(t, pr.Path, "rev-parse", taskRef); tip != repaired {
			t.Fatalf("task branch = %s, want unpublished repair %s", tip, repaired)
		}
		if tip := git(t, pr.Path, "rev-parse", pr.Base); tip != target {
			t.Fatalf("target = %s, want %s", tip, target)
		}
		if calls := h.publishCalls(); !slices.Equal(calls, []p.PR{firstPublish}) {
			t.Fatalf("only the failed head should have been published: %+v", calls)
		}
	}
	assertParked(baseOne)

	verify := func(phase, base string, afterChecks func()) string {
		t.Helper()
		var synth string
		run(phase, 0, func(j p.Job) {
			if j.Queue == nil || j.Branch != first.Branch || j.Head != repaired || j.Base != base || j.Queue.Base != base ||
				j.Queue.CandidateBase != first.Base || j.Queue.Review.Head != repaired || j.Queue.Review.Base != first.Base ||
				j.PriorPR.ID != standing.ID || j.PriorPR.Head != failedHead || j.PriorPR.Closed || j.PriorPR.Merged {
				t.Fatalf("queue job must separate the standing PR, task candidate and dispatch baseline: %+v", j)
			}
		}, func(j p.Job, r p.Result) {
			if r.Status != "ready" || r.Head == "" || !strings.Contains(r.Evidence, "passed") ||
				!strings.HasSuffix(r.Evidence, " — "+r.Head) {
				t.Fatalf("queue checks did not pass: %+v", r)
			}
			synth = r.Head
			if git(t, j.LocalRepo, "rev-list", "--parents", "-n", "1", synth) != synth+" "+base+" "+repaired {
				t.Fatalf("synthesis %s must have parents %s and %s", synth, base, repaired)
			}
			if tip := git(t, pr.Path, "rev-parse", taskRef); tip != j.Head {
				t.Fatalf("Runner moved task ref before receipt: %s, want %s", tip, j.Head)
			}
			t.Logf("queue checked %s at base %s, task %s, standing PR %s at %s", synth, base, repaired, standing.ID, failedHead)
			if afterChecks != nil {
				afterChecks()
			}
		})
		return synth
	}

	stale := verify("first queue re-verification", baseOne, func() {
		baseTwo = queueAdvance(t, pr, "upstream-two.txt", "second advance\n")
	})
	assertParked(baseTwo)
	final := verify("second queue re-verification", baseTwo, nil)
	if stale == final {
		t.Fatalf("the two target baselines produced the same synthesis %s", final)
	}

	item, err := desk.Item(ctx, pr.Name, issue.ID)
	if err != nil || item.Status != "closed" || !item.PR.Merged || item.PR.ID != standing.ID || item.PR.Head != final || item.PR.Base != baseTwo {
		t.Fatalf("valid synthesis of unpublished CI repair must merge through the same PR: status %q, detail %q, PR %+v, error %v",
			item.Status, item.Detail, item.PR, err)
	}
	landed, err := h.Lookup(ctx, issue.ID, first.Branch)
	if err != nil || landed.ID != standing.ID || landed.Head != final || !landed.Merged {
		t.Fatalf("hosted PR did not record the final merge: %+v %v", landed, err)
	}
	if tip := git(t, pr.Path, "rev-parse", taskRef); tip != final {
		t.Fatalf("task branch = %s, want %s", tip, final)
	}
	if tip := git(t, pr.Path, "rev-parse", pr.Base); tip != final {
		t.Fatalf("target = %s, want merged synthesis %s", tip, final)
	}
	if got := git(t, pr.Path, "show", pr.Base+":feature.txt"); got != "feature\nCI fix" {
		t.Fatalf("merged feature content = %q", got)
	}
	mergedHead, _ := h.merged.Load().(string)
	if mergedHead != final {
		t.Fatalf("hosted CI accepted %q, want %s", mergedHead, final)
	}
	if j, err := desk.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("delivery should leave no further queue or Lead work: %+v %v", j, err)
	}
	wantPublishes := []p.PR{firstPublish, {Branch: first.Branch, Head: final, Base: baseTwo}}
	if calls := h.publishCalls(); !slices.Equal(calls, wantPublishes) {
		t.Fatalf("publish calls = %+v, want %+v", calls, wantPublishes)
	}
	if got := len(captured[leadPromptFiles]); got != 4 {
		t.Fatalf("Lead launched %d times, want 4 across the two model rounds", got)
	}
	t.Logf("same PR %s merged %s at baseline %s, two publish calls and four Lead launches", standing.ID, final, baseTwo)
}
