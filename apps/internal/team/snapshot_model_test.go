package team

// The #832 snapshot model association. The tick snapshot may name a
// member's model and provider only while that member's actual CLI launch is
// in flight and only when that launch's own argv explicitly named them —
// a CLI default is never reported as a named current model, a finished
// round, fallback switch or stopped member never leaves a residual model,
// and the run association rides the identities the launch journal already
// scopes every fact with.

import (
	"testing"
)

// TestSnapshotCurrentModelTracksLiveLaunch pins the live observation: an
// explicitly named --provider/--model appears while the launch runs, a
// differently named replacement launch overwrites it, and finishLaunch
// clears it — no residue after end.
func TestSnapshotCurrentModelTracksLiveLaunch(t *testing.T) {
	tm := &team{session: "sess-abc", inbox: map[string][]msg{}, sink: &memSink{}}
	m := &member{id: "dev", role: "worker"}
	tm.members = map[string]*member{"dev": m}
	tm.busy = map[string]bool{"dev": true}

	span := tm.startLaunch(m, []string{"claude", "--provider", "anthropic", "--model", "claude-sonnet-4"}, 1, "in", "", launchSwitch{})
	if span == nil {
		t.Fatal("startLaunch returned no span")
	}
	snap := tm.sampleSnapshot()
	if snap == nil {
		t.Fatal("no snapshot while the team lock is free")
	}
	if snap.Session != "sess-abc" {
		t.Fatalf("Session = %q, want the run's own session marker", snap.Session)
	}
	if snap.Instance != "" {
		t.Fatalf("Instance = %q, want empty without an attached journal", snap.Instance)
	}
	if len(snap.Members) != 1 {
		t.Fatalf("members = %d, want 1", len(snap.Members))
	}
	got := snap.Members[0]
	if got.Model != "claude-sonnet-4" || got.Provider != "anthropic" {
		t.Fatalf("live launch model = %q/%q, want claude-sonnet-4/anthropic", got.Provider, got.Model)
	}

	// A fallback switch replaces the observation with the new candidate's
	// own named facts; the previous launch's model never reappears.
	span2 := tm.startLaunch(m, []string{"codex", "--provider", "openai", "--model", "gpt-5.1-codex"}, 2, "in", "", launchSwitch{})
	snap = tm.sampleSnapshot()
	if got := snap.Members[0]; got.Model != "gpt-5.1-codex" || got.Provider != "openai" {
		t.Fatalf("after switch model = %q/%q, want gpt-5.1-codex/openai", got.Provider, got.Model)
	}
	// The replaced span's late seal must not clear the newer launch's facts.
	tm.finishLaunch(span, LaunchFailover, "candidate failed", "", false)
	if got := tm.sampleSnapshot().Members[0]; got.Model != "gpt-5.1-codex" {
		t.Fatalf("replaced span seal cleared the live launch: model = %q", got.Model)
	}

	// Ending the launch ends the observation: nothing residual survives the
	// round, switch or end.
	tm.finishLaunch(span2, LaunchOK, "", "", true)
	if got := tm.sampleSnapshot().Members[0]; got.Model != "" || got.Provider != "" {
		t.Fatalf("finished launch left residual model %q/%q", got.Provider, got.Model)
	}
}

// TestSnapshotCurrentModelOmitsDefaults pins the missing-report side: a
// launch whose argv names no --model/--provider runs on the CLI's default —
// real for the launch, but never invented into a named current model, and
// the CLI binary label is never shown as one.
func TestSnapshotCurrentModelOmitsDefaults(t *testing.T) {
	tm := &team{session: "sess-abc", inbox: map[string][]msg{}, sink: &memSink{}}
	m := &member{id: "dev", role: "worker"}
	tm.members = map[string]*member{"dev": m}
	tm.busy = map[string]bool{"dev": true}

	span := tm.startLaunch(m, []string{"codex", "exec", "--full-auto"}, 1, "in", "", launchSwitch{})
	if span == nil {
		t.Fatal("startLaunch returned no span")
	}
	got := tm.sampleSnapshot().Members[0]
	if got.Model != "" || got.Provider != "" {
		t.Fatalf("default-model launch reported model %q/%q, want both absent", got.Provider, got.Model)
	}
	// The split --model=value form parses the same way as the split form,
	// so a later launch naming a model is reported, never missed.
	span2 := tm.startLaunch(m, []string{"claude", "--model=claude-haiku-4"}, 2, "in", "", launchSwitch{})
	got = tm.sampleSnapshot().Members[0]
	if got.Model != "claude-haiku-4" {
		t.Fatalf("--model= form reported model %q, want claude-haiku-4", got.Model)
	}
	tm.finishLaunch(span, LaunchOK, "", "", true)
	tm.finishLaunch(span2, LaunchOK, "", "", true)
	if got := tm.sampleSnapshot().Members[0]; got.Model != "" || got.Provider != "" {
		t.Fatalf("end left residual model %q/%q", got.Provider, got.Model)
	}
}

// TestSnapshotBindingCarriesAssociation pins the synchronous binding push:
// the same run association and live-model rules hold for the quiescent
// registration sample, and a member seen between launches carries none.
func TestSnapshotBindingCarriesAssociation(t *testing.T) {
	tm := &team{session: "sess-abc", inbox: map[string][]msg{}, sink: &memSink{}}
	m := &member{id: "lead", role: "lead"}
	tm.members = map[string]*member{"lead": m}

	snap := tm.sampleBinding()
	if snap == nil {
		t.Fatal("binding sample must always return an observation")
	}
	if snap.Session != "sess-abc" {
		t.Fatalf("binding Session = %q, want the run's own marker", snap.Session)
	}
	if got := snap.Members[0]; got.Model != "" || got.Provider != "" {
		t.Fatalf("member between launches reported model %q/%q", got.Provider, got.Model)
	}

	// The instance follows the attached journal's scope when one exists.
	tm.launch = fakeJournal{inst: "inst-xyz"}
	if got := tm.sampleBinding(); got.Instance != "inst-xyz" {
		t.Fatalf("binding Instance = %q, want the journal's own instance", got.Instance)
	}
	span := tm.startLaunch(m, []string{"pi", "--provider", "anthropic", "--model", "claude-opus-4"}, 1, "in", "", launchSwitch{})
	if got := tm.sampleBinding().Members[0]; got.Model != "claude-opus-4" || got.Provider != "anthropic" {
		t.Fatalf("binding model = %q/%q, want claude-opus-4/anthropic", got.Provider, got.Model)
	}
	tm.finishLaunch(span, LaunchOK, "", "", true)
	if got := tm.sampleBinding().Members[0]; got.Model != "" || got.Provider != "" {
		t.Fatalf("binding end left residual model %q/%q", got.Provider, got.Model)
	}
}

type fakeJournal struct {
	inst string
}

func (j fakeJournal) journalInstance() string    { return j.inst }
func (fakeJournal) SpoolBegin(LaunchIdent) error { return nil }
func (fakeJournal) SpoolNative(LaunchIdent, []string, string, []byte, ...launchSwitch) error {
	return nil
}
func (fakeJournal) Record(LaunchRecord) {}
