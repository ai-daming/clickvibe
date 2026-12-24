package team

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIdleHandoffBoundary(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"receipt", "silent"} {
		t.Run(mode, func(t *testing.T) {
			repo, bin, dir := serialFixture(t)
			job := baseJob(repo)
			job.Base = headSHA(t, repo)
			job.Branch = "clickvibe/receipt"
			mark := filepath.Join(bin, "marks")
			ask := `1) call cv_assign '{"assignments":[{"id":"w","task":"check"}]}' ;;
2) call cv_talk '{"to":"w","message":"fix divider"}'
   call cv_team '{}'
   touch "` + mark + `/released" ;;`
			workerStep := `2) i=0
   until test -f "` + mark + `/released"; do i=$((i+1)); test "$i" -lt 100 || exit 37; sleep 0.025; done
   echo fixed > divider
   call cv_done '{"summary":"fixed"}' ;;`
			next := `3) call cv_review '{}' ;;`
			if mode == "silent" {
				workerStep = "2) echo silence ;;"
				next = `3) call cv_integrate '{"integrate":["w"]}' ;;`
			}
			lead := stagedScript(t, bin, filepath.Join(mark, "lead"), fmt.Sprintf("%s\n%s\n", ask, next)+`4) call cv_stop '{"to":"w"}' ;;
5) call cv_no_changes '{"summary":"withdrawn"}' ;;`)
			worker := stagedScript(t, bin, filepath.Join(mark, "worker"), `1) call cv_done '{"summary":"verified"}' ;;
`+workerStep)
			review := fakeModelIn(t, bin, "reviewer", "grep -q fixed divider || exit 21", []string{`{"name":"cv_approve","arguments":{"summary":"approved"}}`})
			sink := &memSink{repo: repo}
			ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
			defer cancel()
			r, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: review, MaxWorkers: 1, TimeoutSeconds: 9}, dir, sink)
			adopts := eventsOfKind(t, sink, "adopt")
			if mode == "silent" {
				if err != nil || r.Status != "no_changes" || len(adopts) != 0 || !sink.hasEvent("note", "cannot integrate w") || !sink.hasEvent("note", "without a reply or cv_done") {
					t.Fatalf("silent worker reused: %+v %v %+v\n%s", r, err, adopts, eventTail(t, sink, 20))
				}
			} else if err != nil || r.Status != "ready" || len(adopts) != 1 || adopts[0].Delegation != 2 || !sink.hasEvent("tool_call", "{}") {
				t.Fatalf("Lead blocked on worker: %+v %v %+v\n%s", r, err, adopts, eventTail(t, sink, 18))
			}
		})
	}
}
