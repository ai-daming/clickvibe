package team

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The first process has handed off its verification but cannot exit until
// the Lead has submitted a new request (#627). One slot, no timing guesses.
func TestWorkerSealedFollowup(t *testing.T) {
	for name, request := range map[string]string{
		"assign": `{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"PATCH-627"}]}}`,
		"talk":   `{"name":"cv_talk","arguments":{"to":"w","message":"PATCH-627"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			repo, bin, dir := sandboxAwareLaunchFixture(t)
			job := baseJob(repo)
			job.Base = headSHA(t, repo)
			job.Branch = "clickvibe/late"
			mark := filepath.Join(bin, "marks", "worker")
			lead := fakeModelIn(t, bin, "lead", fmt.Sprintf(`
if [ "$n" = 2 ]; then until test -e %q/sealed; do sleep 0.025; done; fi
if [ "$n" = 3 ]; then touch %q/release; fi`, mark, mark), []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"verify only"}]}}`, request,
				`{"name":"cv_review","arguments":{}}`,
				`{"name":"cv_no_changes","arguments":{"summary":"wrong"}}`,
			})
			worker := stagedScript(t, bin, mark, `1) call cv_talk '{"to":"lead","message":"finishing verification"}'
	call cv_done '{"summary":"verified"}'
	touch "$d/sealed"
	until test -e "$d/release"; do sleep 0.025; done ;;
2) grep -q PATCH-627 "$d/in-2.md" || exit 22
	echo fixed > divider
	call cv_done '{"summary":"fixed"}' ;;`)
			reviewer := fakeModelIn(t, bin, "reviewer", "grep -q fixed divider || exit 25", []string{
				`{"name":"cv_approve","arguments":{"summary":"confirmed"}}`,
			})
			sink := &memSink{repo: repo}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			r, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 15}, dir, sink)
			adopted := eventsOfKind(t, sink, "adopt")
			if err != nil || r.Status != "ready" || r.Head == job.Base || len(adopted) != 1 || adopted[0].Delegation != 2 || len(adopted[0].Commits) != 1 || len(eventsOfKind(t, sink, "worker_started")) != 2 {
				t.Fatalf("late %s: %v %+v, adopted %+v\n%s", name, err, r, adopted, eventTail(t, sink, 20))
			}
		})
	}
}

func TestUnintegratedWorkBlocksNoChanges(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := serialFixture(t)
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/late"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"premature"}}`,
		`{"name":"cv_stop","arguments":{"to":"dev","summary":"withdraw patch"}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"withdrawn"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", "echo changed > edited.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"edited"}}`,
	})
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 10}, dir, sink)
	done := eventsOfKind(t, sink, "done")
	adopted := eventsOfKind(t, sink, "adopt")
	if err != nil || r.Status != "no_changes" || r.Summary != "withdrawn" ||
		!sink.hasEvent("note", "not integrated") || !sink.hasEvent("stop", "withdraw patch") ||
		len(done) != 1 || len(done[0].Commits) != 1 || len(adopted) != 0 {
		t.Fatalf("%v %+v done %+v adopted %+v\n%s", err, r, done, adopted, eventTail(t, sink, 15))
	}
}
