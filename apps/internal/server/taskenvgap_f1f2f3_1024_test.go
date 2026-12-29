package server

// Round 1 finding regressions for Issue #1024:
//   F1 — an unconfirmed handoff's first persisted decision is already
//        paused (one save, no release on failure), and an older live
//        unconfirmed record is conservatively blocked for every machine.
//   F2 — a decision that already settled an ordinary task lease rejects a
//        replayed finish before any candidate stage or external write,
//        both while the leftover lease is still live and after expiry,
//        without reviving it through tick rotation; a fresh lease resumes.
//   F3 — a running-check gap's managed family must match the configured
//        check's actual invoked family at the proven tree (direct,
//        provable wrapper, platform-aware names); a mismatched or
//        unprovable family stays on the ordinary model-wait path.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func f123SetChecks(t *testing.T, s *Server, pr p.Project, checks [][]string) p.Project {
	t.Helper()
	pj := s.projects[pr.Name]
	pj.Checks = checks
	s.projects[pr.Name] = pj
	pr.Checks = checks
	return pr
}

// f123CommitWithFile builds one commit on base carrying a single
// executable script file at the repository root.
func f123CommitWithFile(t *testing.T, repo, base, name, body string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(src, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	blob := gitTest(t, repo, "hash-object", "-w", src)
	cmd := exec.Command("git", "-C", repo, "mktree")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("100755 blob %s\t%s\n", blob, name))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mktree: %s: %v", out, err)
	}
	tree := strings.TrimSpace(string(out))
	return gitTest(t, repo, "commit-tree", tree, "-p", base, "-m", "wrapper candidate")
}

// f123GapResult builds a running-check task EnvMissing result for one
// configured check, naming the given tool family and proof head.
func f123GapResult(t *testing.T, pr p.Project, j p.Job, index int, head, tool string, plat p.RunnerPlatform) p.Result {
	t.Helper()
	return p.Result{
		Status:  "wait",
		Summary: "缺少 " + tool,
		EnvMissing: &p.EnvMissing{
			Scope: p.EnvScopeTask, Base: j.Base, Head: head,
			CheckIndex: index, ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[index]),
			Tool: tool, Stage: p.EnvStageHostEntry,
			Cause:    "no " + tool + " executable in controlled PATH",
			Platform: plat,
		},
	}
}

// TestTaskEnvGapUnconfirmedFirstSavePausedSingleWrite proves F1's normal
// path: the unconfirmed handoff persists Hold=paused together with its
// environment record in the first (and only) settlement transition — no
// intermediate auto-claimable wait event is written — and the lease is
// released. A decision-store failure before that save releases nothing and
// leaves no persisted environment wait; the exact retry settles once.
func TestTaskEnvGapUnconfirmedFirstSavePausedSingleWrite(t *testing.T) {
	t.Parallel()
	t.Run("first persisted state is paused in one transition", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = taskChecks(t, s, pr)
		ctx := t.Context()
		j := taskClaim(t, s, "m1", nil)
		r := taskCheckGap(t, pr, j, "")
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold != "paused" || d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
			t.Fatalf("first persisted decision must already be paused on the env record: hold %q wait %+v", d.Hold, d.Wait)
		}
		if d.EnvGap == nil || !d.EnvGap.Unconfirmed || d.EnvGap.RunnerID != "m1" {
			t.Fatalf("the record must pin the scene machine: %+v", d.EnvGap)
		}
		if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
			t.Fatalf("the claim must be released after the single pause save, got %q", key)
		}
		events, err := s.Logs(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		var waiting, paused int
		for _, e := range events {
			if e.Kind == deliveryKind && e.To == "env/"+attemptWaiting {
				waiting++
			}
			if e.Kind == deliveryKind && e.To == "env/"+attemptPaused {
				paused++
			}
		}
		if waiting != 0 || paused != 1 {
			t.Fatalf("the unconfirmed settlement must be one paused transition (waiting=%d paused=%d), events: %+v", waiting, paused, events)
		}
	})

	t.Run("save failure keeps the lease and persists no wait", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = taskChecks(t, s, pr)
		ctx := t.Context()
		j := taskClaim(t, s, "m1", nil)
		r := taskCheckGap(t, pr, j, "")

		// Make the decision ref unwritable through Git's own lock so the
		// very first pause save fails deterministically.
		lock := filepath.Join(pr.Path, ".git", filepath.FromSlash(decisionRef(j.Issue.ID)+".lock"))
		if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lock, []byte("locked\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j.Claim, r); err == nil {
			t.Fatal("a failed first pause save must fail the finish")
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold != "" || d.Wait != nil || d.EnvGap != nil {
			t.Fatalf("a failed save must persist nothing claimable or paused: %+v", d)
		}
		l, ok := s.leaseSnapshot(j.Claim)
		if !ok || l.Released || !s.now().Before(l.Until) {
			t.Fatalf("a failed pause save must not release the lease: ok=%v lease=%+v", ok, l)
		}
		if got := s.issueLeaseKey(pr.Name, j.Issue.ID); got != j.Claim {
			t.Fatalf("lease key after failed save = %q, want %q", got, j.Claim)
		}
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
		// The exact same finish retry now settles once, paused.
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatalf("retry finish: %v", err)
		}
		d = readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold != "paused" || d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 ||
			d.EnvGap == nil || !d.EnvGap.Unconfirmed {
			t.Fatalf("retry must persist the paused env record once: %+v %+v", d.Wait, d.EnvGap)
		}
		if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
			t.Fatalf("retry must release the lease, got %q", key)
		}
	})
}

