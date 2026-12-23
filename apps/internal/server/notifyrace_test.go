package server

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestOnIssueMessageConcurrentProjectsSerializeOneSubscriber pins the
// delivery contract of one subscribed channel under concurrent emits from
// several projects: the per-subscriber chain booking serializes, so every
// message is delivered exactly once, per project in emit order, and the
// callback of a single subscriber never runs reentrantly while the previous
// message is still being delivered. A slow connector stays outside every
// lock, so this exercises the same path concurrent Issue writes take.
func TestOnIssueMessageConcurrentProjectsSerializeOneSubscriber(t *testing.T) {
	t.Parallel()
	pr := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"}
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"demo": &fixture{}}, false)
	if err != nil {
		t.Fatal(err)
	}
	const projects, rounds = 8, 25
	delivered := make(chan string, projects*rounds)
	var inside sync.Mutex
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		if !inside.TryLock() {
			t.Error("single subscriber reentered while the previous message was still delivering")
			return
		}
		defer inside.Unlock()
		delivered <- it.Project + "|" + c.Text
	})
	var wg sync.WaitGroup
	for g := range projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("proj%d", g)
			for i := range rounds {
				s.emit(p.Item{Project: name}, p.Comment{Text: strconv.Itoa(i)})
			}
		}()
	}
	wg.Wait()
	order := map[string][]int{}
	for range projects * rounds {
		var m string
		select {
		case m = <-delivered:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d messages delivered; a message was lost", flat(order), projects*rounds)
		}
		name, seq, ok := strings.Cut(m, "|")
		if !ok {
			t.Fatalf("undecodable delivery %q", m)
		}
		n, err := strconv.Atoi(seq)
		if err != nil {
			t.Fatalf("undecodable sequence in %q", m)
		}
		order[name] = append(order[name], n)
	}
	if len(order) != projects {
		t.Fatalf("messages from %d projects arrived, want %d: %v", len(order), projects, order)
	}
	for name, seqs := range order {
		if len(seqs) != rounds {
			t.Fatalf("%s delivered %d messages, want %d (lost or duplicated): %v", name, len(seqs), rounds, seqs)
		}
		for i, n := range seqs {
			if n != i {
				t.Fatalf("%s delivered out of order at position %d: got %d in %v", name, i, n, seqs)
			}
		}
	}
}

func flat(order map[string][]int) int {
	n := 0
	for _, seqs := range order {
		n += len(seqs)
	}
	return n
}
