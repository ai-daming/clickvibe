package team

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestLeadSessionMultiTurnReuse(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())

	cases := []struct {
		name       string
		argv       []string
		cli        string
		checkFirst func(t *testing.T, first *toolSession, firstArgs []string)
		check      func(t *testing.T, first, resumed *toolSession, argv []string)
	}{
		{
			name: "claude",
			argv: []string{"claude", "-p", "--output-format", "stream-json"},
			cli:  nativeCLIClaude,
			checkFirst: func(t *testing.T, first *toolSession, fArgs []string) {
				t.Helper()
				if at := slices.Index(fArgs, "--session-id"); at < 0 || fArgs[at+1] != first.native.id {
					t.Fatalf("claude first turn missing --session-id %s: %v", first.native.id, fArgs)
				}
			},
			check: func(t *testing.T, first, resumed *toolSession, argv []string) {
				t.Helper()
				rArgs := resumed.native.args(isolatedMemberArgs(argv))
				if at := slices.Index(rArgs, "--resume"); at < 0 || rArgs[at+1] != first.native.id {
					t.Fatalf("claude resumed turn missing --resume %s: %v", first.native.id, rArgs)
				}
			},
		},
		{
			name: "codex",
			argv: []string{"codex", "exec", "--sandbox", "runner", "-m", "gpt-5", "-"},
			cli:  nativeCLICodex,
			check: func(t *testing.T, first, resumed *toolSession, argv []string) {
				t.Helper()
				rArgs := resumed.native.args(isolatedMemberArgs(argv))
				at := slices.Index(rArgs, "resume")
				if at < 0 || at+2 >= len(rArgs) || rArgs[at+1] != memberTestThread || rArgs[at+2] != "-" {
					t.Fatalf("codex resumed turn missing resume %s -: %v", memberTestThread, rArgs)
				}
			},
		},
		{
			name: "pi",
			argv: []string{"pi", "--continue", "-p"},
			cli:  nativeCLIPi,
			check: func(t *testing.T, first, resumed *toolSession, argv []string) {
				t.Helper()
				rArgs := resumed.native.args(isolatedMemberArgs(argv))
				if !slices.Equal(rArgs, []string{"pi", "--session-dir", first.native.dir, "--session-id", first.native.id, "-p"}) {
					t.Fatalf("pi resumed args mismatch: %v", rArgs)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tm, _, _ := journalTeam(t)
			lead := &member{id: "lead", role: "lead", wt: tm.repo, start: tm.base}
			tm.members["lead"] = lead

			first := prepareMemberTest(t, tm, lead, tc.argv...)
			if first.native.number != 1 || first.native.cli != tc.cli || first.native.established {
				t.Fatalf("unexpected first lead generation: %+v", first.native)
			}
			if tc.checkFirst != nil {
				tc.checkFirst(t, first, first.native.args(isolatedMemberArgs(tc.argv)))
			}
			id := first.native.id
			if tc.cli == nativeCLICodex {
				id = memberTestThread
			}
			full := "# Role\n\nYou are the lead.\n# Project\n\nDemo\n# Issue\n\nOriginal issue\n# Shared context\n\nSpec: s1"
			if in := first.memberSessionInput(full, nil, full); !strings.Contains(in, "# Role") || !strings.Contains(in, "# Authoritative facts") {
				t.Fatalf("first lead turn must carry full bootstrap + authoritative facts:\n%s", in)
			}
			nativeFile := memberTestTranscript(t, first.native, id)
			first.nativeFacts = memberSessionFacts{isLead: true, base: tm.base, target: tm.job.Base, digest: tm.job.Digest, comments: map[string]string{"c1": "initial decision"}}
			first.completeMemberSession(id, "", nil)
			if !first.native.established || first.native.file != nativeFile {
				t.Fatalf("lead session not established: %+v", first.native)
			}

			resumed := prepareMemberTest(t, tm, lead, tc.argv...)
			if resumed.native != first.native || resumed.native.number != 1 || !resumed.native.established {
				t.Fatalf("lead did not reuse g1: %+v", resumed.native)
			}
			tc.check(t, first, resumed, tc.argv)

			resumed.nativeFacts = tm.memberSessionFacts(t.Context(), lead, resumed.native)
			in := resumed.memberSessionInput(full, []msg{{From: "api", Text: "worker finished"}}, full)
			if !strings.HasPrefix(in, "# Authoritative facts") || !strings.Contains(in, "# This round") || !strings.Contains(in, "From api: worker finished") {
				t.Fatalf("resumed lead prompt missing delta structure:\n%s", in)
			}
			for _, excluded := range []string{"# Role", "# Project", "# Issue", "# Shared context", "initial decision"} {
				if strings.Contains(in, excluded) {
					t.Errorf("resumed lead delta must not repeat %q:\n%s", excluded, in)
				}
			}

			// Unknown/custom wrapper CLI keeps ephemeral privateCLI + full prompt.
			wrapper := newSession(t.Context(), tm, lead, false)
			defer wrapper.finishInput(true)
			if g, err := wrapper.prepareMemberSession([]string{"lead-custom-wrapper"}, tm.dir); g != nil || err != nil || lead.nativeSession != nil {
				t.Fatalf("wrapper CLI should disable persistent lead session: g=%v err=%v stored=%v", g, err, lead.nativeSession)
			}
		})
	}
}

