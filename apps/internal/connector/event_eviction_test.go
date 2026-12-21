package connector

import (
	"strconv"
	"testing"
	"time"
)

// Event receipts past the Feishu redelivery window are evicted first, so a
// receipt is never evicted out from under a redelivery it must absorb. Only
// a map entirely full of fresh receipts falls back to the oldest.
func TestEventEvictionKeepsFreshReceipts(t *testing.T) {
	s, err := newStore(""); if err != nil {
		t.Fatal(err)
	}
	defer s.mu.Unlock()
	s.mu.Lock()
	base := s.now().Add(-48 * time.Hour)
	// One stale receipt, many fresh ones.
	s.st.Events["stale"] = eventRecord{At: base}
	for i := 0; i < maxEventRecords; i++ {
		s.st.Events[freshEventKey(i)] = eventRecord{At: s.now()}
	}
	s.evict()
	if _, ok := s.st.Events["stale"]; ok {
		t.Fatal("超出重投递窗口的回执应先被淘汰")
	}
	if len(s.st.Events) > maxEventRecords {
		t.Fatalf("回执数应受上限约束: %d", len(s.st.Events))
	}
	// All receipts fresh: eviction falls back to the oldest and never
	// removes more than the overflow, keeping the window intact.
	s2, err := newStore(""); if err != nil {
		t.Fatal(err)
	}
	defer s2.mu.Unlock()
	s2.mu.Lock()
	for i := 0; i < maxEventRecords; i++ {
		s2.st.Events[freshEventKey(i)] = eventRecord{At: s2.now()}
	}
	s2.st.Events["newest"] = eventRecord{At: s2.now()}
	s2.evict()
	if _, ok := s2.st.Events["newest"]; !ok {
		t.Fatal("窗口内的最新回执不得被淘汰")
	}
	if len(s2.st.Events) > maxEventRecords {
		t.Fatalf("回执数应受上限约束: %d", len(s2.st.Events))
	}
}

func freshEventKey(i int) string {
	return "ev-" + strconv.Itoa(i)
}
