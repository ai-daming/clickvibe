# #1108 hosted CI repair — TestLongAgentDiscussion — original evidence

Candidate: b6a26c6709827eedecca8c638e7c4ba51153c715 (checkout HEAD before fix)
Baseline: b2c00dd59a356a478e4fa83502d64247dae410bb (target dev)
Hosted failure: run 52699170360 job 163094157690, Go Team shard 0/3,
`../scripts/go-test-shard.sh 0 3 ./internal/team -race -timeout 10m` (from apps),
TestLongAgentDiscussion at team_test.go:880 after 45.04s:
`team lead phase: read comments: context deadline exceeded`.

## Candidate vs baseline
Both baseline and candidate contain the identical test body: `t.Parallel()` plus a
fixed 45s outer context guard. The hosted failure is not introduced by a candidate
change; it is a latent flake present in both. Repository history already diagnosed
this exact failure twice (842e5188: fixed 45s guard too tight under a loaded suite
machine, budget derived from round count; 9b59fd55: run the ~66-round test serially
so parallel fixture launches do not distort its scheduling).

## Root cause (fixture, not product)
The run makes ~66 sequential member rounds (47 Lead, 9 worker, 9 reviewer), each a
process spawn plus local curl. `t.Parallel()` launches it alongside other parallel
fixtures; on the slower hosted runner under `-race`, scheduling contention pushed
the run past its own 45s outer guard. The guard expiry surfaced as the Lead's
`absorbComments` read returning `context deadline exceeded`, wrapped by the
production `read comments:` diagnostic. All behavioral assertions passed up to the
guard firing; production timeouts and gates were not involved.

## Fix
`apps/internal/team/team_test.go`: removed `t.Parallel()` from
TestLongAgentDiscussion (serial fixture, same shape as parallelFixture otherwise).
45s guard, discussion depth, and every assertion unchanged. No production code,
no production timeout, no assertion skipped or loosened.

## Checks actually run (local Linux, Go race)
1. `go test ./internal/team -run TestLongAgentDiscussion -count=1 -v` → PASS 5.77s (pre-fix code also passed locally — reproduction limitation: the flake needs hosted-runner contention; not reproduced locally).
2. `go test ./internal/team -run TestLongAgentDiscussion -race -count=1` → PASS (10.3s pre-fix, 9.2s post-fix).
3. Post-fix: `go test ./internal/team -run TestLongAgentDiscussion -race -count=1 -v` → PASS 8.15s.
4. Post-fix focused trio (`TestLongAgentDiscussion|TestHappyPathAssignReviewApprovePublish|TestIdleTurnHonorsCancellation`) → ok.
5. Post-fix hosted-equivalent shard entry: `../scripts/go-test-shard.sh 0 3 ./internal/team -race -timeout 10m` → 343/1027 tests, ok 120.7s.
6. `git diff --check` clean; `go vet ./internal/team` clean.

## Not executed / limitations
- The hosted run 52699170360 itself was not re-run from this workspace; local shard success is the closest available evidence, not a hosted green.
- The contention flake could not be reproduced deterministically on this machine (pre-fix code passes locally); attribution to scheduling contention rests on the hosted log (45.04s ≈ guard bound) and prior diagnoses 842e5188/9b59fd55.
