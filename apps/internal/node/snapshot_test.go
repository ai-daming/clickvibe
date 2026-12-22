package node

// The optional tick snapshot. The old renewal body stays byte-identical, a
// registered sampler adds the TeamSnapshot JSON, and any sampling, size or
// encoding failure falls back to the plain renewal — a lease is never lost
// to observability and the tick loop never crashes on a sampler.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// tickBodies answers every tick with 200 and hands the raw request body to
// the channel, so a test pins exactly what the old and the new path send.
func tickBodies(t *testing.T) (*httptest.Server, <-chan []byte) {
	t.Helper()
	bodies := make(chan []byte, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		bodies <- b
		w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, bodies
}

func readTick(t *testing.T, bodies <-chan []byte) []byte {
	t.Helper()
	select {
	case b := <-bodies:
		return b
	case <-time.After(3 * time.Second):
		t.Fatal("no tick request arrived")
		return nil
	}
}

func TestTickWithoutSamplerKeepsBodylessRenewal(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The old path marshals a nil body: the bytes must stay exactly the old
	// `null`, so an old Server decodes the renewal unchanged.
	if got := readTick(t, bodies); string(got) != "null" {
		t.Fatalf("tick body without a sampler = %q, want the old nil-body renewal", got)
	}
	// A registered sampler that reports nothing keeps the old body too.
	c.SetTeamSnapshot(func() *p.TeamSnapshot { return nil })
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readTick(t, bodies); string(got) != "null" {
		t.Fatalf("tick body with a nil sample = %q, want the old nil-body renewal", got)
	}
}

func TestTickCarriesRegisteredSnapshot(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	want := p.TeamSnapshot{UsedSeconds: 30, LimitSeconds: 600, Paused: true, WatchdogSeconds: 4, RotateBytes: 131072,
		Members: []p.MemberSnapshot{{ID: "lead", Role: "lead", State: "running", Activity: "go test",
			ElapsedSeconds: 5, IdleSeconds: 4, ToolActive: true, ContextBytes: 2048, Rotations: 2}}}
	c.SetTeamSnapshot(func() *p.TeamSnapshot {
		s := want
		return &s
	})
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got p.TeamSnapshot
	if err := json.Unmarshal(readTick(t, bodies), &got); err != nil {
		t.Fatalf("tick body is not a TeamSnapshot: %v", err)
	}
	if got.UsedSeconds != want.UsedSeconds || got.LimitSeconds != want.LimitSeconds || !got.Paused ||
		got.WatchdogSeconds != want.WatchdogSeconds || got.RotateBytes != want.RotateBytes ||
		len(got.Members) != 1 || got.Members[0] != want.Members[0] {
		t.Fatalf("tick snapshot = %+v, want %+v", got, want)
	}
	// Withdrawing the sampler restores the old body at once.
	c.SetTeamSnapshot(nil)
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b := readTick(t, bodies); string(b) != "null" {
		t.Fatalf("tick body after withdrawal = %q, want the old nil-body renewal", b)
	}
}

// TestTickCarriesZeroUsedFirstRoundSnapshot: the first round's observation
// legitimately carries used_seconds 0 and an empty roster; it still rides
// the tick instead of falling back to the plain renewal.
func TestTickCarriesZeroUsedFirstRoundSnapshot(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	c.SetTeamSnapshot(func() *p.TeamSnapshot { return &p.TeamSnapshot{Members: []p.MemberSnapshot{}} })
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got p.TeamSnapshot
	if err := json.Unmarshal(readTick(t, bodies), &got); err != nil {
		t.Fatalf("tick body is not a TeamSnapshot: %v", err)
	}
	if got.UsedSeconds != 0 || got.Members == nil || len(got.Members) != 0 {
		t.Fatalf("first-round snapshot = %+v", got)
	}
}

func TestTickSamplerFailureFallsBackToRenewal(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	// A panicking sampler must not crash the tick loop nor lose the renewal.
	c.SetTeamSnapshot(func() *p.TeamSnapshot { panic("sampler exploded") })
	if err := c.tick(t.Context()); err != nil {
		t.Fatalf("a sampler panic must fall back to the plain renewal: %v", err)
	}
	if got := readTick(t, bodies); string(got) != "null" {
		t.Fatalf("tick body after a sampler panic = %q, want the old nil-body renewal", got)
	}
	// A sample whose JSON exceeds the 64 KiB bound is dropped, not sent.
	c.SetTeamSnapshot(func() *p.TeamSnapshot {
		return &p.TeamSnapshot{Members: []p.MemberSnapshot{{ID: "lead", Activity: strings.Repeat("a", p.MaxSnapshotBytes)}}}
	})
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readTick(t, bodies); string(got) != "null" {
		t.Fatalf("tick body for an oversized sample = %q, want the old nil-body renewal", got)
	}
	// The bound itself is inclusive: a sample of exactly the bound goes out.
	fill := p.MaxSnapshotBytes - func() int {
		b, _ := json.Marshal(&p.TeamSnapshot{Members: []p.MemberSnapshot{{ID: "lead", Activity: "x"}}})
		return len(b) - 1
	}()
	c.SetTeamSnapshot(func() *p.TeamSnapshot {
		return &p.TeamSnapshot{Members: []p.MemberSnapshot{{ID: "lead", Activity: strings.Repeat("a", fill)}}}
	})
	if err := c.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got p.TeamSnapshot
	if err := json.Unmarshal(readTick(t, bodies), &got); err != nil {
		t.Fatalf("a sample of exactly the bound must ride the tick: %v", err)
	}
	if len(got.Members) != 1 || len(got.Members[0].Activity) != fill {
		t.Fatal("exactly 64 KiB must be sent without dropping or truncating the sample")
	}
}

// TestTickSamplerSwapIsRaceFree: registration, sampling and withdrawal run
// concurrently in production (the tick loop samples while the Team's run
// goroutine registers or withdraws), so the swap must be synchronized.
func TestTickSamplerSwapIsRaceFree(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := c.tick(t.Context()); err != nil {
				t.Errorf("tick: %v", err)
				return
			}
			<-bodies
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			c.SetTeamSnapshot(func() *p.TeamSnapshot { return &p.TeamSnapshot{UsedSeconds: i} })
			c.SetTeamSnapshot(nil)
		}
	}()
	wg.Wait()
}

