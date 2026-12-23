package team

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A private reply cannot publish local work. A subsequent Lead message
// can request a handoff without recreating the member's private checkout.
func TestWorkerIdleConversation(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	for _, mode := range []string{"private", "dirty", "answer", "advance"} {
		t.Run(mode, func(t *testing.T) {
			repo, bin, dir := parallelFixture(t)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/idle"
			sink := &memSink{repo: repo}
			ask := `{"name":"cv_talk","arguments":{"to":"w","message":"follow up"}}`
			seq := []string{`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"verify only"}]}}`}
			done := `{"name":"cv_done","arguments":{"summary":"verified"}}`
			answer := `{"name":"cv_talk","arguments":{"to":"lead","message":"update"}}`
			work := []string{done}
			setup := ""
			switch mode {
			case "answer":
				seq = append(seq, ask, `{"name":"cv_no_changes","arguments":{"summary":"premature"}}`, `{"name":"cv_wait","arguments":{}}`)
			case "advance":
				next := commitTree(t, repo, j.Base, "updated baseline")
				sink.readBase = func() (string, error) { return next, nil }
				seq = append(seq, `{"name":"cv_integrate","arguments":{"integrate":[]}}`, ask)
				setup = `if [ "$n" = 2 ];then test "$(git rev-parse HEAD)" = "` + next + `" || exit 23; echo change > divider;fi`
				work = append(work, done)
			default:
				seq = append(seq, ask, `{"name":"cv_wait","arguments":{}}`, `{"name":"cv_integrate","arguments":{"integrate":["w"]}}`, ask)
				setup = `if [ "$n" = 2 ];then echo change > divider; `
				if mode == "private" {
					setup += `git add divider && git commit -qm private || exit 21; `
				}
				setup += `elif [ "$n" = 3 ];then grep -q change divider || exit 22; fi`
				work = append(work, answer, done)
			}
			if mode != "answer" {
				seq = append(seq, `{"name":"cv_review","arguments":{}}`)
			}
			seq = append(seq, `{"name":"cv_no_changes","arguments":{"summary":"verified"}}`)
			lead := fakeModelIn(t, bin, "lead", "", seq)
			var w []string
			if mode == "answer" {
				// The reply wakes the Lead before the worker exits. Keep the worker
				// active until the Lead sees the refusal and starts its wait turn.
				w = stagedScript(t, bin, filepath.Join(bin, "marks", "worker"), `1) call cv_done '{"summary":"verified"}' ;;
2) call cv_talk '{"to":"lead","message":"update"}'
   until test -s "`+filepath.Join(bin, "lead.lines.in-4.md")+`"; do sleep 0.025; done ;;`)
			} else {
				w = fakeModelIn(t, bin, "worker", setup, work)
			}
			reviewer := fakeModelIn(t, bin, "reviewer", "grep -q change divider || exit 24", []string{`{"name":"cv_approve","arguments":{"summary":"ready"}}`})
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			r, err := Run(ctx, j, p.Models{Lead: lead, Worker: w, Reviewer: reviewer, TimeoutSeconds: 12, MaxWorkers: 1}, dir, sink)
			adopted := eventsOfKind(t, sink, "adopt")
			if mode == "answer" {
				if err != nil || r.Status != "no_changes" || len(adopted) != 0 || len(eventsOfKind(t, sink, "done")) != 1 || !sink.hasEvent("message", "update") || r.Summary != "verified" || !sink.hasEvent("note", "not integrated") {
					t.Fatalf("answer %+v %v\n%s", r, err, eventTail(t, sink, 15))
				}
				return
			}
			if err != nil || r.Status != "ready" || len(adopted) != 1 || adopted[0].Delegation != len(work) || len(adopted[0].Commits) != 1 {
				t.Fatalf("delivery %+v %v, adopted %+v\n%s", r, err, adopted, eventTail(t, sink, 15))
			}
			if mode != "advance" && !sink.hasEvent("note", "cannot integrate w") {
				t.Fatal("unsubmitted edits were not refused")
			}
		})
	}
}
