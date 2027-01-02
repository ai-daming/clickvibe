package server

import (
	"context"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestClaimTaskServicesRequiresReadyRunner(t *testing.T) {
	s, h, _, pr, _ := gateEnv(t)
	pr.Services = map[string]p.Service{"cache": {Image: "redis:7"}}
	pr.Checks = [][]string{{p.ServiceCheckMarker, "alpine:3", "true"}}
	s.projects[pr.Name] = pr
	addCapableRunner(t, s, gateRunnerGood, nil)
	addCapableRunner(t, s, gateRunnerB, nil)
	gateSetRunnerCaps(t, s, gateRunnerGood, &p.RunnerCapabilities{TaskServices: p.CapabilityReady})
	gateSetRunnerCaps(t, s, gateRunnerB, &p.RunnerCapabilities{TaskServices: p.CapabilityUnavailable})
	for _, runner := range []string{"", gateRunnerB} {
		if got, _ := gateClaimHTTP(t, h, runner); got {
			t.Fatalf("Runner %q without observed readiness claimed service work", runner)
		}
	}
	if got, _ := gateClaimHTTP(t, h, gateRunnerGood); !got {
		t.Fatal("ready Runner could not claim the configured project")
	}
}

func TestQueueTaskServicesRequiresReadyRunner(t *testing.T) {
	s, _, host, pr, _ := gateEnv(t)
	pr.Services = map[string]p.Service{"cache": {Image: "redis:7"}}
	pr.Checks = [][]string{{p.ServiceCheckMarker, "alpine:3", "true"}}
	s.projects[pr.Name] = pr
	addCapableRunner(t, s, gateRunnerGood, nil)
	gateSetRunnerCaps(t, s, gateRunnerGood, &p.RunnerCapabilities{TaskServices: p.CapabilityReady})
	ctx := context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: gateRunnerGood})
	candidateFile(t, pr, "one.txt", "one")
	j, err := s.claim(ctx, p.ClaimWork)
	if err != nil || j.Claim == "" {
		t.Fatalf("candidate claim: %v", err)
	}
	tree := gitTest(t, pr.Path, "write-tree")
	head := gitTest(t, pr.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, head)
	resetIndex(t, pr.Path)
	result := p.Result{Status: "ready", Summary: "done", Head: head, Evidence: "configured service check passed",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
	advance(t, host, pr, "base0", "0")
	if err := s.Finish(ctx, j.Claim, result); err != nil {
		t.Fatal(err)
	}
	if slot := laneOf(t, pr, "t1"); slot == nil {
		t.Fatal("finish did not park the candidate in the merge lane")
	}
	gateSetRunnerCaps(t, s, gateRunnerGood, &p.RunnerCapabilities{TaskServices: p.CapabilityUnavailable})
	if j, err := s.claim(ctx, p.ClaimQueue); err != nil || j.Claim != "" {
		t.Fatalf("unavailable Runner queue claim: claim=%q err=%v", j.Claim, err)
	}
	gateSetRunnerCaps(t, s, gateRunnerGood, &p.RunnerCapabilities{TaskServices: p.CapabilityReady})
	verify, err := s.claim(ctx, p.ClaimQueue)
	if err != nil || verify.Claim == "" || verify.Queue == nil || verify.Project.Services["cache"].Image != "redis:7" {
		t.Fatalf("queue did not dispatch with its services after recovery: claim=%q err=%v", verify.Claim, err)
	}
}
