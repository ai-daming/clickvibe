package team

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestReviewerCanAskLeadDuringReview(t *testing.T) {
	repo, dir := initRepo(t), t.TempDir()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/conversation"
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"a","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_talk","arguments":{"to":"reviewer","message":"yes, file x"}}`})
	worker := fakeModel(t, dir, "worker", "echo created > x", []string{`{"name":"cv_done","arguments":{"summary":"created"}}`})
	review := fakeModel(t, dir, "review", "", []string{`{"name":"cv_talk","arguments":{"to":"lead","message":"which file?"}}`, `{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	if r, e := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: review}, dir, &memSink{repo: repo}); e != nil || r.Status != "ready" {
		t.Fatal(e, r)
	}
	for file, text := range map[string]string{"lead.lines.in-3.md": "which file?", "review.lines.in-2.md": "yes, file x", "worker.lines.in-1.md": "pending"} {
		raw, e := os.ReadFile(filepath.Join(os.Getenv("GOCACHE"), "fakebin", file))
		if e != nil || !strings.Contains(string(raw), text) {
			t.Fatal(file, text, e)
		}
	}
}
func TestLeadWakesForWorkerQuestion(t *testing.T) {
	tm := team{active: 1, sink: &memSink{}, members: map[string]*member{"lead": {role: "lead"}}, inbox: map[string][]msg{}, busy: map[string]bool{}, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { tm.waitWorkers(ctx, false); done <- ctx.Err() == nil }()
	tm.deliver(ctx, "api", "lead", "what?")
	if !<-done || len(tm.wake) == 0 && len(tm.drain("lead")) != 1 {
		t.Fatal("message lost")
	}
}
