package audit

// Regression coverage for review findings F8 and F9 on the audit outbound
// boundary (issue #224): credential values behind quoted JSON keys and inside
// JSON-escaped values, and overlapping private transcripts (a reply quoted
// inside a longer steering entry, multiline re-flow, adjacent repeats, short
// token boundaries). Cases run the real dispatcher → SQLite → POST queue for
// headline/summary/details, plus the sibling outlets — HITL prompt
// substitute, reconcile cause, publisher failure warning — which must drop
// every secret and ambiguous fragment while keeping their safe cause text.

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// dispatchReviewBody queues one review verdict carrying payload in the
// headline, summary, and findings through the real dispatcher and its
// durable SQLite queue, and returns the single captured POST body.
func dispatchReviewBody(t *testing.T, mutate func(*store.Task) error, payload string) string {
	t.Helper()
	ctx, db, task := fixture(t, mutate)
	host := &recordingGitHub{}
	d := NewDispatcher(ctx, &Publisher{Store: db, GitHub: host}, 0)
	d.Review(ctx, testRepoConfig(false), task, 1, 778,
		merge.PullRequest{Number: 7, HeadSHA: "abcdef0123456789"},
		&review.Verdict{Decision: review.Wait,
			DecisionBrief: payload, Summary: payload, Findings: []string{payload}})
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if host.tries() != 1 || host.posts() != 1 {
		t.Fatalf("expected exactly one captured POST, got tries=%d posts=%d", host.tries(), host.posts())
	}
	return host.bodies[0]
}

