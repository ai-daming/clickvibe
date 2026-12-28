package connector

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// Capability lifecycle (#999): a shared round whose pending-disclosure mark
// cannot be persisted fails closed BEFORE the Intake call — and the one-turn
// desk callback capability it already registered must be revoked on that
// same failure path, not left behind for a later caller to trip over.
func TestSharedRoundPersistFailureRevokesDeskCapability999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("engine state path swap requires a POSIX filesystem")
	}
	h := newGateHarness(t, t.TempDir(), func() dialog.Response {
		return dialog.Response{Question: "目标分支是哪个？"}
	})
	eng := h.eng
	if got := eng.cfg.Registry.RegisteredDesks(); got != 0 {
		t.Fatalf("fresh harness must register nothing, got %d", got)
	}
	// Observer sanity: a registration is visible and its release revokes it.
	scope, release := eng.cfg.Registry.RegisterDesk("demo", h.desk, intakeapi.DeskOptions{})
	if got := eng.cfg.Registry.RegisteredDesks(); got != 1 {
		t.Fatalf("probe registration must be visible, got %d", got)
	}
	release()
	if got := eng.cfg.Registry.RegisteredDesks(); got != 0 {
		t.Fatalf("probe release must revoke, got %d", got)
	}
	_ = scope

	eng.mu.Lock()
	c := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), "demo", "oc_g")
	c.Root = "om_root"
	broken := eng.st.path
	eng.st.path = filepath.Join(broken, "missing", "connector-state.json")
	_, roundErr := eng.roundLocked(context.Background(), c, dialog.Request{}, 0)
	eng.st.path = broken
	eng.mu.Unlock()
	if roundErr == nil {
		t.Fatalf("the round must fail when the disclosure mark cannot persist")
	}
	if got := eng.cfg.Registry.RegisteredDesks(); got != 0 {
		t.Fatalf("the failed round's desk callback capability must be revoked immediately, %d left", got)
	}
}

// Interleaving (#999): quiescence check and flag deletion share one lock
// boundary, so a same-topic round that starts (and persists its own mark)
// while a confirming round clears can never lose that fresher mark — the
// clear either sees the round busy and skips, or completes strictly before
// the round's mark re-lands. The busy-guard half is deterministic
// (TestSharedClearWaitsForInFlightRound999); the interleaved window itself
// is exercised here as a bounded concurrent stress run under the race
// detector, closed by a deterministic in-flight tail assertion.
func TestSharedClearInterleavedRoundKeepsFresherMark999(t *testing.T) {
	h := newGateHarness(t, t.TempDir(), func() dialog.Response {
		return dialog.Response{Question: "哪个环境？"}
	})
	eng := h.eng
	key := gateKey("om_root")
	eng.mu.Lock()
	a := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), "demo", "oc_g")
	a.Bot, a.Root = "cli_x", "om_root"
	b := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_b"), "demo", "oc_g")
	b.Bot, b.Root = "cli_x", "om_root"
	eng.mu.Unlock()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	// The clearing side: a confirmed reply of conversation a.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			select {
			case <-stop:
				return
			default:
			}
			eng.clearSharedRebuildIfQuiescent(a.ID)
		}
	}()
	// The speaking side: member b starts mini-rounds; each persists its own
	// pending-disclosure mark while its conversation is busy.
	for i := 0; i < 300; i++ {
		eng.mu.Lock()
		b.busy = true
		eng.mu.Unlock()
		if err := eng.markSharedTopicRebuild(b.ID, "共享话题本轮模型输出尚未确认公开送达"); err != nil {
			t.Fatalf("mark persist: %v", err)
		}
		eng.mu.Lock()
		b.busy = false
		eng.mu.Unlock()
	}
	close(stop)
	wg.Wait()

	// Deterministic tail: with member b's round genuinely in flight, one
	// clear must not drop the mark that round just persisted.
	eng.mu.Lock()
	b.busy = true
	eng.mu.Unlock()
	if err := eng.markSharedTopicRebuild(b.ID, "共享话题本轮模型输出尚未确认公开送达"); err != nil {
		t.Fatalf("tail mark persist: %v", err)
	}
	eng.clearSharedRebuildIfQuiescent(a.ID)
	if h.flag(key) == "" {
		t.Fatalf("an in-flight same-topic round's fresher mark must survive a concurrent clear")
	}
	eng.mu.Lock()
	b.busy = false
	eng.mu.Unlock()
	eng.clearSharedRebuildIfQuiescent(a.ID)
	if h.flag(key) != "" {
		t.Fatalf("a quiescent topic must clear the flag")
	}
}
