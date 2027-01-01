# #1142 / job 163678023770 run 52871561639 — joint 783 fixture fix (connector-ci)

## What was done
- `apps/internal/connector/approval_joint_783_test.go` only (connector tests, per Issue scope):
  - Fake Feishu now returns a **distinct dedicated-topic id** `om_auto_joint783` (`jointAutoRoot`) via `setRootID` in `jointWire`; the previous default `om_root` was not distinguishable from any other root id.
  - `jointApprovalDelivered`, `jointQuiet` and the gated status-line loop now assert the **exact dedicated root**: reply and approval card must carry `rootID == jointAutoRoot`, and any landing on the original demand topic `root1` is a hard failure (#1142 outbound isolation).
  - `jointAwaitCardUnknown` reads the persisted card claim under the new key `out:card/<jointAutoRoot>/<notice>` (matches `approval_notice.go` `cardKey := "card/"+root+"/"+key`).
  - File-header narrative updated to the dedicated-topic flow.

## Verification records

### Attempted native run — BLOCKED by sandbox
Raw commands and outputs (verbatim):

```
$ cd apps && go test ./internal/connector/ -run 'TestApprovalNoticeJoint783' -v
/bin/bash: go: command not found

$ which -a go; ls /usr/local/go/bin /opt/homebrew/bin/go ~/go/bin
(no output)

$ PATH ... sessions/.../g1/bin ...  -> directory does not exist:
ls: /Users/yinwm/.local/clickvibe/runtime/79983a64b2810cc11b959303b2bc2d21bf06780edd491043/sessions/636f6e6e63746f722d6369/g1/bin: No such file or directory

$ ls /Users/yinwm  /opt/homebrew/bin /Users/yinwm/.local/clickvibe/runtime/
ls: ... Operation not permitted   (sandbox confined to the checkout)

$ find / -maxdepth 6 -name 'go' -type f ... -> no Go toolchain found
```

Environment gap: no Go toolchain is reachable from this worker sandbox. Therefore
`go vet`, the focused reproduction (`-run TestApprovalNoticeJoint783`) and the
Issue-required `go test ./apps/internal/connector/...` were **NOT executed** and
must be verified by CI or a later teammate with a Go toolchain.

### Static self-review (executed)
- `git diff` reviewed hunk-by-hunk (above); one comment-prefix syntax slip was
  introduced and fixed during editing; final diff is comment + string-literal
  changes plus one helper (`jointAutoRoot` const) and one `setRootID` call.
- No production code touched; `git diff --stat`:
  `apps/internal/connector/approval_joint_783_test.go | 43 insertions, 12 deletions`.
