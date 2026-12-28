# platform-entry — independent diagnosis of the reported full-suite failures (integrated base 9d11bc1e)

Environment: real Ubuntu host, uid 1000, bwrap available; all runs under a long TMPDIR ($TMPDIR/repro), every run time-bounded with `timeout`.

## 1. internal/server TestBoardPostsAfterHandoffReachServer — NOT REPRODUCED
- Focused: `go test ./internal/server/ -run TestBoardPostsAfterHandoffReachServer -count=1` → PASS (5.4s).
- Full suite: `go test ./internal/server/ -count=1 -json` → package PASS, 0 failing tests.
- linux-boundary's failure in their `./...` run is not reproducible on the same host/base; suspected environmental (e.g. managed short TMPDIR or parallel-load interference). No fix delivered; nothing to root-cause without a reproduction.

## 2. apps/integration — root-caused: TestFeishuIssueCommentsAcrossChannels (deterministic, 3/3 + full-run fail)
Mechanism (demonstrated):
- The fixture fake model (`integration/comments_test.go:110-111`) writes its invocation receipt to `t.TempDir()/invocations` as its first statement (`#!/bin/sh` + `set -eu`).
- Since the #1017 fsbox wave, the production intake entry (`requireEvidence`, intake.Handler — exactly what this test drives) launches the model under fsbox with only the explicit grant set (per-call temp work dir, call spool dir, private state; nothing else). The arbitrary host receipt path is not granted.
- The write fails (masked path → redirection failure); `sh -eu` exits with status 2 — verified live: `echo x >> <ungranted>` under `set -eu` → EXIT=2, matching the logged `err="exit status 2"`.
- Result: the discuss round fails, Feishu receives `处理失败：Intake: 需求讨论服务暂时不可用` instead of `等待 Team 领取` (comments_test.go:251).
Baseline control: the same test PASSES at target baseline c1e5e2de (verified in an isolated temporary worktree, since removed). Failure is introduced by the wave, not pre-existing.
Only this one integration test failed in the -json full-run capture.

## 3. Smoke rerun of platform launcher/receipt tests after fsbox write finalization — ALL PASS (run twice)
`go test ./internal/node/ -run 'Live|Isolation|WriteScope|Receipt|ManagedScratch|RealJava'`: TestFsboxVerifyLiveEntryGrantedAndDenied, UnauthorizedAbsoluteExecutableRejected, PathEntryExactGrantOnly, SymlinkedLauncherKeepsPackageContext, ChildToolDiscovery, WriteScope, IsolationFailureRefusesCommand, InterruptionLeavesNoReceipt, ReceiptTruncatedEchoRetriesIdempotently, ManagedScratch, RealJavaConsumesManagedHome — all PASS. `go test ./internal/intake/ -count=1` → ok (99.8s).

## 4. Fix scope (NOT delivered — overlaps Intake, per assignment)
No pure-integration-test fix exists: the fake CLI's only durable writable grants are the call-spool dir (path not exposed to the model) and, for supported CLIs only, the private state dir; the per-call temp dir is removed by tempwrite.Finish after each call. The codebase already has the documented, unexported seam for exactly this — `modelTempRootFixture` (model.go:1269, doc: "pin the sandbox's writable call directory to a path their fake CLI fixtures reference by exact path"), used by intake's own TestMain (testmain_test.go:45).
Precise proposal:
1. intake: export a narrow test-only hook (e.g. `intake.ModelTempRootFixture func() string`) setting/clearing the existing unexported var; production unchanged, nil default.
2. integration/comments_test.go: pin the temp root to one `t.TempDir()`, place `invocations` under it, keep the exact 2-call assertion unchanged.
This preserves the assertion through the production sandbox boundary rather than skipping/loosening it. Awaiting lead decision: deliver here on authorization, or hand to intake-entry.
