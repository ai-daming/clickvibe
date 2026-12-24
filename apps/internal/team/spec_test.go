package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A plan recorded for an older issue version stays visible as superseded
// context for the Lead and the Reviewer, but it never satisfies require_spec:
// the review is refused until a fresh plan is recorded, and only that fresh
// plan is persisted and delivered.
func TestSupersededSpecKeepsContextButRequiresFreshSpec(t *testing.T) {
	t.Parallel()
	for _, digest := range []string{"digest-old", ""} {
		t.Run("digest="+digest, func(t *testing.T) {
			repo, bin, dir := serialFixture(t)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/superseded"
			j.Project.RequireSpec = true
			j.Digest = "digest-new"
			j.Spec = "plan recorded before the issue edit"
			j.SpecDigest = digest
			lead := fakeModelIn(t, bin, "lead", "", []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
				`{"name":"cv_review","arguments":{"summary":"first attempt"}}`,
				`{"name":"cv_review","arguments":{"spec":"revised plan","summary":"review with the fresh plan"}}`,
				`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
			})
			worker := fakeModelIn(t, bin, "dev", "echo change > f.txt", []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
			reviewer := fakeModelIn(t, bin, "review", `
grep -q "Spec: revised plan" "$d.in-1.md" || exit 9
grep -q "Superseded spec" "$d.in-1.md" && exit 10
grep -q "plan recorded before the issue edit" "$d.in-1.md" && exit 11`, []string{
				`{"name":"cv_approve","arguments":{"summary":"fresh plan reviewed"}}`,
			})
			sink := &memSink{repo: repo}
			r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
			if err != nil || r.Status != "ready" || r.Spec != "revised plan" {
				t.Fatalf("Run: %v %+v", err, r)
			}
			// The refused first review never reached the reviewer.
			if n, err := os.ReadFile(reviewer[0] + ".lines.n"); err == nil && strings.TrimSpace(string(n)) != "1" {
				t.Fatalf("reviewer ran more than once: %s", n)
			}
			// The lead still sees the superseded plan as context while re-deriving
			// the fresh one (turn 2 is the refused review attempt; turn 3's input is
			// rendered before its cv_review records the fresh plan).
			in1, err := os.ReadFile(lead[0] + ".lines.in-2.md")
			if err != nil {
				t.Fatalf("second lead turn missing: %v", err)
			}
			if !strings.Contains(string(in1), "The Issue body above decides acceptance") || !strings.Contains(string(in1), "plan recorded before the issue edit") {
				t.Fatalf("lead must still see the superseded plan as context: %s", in1)
			}
			if want := []string{"revised plan"}; strings.Join(sink.specs, "\n") != strings.Join(want, "\n") {
				t.Fatalf("exactly the fresh plan must be persisted: %v", sink.specs)
			}
		})
	}
}
