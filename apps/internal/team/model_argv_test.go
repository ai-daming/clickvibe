package team

// The #1185 model argv parsing contract: modelPartsOf is the shared entry
// for the journal launch record, the live member snapshot, member context
// and fallback switching. Codex names its model with the short `-m 值`
// form, so the same parsing must accept it exactly like the long
// `--model 值` / `--model=值` forms — while never consuming a missing
// value: a following stdin marker "-", another option, or the "--"
// separator is not a value, and input after "--" is never scanned.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestModelPartsOfCodexShortModel(t *testing.T) {
	cases := []struct {
		name         string
		argv         []string
		wantProvider string
		wantModel    string
	}{
		{
			name:      "codex exec -m value",
			argv:      []string{"codex", "exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-"},
			wantModel: "gpt-6.2-sol",
		},
		{
			name:      "codex long --model value",
			argv:      []string{"codex", "exec", "--model", "gpt-6.2-sol", "-"},
			wantModel: "gpt-6.2-sol",
		},
		{
			name:      "codex long --model=value",
			argv:      []string{"codex", "exec", "--model=gpt-6.2-sol", "-"},
			wantModel: "gpt-6.2-sol",
		},
		{
			name:         "pi provider and model",
			argv:         []string{"pi", "--provider", "zai-coding-cn", "--model", "glm-5.3:high", "-p"},
			wantProvider: "zai-coding-cn",
			wantModel:    "glm-5.3:high",
		},
		{
			name:         "claude long forms unchanged",
			argv:         []string{"claude", "-p", "--provider", "anthropic", "--model=claude-sonnet-4", "-"},
			wantProvider: "anthropic",
			wantModel:    "claude-sonnet-4",
		},
		{
			name: "-m missing value before stdin dash",
			argv: []string{"codex", "exec", "--skip-git-repo-check", "-m", "-"},
		},
		{
			name: "-m missing value before separator",
			argv: []string{"codex", "exec", "-m", "--", "resume", "thread", "-"},
		},
		{
			name: "-m missing value before option",
			argv: []string{"codex", "exec", "-m", "--skip-git-repo-check", "-"},
		},
		{
			name: "-m last with no following token",
			argv: []string{"codex", "exec", "-m"},
		},
		{
			name: "-m after separator is input, never scanned",
			argv: []string{"codex", "exec", "--", "-m", "gpt-6.2-sol", "-"},
		},
		{
			name:      "-m before separator, later input untouched",
			argv:      []string{"codex", "exec", "-m", "gpt-6.2-sol", "--", "-m", "other-model", "-"},
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "no model named at all",
			argv: []string{"codex", "exec", "--full-auto", "-"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotProvider, gotModel := modelPartsOf(tc.argv)
			if gotProvider != tc.wantProvider || gotModel != tc.wantModel {
				t.Fatalf("modelPartsOf(%v) = %q/%q, want %q/%q", tc.argv, gotProvider, gotModel, tc.wantProvider, tc.wantModel)
			}
		})
	}
}

func TestModelLabelCodexShortModel(t *testing.T) {
	if got := modelLabel([]string{"codex", "exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-"}); got != "gpt-6.2-sol" {
		t.Fatalf("modelLabel = %q, want gpt-6.2-sol", got)
	}
	// Without a named model the label falls back to the executable name,
	// never to invented model facts (#1185 original defect).
	if got := modelLabel([]string{"codex", "exec", "-m", "-"}); got != "codex" {
		t.Fatalf("modelLabel = %q, want codex", got)
	}
}

