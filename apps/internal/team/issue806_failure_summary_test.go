package team

// #806: a model CLI failure that exits because the workspace routing timed
// out must keep the automatic-wait policy even when stderr carries long
// echoed prompt/issue text, reconnect logs and skill warnings. These tests
// pin the Team side of the contract: the phase and the short redacted actual
// cause reach the Runner result, fallback switching keeps its cooldown and
// switch cause bounded/redacted, and genuine authentication or permission
// refusals never inherit an automatic wait from earlier text or candidates.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func issue806Fixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	if useSandboxStandinIfNestedDenied(t) {
		return serialFixture(t)
	}
	return parallelFixture(t)
}

// failingStderrModel builds a model CLI that reads its prompt, writes the
// given stderr fixture verbatim and exits 1. Unlike failingModelIn's echo,
// the file form keeps large mixed logs and credential-shaped fixtures
// intact.
func failingStderrModel(t *testing.T, bin, name, stderr string) []string {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(bin, name+".stderr")
	if err := os.WriteFile(fixture, []byte(stderr), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(bin, name)
	sh := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\ncat %q >&2\nexit 1\n", fixture)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

func TestIssue806TransientRouteTimeoutAutoWaitsWithPhaseAndTailCause(t *testing.T) {
	repo, bin, dir := issue806Fixture(t)
	base := headSHA(t, repo)
	bodyMarker := "ISSUE806-BODY-MARKER"
	secret := "sk-issue806secretvalue"
	long := bodyMarker + "\n" +
		strings.Repeat("codex_skills_extension: install system skill\n", 60) +
		"Authorization: Bearer " + secret + "\n" +
		strings.Repeat("reconnect: stream frame decoded with no content\n", 20) +
		"workspace routing discovery timed out\n"
	lead := failingStderrModel(t, bin, "codex", long)
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/issue806-wait"
	job.Digest = "issue806-wait"
	sink := &memSink{repo: repo}

	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("a route timeout converts to the auto-wait result, not a failure: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("route timeout must auto-wait: %+v", res)
	}
	for _, want := range []string{"phase model-call:", "workspace routing discovery timed out", "无需人工介入"} {
		if !strings.Contains(res.Summary, want) {
			t.Fatalf("wait summary lost %q: %q", want, res.Summary)
		}
	}
	// The Server persists the tail of the summary as the wait reason and
	// later reuses it when the wait budget is exhausted; both the phase and
	// the actual exit cause must survive that projection.
	reason := protocol.DiagnosticTail(res.Summary)
	for _, want := range []string{"phase model-call:", "workspace routing discovery timed out"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("persisted wait reason lost %q: %q", want, reason)
		}
	}
	for _, forbidden := range []string{bodyMarker, secret, "ISSUE806"} {
		if strings.Contains(res.Summary, forbidden) || strings.Contains(reason, forbidden) {
			t.Fatalf("wait summary must not carry echoed body or credentials (%q): %q", forbidden, res.Summary)
		}
	}
	if strings.ContainsAny(reason, "\r\n") {
		t.Fatalf("persisted wait reason must stay single-line: %q", reason)
	}
	if !sink.hasEvent("wait", "phase model-call") || !sink.hasEvent("wait", "workspace routing discovery timed out") {
		t.Fatalf("wait log must record the phase and actual cause: %v", sink.kinds())
	}
}

func TestIssue806PermanentRefusalAfterTimeoutLogStaysFailed(t *testing.T) {
	long := func(refusal string) string {
		return "workspace routing discovery timed out\n" +
			strings.Repeat("reconnect: TLS handshake retry\n", 20) +
			"Authorization: Bearer sk-issue806secretvalue\n" +
			refusal + "\n"
	}
	cases := []struct {
		name   string
		stderr string
		want   string
	}{
		{"auth", long("API Error: 401 Unauthorized: invalid api key"), "401"},
		{"permission", long("codex: operation not permitted: sandbox-exec"), "operation not permitted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := issue806Fixture(t)
			base := headSHA(t, repo)
			lead := failingStderrModel(t, bin, "codex", tc.stderr)
			models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
			job := baseJob(repo)
			job.Base = base
			job.Branch = "clickvibe/issue806-" + tc.name
			job.Digest = "issue806-" + tc.name
			sink := &memSink{repo: repo}

			res, err := Run(context.Background(), job, models, dir, sink)
			if err == nil {
				t.Fatalf("a real %s refusal must fail the run: %+v", tc.name, res)
			}
			if res.Status == "wait" || sink.hasEvent("wait", "") {
				t.Fatalf("a %s refusal must never enter auto-wait: %+v events=%v", tc.name, res, sink.kinds())
			}
			msg := err.Error()
			for _, want := range []string{"phase model-call:", tc.want} {
				if !strings.Contains(msg, want) {
					t.Fatalf("failure lost %q: %q", want, msg)
				}
			}
			if strings.Contains(msg, "sk-issue806secretvalue") || strings.ContainsAny(msg, "\r\n") {
				t.Fatalf("failure must be single-line redacted: %q", msg)
			}
		})
	}
}

