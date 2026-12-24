package team

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestLeadWakesForWorkerQuestion(t *testing.T) {
	t.Parallel()
	tm := team{active: 1, sink: &memSink{}, members: map[string]*member{"lead": {role: "lead"}}, inbox: map[string][]msg{}, busy: map[string]bool{}, wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { tm.waitWorkers(ctx, false); done <- ctx.Err() == nil }()
	if _, err := tm.deliver(ctx, "api", "lead", "what?"); err != nil {
		t.Fatal(err)
	}
	if !<-done || len(tm.drain("lead")) != 1 {
		t.Fatal("message lost")
	}
	tm.members["api"] = &member{id: "api", role: "worker", stopped: true}
	err := tm.queueMessage(t.Context(), "lead", "api", "hello")
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("queueing to a stopped member must refuse with a reason, got %v", err)
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if len(tm.inbox["api"]) != 0 {
		t.Fatalf("stopped member received a message: %v", tm.inbox["api"])
	}
}
