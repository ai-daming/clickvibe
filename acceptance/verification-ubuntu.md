# Verification: CI regression fix for #995 blocker (TestGroupMentionWakesIdleReviewerForDiscussion)

- Platform: Linux (Ubuntu, daming-ubuntu, linux/amd64, 16 cores) — same platform family as the failed CI job.
- Base commit: 8447a8576b7a4b20bfeef1d164c4c7af55b7e780 (integration baseline)
- Fix commit: 723ed688 (test-only change in apps/internal/team/group_talk_test.go)
- Toolchain: go1.27.4 (matches go.mod requirement; CI runs GOTOOLCHAIN=local with setup-go 1.27.x)
- Commands (each under a fixed `timeout` bound):
  1. `go test -race -count=1 -timeout 8m ./internal/team/` → ok, 65.5s (full package that failed in CI shard "Go Team (0/3)")
  2. `go test -race -count=50 -timeout 4m -run "TestGroupMentionWakesIdleReviewerForDiscussion|TestGroupMentionDiscussesWithoutResume" ./internal/team/` → ok, 5.9s
- Baseline checks (before fix, same host):
  - `go test -race -count=40 -run TestGroupMentionWakesIdleReviewerForDiscussion` → ok (flake did not reproduce on an idle 16-core machine; the CI failure evidence is the original job log archived at acceptance/ci-original-failure-go-team-0of3.txt). Forced-widening experiments (script writing extra files after the prompt, with and without delays, count=10/30) also passed on the baseline — the Go-side cancel-then-cleanup ordering makes the child-write race hard to hit on an idle machine. The CI log remains the authoritative failure evidence.
- Local macOS workspace: tests in this family cannot execute locally — the member sandbox wrapper fails with "sandbox-exec: sandbox_apply: Operation not permitted" in this worker environment (environment limitation, affects baseline and fix equally). All real test runs were done on the Linux host above.
- Root cause: the test returned as soon as the discussion prompt file carried the question text, while the group @ answer turn still ran in its cancelable goroutine; `t.TempDir`'s RemoveAll cleanup raced the still-in-flight answer turn (its child process and post-call bookkeeping under `tm.dir`), producing `unlinkat .../001: directory not empty`. The fix waits for the answer's busy state to clear — `release()` clears it only after the model call returns and its logging completes — before the test returns, the same synchronization the sibling test `TestGroupMentionDiscussesWithoutResume` already applies. No assertions changed.
