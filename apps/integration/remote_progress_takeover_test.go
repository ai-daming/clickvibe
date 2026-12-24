package integration

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// startPausedRemoteCandidate starts a Runner whose candidate pauses at its resume gate with a live sink.
func startPausedRemoteCandidate(f *remoteFixture, cfg node.Config, filename, content string) (remoteCandidate, <-chan error, chan struct{}, p.Sink) {
	f.t.Helper()
	sinks := make(chan p.Sink, 1)
	wake := make(chan struct{})
	cand, done := startRemoteCandidate(f, cfg, filename, content, func(ctx context.Context, s p.Sink) error {
		sinks <- s
		return waitRemoteResume(ctx, wake)
	})
	select {
	case s := <-sinks:
		return cand, done, wake, s
	case err := <-done:
		f.t.Fatalf("%s ended before pausing: %v", cfg.Name, err)
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
	}
	return remoteCandidate{}, nil, nil, nil
}

// TestRemoteProgressTakeover: after A's saved progress is taken over by B, A's stale client is revoked (node.ErrRevoked) and refs/issue/B ownership stay intact.
func TestRemoteProgressTakeover(t *testing.T) {
	for _, mode := range []string{"worker-pending", "candidate-integrated"} {
		t.Run(mode, func(t *testing.T) {
			var gate atomic.Bool
			var oldClaim atomic.Value
			var revokedBundles atomic.Int32
			f := newRemoteFixture(t, repo(t), func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					stale := gate.Load() && r.Header.Get("X-ClickVibe-Claim") == oldClaim.Load()
					if stale && r.URL.Path == execAPI+p.ExecBundlePath {
						rec := &probeRecorder{ResponseWriter: w, code: http.StatusOK}
						next.ServeHTTP(rec, r)
						// exec_git.go answers revoked or stale Git bundles with HTTP 409
						// and X-ClickVibe-Lease-Expired: "1", so count only that header.
						if rec.code == http.StatusConflict && w.Header().Get("X-ClickVibe-Lease-Expired") == "1" {
							revokedBundles.Add(1)
						}
						return
					}
					// Block only A's automatic lease-renewal ticks before the first real
					// HTTP 409 (expired-lease) bundle response; afterwards SaveProgress and
					// formal delivery must reach the real tick to confirm revocation via
					// the X-ClickVibe-Lease-Expired header.
					if stale && revokedBundles.Load() == 0 && r.URL.Path == execAPI+"tick" &&
						r.Header.Get("X-ClickVibe-Runner-ID") != "" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			issue := f.issue("interrupted progress", "hand the breakpoint to another Runner")

			a := f.runner("mac")
			aCand, aDone, aWake, aSink := startPausedRemoteCandidate(f, a, "alpha.txt", "from mac")
			oldClaim.Store(aCand.job.Claim)
			if aCand.job.Issue.ID != issue.ID {
				t.Fatalf("A claimed issue %s, want %s", aCand.job.Issue.ID, issue.ID)
			}

			meta := p.ProgressCommitMeta{Start: aCand.job.Base, Base: aCand.job.Base, Digest: aCand.job.Digest}
			switch mode {
			case "worker-pending":
				session := p.RunSession(aCand.job.Claim)
				if err := aSink.Log(f.ctx, p.Event{ID: "assign-worker", Kind: "assign", Agent: "lead", Role: "lead",
					To: "worker", Session: session, Delegation: 1}); err != nil {
					t.Fatal(err)
				}
				meta.Workers = []p.ProgressWorker{{Session: session, Member: "worker", Delegation: 1,
					Start: aCand.job.Base, Head: aCand.result.Head}}
			case "candidate-integrated":
				meta.Candidate = aCand.result.Head
			}
			saver := aSink.(p.ProgressSaver)
			ref := devProgressIssueRef(t, issue.ID)
			if err := saver.SaveProgress(f.ctx, aCand.job.LocalRepo, meta, ""); err != nil {
				t.Fatal(err)
			}
			version := git(t, f.project.Path, "rev-parse", ref)
			if saved := devProgressMeta(t, f.project, version); !reflect.DeepEqual(saved, meta) {
				t.Fatalf("saved progress = %+v, want %+v", saved, meta)
			}

			// A goes offline: stop its lease renewals and expire the lease.
			gate.Store(true)
			f.expire(aCand.job)

			b := f.runner("ubuntu")
			bCand, _, _, bSink := startPausedRemoteCandidate(f, b, "beta.txt", "from ubuntu")

			if bCand.job.Issue.ID != issue.ID {
				t.Fatalf("B claimed issue %s, want %s", bCand.job.Issue.ID, issue.ID)
			}
			if bCand.job.Claim == aCand.job.Claim {
				t.Fatal("B reused A's revoked claim")
			}
			assertJobProgress(t, bCand.job, ref, version, meta)
			if bCand.job.Base != aCand.job.Base {
				t.Fatalf("B base %s, want A base %s", bCand.job.Base, aCand.job.Base)
			}
			bSaver := bSink.(p.ProgressSaver)
			gotMeta, gotVersion, err := bSaver.LoadProgress(f.ctx, bCand.job.LocalRepo)
			if err != nil {
				t.Fatal(err)
			}
			wantResume := aCand.job.Base
			if mode == "candidate-integrated" {
				wantResume = aCand.result.Head
			}
			if gotVersion != version || gotMeta.ResumeHead() != wantResume || !reflect.DeepEqual(gotMeta, meta) {
				t.Fatalf("B loaded progress %q (resume head %s) %+v, want %q (resume head %s) %+v",
					gotVersion, gotMeta.ResumeHead(), gotMeta, version, wantResume, meta)
			}
			if got := git(t, bCand.job.LocalRepo, "show", aCand.result.Head+":alpha.txt"); got != "from mac" {
				t.Fatalf("B's copy of %s holds %q, want %q", aCand.result.Head, got, "from mac")
			}
			if parent := git(t, bCand.job.LocalRepo, "rev-parse", aCand.result.Head+"^"); parent != aCand.job.Base {
				t.Fatalf("A head parent %s, want A base %s", parent, aCand.job.Base)
			}

			refsBefore := git(t, f.project.Path, "show-ref")
			if code, h := f.request(http.MethodPost, execAPI+"tick", aCand.job.Claim, nil); code != http.StatusConflict || h.Get("X-ClickVibe-Lease-Expired") != "" {
				t.Fatalf("revoked raw tick returned HTTP %d, headers %v", code, h)
			}

			// Before B hands anything back, A's stale client must be revoked.
			newCode := git(t, aCand.job.LocalRepo, "-c", "user.name=Test", "-c", "user.email=test@example.org",
				"-c", "commit.gpgSign=false", "commit-tree", aCand.result.Head+"^{tree}",
				"-p", aCand.result.Head, "-m", "later work")
			meta2 := meta
			switch mode {
			case "worker-pending":
				meta2.Workers = []p.ProgressWorker{{Session: meta.Workers[0].Session, Member: meta.Workers[0].Member,
					Delegation: meta.Workers[0].Delegation, Start: meta.Workers[0].Start, Head: newCode}}
			case "candidate-integrated":
				meta2.Candidate = newCode
			}
			if err := saver.SaveProgress(f.ctx, aCand.job.LocalRepo, meta2, version); !errors.Is(err, node.ErrRevoked) {
				t.Fatalf("revoked SaveProgress err = %v, want node.ErrRevoked", err)
			}
			if n := revokedBundles.Load(); n != 1 {
				t.Fatalf("A's revoked SaveProgress produced %d rejected bundles, want 1", n)
			}
			close(aWake)
			if err := f.finished(aDone); !errors.Is(err, node.ErrRevoked) {
				t.Fatalf("revoked formal delivery err = %v, want node.ErrRevoked", err)
			}
			if n := revokedBundles.Load(); n != 2 {
				t.Fatalf("A's revoked delivery produced %d rejected bundles, want 2", n)
			}

			assertProgressRef(t, f.project, ref, version)
			if refsAfter := git(t, f.project.Path, "show-ref"); refsAfter != refsBefore {
				t.Fatalf("project refs changed during A's late writes:\n%s\nwant\n%s", refsAfter, refsBefore)
			}
			if i, err := f.host.Get(f.ctx, issue.ID); err != nil || i.Closed {
				t.Fatalf("issue must stay open: closed=%v err=%v", i.Closed, err)
			}
			if v := f.status(); len(v.Teams) != 1 || v.Teams[0].Issue != issue.ID ||
				v.Teams[0].RunnerID != node.RunnerID(b.Runtime) {
				t.Fatalf("B must keep the lease on its own Runner: %+v", v.Teams)
			}
		})
	}
}
