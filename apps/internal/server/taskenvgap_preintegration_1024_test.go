package server

// Pre-integration follow-ups for Issue #1024:
//   - a decision that already ended the ordinary lease round blocks its
//     leftover live lease from writing development progress or any other
//     claim-bound business state, while a fresh lease writes normally and
//     artifact upload stays on its own evidence path;
//   - a task-scope environment report's positive Windows command
//     vocabulary is bound to the lease's authenticated poll observation:
//     an observation on a different platform refuses the report.

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestTaskEnvGapSettledLeaseProgressWriteRejected(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	pr = taskChecks(t, s, pr)
	ctx := t.Context()
	j := taskClaim(t, s, "m1", nil)
	leasePath := filepath.Join(root, "leases", j.Claim+".json")
	leaseBytes, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatalf("read live lease: %v", err)
	}
	if err := s.Finish(ctx, j.Claim, taskPreStart(j)); err != nil {
		t.Fatalf("settle pre-start gap: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.LeaseSettled == "" {
		t.Fatal("the settlement must record the ended lease marker")
	}
	// Simulate the crash window: the decision save landed, the lease file
	// survived. Restart loads that exact leftover as a live lease.
	if err := os.WriteFile(leasePath, leaseBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	s2 := restart(t, s, pr)
	if l, ok := s2.leaseSnapshot(j.Claim); !ok || l.Released {
		t.Fatalf("leftover lease must look live after restart: ok=%v lease=%+v", ok, l)
	}

	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "preintegration.txt", "old lease work\n")
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: j.Digest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	upload := progressUploadFor(t, j, meta, version, "")

	// The real progress entry must refuse the settled lease without moving
	// the ref or writing the candidate object set.
	w := serveProgressUpload(t, s2, j.Claim, upload, bundle)
	if w.Code != http.StatusConflict {
		t.Fatalf("settled lease progress upload: HTTP %d %q, want 409", w.Code, w.Body.String())
	}
	if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != "" {
		t.Fatalf("settled lease wrote progress ref %q", got)
	}

	// Every other claim-bound decision write shares the same settled-round
	// gate (they all enter through s.locked under the issue lock).
	for name, call := range map[string]func() error{
		"recordSpec": func() error { return s2.recordSpec(ctx, j.Claim, j.Digest, "late plan") },
		"proposeBody": func() error {
			return s2.proposeBody(ctx, j.Claim, p.Proposal{Title: "late", Body: "late", Digest: j.Digest})
		},
		"withdrawProposal": func() error { return s2.withdrawProposal(ctx, j.Claim, "missing") },
		"leadComment": func() error {
			return s2.leadComment(ctx, j.Claim, p.Comment{Role: "lead", Text: "late", RequestID: "late-1"})
		},
		"recordRound": func() error {
			return s2.recordRound(ctx, j.Claim, p.Review{Round: 1, Decision: "approve", Head: candidate, Base: j.Base, Digest: j.Digest})
		},
	} {
		if err := call(); !errors.Is(err, ErrStale) {
			t.Fatalf("%s from a settled lease = %v, want ErrStale", name, err)
		}
	}
	after := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if after.Spec != "" || after.Proposal != nil || len(after.Rounds) != 0 {
		t.Fatalf("a settled lease wrote business decision state: %+v", after)
	}

	// Once the settled residue expires, a fresh lease on the same issue
	// writes progress normally.
	advanceClock(t, s2, 2*time.Minute)
	j2 := taskClaim(t, s2, "m2", nil)
	if j2.Claim == "" || j2.Claim == j.Claim {
		t.Fatalf("fresh lease after settled residue: %q", j2.Claim)
	}
	w = serveProgressUpload(t, s2, j2.Claim, upload, bundle)
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("fresh lease progress upload: HTTP %d %q", w.Code, w.Body.String())
	}
	if got := progressRefVersion(t, ctx, pr, j.Issue.ID); got != version {
		t.Fatalf("fresh lease progress ref = %q, want %q", got, version)
	}
}

