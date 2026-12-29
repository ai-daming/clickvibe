package team

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestLeadSessionRebuildAfterIdleTurns(t *testing.T) {
	for _, tc := range []struct {
		name      string
		third     string
		wantAbort bool
	}{
		{"recovers with team tool", `{"name":"cv_no_changes","arguments":{"summary":"completed after rebuild"}}`, false},
		{"aborts on third idle turn", `{"name":"cv_wait","arguments":{}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useSandboxStandinIfNestedDenied(t)
			t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
			repo, bin, dir := launchFixture(t)
			job := baseJob(repo)
			job.Base = headSHA(t, repo)
			job.Branch = "clickvibe/native-lead-idle"
			job.Digest = "d-native-lead-idle"
			job.Issue.Body = "Inspect the fixture and report the outcome."

			lead := piFakeModel(t, bin, "idle-lead", `
sid=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift ;;
  esac
  shift
done
test -n "$sid" || exit 41
printf '{"type":"session","id":"%s","turn":%s}\n' "$sid" "$n" >> "$PI_CODING_AGENT_DIR/$sid.jsonl" || exit 42
`, []string{
				"",
				`{"name":"cv_wait","arguments":{}}`,
				tc.third,
			})
			sink := &memSink{repo: repo}
			journal := &launchRecorder{}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			res, err := Run(ctx, job, protocol.Models{
				Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 15,
			}, dir, sink, withLaunchJournalForTest(journal))
			if tc.wantAbort {
				const failure = "lead returned plain text or called cv_wait 3 consecutive times with no active workers and no new input; aborting idle loop"
				if err == nil || !strings.Contains(err.Error(), failure) {
					t.Fatalf("expected idle-loop failure on the third turn, got %v", err)
				}
			} else if err != nil || res.Status != "no_changes" {
				t.Fatalf("expected no_changes on the third turn, got %+v, %v", res, err)
			}

			launches := journal.forMember("lead")
			if len(launches) != 3 {
				t.Fatalf("expected exactly 3 Lead launches, got %d", len(launches))
			}
			first, second, third := launches[0], launches[1], launches[2]
			if first.NativeSource != second.NativeSource || !strings.Contains(second.Input, "# This round") ||
				strings.Contains(second.Input, "# Role") || first.UsedTools || !second.UsedTools {
				t.Fatalf("expected plain text followed by cv_wait on the resumed Lead session:\n%s", second.Input)
			}
			if filepath.Base(first.NativeSource) != "g1" || filepath.Base(third.NativeSource) != "g2" || !third.UsedTools {
				t.Fatalf("expected fresh Lead generation for the third tool call, got %q then %q", first.NativeSource, third.NativeSource)
			}
			for _, want := range []string{
				"# Role", "# Issue", job.Issue.Body, "# Authoritative facts",
				"Target branch baseline: " + job.Base, "No workers are currently running.",
			} {
				if !strings.Contains(third.Input, want) {
					t.Errorf("third prompt missing %q:\n%s", want, third.Input)
				}
			}
			if strings.Contains(third.Input, "# History") || strings.Contains(third.Input, "raw stdout from turn 1") {
				t.Errorf("third prompt retained old Lead output:\n%s", third.Input)
			}

			for _, generation := range []struct {
				dir   string
				turns []string
			}{
				{first.NativeSource, []string{`"turn":1`, `"turn":2`}},
				{third.NativeSource, []string{`"turn":3`}},
			} {
				files, err := filepath.Glob(filepath.Join(generation.dir, "*.jsonl"))
				if err != nil || len(files) != 1 {
					t.Fatalf("expected one retained native transcript in %q, got %v, %v", generation.dir, files, err)
				}
				body, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				for _, turn := range generation.turns {
					if !strings.Contains(string(body), turn) {
						t.Errorf("transcript %s missing %s: %s", files[0], turn, body)
					}
				}
			}

			notes := 0
			for _, ev := range sink.events {
				if ev.Agent != "lead" || ev.Kind != "note" || !strings.Contains(ev.Text, "two consecutive idle turns") {
					continue
				}
				notes++
				at, err := time.Parse(time.RFC3339Nano, ev.Time)
				if err != nil || at.Before(second.EndedAt) || at.After(third.StartedAt) ||
					!strings.HasPrefix(ev.Text, "Lead native session g1 (pi):") ||
					!strings.Contains(ev.Text, "rebuilding") || strings.Contains(ev.Text, "\n") {
					t.Errorf("expected a single-line rebuild note between the second and third launches, got %+v", ev)
				}
			}
			if notes != 1 {
				t.Errorf("expected one Lead session rebuild note, got %d", notes)
			}
		})
	}
}

func TestIdleWaitSpinBreakerAbortsOnThirdConsecutiveWait(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-wait-abort"
	j.Digest = "d-idle-abort"

	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"should never be reached"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         []string{"true"},
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	_, err := Run(context.Background(), j, models, dir, sink)
	if err == nil {
		t.Fatal("expected idle cv_wait loop to abort")
	}
	if !strings.Contains(err.Error(), "cv_wait 3 consecutive times") {
		t.Fatalf("unexpected error: %v", err)
	}
	if n := invocations(t, bin, "lead"); n != 3 {
		t.Fatalf("expected lead called 3 times, got %d", n)
	}
	notes := 0
	for _, ev := range sink.events {
		if ev.Kind == "note" && ev.To == "lead" && strings.Contains(ev.Text, "No workers are currently running") {
			notes++
		}
	}
	if notes != 2 {
		t.Fatalf("expected 2 guidance notes before abort, got %d", notes)
	}
}

func TestIdleWaitCounterResetsOnAssign(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/idle-wait-reset"
	j.Digest = "d-idle-reset"

	worker := fakeModelIn(t, bin, "worker", "", []string{
		`{"name":"cv_done","arguments":{"summary":"worker finished"}}`,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"do work"}]}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_wait","arguments":{}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"completed after reset"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{
		Lead:           lead,
		Worker:         worker,
		Reviewer:       []string{"true"},
		TimeoutSeconds: 30,
	}

	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("expected assign to reset idle wait counter, got error: %v", err)
	}
	if res.Status != "no_changes" {
		t.Fatalf("expected no_changes, got %+v", res)
	}
}