func TestLeadSessionAuthoritativeFactsOverride(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	repo, _, dir := launchFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest = base, "digest-v1"
	tm := &team{
		dir: dir, repo: repo, base: base, job: job, sink: &memSink{repo: repo},
		inbox: map[string][]msg{}, members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead", wt: repo, start: base}
	w1 := &member{id: "api", role: "worker", wt: repo, start: base, item: "a1", deleg: 1}
	tm.members["lead"] = lead
	tm.members["api"] = w1
	tm.order = []string{"api"}
	tm.seen = map[string]string{"c1": "old decision"}

	argv := []string{"pi", "-p"}
	first := prepareMemberTest(t, tm, lead, argv...)
	memberTestTranscript(t, first.native, first.native.id)
	first.nativeFacts = tm.memberSessionFacts(t.Context(), lead, first.native)
	first.completeMemberSession("", "", nil)

	// Advance base, add a mid-run user comment, worker returned & integrated ledgers,
	// pending proposal, superseded spec, CI diagnosis, and an open reset finding.
	if _, err := privateGit(t.Context(), tm.repo, "", "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "advance base for lead facts"); err != nil {
		t.Fatal(err)
	}
	newBase := headSHA(t, tm.repo)
	tm.base = newBase
	tm.job.Base = newBase
	tm.job.Digest = "digest-v2"
	tm.job.Issue.Title = "Updated Issue Title"
	tm.job.Issue.Body = "Updated Issue Body"
	tm.spec = "new-spec-v2"
	tm.priorSpec = "old-spec-v1"
	tm.pendingProposal = &protocol.Proposal{ID: "prop-7", Digest: "digest-v2", Title: "Clarify acceptance"}
	tm.seen = map[string]string{"c1": "old decision", "c2": "user changed acceptance mid-run"}
	tm.res = map[string]*workResult{
		"api": {id: "api", base: newBase, head: newBase, summary: "implemented api endpoint", deleg: 1, item: "a1"},
	}
	tm.adopted = []workResult{
		{id: "ui", base: newBase, head: newBase, summary: "ui integrated cleanly", adopted: true, deleg: 1},
	}
	tm.lastReview = "reviewer changes: handle empty payload"
	tm.rounds = []protocol.Review{
		{
			Round: 1, Member: "lead", Decision: protocol.DecisionReset,
			Head: newBase, Base: newBase, Digest: "digest-v2",
			Message: "re-architect state machine",
			Findings: []protocol.Finding{
				{ID: "F1", Severity: protocol.SeverityReset, Status: protocol.StatusOpen, Title: "state machine split"},
			},
		},
	}
	tm.job.Handoff = &protocol.Handoff{
		Head: newBase,
		CI: &protocol.CIDiagnosis{
			Head:   newBase,
			Failed: []protocol.CIFailure{{Job: "linux-test", Cause: "exit status 1", Log: "FAIL TestFoo"}},
		},
	}

	resumed := prepareMemberTest(t, tm, lead, argv...)
	resumed.reply = true
	resumed.nativeFacts = tm.memberSessionFacts(t.Context(), lead, resumed.native)
	in := resumed.memberSessionInput("IGNORED FULL", []msg{{From: "review", Text: "formal reviewer asks lead", Group: true, Mentions: []string{"lead"}}}, "IGNORED CLEAN")

	for _, want := range []string{
		"# Authoritative facts",
		"Native session memory is working memory only",
		"Current base: " + newBase,
		"Baseline changed since the last completed turn",
		"Current base advanced",
		"Updated requirement (digest-v2): Updated Issue Title",
		"Updated spec: new-spec-v2",
		"Superseded spec (not confirmed for the current issue version): old-spec-v1",
		"Pending body proposal: Proposal prop-7 (Clarify acceptance)",
		"Latest review finding: reviewer changes: handle empty payload",
		"New review rounds recorded:",
		"Round 1 (lead, reset): re-architect state machine",
		"# Design resets",
		"F1 (reset): state machine split",
		"Live worker roster:",
		"api: worker [returned, awaiting integration, item a1, round 1]",
		"Returned work awaiting integration:",
		"implemented api endpoint",
		"Integrated work on the current base:",
		"ui integrated cleanly",
		"User comment c2 (new or edited): user changed acceptance mid-run",
		"Hosted CI diagnosis for candidate " + newBase,
		"linux-test: exit status 1",
		"FAIL TestFoo",
		"This turn is for discussion only. Use cv_talk to answer.",
		"[group all @lead]",
		"formal reviewer asks lead",
	} {
		if !strings.Contains(in, want) {
			t.Errorf("resumed lead authoritative facts missing %q:\n%s", want, in)
		}
	}
	if strings.Contains(in, "old decision") {
		t.Errorf("unchanged comment should not be repeated in delta:\n%s", in)
	}
}

func TestLeadSessionPointerHandoffRotation(t *testing.T) {
	for _, scenario := range []string{"stdout", "error"} {
		t.Run(scenario, func(t *testing.T) {
			useSandboxStandinIfNestedDenied(t)
			repo, bin, dir := launchFixture(t)
			t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
			const secret = "lead_handoff_secret_token_999"
			t.Setenv("OPENAI_API_KEY", secret)

			exe := filepath.Join(bin, "pi")
			handoffAction := `echo "delegation plan: api owns parser; checked docs/spec.md:12"`
			if scenario == "error" {
				handoffAction = `printf '%s\nlead handoff refused\n' "$OPENAI_API_KEY" >&2; exit 9`
			}
			script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift ;;
  esac
  shift
done
test -n "$sid" || exit 41
file="$PI_CODING_AGENT_DIR/$sid.jsonl"
input=$(cat)
case "$input" in
  *'read-only session rotation handoff for the Lead'*)
    test -s "$file" || exit 42
    case "$input" in
      *'Record coordination and reasoning pointers only'*) ;;
      *) exit 44 ;;
    esac
    %s
    ;;
  *'first lead wake'*)
    printf '{"type":"session","id":"%%s"}\n' "$sid" >> "$file"
    printf '%%s\n' '{"type":"model_change","provider":"test","modelId":"test-model","contextWindow":100}' '{"type":"message","message":{"role":"assistant","provider":"test","model":"test-model","usage":{"input":10,"cacheRead":50}}}' >> "$file"
    echo 'first lead turn done'
    ;;
  *'second lead wake'*)
    printf '{"type":"session","id":"%%s"}\n' "$sid" >> "$file"
    echo 'second lead turn done'
    ;;
  *) exit 43 ;;