// TestSnapshotCurrentModelCodexShortModelPerRole: the same Codex short
// `-m` argv drives the runtime observation identically for every member
// role through the real member launch entry (startLaunch is the entry the
// production launch path itself uses to set the live snapshot facts).
func TestSnapshotCurrentModelCodexShortModelPerRole(t *testing.T) {
	argv := []string{"codex", "exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-"}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		t.Run(role, func(t *testing.T) {
			tm := &team{session: "sess-codex", inbox: map[string][]msg{}, sink: &memSink{}}
			m := &member{id: role, role: role}
			tm.members = map[string]*member{role: m}
			tm.busy = map[string]bool{role: true}

			span := tm.startLaunch(m, argv, 1, "in", "", launchSwitch{})
			if span == nil {
				t.Fatal("startLaunch returned no span")
			}
			got := tm.sampleSnapshot().Members[0]
			if got.Model != "gpt-6.2-sol" || got.Provider != "" {
				t.Fatalf("%s live snapshot model = %q/%q, want gpt-6.2-sol with no provider", role, got.Provider, got.Model)
			}
			tm.finishLaunch(span, LaunchOK, "", "", true)
			if got := tm.sampleSnapshot().Members[0]; got.Model != "" || got.Provider != "" {
				t.Fatalf("%s finished launch left residual model %q/%q", role, got.Provider, got.Model)
			}
		})
	}
}

// TestLaunchJournalCodexShortModelPerRole drives a real team Run whose
// Lead, Worker and Reviewer all launch through the same Codex argv shape
// (`codex exec --sandbox runner -m gpt-6.2-sol -`). The CLI processes are
// controlled local fixtures (captureCLIFixture stand-ins that record their
// argv and stdin, write a native session file under the private CLI state
// dir and emit one scripted MCP action per turn) — the argv parsing, the
// launch span, the durable journal record and the role wiring are all the
// original production paths. Every role's journal launch record must name
// cli=codex, model=gpt-6.2-sol.
func TestLaunchJournalCodexShortModelPerRole(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	// Resolve the real executable path even when TMPDIR uses /var.
	bin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	lead := append(captureCLIFixture(t, filepath.Join(bin, "lead"), "codex", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"write codex model evidence"}],"spec":"add a file"}}`,
		`{"name":"cv_review","arguments":{}}`,
	}), "exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-")
	worker := append(captureCLIFixture(t, filepath.Join(bin, "dev"), "codex", []string{
		`{"name":"cv_done","arguments":{"summary":"delivered the codex model evidence"}}`,
	}), "exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-")
	// The worker stand-in must make a real edit so the round has a candidate.
	script, err := os.ReadFile(worker[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worker[0], []byte(strings.Replace(string(script), "#!/bin/sh\n", "#!/bin/sh\necho hello > feature.txt\n", 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	reviewer := append(captureCLIFixture(t, filepath.Join(bin, "reviewer"), "codex", []string{
		`{"name":"cv_approve","arguments":{"summary":"looks good"}}`,
	}), "exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-")
	jr := &launchRecorder{}
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 60}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "job-digest-codex-m"
	j.Branch = "clickvibe/codex-short-model"
	res, err := Run(context.Background(), j, models, dir, sink, withLaunchJournalForTest(jr))
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v status=%+v", err, res)
	}
	for _, tc := range []struct {
		id, role string
	}{
		{"lead", "lead"},
		{"dev", "worker"},
		{"reviewer", "reviewer"},
	} {
		recs := jr.forMember(tc.id)
		if len(recs) < 1 {
			t.Fatalf("%s must have journaled launches", tc.id)
		}
		for i, rec := range recs {
			if rec.CLI != "codex" {
				t.Fatalf("%s record %d CLI = %q, want codex", tc.id, i, rec.CLI)
			}
			if rec.Model != "gpt-6.2-sol" {
				t.Fatalf("%s record %d Model = %q, want gpt-6.2-sol", tc.id, i, rec.Model)
			}
			if rec.Role != tc.role {
				t.Fatalf("%s record %d Role = %q, want %s", tc.id, i, rec.Role, tc.role)
			}
			if rec.Ident.Launch != i+1 || rec.Ident.Attempt != 1 {
				t.Fatalf("%s record %d identity %+v: launches must be 1-based, first attempt", tc.id, i, rec.Ident)
			}
			if rec.Outcome != LaunchOK || rec.Cause != "" {
				t.Fatalf("%s record %d outcome=%s cause=%q", tc.id, i, rec.Outcome, rec.Cause)
			}
		}
	}
}