// TestRedactionBoundaryQueueBodyPrivacy walks the production queue for the
// F8 credential shapes and the F9 overlap shapes: no secret or private
// fragment may reach the POST, while neighboring nonsecret text and
// repo-relative references stay readable.
func TestRedactionBoundaryQueueBodyPrivacy(t *testing.T) {
	overlapMutate := func(task *store.Task) error {
		task.ReplyText = "the private task instruction"
		task.Steering = []string{"the private task instruction has a synthetic extension"}
		return nil
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*store.Task) error
		payload string
		banned  []string
		want    []string
	}{
		{
			name:    "quoted JSON key",
			payload: `configuration excerpt {"password":"syntheticCredentialOnlyForTest"}`,
			banned:  []string{"syntheticCredentialOnlyForTest"},
			want:    []string{`configuration excerpt {"password":[REDACTED]}`},
		},
		{
			name:    "JSON escaped quotes and backslashes in value",
			payload: `config dump {"password":"head \"hq1\" mid \\ tail tq1"}`,
			banned:  []string{"hq1", "tq1", `head \`, `mid \`},
			want:    []string{`{"password":[REDACTED]}`},
		},
		{
			name:    "nested JSON field keeps public sibling",
			payload: `{"svc":{"outer":"public note kept","api_key":"synthNestedKey99"}}`,
			banned:  []string{"synthNestedKey99"},
			want:    []string{`{"svc":{"outer":"public note kept","api_key":[REDACTED]}}`},
		},
		{
			name:    "URL userinfo and token",
			payload: "clone https://deploy:synthUrlPass7@host.example/x.git and ghp_synthTokValue22 ready",
			banned:  []string{"synthUrlPass7", "synthTokValue22"},
			want:    []string{"https://[REDACTED]&#64;host.example/x.git"},
		},
		{
			name: "self-overlapping copies of one transcript",
			mutate: func(task *store.Task) error {
				task.Steering = []string{"red blue red"}
				return nil
			},
			payload: "red blue red blue red",
			banned:  []string{"blue", "red blue"},
			want:    []string{"[REDACTED]"},
		},
		{
			name:    "crafted marker-prefixed credential value",
			payload: "leak probe token=[REDACTEDsecretSuffix end",
			banned:  []string{"secretSuffix", "[REDACTEDsecretSuffix"},
			want:    []string{"token=[REDACTED] end"},
		},
		{
			name:    "exact placeholder value is idempotent",
			payload: "retry after token=[REDACTED] rotation",
			want:    []string{"retry after token=[REDACTED] rotation"},
		},
		{
			// The exact-marker skip must check the lexical terminator behind
			// the bracket: a placeholder fronting glued credential material is
			// a live value, not an idempotent one.
			name:    "exact placeholder fronts live suffix",
			payload: "leak probe token=[REDACTED]secretSuffix end",
			banned:  []string{"secretSuffix"},
			want:    []string{"token=[REDACTED] end"},
		},
		{
			// Pipeline-reachable doubled-bracket shape: the PAT rule truncates
			// at ']' and the key/value rule must consume the continuation.
			name:    "live value truncated by bracket consumes continuation",
			payload: "leak probe password=github_pat_X]secretTail end",
			banned:  []string{"secretTail"},
			want:    []string{"password=[REDACTED] end"},
		},
		{
			name:    "adjacent public text after placeholder preserved",
			payload: "token=[REDACTED], rotation done and token=[REDACTED] fine",
			want:    []string{"token=[REDACTED], rotation done", "token=[REDACTED] fine"},
		},
		{
			// Complete quoted JSON credentials are consumed before the bearer
			// rule mutates inside the string, so the whole value disappears.
			name:    "quoted JSON credential with bearer inside consumed whole",
			payload: `{"secret":"rotate bearer synthAuthVal77 now","pub":"keep"}`,
			banned:  []string{"synthAuthVal77"},
			want:    []string{"secret\":[REDACTED],\"pub\":\"keep\""},
		},
		{
			name:    "quoted JSON credential with PAT inside consumed whole",
			payload: `{"secret":"keep github_pat_synthPatVal88 tail","pub":"keep"}`,
			banned:  []string{"synthPatVal88"},
			want:    []string{"secret\":[REDACTED],\"pub\":\"keep\""},
		},
		{
			name:    "unicode separator between key and value",
			payload: "password\u2003:\u2003synthUnicodeValue88 end",
			banned:  []string{"synthUnicodeValue88"},
			want:    []string{"password\u2003:\u2003[REDACTED] end"},
		},
		{
			name:    "reply inside longer steering entry",
			mutate:  overlapMutate,
			payload: "the private task instruction has a synthetic extension",
			banned:  []string{"has a synthetic extension", "the private task instruction"},
			want:    []string{"[REDACTED]"},
		},
		{
			name: "multiline steering quoted back reflowed",
			mutate: func(task *store.Task) error {
				task.Steering = []string{"private multiline opener stays hidden\nprivate multiline closer stays hidden"}
				return nil
			},
			payload: "quoted: private multiline opener stays hidden private multiline closer stays hidden endnote",
			banned:  []string{"multiline opener", "multiline closer"},
			want:    []string{"quoted: [REDACTED] endnote"},
		},
		{
			name: "adjacent repeated private value",
			mutate: func(task *store.Task) error {
				task.ReplyText = "syntheticadjacentvalue1"
				return nil
			},
			payload: "gate outcome: syntheticadjacentvalue1 syntheticadjacentvalue1 syntheticadjacentvalue1 syntheticadjacentvalue1 done",
			banned:  []string{"syntheticadjacentvalue1"},
			want:    []string{"gate outcome:", "done"},
		},
		{
			name: "short value at token boundaries",
			mutate: func(task *store.Task) error {
				task.ReplyText = "synthshort"
				return nil
			},
			payload: "x synthshort synthshort y keep",
			banned:  []string{"synthshort"},
			want:    []string{"keep"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := dispatchReviewBody(t, tc.mutate, tc.payload)
			for _, banned := range tc.banned {
				if strings.Contains(body, banned) {
					t.Fatalf("POST body leaked %q:\n%s", banned, body)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Fatalf("POST body missing %q:\n%s", want, body)
				}
			}
		})
	}
}

// TestRedactionBoundarySiblingOutlets covers the non-review outbound
// boundaries for the same shapes: the HITL prompt substitute, the reconcile
// cause POST, and the publisher failure warning — secrets and overlapping
// transcripts gone, safe cause text still present.
func TestRedactionBoundarySiblingOutlets(t *testing.T) {
	const reply = "outer private context slice"
	steering := []string{"outer private context slice inner steering tail"}

	// HITL prompt substitute: JSON-escaped credential value and an
	// overlapping reply/steering quote both fail to publish.
	prompt := SanitizePrompt(`prompt config {"password":"synthPromptEscaped \"pe1\" done"}`, reply, steering)
	if strings.Contains(prompt, "pe1") || strings.Contains(prompt, "synthPromptEscaped") {
		t.Fatalf("HITL prompt leaked an escaped JSON credential: %q", prompt)
	}
	if !strings.Contains(prompt, `"password":[REDACTED]`) {
		t.Fatalf("HITL prompt lost the redacted JSON credential: %q", prompt)
	}
	prompt = SanitizePrompt("reviewer pasted: "+steering[0], reply, steering)
	if strings.Contains(prompt, "outer private context") || strings.Contains(prompt, "inner steering tail") {
		t.Fatalf("HITL prompt leaked an overlapping transcript: %q", prompt)
	}
	if prompt != "reviewer pasted: [REDACTED]" {
		t.Fatalf("overlapping transcript did not collapse to one placeholder: %q", prompt)
	}
	// Ambiguous sensitive fragment (unterminated quoted value) fails closed.
	if got := SanitizePrompt(`{"password":"unterminated value`, reply, steering); got != withheldText {
		t.Fatalf("ambiguous credential fragment must fail closed: %q", got)
	}
	// Double sanitization over an already-redacted cause is idempotent: the
	// exact placeholder survives, a marker-prefixed live value does not.
	if got := SanitizePrompt(`cause: {"password":[REDACTED]} ok`, reply, steering); got != `cause: {"password":[REDACTED]} ok` {
		t.Fatalf("double sanitization must leave the exact placeholder intact: %q", got)
	}
	if got := SanitizePrompt(`cause: token=[REDACTEDsuffix ok`, reply, steering); strings.Contains(got, "suffix") {
		t.Fatalf("marker-prefixed value was skipped instead of redacted: %q", got)
	}
	// The closed-bracket variant: the exact placeholder fronts a live suffix,
	// which must go while the placeholder and safe tail stay.
	if got := SanitizePrompt("cause: token=[REDACTED]secretSuffix ok", reply, steering); strings.Contains(got, "secretSuffix") || got != "cause: token=[REDACTED] ok" {
		t.Fatalf("placeholder-fronted suffix was skipped instead of redacted: %q", got)
	}
	// Adjacent public text behind a lexically terminated placeholder stays.
	if got := SanitizePrompt("cause: token=[REDACTED], rotation done", reply, steering); got != "cause: token=[REDACTED], rotation done" {
		t.Fatalf("adjacent public text after the placeholder must stay: %q", got)
	}
	// An embedded JSON credential already reduced to the placeholder stays
	// byte-identical under re-quoting.
	if got := SanitizePrompt(`dump {"password":[REDACTED],"pub":"keep"}`, reply, steering); got != `dump {"password":[REDACTED],"pub":"keep"}` {
		t.Fatalf("embedded JSON placeholder must stay idempotent: %q", got)
	}

	// Reconcile cause and publisher failure warning share one fixture task
	// whose envelope carries the overlapping transcript.
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = reply
		task.Steering = steering
		return nil
	})
	recon := errors.New(`merge failed: {"password":"synthReconValue33"} after outer private context slice inner steering tail`)
	paused := openReconcileAttention(t, db, ctx, task, "apply failed quoting")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", recon)
	if host.posts() != 1 {
		t.Fatalf("reconcile posts = %d, want 1", host.posts())
	}
	body := host.bodies[0]
	for _, banned := range []string{"synthReconValue33", "inner steering tail", "outer private context"} {
		if strings.Contains(body, banned) {
			t.Fatalf("reconcile body leaked %q:\n%s", banned, body)
		}
	}
	if !strings.Contains(body, `Cause: merge failed: {"password":[REDACTED]}`) {
		t.Fatalf("reconcile body lost the safe cause with redacted credential:\n%s", body)
	}

	warnings, setWarnings := captureWarnings(t)
	gh := &recordingGitHub{err: errors.New(`post rejected: {"password":"synthWarnValue44"} (status 502)`)}
	wp := &Publisher{Store: db, GitHub: gh}
	setWarnings(wp)
	wp.Review(ctx, testRepoConfig(false), task, 1, 779,
		merge.PullRequest{Number: 7, HeadSHA: "abcdef0123456789"},
		&review.Verdict{Decision: review.Wait})
	if gh.tries() != 1 || gh.posts() != 0 {
		t.Fatalf("tries = %d, posts = %d, want one failed attempt", gh.tries(), gh.posts())
	}
	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %v, want one line", lines)
	}
	line := lines[0]
	if strings.Contains(line, "synthWarnValue44") {
		t.Fatalf("warning leaked the JSON credential: %q", line)
	}
	if !strings.Contains(line, `[REDACTED]`) || !strings.Contains(line, "post rejected") || !strings.Contains(line, "status 502") {
		t.Fatalf("warning lost the safe cause beside the redaction: %q", line)
	}
}
