package connector

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// Event receipts past the Feishu redelivery window are evicted first, so a
// receipt is never evicted out from under a redelivery it must absorb.
func TestEventEvictionKeepsFreshReceipts(t *testing.T) {
	s, err := newStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer s.mu.Unlock()
	s.mu.Lock()
	base := s.now().Add(-48 * time.Hour)
	// One stale receipt, many fresh ones: the stale one makes room.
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
}

// A receipt table entirely full of fresh (in-window) receipts evicts
// nothing: the new event is refused without consuming its dedup keys, so
// Feishu redelivers it later instead of a lost receipt replaying side
// effects. Once the receipts age past the window, admission resumes.
func TestEventCapacityFullWindowRefusesWithoutSideEffects(t *testing.T) {
	cfg := testIntake(t, draftScript(testDraftJSON))
	e, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	clock := e.st.now()
	e.st.now = func() time.Time { return clock }
	for i := 0; i < maxEventRecords; i++ {
		e.st.st.Events[freshEventKey(i)] = eventRecord{At: clock}
	}
	e.mu.Unlock()

	// A fresh event cannot be admitted: every receipt is in-window, and
	// consuming any of them could let its redelivery replay later.
	first, err := e.accept(nil, "ev-new-inside-window")
	if first || err == nil {
		t.Fatalf("满表窗口内必须拒收新事件: first=%v err=%v", first, err)
	}
	e.mu.Lock()
	if len(e.st.st.Events) != maxEventRecords {
		e.mu.Unlock()
		t.Fatalf("拒收不得改动既有回执: %d", len(e.st.st.Events))
	}
	if _, ok := e.st.st.Events["ev-new-inside-window"]; ok {
		e.mu.Unlock()
		t.Fatal("被拒事件的去重键不得被消费")
	}
	for i := 0; i < maxEventRecords; i++ {
		if _, ok := e.st.st.Events[freshEventKey(i)]; !ok {
			e.mu.Unlock()
			t.Fatalf("窗口内回执 %d 被淘汰", i)
			return
		}
	}
	e.mu.Unlock()

	// The redelivery of the refused event arrives and is admitted after
	// the receipts aged past the window; the first admission is fresh.
	e.mu.Lock()
	e.st.now = func() time.Time { return clock.Add(eventKeepAfter + time.Hour) }
	e.mu.Unlock()
	first, err = e.accept(nil, "ev-new-inside-window")
	if !first || err != nil {
		t.Fatalf("窗口外腾出空间后应接受重投递: first=%v err=%v", first, err)
	}
	e.mu.Lock()
	evicted := 0
	for i := 0; i < maxEventRecords; i++ {
		if _, ok := e.st.st.Events[freshEventKey(i)]; !ok {
			evicted++
		}
	}
	n := len(e.st.st.Events)
	_, admitted := e.st.st.Events["ev-new-inside-window"]
	e.mu.Unlock()
	if !admitted || evicted != 1 || n != maxEventRecords {
		t.Fatalf("腾位应恰好淘汰一个超出窗口的旧回执: admitted=%v evicted=%d n=%d", admitted, evicted, n)
	}

	// And a genuine duplicate is still absorbed without a second record.
	first, err = e.accept(nil, "ev-new-inside-window")
	if first || err != nil {
		t.Fatalf("重复回执必须去重: first=%v err=%v", first, err)
	}
}

// SeeEvent shares the same admission guard: a full in-window table refuses
// channel events too, with the failure reported to the caller.
func TestSeeEventRefusedWhenReceiptTableFullOfWindowReceipts(t *testing.T) {
	cfg := testIntake(t, draftScript(testDraftJSON))
	e, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	now := e.st.now()
	for i := 0; i < maxEventRecords; i++ {
		e.st.st.Events[freshEventKey(i)] = eventRecord{At: now}
	}
	e.mu.Unlock()
	first, err := e.SeeEvent("ev-channel-full")
	if first || err == nil || !strings.Contains(err.Error(), "回执") {
		t.Fatalf("满表窗口内 SeeEvent 必须拒绝并说明: first=%v err=%v", first, err)
	}
	e.mu.Lock()
	_, ok := e.st.st.Events["ev-channel-full"]
	e.mu.Unlock()
	if ok {
		t.Fatal("被拒事件不得留下回执")
	}
}

func freshEventKey(i int) string {
	return "ev-" + strconv.Itoa(i)
}
