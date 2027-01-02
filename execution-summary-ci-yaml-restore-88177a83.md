# Execution summary — CI YAML revision restore (round of 88177a83)

## What was done
- Added commit `88177a83` ("Restore scripts/test_ci_reuse.py to pre-round content;
  keep CI YAML permissions/paths fix only") on top of `899f851e`, no history rewrite.
- `scripts/test_ci_reuse.py` restored to the byte content of pre-round baseline
  `bc07502d5893ab211eff20450f585effbd5fc127`, removing the round-added
  `WorkflowPermissionsTest` class that introduced an undeclared PyYAML dependency.
- Final candidate diff vs `bc07502d58` is CI-YAML-only:
  `.github/workflows/ci.yml` (+30/−4); `scripts/test_ci_reuse.py` diff vs `bc07502d58`
  and vs `801c5110` is empty (blob `798e57716464e59e5c0652d722f8a44e9775edcb`).

## Re-run verification (this round, local)
1. Restored script suite, original setuptools-independent commands:
   `python3 -m unittest scripts/test_ci_reuse.py -v` → **Ran 86 tests … OK** (91.5s).
   These 86 tests are byte-identical to the suite already executed under
   `801c5110`; no new tool or dependency used.
2. Two independent parser assertions on the **final** `ci.yml`, both from
   temp/local files, no downloads:
   - **PyYAML** (local): reuse jobs exactly
     `go-core, go-integration, go-server, go-team`, each with permissions exactly
     `{contents: read, actions: read, pull-requests: read}` and push-only
     `GITHUB_TOKEN` env on the `id: reuse` step; no other job gained
     `actions`/`pull-requests` permissions.
   - **go.yaml.in/yaml/v3 v3.0.4** (local module cache, `GOPROXY=off`, temp module):
     same reuse job set, each pinned to exactly the three read-only permissions.

## Not executed (hosted CI, unchanged from prior review)
Real-token merge→push reuse positive case, witness PR run, branch protection /
release-gate interaction; residual risk unchanged: if repo default workflow
permissions are restricted the reuse silently degrades to real runs (fail-safe).
