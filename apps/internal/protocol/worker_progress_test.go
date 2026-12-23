package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWorkerProgressClaimSummary(t *testing.T) {
	first := WorkerSource{Session: RunSession("first"), Member: "w", Delegation: 1}
	second := WorkerSource{Session: RunSession("second"), Member: "w", Delegation: 1}
	version := strings.Repeat("a", 40)
	job := Job{
		Progress: &JobProgress{Version: version},
		WorkerProgress: []WorkerProgressSummary{
			{Source: first, Task: "implement", ApplicableDigest: strings.Repeat("b", 64), AdoptedBy: strings.Repeat("c", 40)},
			{Source: second, Task: "verify", Withdrawn: true},
		},
	}
	wire, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Job
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, want := range job.WorkerProgress {
		if got, ok := decoded.WorkerProgressFor(version, want.Source); !ok || got != want {
			t.Fatalf("summary for %+v = %+v, %v; want %+v", want.Source, got, ok, want)
		}
	}
	if _, ok := decoded.WorkerProgressFor(strings.Repeat("c", 40), first); ok {
		t.Fatal("used a summary from a different progress version")
	}
	if _, ok := decoded.WorkerProgressFor(version, WorkerSource{Session: first.Session, Member: first.Member, Delegation: 2}); ok {
		t.Fatal("used a summary from a different delegation")
	}
	decoded.WorkerProgress = append(decoded.WorkerProgress, WorkerProgressSummary{Source: first, Withdrawn: true})
	if _, ok := decoded.WorkerProgressFor(version, first); ok {
		t.Fatal("used an ambiguous summary")
	}
	decoded.Progress = nil
	if _, ok := decoded.WorkerProgressFor(version, second); ok {
		t.Fatal("used a summary without a progress snapshot")
	}
	legacy, err := json.Marshal(Job{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacy), `"worker_progress"`) {
		t.Fatalf("empty worker summaries written on legacy job: %s", legacy)
	}
}

func TestWorkerProgressEventOrigin(t *testing.T) {
	origin := WorkerSource{Session: RunSession("old"), Member: "w", Delegation: 2}
	for _, kind := range []string{"assign", "stop", "adopt"} {
		t.Run(kind, func(t *testing.T) {
			event := Event{Kind: kind, Session: RunSession("new"), To: "w", Delegation: 2, WorkerSource: &origin}
			wire, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Event
			if err := json.Unmarshal(wire, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.WorkerSource == nil || *decoded.WorkerSource != origin || decoded.Session != event.Session {
				t.Fatalf("lost actor session or source: %+v", decoded)
			}
		})
	}
}
