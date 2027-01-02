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
	"encoding/json"
	"fmt"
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

			span := tm.startLaunch(m, argv, 1, "in", "", launchSwitch{}, launchSelection{})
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
// (`codex exec --sandbox runner -m gpt-6.2-sol -`). That shape maps to the
// production App Server duplex path (#740), so the CLI processes are
// controlled local fixtures speaking the app-server JSON-RPC protocol: they
// record their argv, write a rollout session file under the private
// CODEX_HOME the launch configured, answer thread/start and thread/resume,
// and emit their scripted ephemeral MCP action on turn/start (the same
// endpoint channel the production `-c mcp_servers.clickvibe.*` injection
// carries). The argv parsing, the launch span, the durable journal record
// and the role wiring are all the original production paths. Every role's
// journal launch record must name cli=codex, model=gpt-6.2-sol, and the
// default reviewer keeps its reserved "review" identity. The default
// durable journal records the launches: the assertions read the actual
// persisted JournalKind summaries the run published, the same records
// production archives.
func TestLaunchJournalCodexShortModelPerRole(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	// Resolve the real executable path even when TMPDIR uses /var.
	bin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	lead := codexAppFixture(t, filepath.Join(bin, "lead"), "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"write codex model evidence"}],"spec":"add a file"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := codexAppFixture(t, filepath.Join(bin, "dev"), "echo hello > feature.txt\n", []string{
		`{"name":"cv_done","arguments":{"summary":"delivered the codex model evidence"}}`,
	})
	reviewer := codexAppFixture(t, filepath.Join(bin, "review"), "", []string{
		`{"name":"cv_approve","arguments":{"summary":"looks good"}}`,
	})
	argvTail := []string{"exec", "--sandbox", "runner", "-m", "gpt-6.2-sol", "-"}
	lead = append(lead, argvTail...)
	worker = append(worker, argvTail...)
	reviewer = append(reviewer, argvTail...)
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 60}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "job-digest-codex-m"
	j.Branch = "clickvibe/codex-short-model"
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v status=%+v", err, res)
	}
	want := map[string]string{"lead": "lead", "dev": "worker", "review": "reviewer"}
	got := map[string]int{"lead": 0, "dev": 0, "review": 0}
	sums, _ := journalKinds(&sink.memSink)
	for i, e := range sums {
		var js p.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("summary %d: %v", i, err)
		}
		if js.Kind != "" {
			continue // shared evidence summary, not an actual CLI launch record
		}
		role, ok := want[js.Member]
		if !ok {
			t.Fatalf("summary %d names unexpected member %q", i, js.Member)
		}
		got[js.Member]++
		n := got[js.Member]
		if js.CLI != "codex" {
			t.Fatalf("%s launch %d CLI = %q, want codex", js.Member, n, js.CLI)
		}
		if js.Model != "gpt-6.2-sol" {
			t.Fatalf("%s launch %d Model = %q, want gpt-6.2-sol", js.Member, n, js.Model)
		}
		if js.Role != role {
			t.Fatalf("%s launch %d Role = %q, want %s", js.Member, n, js.Role, role)
		}
		if js.Launch != n || js.Attempt != 1 {
			t.Fatalf("%s launch %d identity launch=%d attempt=%d: launches must be 1-based, first attempt", js.Member, n, js.Launch, js.Attempt)
		}
		if js.Outcome != LaunchOK || js.Cause != "" {
			t.Fatalf("%s launch %d outcome=%s cause=%q", js.Member, n, js.Outcome, js.Cause)
		}
	}
	for id, n := range got {
		if n < 1 {
			t.Fatalf("%s must have journaled launches", id)
		}
	}
}

// codexAppFixture builds a Codex App Server stand-in named codex under
// bin: on each invocation it records its effective argv, extracts the
// ephemeral MCP endpoint from the production `-c mcp_servers.clickvibe.url=`
// injection, and speaks the JSON-RPC duplex the mapped launch drives —
// initialize, thread/start (writing a rollout file into the private
// CODEX_HOME), turn/start (where it makes the scripted MCP call and emits
// one agentMessage plus the completed notification) and thread/resume for
// the follow-up launches of an established session. The optional pre lines
// run on the worktree before the scripted action, so a worker stand-in can
// make a real edit.
func codexAppFixture(t *testing.T, bin, pre string, lines []string) []string {
	t.Helper()
	sub := filepath.Join(bin, "codex-fixture")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(sub, "lines")
	if err := os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n"
printf '%%s\n' "$0" > "$d.argv-$n"
for a in "$@"; do printf '%%s\n' "$a"; done >> "$d.argv-$n"
url=""
for a in "$@"; do
  case "$a" in
    mcp_servers.clickvibe.url=*) u=${a#mcp_servers.clickvibe.url=}; url=$(printf '%%s' "$u" | tr -d '"') ;;
  esac
done
[ -n "$url" ] || exit 42
[ -n "$CODEX_HOME" ] || exit 41
file="$CODEX_HOME/sessions/2026/rollout-codex-m.jsonl"
thread="thread-codex-m"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialized"'*) : ;;
    *'"method":"initialize"'*)
      printf '{"id":1,"result":{}}\n' ;;
    *'"method":"thread/resume"'*)
      printf '{"id":2,"result":{"thread":{"id":"%%s"}}}\n' "$thread" ;;
    *'"method":"thread/start"'*)
      mkdir -p "$(dirname "$file")"
      printf '{"type":"session_meta","payload":{"id":"%%s"}}\n' "$thread" > "$file"
      printf '{"id":2,"result":{"thread":{"id":"%%s"}}}\n' "$thread" ;;
    *'"method":"turn/start"'*)
%s
      params=$(sed -n "${n}p" %q)
      if [ -n "$params" ]; then
        curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$url" >/dev/null || exit 23
      fi
      printf '{"id":3,"result":{"turn":{"id":"turn-1"}}}\n'
      printf '{"method":"item/completed","params":{"threadId":"%%s","turnId":"turn-1","item":{"id":"i1","type":"agentMessage","text":"Completed the tool request"}}}\n' "$thread"
      printf '{"method":"turn/completed","params":{"threadId":"%%s","turn":{"id":"turn-1","status":"completed"}}}\n' "$thread"
      echo "native turn $n from codex" >> "$file" ;;
  esac
done
`, data, pre, data)
	script := filepath.Join(sub, "codex")
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}
