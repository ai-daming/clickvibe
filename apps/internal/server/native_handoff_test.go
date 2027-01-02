package server

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestNativeHandoff(t *testing.T) {
	s, _, _, _ := setup(t, false)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	mac := claimContext(t.Context(), "darwin/arm64")
	beat := p.RunnerSnapshot{ID: "aaaaaaaaaaaaaaaa", Version: "dev", Capacity: 1, StartedAt: now}
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	s.observePlatform(linux)
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(mac)
	if err != nil || j.Claim == "" || !slices.Contains(j.Platforms, "linux/amd64") {
		t.Fatalf("missing offer %v %v", j.Platforms, err)
	}
	if err = s.Finish(mac, j.Claim, p.Result{Status: "wait", Summary: "native", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: "native"}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(waitBackoff(1, "model") + time.Second)
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	s.observePlatform(linux)
	if got, err := s.Claim(mac); err != nil || got.Claim != "" {
		t.Fatalf("wrong platform %v %v", got.Claim, err)
	}
	if got, err := s.Claim(linux); err != nil || got.Issue.ID != j.Issue.ID || got.NativeCheck != "native" {
		t.Fatalf("handoff lost %v %v", got.Issue.ID, err)
	}
	now = now.Add(runnerOfflineAfter)
	if len(s.onlinePlatforms()) != 0 {
		t.Fatal("stale platform")
	}
}

// The plain platform handoff keeps its preference indefinitely as an
// automatic wait (#1199): an online target that never claims never hands
// the issue back to another platform, and no window elapses the wait into
// a pause. A restarted Server inherits no Runner from a previous process.
func TestNativeHandoffFallback(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	now := s.now()
	s.now = func() time.Time { return now }
	linux := claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: "aaaaaaaaaaaaaaaa"}), "linux/amd64")
	mac := claimContext(t.Context(), "darwin/arm64")
	beat := p.RunnerSnapshot{ID: "aaaaaaaaaaaaaaaa", Version: "dev", Capacity: 1, StartedAt: now}
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	s.observePlatform(linux)
	j, err := s.Claim(mac)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err = s.Finish(mac, j.Claim, p.Result{Status: "wait", Summary: "native", Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: "linux/amd64", Reason: "native"}}); err != nil {
		t.Fatal(err)
	}
	// Well past any preference window: the target stays online but never
	// claims, so the original platform still yields and no pause is armed.
	now = now.Add(waitBackoff(1, "model") + 3*time.Minute)
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	s.observePlatform(linux)
	if got, err := s.Claim(mac); err != nil || got.Claim != "" {
		t.Fatalf("unclaimed target handed work back: %v %v", got.Claim, err)
	}
	if d := readDecisionOr(t, t.Context(), pr, "opaque"); d.Hold != "" || d.Wait == nil || d.Wait.Platform != "linux/amd64" {
		t.Fatalf("hold %q wait %+v, want the open automatic wait", d.Hold, d.Wait)
	}
	beat.StartedAt = now.Add(time.Second)
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(s.onlinePlatforms()) != 0 {
		t.Fatal("new process inherited old platform")
	}
}

func TestNativeHandoffLiveInventory(t *testing.T) {
	s, _, _, _ := setup(t, false)
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal("claim", err)
	}
	beat := p.RunnerSnapshot{ID: "aaaaaaaaaaaaaaaa", Name: "private-machine", Version: "dev", Capacity: 1, StartedAt: s.now()}
	if err := s.heartbeat(beat, "", ""); err != nil {
		t.Fatal(err)
	}
	s.observePlatform(claimContext(context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: beat.ID}), "windows/amd64"))
	h := s.Handler("secret", "", "", nil)
	for _, key := range []string{"invalid", j.Claim} {
		r := httptest.NewRequest("POST", execPath+"platforms", nil)
		r.Header.Set("Authorization", "Bearer secret")
		r.Header.Set("X-ClickVibe-Claim", key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if key != j.Claim {
			if w.Code == 200 || strings.Contains(w.Body.String(), "windows") {
				t.Fatal("inventory exposed")
			}
		} else if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `["windows/amd64"]` {
			t.Fatalf("inventory %d %s", w.Code, w.Body.String())
		}
	}
}