// TestTaskEnvGapLegacyLiveUnconfirmedBlocked proves F1's defensive gate
// for a record written by an older two-save version (Unconfirmed=true with
// Hold empty): no machine — not the named one either — may auto-claim it,
// even after its backoff expires and the configuration or candidate moves;
// the existing human resume clears the record and hands work out normally.
func TestTaskEnvGapLegacyLiveUnconfirmedBlocked(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	ctx := t.Context()
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	now := s.now().UTC()
	d := decision{
		Wait: &extWait{
			First: now.Add(-time.Hour), Next: now.Add(-time.Minute),
			Kind: "env", Count: 1, Reason: "运行中断但交接未确认",
		},
		EnvGap: &taskEnvGap{
			RunnerID: "m1", Base: j.Base, Head: j.Head,
			CheckIndex: 0, ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[0]),
			Tool: "go", Stage: p.EnvStageHostEntry,
			Platform: obs.Platform.String(), Cause: "legacy live unconfirmed",
			Observation: obs, Unconfirmed: true,
		},
		RunSettled: j.Claim,
	}
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	// Expire the old lease so both normal-tier and expired-tier dispatch
	// would otherwise be able to take the issue.
	s.leases.Lock()
	s.active[j.Claim].Until = s.now().Add(-time.Minute)
	s.leases.Unlock()
	if got := taskTryClaim(t, s, "m2", nil); got.Claim != "" {
		t.Fatalf("another machine must not claim a legacy live unconfirmed record: %q", got.Claim)
	}
	if got := taskTryClaim(t, s, "m1", obs); got.Claim != "" {
		t.Fatalf("the named machine must not auto-claim a legacy live unconfirmed record: %q", got.Claim)
	}
	// Expire the env backoff too and move the check configuration: the
	// conservative gate still holds until an explicit human decision.
	advanceClock(t, s, time.Hour)
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"go", "vet", "./..."}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	if got := taskTryClaim(t, s, "m2", nil); got.Claim != "" {
		t.Fatalf("stale legacy live unconfirmed record must remain blocked: %q", got.Claim)
	}
	if got := taskTryClaim(t, s, "m1", obs); got.Claim != "" {
		t.Fatalf("named machine must remain blocked on stale legacy record: %q", got.Claim)
	}
	// The existing human resume clears the record; normal claiming resumes.
	if err := s.Act(ctx, p.Action{Action: "resume", Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	j2 := taskClaim(t, s, "m2", nil)
	taskDeliver(t, s, j2)
}

// TestTaskEnvGapSettledLeaseReplayRejected proves F2 deterministically
// through the real Finish/restart/tick/claim paths: a decision save that
// settled the round succeeds while its lease file survives on disk
// (simulating an interrupted removal). A replayed finish on the same
// lease — timely or after expiry — is rejected before any candidate/stage
// write, settles no second count or wait, and an expired late tick does
// not rotate and revive it. Once expired, a fresh lease continues the
// work and delivers normally.
func TestTaskEnvGapSettledLeaseReplayRejected(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	pr = taskChecks(t, s, pr)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j := taskClaim(t, s, "m1", nil)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	s.now = runClock(base.Add(time.Minute))
	_, r := taskConfirmedGap(t, ctx, pr, j)

	leasePath := filepath.Join(root, "leases", j.Claim+".json")
	leaseBytes, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatalf("read live lease before finish: %v", err)
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("settle env gap: %v", err)
	}
	d0, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d0.Wait == nil || d0.Wait.Kind != "env" || d0.Wait.Count != 1 || d0.RunSeconds != 60 {
		t.Fatalf("first settlement: wait=%+v runSeconds=%d", d0.Wait, d0.RunSeconds)
	}
	if d0.LeaseSettled != leaseSettledMarker(j.Claim) {
		t.Fatalf("settlement must record the ended ordinary lease marker: %q", d0.LeaseSettled)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("finish must release the lease, got %q", key)
	}

	// Simulate the crash window: the decision save succeeded, the lease
	// file survived on disk. Restart loads that exact leftover lease.
	if err := os.WriteFile(leasePath, leaseBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = runClock(base.Add(time.Minute))
	if l, ok := restarted.leaseSnapshot(j.Claim); !ok || l.Released {
		t.Fatalf("leftover lease must be live after restart: ok=%v lease=%+v", ok, l)
	}

	// Timely replay on the same lease: rejected before any renewal,
	// candidate stage, decision save or count increment.
	beforeRev, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Finish(ctx, j.Claim, r); !errors.Is(err, ErrStale) {
		t.Fatalf("timely replay on settled lease = %v, want ErrStale", err)
	}
	afterRev, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRev.revision != beforeRev.revision {
		t.Fatalf("replayed finish wrote the decision: %q -> %q", beforeRev.revision, afterRev.revision)
	}
	if afterRev.Wait == nil || afterRev.Wait.Count != 1 || afterRev.RunSeconds != 60 {
		t.Fatalf("replayed finish changed settlement: wait=%+v run=%d", afterRev.Wait, afterRev.RunSeconds)
	}
	l, ok := restarted.leaseSnapshot(j.Claim)
	if !ok || l.Released || !l.Until.Equal(leaseExpiry(leaseBytes, t)) {
		t.Fatalf("rejected replay must not renew or release the residue lease: %+v (expiry %v)", l, leaseExpiry(leaseBytes, t))
	}

	// After expiry, an old-Runner tick must not rotate RunID and revive
	// the settled lease, and finish stays refused.
	restarted.now = runClock(base.Add(10 * time.Minute))
	if err := restarted.tick(ctx, j.Claim, runnerIdentity{id: "m1", name: "m1"}); !errors.Is(err, ErrStale) {
		t.Fatalf("expired tick on settled lease = %v, want ErrStale", err)
	}
	l, ok = restarted.leaseSnapshot(j.Claim)
	if !ok || l.RunID != "" || l.Until.Equal(restarted.now().Add(ttl)) || l.Released {
		t.Fatalf("expired tick must not rotate/revive settled lease: %+v", l)
	}
	if err := restarted.Finish(ctx, j.Claim, r); !errors.Is(err, ErrStale) {
		t.Fatalf("expired replay on settled lease = %v, want ErrStale", err)
	}
	afterExpired, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterExpired.revision != beforeRev.revision || afterExpired.Wait.Count != 1 || afterExpired.RunSeconds != 60 {
		t.Fatalf("expired replay changed decision: %q wait=%+v run=%d", afterExpired.revision, afterExpired.Wait, afterExpired.RunSeconds)
	}

	// A fresh lease continues normally: the expired residue is replaced,
	// the old count/settlement is not repeated, and delivery succeeds.
	j2 := taskClaim(t, restarted, "m2", nil)
	if j2.Claim == "" || j2.Claim == j.Claim {
		t.Fatalf("fresh lease after settled residue: %q", j2.Claim)
	}
	taskDeliver(t, restarted, j2)
	final, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.EnvGap != nil {
		t.Fatalf("delivery must retire the gap record: %+v", final.EnvGap)
	}
	if final.RunSeconds != 60 {
		t.Fatalf("fresh continuation must not recount the settled round: runSeconds=%d, want 60", final.RunSeconds)
	}
}

// leaseExpiry decodes the lease file's persisted expiry for the residue
// assertion after a rejected replay.
func leaseExpiry(data []byte, t *testing.T) time.Time {
	t.Helper()
	var l lease
	if err := json.Unmarshal(data, &l); err != nil {
		t.Fatal(err)
	}
	return l.Until
}

// TestTaskEnvGapFamilyBinding proves F3: a running-check report's tool
// family must match the actual managed family invoked by the configured
// check — direct command (platform-aware) or provable wrapper trace at the
// exact proof tree. A Go check declaring Node, a wrapper that cannot be
// traced, and a wrapper claimed with an empty or unverifiable head all
// stay on the ordinary model-wait path; a correct direct check, a wrapper
// introduced by the confirmed candidate and a Windows go.exe command are
// accepted on their corresponding platform.
func TestTaskEnvGapFamilyBinding(t *testing.T) {
	t.Parallel()
	linux := p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}
	windows := p.RunnerPlatform{GOOS: "windows", GOARCH: "amd64"}

	t.Run("go command masquerading as node keeps model wait", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"go", "test", "./..."}})
		j := taskClaim(t, s, "m1", nil)
		_, r := taskConfirmedGap(t, t.Context(), pr, j)
		r.EnvMissing.Tool = "node" // valid family, wrong command
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil || d.Hold != "" {
			t.Fatalf("a mismatched tool family must keep the ordinary model wait: hold %q wait %+v gap %+v", d.Hold, d.Wait, d.EnvGap)
		}
	})

	t.Run("direct go check masquerading as node with empty head keeps model wait", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"go", "test", "./..."}})
		j := taskClaim(t, s, "m1", nil)
		r := f123GapResult(t, pr, j, 0, "", "node", linux)
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil || d.Hold != "" {
			t.Fatalf("a provably mismatched family must not become a safe pause or env wait: hold %q wait %+v gap %+v", d.Hold, d.Wait, d.EnvGap)
		}
	})

	t.Run("correct direct command at matching index succeeds", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"true"}, {"go", "test", "./..."}})
		j := taskClaim(t, s, "m1", nil)
		cand, _ := taskConfirmedGap(t, t.Context(), pr, j)
		r := f123GapResult(t, pr, j, 1, cand, "go", linux)
		if err := s.Finish(t.Context(), j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil || d.EnvGap.Tool != "go" {
			t.Fatalf("correct direct family at index 1 must settle as env: wait %+v gap %+v", d.Wait, d.EnvGap)
		}
		if d.EnvGap.CheckIndex != 1 || d.EnvGap.ArgvDigest != p.EnvMissingArgvDigest(pr.Checks[1]) {
			t.Fatalf("record must bind index 1 and its digest: %+v", d.EnvGap)
		}
	})

	t.Run("provable wrapper introduced by confirmed candidate", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = f123SetChecks(t, s, pr, [][]string{{"bash", "run.sh"}})
		ctx := t.Context()
		j := taskClaim(t, s, "m1", nil)
		cand := f123CommitWithFile(t, pr.Path, j.Base, "run.sh", "#!/bin/sh\nnode -e 'console.log(1)'\n")
		writeProgress(t, ctx, pr, j.Issue.ID, cand, j.Base, "gap-digest")
		r := f123GapResult(t, pr, j, 0, cand, "node", linux)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil || d.EnvGap.Tool != "node" || d.EnvGap.Unconfirmed {
			t.Fatalf("provable wrapper at confirmed candidate must settle as proved env: wait %+v gap %+v", d.Wait, d.EnvGap)
		}
	})

	t.Run("dynamic proved wrapper keeps model wait and unconfirmed unprovable wrapper safe-pauses without env exemption", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			head      func(cand string, j p.Job) string
			body      string
			safePause bool
		}{
			{"dynamic wrapper with confirmed head", func(cand string, _ p.Job) string { return cand }, "#!/bin/sh\n\"$CMD\"\n", false},
			{"empty head with wrapper", func(_ string, _ p.Job) string { return "" }, "#!/bin/sh\nnode -e 'console.log(1)'\n", true},
			{"unverifiable head with wrapper", func(_ string, j p.Job) string { return j.Base }, "#!/bin/sh\nnode -e 'console.log(1)'\n", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				s, _, pr, _ := setup(t, false)
				pr = f123SetChecks(t, s, pr, [][]string{{"bash", "run.sh"}})
				ctx := t.Context()
				j := taskClaim(t, s, "m1", nil)
				cand := f123CommitWithFile(t, pr.Path, j.Base, "run.sh", tc.body)
				writeProgress(t, ctx, pr, j.Issue.ID, cand, j.Base, "gap-digest")
				r := f123GapResult(t, pr, j, 0, tc.head(cand, j), "node", linux)
				if err := s.Finish(ctx, j.Claim, r); err != nil {
					t.Fatalf("finish: %v", err)
				}
				d := readDecisionOr(t, ctx, pr, j.Issue.ID)
				if tc.safePause {
					if d.Hold != "paused" || d.Wait == nil || d.Wait.Kind == "env" || d.EnvGap != nil {
						t.Fatalf("an unconfirmed wrapper without family proof must safe-pause without env exemption: hold %q wait %+v gap %+v", d.Hold, d.Wait, d.EnvGap)
					}
					if !strings.Contains(d.Wait.Reason, "未能由服务端核实") || strings.Contains(d.Wait.Reason, "已核实的执行环境缺项") {
						t.Fatalf("the safe pause must not claim a verified env gap: %q", d.Wait.Reason)
					}
				} else if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil || d.Hold != "" {
					t.Fatalf("an unprovable wrapper family with a confirmed head must keep the ordinary model wait: hold %q wait %+v gap %+v", d.Hold, d.Wait, d.EnvGap)
				}
			})
		}
	})

	t.Run("platform corresponding direct family recognition", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			plat    p.RunnerPlatform
			wantEnv bool
		}{
			{"windows go.exe on windows", windows, true},
			{"windows go.exe on linux", linux, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				s, _, pr, _ := setup(t, false)
				pr = f123SetChecks(t, s, pr, [][]string{{"go.exe", "test", "./..."}})
				ctx := t.Context()
				j := taskClaim(t, s, "m1", nil)
				cand, _ := taskConfirmedGap(t, ctx, pr, j)
				r := f123GapResult(t, pr, j, 0, cand, "go", tc.plat)
				if err := s.Finish(ctx, j.Claim, r); err != nil {
					t.Fatalf("finish: %v", err)
				}
				d := readDecisionOr(t, ctx, pr, j.Issue.ID)
				if tc.wantEnv {
					if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil || d.EnvGap.Tool != "go" {
						t.Fatalf("platform-recognized direct family must settle as env: wait %+v gap %+v", d.Wait, d.EnvGap)
					}
				} else if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil {
					t.Fatalf("family not valid on the reported platform must keep model wait: wait %+v gap %+v", d.Wait, d.EnvGap)
				}
			})
		}
	})
}
