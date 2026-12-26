# #951 Server evidence-gap tests — HEAD 5d5fe83da73d954e53a5481eae1b495f4cfbd7ab (Linux)

Working tree clean at run time (`git status --short` empty after commit).
Full suites ran on the exact committed content before the commit; focused
suites re-ran on the committed tree.

## Reproduction (pre-fix): source fix stashed via
`git stash push internal/server/temporary_ignore.go`; all five new tests failed;
`git stash pop` restored the fix.

    cd apps
    go test -count=1 -run 'TestCreateReceiptFailureKeepsKnownIssueAndJoinedErrors|TestRemoveAbsenceReceiptFailureKeepsFreshResult|TestRemovePendingPersistFailureKeepsFreshRead|TestRemoveSuccessWithFailedReadbackStaysPending|TestRemovePreflightKeepsHostFreshEvidence' ./internal/server
    # pre-fix: FAIL (all five tests)
    # post-fix: ok ... 0.072s

## Final checks (no pipes masking exit codes)

    go build ./...                      # exit 0
    go vet ./internal/server ./internal/host/...   # exit 0
    go test -count=1 ./internal/server            # exit 0, 50.488s
    go test -count=1 ./internal/host              # exit 0, 26.039s
    go test -count=1 ./internal/host/github       # exit 0, 2.926s
    go test -count=1 ./internal/protocol          # exit 0, 0.017s

## On the committed tree (5d5fe83d)

    go test -count=1 -run 'TemporaryIgnore|RemoveTemporary|ClaimRealLocal|ClaimGitHub' ./internal/server  # exit 0
    git diff --check HEAD^ HEAD   # exit 0

Logs: $CV_ARTIFACT_DIR/e951-evidence/*.log
Not executed: real-GitHub end-to-end (needs credentials); no production writes.