func TestTaskEnvGapPlatformObservationBinding(t *testing.T) {
	t.Parallel()
	linux := p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}
	windows := p.RunnerPlatform{GOOS: "windows", GOARCH: "amd64"}

	t.Run("linux observation rejects windows go.exe report", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"go.exe", "test", "./..."}})
		obs := &p.EnvObservation{Platform: linux, Tools: []p.EnvToolFact{{Tool: "go", Version: "1.22.5", Cache: "cafe"}}}
		j := taskClaim(t, s, "m1", obs)
		cand, _ := taskConfirmedGap(t, t.Context(), pr, j)
		r := f123GapResult(t, pr, j, 0, cand, "go", windows)
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil || d.Hold != "" {
			t.Fatalf("platform-mismatched report must keep model wait: hold=%q wait=%+v gap=%+v", d.Hold, d.Wait, d.EnvGap)
		}
	})

	t.Run("matching windows observation accepts go.exe", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"go.exe", "test", "./..."}})
		obs := &p.EnvObservation{Platform: windows, Tools: []p.EnvToolFact{{Tool: "go", Version: "1.22.5", Cache: "cafe"}}}
		j := taskClaim(t, s, "m1", obs)
		cand, _ := taskConfirmedGap(t, t.Context(), pr, j)
		r := f123GapResult(t, pr, j, 0, cand, "go", windows)
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil || d.EnvGap.Tool != "go" || d.EnvGap.Platform != windows.String() {
			t.Fatalf("matching windows observation must settle as env: wait=%+v gap=%+v", d.Wait, d.EnvGap)
		}
	})

	t.Run("no observation keeps report platform vocabulary", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"go.exe", "test", "./..."}})
		j := taskClaim(t, s, "m1", nil)
		cand, _ := taskConfirmedGap(t, t.Context(), pr, j)
		r := f123GapResult(t, pr, j, 0, cand, "go", windows)
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil || d.EnvGap.Tool != "go" {
			t.Fatalf("without an observation the report's platform vocabulary applies: wait=%+v gap=%+v", d.Wait, d.EnvGap)
		}
	})

	t.Run("linux observation rejects unconfirmed windows go.exe report", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"go.exe", "test", "./..."}})
		obs := &p.EnvObservation{Platform: linux, Tools: []p.EnvToolFact{{Tool: "go", Version: "1.22.5", Cache: "cafe"}}}
		j := taskClaim(t, s, "m1", obs)
		r := f123GapResult(t, pr, j, 0, "", "go", windows)
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil || d.Hold != "" {
			t.Fatalf("platform-mismatched unconfirmed report must keep model wait: hold=%q wait=%+v gap=%+v", d.Hold, d.Wait, d.EnvGap)
		}
	})
}

// TestTaskEnvGapUnconfirmedWrapperSafePause proves the safe-pause boundary
// for an unconfirmed running-check wrapper: a wrapper provable in the
// dispatched head or confirmed saved snapshot is not reused as proof of the
// current (possibly changed, unuploaded) wrapper, and a wrapper only in an
// unuploaded file proves no family at all. Both safe-pause the unconfirmed
// handoff for a human without any environment exemption or machine record;
// neither an arbitrary valid family nor a known old tree grants env standing.
func TestTaskEnvGapUnconfirmedWrapperSafePause(t *testing.T) {
	t.Parallel()
	linux := p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}
	for _, tc := range []struct {
		name   string
		tree   string // "dispatched", "progress", "unuploaded"
		tool   string
		expect string // "safe-pause" or "model"
	}{
		{"wrapper in dispatched head, empty runner head", "dispatched", "node", "safe-pause"},
		{"wrapper in confirmed saved progress, empty runner head", "progress", "node", "safe-pause"},
		{"wrapper only in unuploaded file, node report", "unuploaded", "node", "safe-pause"},
		{"wrapper only in unuploaded file, go report", "unuploaded", "go", "safe-pause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pr, _ := setup(t, false)
			pr = f123SetChecks(t, s, pr, [][]string{{"bash", "run.sh"}})
			ctx := t.Context()
			var j p.Job
			switch tc.tree {
			case "dispatched":
				base := gitTest(t, pr.Path, "rev-parse", "refs/heads/main")
				wrapper := f123CommitWithFile(t, pr.Path, base, "run.sh", "#!/bin/sh\nnode -e 'console.log(1)'\n")
				gitTest(t, pr.Path, "update-ref", "refs/heads/"+branch("opaque"), wrapper)
				j = taskClaim(t, s, "m1", nil)
				if j.Head != wrapper {
					t.Fatalf("claim must carry the dispatched wrapper head: got %q want %q", j.Head, wrapper)
				}
			case "progress":
				j = taskClaim(t, s, "m1", nil)
				wrapper := f123CommitWithFile(t, pr.Path, j.Base, "run.sh", "#!/bin/sh\nnode -e 'console.log(1)'\n")
				writeProgress(t, ctx, pr, j.Issue.ID, wrapper, j.Base, "gap-digest")
			default:
				j = taskClaim(t, s, "m1", nil)
			}
			r := f123GapResult(t, pr, j, 0, "", tc.tool, linux)
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatalf("finish: %v", err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if tc.expect == "model" {
				if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil || d.Hold != "" {
					t.Fatalf("expected model wait: hold=%q wait=%+v gap=%+v", d.Hold, d.Wait, d.EnvGap)
				}
				return
			}
			if d.Hold != "paused" || d.Wait == nil || d.Wait.Kind == "env" || d.EnvGap != nil {
				t.Fatalf("unconfirmed wrapper must safe-pause without env exemption: hold=%q wait=%+v gap=%+v", d.Hold, d.Wait, d.EnvGap)
			}
			if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
				t.Fatalf("safe pause must release the lease, got %q", key)
			}
			if !strings.Contains(d.Wait.Reason, "未能由服务端核实") || strings.Contains(d.Wait.Reason, "已核实的执行环境缺项") {
				t.Fatalf("reason must not claim a verified environment gap: %q", d.Wait.Reason)
			}
			// No machine receives it automatically, and restart preserves it.
			if got := taskTryClaim(t, s, "m2", nil); got.Claim != "" {
				t.Fatal("safe pause must not hand the issue to another machine")
			}
			advanceClock(t, s, time.Hour)
			if got := taskTryClaim(t, s, "m1", nil); got.Claim != "" {
				t.Fatal("safe pause must not auto-reclaim on the named machine")
			}
			s = restart(t, s, pr)
			if got := taskTryClaim(t, s, "m2", nil); got.Claim != "" {
				t.Fatal("safe pause must survive a restart")
			}
		})
	}
}
