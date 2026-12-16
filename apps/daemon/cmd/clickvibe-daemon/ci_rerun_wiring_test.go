package main

// Production wiring evidence for the review-phase CI rerun gateway (#517):
// the exact constructor helper serve() uses, driven against a real
// github.Client that can only reach one isolated fake gh shim. It proves
// the two rollout guarantees of docs/design/daemon.md §5.1:
//
//  1. the production engine carries a non-nil CIRerun gateway wired to the
//     same client and resolver as every other boundary (the composed
//     end-to-end state-machine suite lives in internal/runner
//     ci_rerun_bridge_test.go and is reused unchanged);
//  2. with the shipped default configuration — no ci_rerun policy, or a
//     populated policy that is not enabled — the gateway fails closed
//     before any request: zero gh invocations, the candidate stays
//     ineligible and the original flow proceeds untouched.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
)

// ciRerunFakeGH installs an isolated fake gh that records every invocation
// to the returned log path and refuses every call. The log proves the
// disabled-config path performs no reads and no writes.
func ciRerunFakeGH(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "calls")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\necho 'gh: unexpected invocation' >&2\nexit 31\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RETRY_COUNTER_FILE", filepath.Join(t.TempDir(), "retry-counter"))
	return log
}

func ciRerunReadCalls(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var lines []string
	start := 0
	for i := 0; i <= len(data); i++ {
		if i == len(data) || data[i] == '\n' {
			if i > start {
				lines = append(lines, string(data[start:i]))
			}
			start = i + 1
		}
	}
	return lines
}

func TestCIRerunWiringAttachesGatewayToProductionEngine(t *testing.T) {
	log := ciRerunFakeGH(t)
	client := github.New(nil)
	resolver := func(context.Context, string) (config.Repo, error) {
		return config.Repo{Repo: "testorg/project", BaseBranch: "dev"}, nil
	}
	engine := &runner.Engine{GitHub: client, ResolveRepo: resolver}
	wireCIRerun(engine, client, resolver)
	if engine.CIRerun == nil {
		t.Fatal("production wiring left Engine.CIRerun nil")
	}
	if calls := ciRerunReadCalls(t, log); len(calls) != 0 {
		t.Fatalf("wiring alone invoked gh: %v", calls)
	}
}

func TestCIRerunDisabledPolicyFailsClosedWithoutAnyRead(t *testing.T) {
	cases := map[string]*config.CIRerunPolicy{
		"nil policy (shipped default)": nil,
		"populated but disabled": {Enabled: false, WorkflowPins: []string{
			".github/workflows/ci.yml@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			Attestation: "scheduling-only"},
	}
	for name, policy := range cases {
		t.Run(name, func(t *testing.T) {
			log := ciRerunFakeGH(t)
			client := github.New(nil)
			resolver := func(context.Context, string) (config.Repo, error) {
				return config.Repo{Repo: "testorg/project", BaseBranch: "dev", CIRerun: policy}, nil
			}
			engine := &runner.Engine{GitHub: client, ResolveRepo: resolver}
			wireCIRerun(engine, client, resolver)
			target, eligible, err := engine.CIRerun.Evaluate(t.Context(),
				config.Repo{Repo: "testorg/project", BaseBranch: "dev", CIRerun: policy},
				636, "worker/517-sub", "0123456789abcdef0123456789abcdef0123456789", "summary")
			if err != nil {
				t.Fatalf("evaluate with disabled policy: %v", err)
			}
			if target != nil || eligible {
				t.Fatal("disabled policy armed a rerun target")
			}
			if calls := ciRerunReadCalls(t, log); len(calls) != 0 {
				t.Fatalf("disabled policy caused %d gh invocation(s): %v", len(calls), calls)
			}
		})
	}
}