esac
`, handoffAction)
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}

			base := headSHA(t, repo)
			lead := &member{id: "lead", role: "lead", wt: repo, start: base, argv: []string{exe, "-p"}}
			sink := &memSink{repo: repo}
			journal := &launchRecorder{}
			job := baseJob(repo)
			job.Base, job.Digest = base, "lead-digest-1"
			tm := &team{
				dir: dir, repo: repo, base: base, job: job, sink: sink, launch: journal, session: "lead-handoff-test",
				inbox: map[string][]msg{}, members: map[string]*member{"lead": lead},
			}

			if _, err := tm.call(t.Context(), lead, nil, "first lead wake", "", true); err != nil {
				t.Fatalf("first lead wake: %v", err)
			}
			if lead.nativeSession == nil || lead.nativeSession.number != 1 || !strings.Contains(lead.nativeSession.pendingRotate, "60/100") {
				t.Fatalf("expected 60%% pendingRotate on lead g1: %+v", lead.nativeSession)
			}

			// Mutate authoritative state before the second wake to confirm the
			// fresh bootstrap places current facts above any handoff pointer note.
			if _, err := privateGit(t.Context(), repo, "", "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "lead baseline advance"); err != nil {
				t.Fatal(err)
			}
			newBase := headSHA(t, repo)
			tm.base, tm.job.Base, tm.job.Digest = newBase, newBase, "lead-digest-2"
			tm.job.Feedback = "fresh human direction after rotation"

			if _, err := tm.call(t.Context(), lead, nil, "second lead wake", "", true); err != nil {
				t.Fatalf("second lead wake: %v\n%s", err, eventTail(t, sink, 20))
			}

			launches := journal.forMember("lead")
			if len(launches) != 3 {
				t.Fatalf("expected 3 lead launches (g1, handoff, g2), got %d", len(launches))
			}
			if launches[0].NativeSource != launches[1].NativeSource || launches[2].NativeSource == launches[1].NativeSource {
				t.Fatalf("expected handoff on g1 and fresh g2 dir: %+v", launches)
			}
			if lead.nativeSession == nil || lead.nativeSession.number != 2 || !lead.nativeSession.established || lead.nativeHandoff != nil {
				t.Fatalf("lead did not cleanly establish g2: %+v handoff=%+v", lead.nativeSession, lead.nativeHandoff)
			}

			// Ensure no handoff file leaked into the Git worktree.
			if _, err := os.Stat(filepath.Join(repo, "handoff")); !os.IsNotExist(err) {
				t.Fatalf("handoff must never be written into Git worktree: %v", err)
			}

			input := launches[2].Input
			if !strings.HasPrefix(input, "# Authoritative facts") || !strings.Contains(input, "# Role") || !strings.Contains(input, "Current base: "+newBase) || !strings.Contains(input, "fresh human direction after rotation") {
				t.Fatalf("g2 bootstrap missing authoritative facts:\n%s", input)
			}
			pointerIdx := strings.Index(input, "# Handoff pointer note (non-authoritative)")
			if scenario == "stdout" {
				if pointerIdx < 0 {
					t.Fatalf("g2 bootstrap missing handoff pointer section:\n%s", input)
				}
				if factsIdx := strings.Index(input, "fresh human direction after rotation"); factsIdx > pointerIdx {
					t.Fatalf("authoritative facts must precede handoff pointer note:\n%s", input)
				}
				if !strings.Contains(input[pointerIdx:], "delegation plan: api owns parser; checked docs/spec.md:12") {
					t.Fatalf("handoff pointer content missing:\n%s", input[pointerIdx:])
				}
			} else {
				if pointerIdx >= 0 {
					t.Fatalf("failed handoff must not inject pointer section:\n%s", input)
				}
				notes := eventTail(t, sink, 20)
				if !strings.Contains(notes, "Lead native session g1") || !strings.Contains(notes, "lead handoff refused") {
					t.Fatalf("expected bounded lead handoff diagnostic note:\n%s", notes)
				}
				if strings.Contains(notes, secret) {
					t.Fatalf("secret leaked into diagnostic note:\n%s", notes)
				}
			}
		})
	}
}

func TestLeadSessionForcedRebuildBoundaries(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	t.Run("cv_reset_invalidates_lead", func(t *testing.T) {
		tm, sink, _ := journalTeam(t)
		lead := &member{id: "lead", role: "lead", wt: tm.repo, start: tm.base}
		tm.members["lead"] = lead
		argv := []string{"pi", "-p"}

		first := prepareMemberTest(t, tm, lead, argv...)
		memberTestTranscript(t, first.native, first.native.id)
		first.completeMemberSession("", "", nil)
		if lead.nativeSession == nil || lead.nativeSession.number != 1 {
			t.Fatalf("expected established lead g1: %+v", lead.nativeSession)
		}

		rec := protocol.Review{
			Round: 1, Member: "lead", Decision: protocol.DecisionReset,
			Head: tm.base, Base: tm.job.Base, Digest: tm.job.Digest,
			Message: "redesign boundary",
			Findings: []protocol.Finding{
				{ID: "F1", Severity: protocol.SeverityReset, Status: protocol.StatusOpen, Title: "split layers"},
			},
		}
		if err := tm.recordReset(t.Context(), operation{Summary: "redesign boundary", recorded: &rec}); err != nil {
			t.Fatalf("recordReset: %v", err)
		}
		if lead.nativeSession != nil || lead.nativeEpoch != 1 {
			t.Fatalf("recordReset must invalidate lead native session: session=%+v epoch=%d", lead.nativeSession, lead.nativeEpoch)
		}
		second := prepareMemberTest(t, tm, lead, argv...)
		if second.native.number != 2 || second.native.established {
			t.Fatalf("expected fresh lead g2 after cv_reset: %+v", second.native)
		}
		if !strings.Contains(eventTail(t, sink, 20), "context_rotation lead lead->: design reset") {
			t.Fatalf("expected context_rotation for lead on design reset:\n%s", eventTail(t, sink, 20))
		}
	})

	t.Run("delivery_review_return_invalidates_lead", func(t *testing.T) {
		tm, sink, _ := journalTeam(t)
		lead := &member{id: "lead", role: "lead", wt: tm.repo, start: tm.base}
		tm.members["lead"] = lead
		argv := []string{"pi", "-p"}

		first := prepareMemberTest(t, tm, lead, argv...)
		memberTestTranscript(t, first.native, first.native.id)
		first.completeMemberSession("", "", nil)

		// No approving round recorded -> decideDelivery blocks delivery and returns control to Lead.
		_, done, err := tm.decideDelivery(t.Context(), tm.repo, tm.base)
		if err != nil || done {
			t.Fatalf("expected blocked delivery return: done=%v err=%v", done, err)
		}
		if lead.nativeSession != nil || lead.nativeEpoch != 1 {
			t.Fatalf("delivery review return must invalidate lead native session: session=%+v epoch=%d", lead.nativeSession, lead.nativeEpoch)
		}
		second := prepareMemberTest(t, tm, lead, argv...)
		if second.native.number != 2 || second.native.established {
			t.Fatalf("expected fresh lead g2 after delivery review return: %+v", second.native)
		}
		if !strings.Contains(eventTail(t, sink, 20), "context_rotation lead lead->: delivery review returned") {
			t.Fatalf("expected context_rotation for lead on delivery review return:\n%s", eventTail(t, sink, 20))
		}
	})

	t.Run("failover_and_missing_state_rebuild_lead", func(t *testing.T) {
		tm, sink, _ := journalTeam(t)
		lead := &member{id: "lead", role: "lead", wt: tm.repo, start: tm.base}
		tm.members["lead"] = lead

		g1 := prepareMemberTest(t, tm, lead, "pi", "-p")
		file := memberTestTranscript(t, g1.native, g1.native.id)
		g1.completeMemberSession("", "", nil)

		// Delete state file -> forces rebuild to g2 with diagnostic note.
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		g2 := prepareMemberTest(t, tm, lead, "pi", "-p")
		if g2.native.number != 2 || g2.native.established {
			t.Fatalf("missing state file must rebuild lead to g2: %+v", g2.native)
		}
		if !strings.Contains(eventTail(t, sink, 20), "Lead native session g1 (pi): native state file is missing; rebuilding") {
			t.Fatalf("missing lead rebuild note:\n%s", eventTail(t, sink, 20))
		}
		memberTestTranscript(t, g2.native, g2.native.id)
		g2.completeMemberSession("", "", nil)

		// Failover to Claude CLI -> forces rebuild to g3.
		g3 := prepareMemberTest(t, tm, lead, "claude", "-p")
		if g3.native.number != 3 || g3.native.cli != nativeCLIClaude || g3.native.established {
			t.Fatalf("CLI failover must rebuild lead to g3: %+v", g3.native)
		}
	})
}

func TestLeadSessionFailureRecoveryPreservesInbox(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	const secret = "lead_corrupt_secret_value_777"
	t.Setenv("OPENAI_API_KEY", secret)

	exe := filepath.Join(bin, "pi")
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) sid=$2; shift ;;
  esac
  shift
done
file="$PI_CODING_AGENT_DIR/$sid.jsonl"
cat >/dev/null
if [ -s "$file" ]; then
  printf '%s\ncorrupt session file on resume\n' "$OPENAI_API_KEY" >&2
  exit 1
fi
printf '{"type":"session","id":"%s"}\n' "$sid" >> "$file"
echo "established"
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	base := headSHA(t, repo)
	lead := &member{id: "lead", role: "lead", wt: repo, start: base, argv: []string{exe, "-p"}}
	sink := &memSink{repo: repo}
	journal := &launchRecorder{}
	job := baseJob(repo)
	job.Base, job.Digest = base, "digest-1"
	tm := &team{
		dir: dir, repo: repo, base: base, job: job, sink: sink, launch: journal, session: "lead-recover-test",
		inbox: map[string][]msg{}, members: map[string]*member{"lead": lead},
	}

	// Turn 1: establish g1.
	if _, err := tm.call(t.Context(), lead, nil, "", "", false); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if lead.nativeSession == nil || lead.nativeSession.number != 1 || !lead.nativeSession.established {
		t.Fatalf("expected established lead g1: %+v", lead.nativeSession)
	}
	// Drain any post-turn system notice before Turn 2 (matching the Lead loop).
	_ = tm.drain("lead")

	// Turn 2: corrupt native session error -> fails, preserves unconfirmed user & teammate messages in order.
	pending := []msg{
		{From: "user", Text: "first human requirement"},
		{From: "api", Text: "second teammate update"},
	}
	if _, err := tm.call(t.Context(), lead, pending, "", "", false); err == nil {
		t.Fatal("expected turn 2 to fail on corrupt session")
	}
	if !lead.nativeSession.rebuild {
		t.Fatalf("corrupt session error must mark lead g1 for rebuild: %+v", lead.nativeSession)
	}
	replayed := tm.drain("lead")
	if len(replayed) != 2 || replayed[0].From != "user" || replayed[0].Text != "first human requirement" ||
		replayed[1].From != "api" || replayed[1].Text != "second teammate update" {
		t.Fatalf("unconfirmed lead inbox not preserved in order: %+v", replayed)
	}
	notes := eventTail(t, sink, 20)
	if !strings.Contains(notes, "Lead native session g1 (pi): resume failed; rebuilding on the next turn") {
		t.Fatalf("missing bounded lead recovery note:\n%s", notes)
	}
	if strings.Contains(notes, secret) {
		t.Fatalf("secret leaked in recovery note:\n%s", notes)
	}

	// Turn 3: rebuilds cleanly to g2 with full bootstrap and delivers preserved messages in order.
	if _, err := tm.call(t.Context(), lead, replayed, "", "", false); err != nil {
		t.Fatalf("turn 3 recovery: %v", err)
	}
	if lead.nativeSession == nil || lead.nativeSession.number != 2 || !lead.nativeSession.established {
		t.Fatalf("expected established lead g2 after recovery: %+v", lead.nativeSession)
	}
	launches := journal.forMember("lead")
	if len(launches) != 3 {
		t.Fatalf("expected 3 lead launches, got %d", len(launches))
	}
	in3 := launches[2].Input
	uIdx := strings.Index(in3, "first human requirement")
	aIdx := strings.Index(in3, "second teammate update")
	if !strings.Contains(in3, "# Role") || uIdx < 0 || aIdx < 0 || uIdx >= aIdx {
		t.Fatalf("turn 3 recovery must use full bootstrap and preserve message order:\n%s", in3)
	}
}

func TestLeadSessionReviewerAndIdleBoardIsolation(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	tm, _, dir := journalTeam(t)
	lead := &member{id: "lead", role: "lead", wt: tm.repo, start: tm.base}
	tm.members["lead"] = lead
	argv := []string{"pi", "-p"}

	// Establish Lead native session g1.
	g1 := prepareMemberTest(t, tm, lead, argv...)
	memberTestTranscript(t, g1.native, g1.native.id)
	g1.completeMemberSession("", "", nil)
	if lead.nativeSession == nil || !lead.nativeSession.established {
		t.Fatalf("expected established lead native session: %+v", lead.nativeSession)
	}

	// Formal Reviewer, reviewReply (Lead & Reviewer), and idleBoard (Lead & Worker)
	// must all remain strictly ephemeral/isolated and never touch Lead's native session.
	for _, sc := range []struct {
		id, role    string
		idle, reply bool
	}{
		{id: "review", role: "reviewer"},
		{id: "review", role: "reviewer", reply: true},
		{id: "lead", role: "lead", idle: true},
		{id: "lead", role: "lead", reply: true},
		{id: "api", role: "worker", idle: true},
	} {
		visitor := &member{id: sc.id, role: sc.role, nativeSession: lead.nativeSession}
		s := &toolSession{team: tm, me: visitor, ctx: t.Context(), idleBoard: sc.idle, reviewReply: sc.reply}
		if g, err := s.prepareMemberSession(argv, dir); g != nil || err != nil || visitor.nativeSession != lead.nativeSession {
			t.Fatalf("isolation %+v unexpectedly used native session: g=%v err=%v", sc, g, err)
		}
	}
}