func TestIssue806FallbackSwitchKeepsShortRedactedCause(t *testing.T) {
	repo, bin, dir := issue806Fixture(t)
	base := headSHA(t, repo)
	bodyMarker := "ISSUE806-SWITCH-BODY"
	secret := "sk-issue806switchsecret"
	stderr := bodyMarker + "\n" +
		strings.Repeat("echoed prompt body reconnect frame\n", 30) +
		"Authorization: Bearer " + secret + "\n" +
		strings.Repeat("reconnect padding ", 20) +
		"API Error: 429 Too Many Requests: rate limit exceeded\n"
	primary := failingStderrModel(t, bin, "codex", stderr)
	fallback := fakeModelIn(t, bin, "lead-fallback-806", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"fallback finished"}}`,
	})
	models := protocol.Models{
		Lead:           primary,
		LeadFallbacks:  [][]string{fallback},
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/issue806-fallback"
	job.Digest = "issue806-fallback"
	sink := &memSink{repo: repo}

	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil || res.Status != "no_changes" || res.Summary != "fallback finished" {
		t.Fatalf("fallback must recover the run: res=%+v err=%v", res, err)
	}
	if n := invocations(t, bin, "lead-fallback-806"); n != 1 {
		t.Fatalf("fallback lead invoked %d times, want 1", n)
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "model-cooldown.json"))
	if err != nil {
		t.Fatalf("fallback switch must record the failed primary cooldown: %v", err)
	}
	entries := map[string]cooldownEntry{}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("invalid cooldown record: %v", err)
	}
	entry, ok := entries[modelKey(primary)]
	if !ok || !entry.Waitable || entry.Reason == "" {
		t.Fatalf("primary cooldown entry missing or not waitable: %+v", entries)
	}
	if !strings.Contains(entry.Reason, "rate limit") && !strings.Contains(entry.Reason, "429") {
		t.Fatalf("cooldown reason lost the actual cause: %q", entry.Reason)
	}
	if strings.Contains(entry.Reason, bodyMarker) || strings.Contains(entry.Reason, secret) {
		t.Fatalf("switch cause leaked echoed body or credential: %q", entry.Reason)
	}
	if strings.ContainsAny(entry.Reason, "\r\n") || len([]rune(entry.Reason)) > modelCallCauseRunes+1 {
		t.Fatalf("switch cause must stay short and single-line: %q", entry.Reason)
	}
	if sink.hasEvent("wait", "") {
		t.Fatalf("a successful fallback ends the run without an auto-wait: %v", sink.kinds())
	}
}

func TestIssue806FallbackPermanentRefusalDoesNotInheritWait(t *testing.T) {
	repo, bin, dir := issue806Fixture(t)
	base := headSHA(t, repo)
	primary := failingStderrModel(t, bin, "codex", "API Error: 429 Too Many Requests: rate limit exceeded\n")
	fallback := failingStderrModel(t, bin, "fallback", "API Error: 401 Unauthorized: invalid api key\n")
	models := protocol.Models{
		Lead:           primary,
		LeadFallbacks:  [][]string{fallback},
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/issue806-fallback-refusal"
	job.Digest = "issue806-fallback-refusal"
	sink := &memSink{repo: repo}

	res, err := Run(context.Background(), job, models, dir, sink)
	if err == nil {
		t.Fatalf("a final authentication refusal must fail the run: %+v", res)
	}
	if res.Status == "wait" || sink.hasEvent("wait", "") {
		t.Fatalf("a final authentication refusal must not inherit the earlier rate-limit wait: %+v events=%v", res, sink.kinds())
	}
	msg := err.Error()
	if !strings.Contains(msg, "phase model-call:") || !strings.Contains(msg, "401") {
		t.Fatalf("failure must keep the phase and final refusal: %q", msg)
	}
	if !sink.hasEvent("note", "failing over") {
		t.Fatalf("the primary rate limit should still fail over to the fallback: %v", sink.kinds())
	}
}

func TestIssue806ModelCallErrorKeepsTypedCause(t *testing.T) {
	tm := &team{job: protocol.Job{Claim: "claim-806"}, dir: t.TempDir()}
	inner := &modelCommandError{
		err:     fmt.Errorf("codex: %s workspace routing discovery timed out", strings.Repeat("padding ", 80)),
		failure: protocol.ModelFailure{Kind: protocol.ModelFailureTransient},
	}
	got := tm.modelCallFailure(inner)
	if !protocol.IsTransient(got) {
		t.Fatalf("phase wrapper must keep the typed transient marker: %v", got)
	}
	mf, ok := modelFailureOf(got)
	if !ok || mf.Kind != protocol.ModelFailureTransient {
		t.Fatalf("phase wrapper must keep the model failure classification: %+v %v", mf, ok)
	}
	if !errors.Is(got, inner) {
		t.Fatalf("phase wrapper must unwrap to the original error")
	}
	msg := got.Error()
	if !strings.HasPrefix(msg, "phase model-call: ") || !strings.Contains(msg, "workspace routing discovery timed out") {
		t.Fatalf("phase wrapper must carry the phase and tail cause: %q", msg)
	}
	if strings.ContainsAny(msg, "\r\n") || len([]rune(msg)) > len([]rune("phase model-call: "))+modelCallCauseRunes+1 {
		t.Fatalf("phase wrapper must stay bounded and single-line: %q", msg)
	}
	if got := tm.modelCallFailure(context.DeadlineExceeded); !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("phase wrapper must keep context errors inspectable: %v", got)
	}
}