func TestTickEncodingFailureStillRenews(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	if err := c.post(t.Context(), "tick", make(chan int), nil); err != nil {
		t.Fatal(err)
	}
	if b := readTick(t, bodies); string(b) != "null" {
		t.Fatalf("invalid fallback body: %q", b)
	}
}

// TestSyncSnapshotPushesExplicitSnapshot pins the synchronous binding push:
// it renews the lease through the same tick route carrying the explicit
// sample, and a nil sample is a loud error — the push happens exactly where
// the board identity binding must exist, never as a silent plain renewal.
func TestSyncSnapshotPushesExplicitSnapshot(t *testing.T) {
	srv, bodies := tickBodies(t)
	c := NewClient(srv.URL, "key", "claim", t.TempDir())
	if err := c.SyncSnapshot(t.Context(), func() *p.TeamSnapshot {
		return &p.TeamSnapshot{Members: []p.MemberSnapshot{{ID: "lead", Role: "lead", State: "running"}}}
	}); err != nil {
		t.Fatal(err)
	}
	var snap p.TeamSnapshot
	if err := json.Unmarshal(readTick(t, bodies), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Members) != 1 || snap.Members[0].ID != "lead" || snap.Members[0].Role != "lead" {
		t.Fatalf("explicit push sample: %+v", snap)
	}
	if err := c.SyncSnapshot(t.Context(), func() *p.TeamSnapshot { return nil }); err == nil {
		t.Fatal("a nil sample must fail the push, not renew silently")
	}
	if err := c.SyncSnapshot(t.Context(), nil); err == nil {
		t.Fatal("a nil sampler must fail the push, not renew silently")
	}
	if err := c.SyncSnapshot(t.Context(), func() *p.TeamSnapshot { return &p.TeamSnapshot{} }); err == nil {
		t.Fatal("a snapshot without a member list must fail the push, not renew silently")
	}
	if err := c.SyncSnapshot(t.Context(), func() *p.TeamSnapshot {
		return &p.TeamSnapshot{Members: []p.MemberSnapshot{{ID: strings.Repeat("a", p.MaxSnapshotBytes)}}}
	}); err == nil {
		t.Fatal("an oversized snapshot must fail the push, not degrade to a plain renewal")
	}
	select {
	case b := <-bodies:
		t.Fatalf("a failed explicit push must send nothing: %s", b)
	default:
	}
}
