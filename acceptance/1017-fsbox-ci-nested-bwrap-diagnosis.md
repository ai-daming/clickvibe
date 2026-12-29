# #1017 · Go Core & Host fsbox nested bwrap 失败诊断（候选 40cb4143）

- CI: GitHub Actions run 52597099381, job 162753154227 (Go Core & Host, ubuntu-latest)
- 失败测试: `apps/internal/fsbox/finalize_test.go` TestLiveSyntheticRootAndAncestorsReadOnly、
  `apps/internal/fsbox/live_test.go` TestLiveNestedIsolationEntry（均含**第二层** bwrap 启动）
- 失败形态: 外层 fsbox sandbox 启动并断言通过，内层 bwrap 报
  `No permissions to creating a new namespace`（clone(CLONE_NEWUSER) EPERM）。

## 结论（根因）

托管 runner（ubuntu-24.04 起默认并延续到 26.04）启用
`kernel.apparmor_restrict_unprivileged_userns=1`（GitHub runner-images issue #10443 确认，
修复 PR #11489 被以"已有 workaround"为由关闭）。该限制下：

1. 第一层 bwrap 能通过 Ubuntu 自带的 bwrap AppArmor profile（apparmor 包的
   `bwrap-userns-restrict`，profile 名 `bwrap` 挂到 /usr/bin/bwrap，含 `allow userns`）获得
   一次 user-namespace 创建许可 —— 所以 Team/Integration 的
   "Prepare Runner filesystem isolation" 探针（单层 `bwrap --ro-bind / / ... -- /bin/true`）
   和 go-core 的外层 sandbox 都能成功。
2. 但该 profile 的明确设计是"剥夺 sandbox 内子进程能力，阻止用 bwrap 递归绕过 userns
   限制"（profile 文件头注释原文）。沙箱内再次 exec /usr/bin/bwrap（第二层）时以堆叠的
   `unpriv_bwrap` 身份运行，创建新的 user namespace 被拒 → EPERM → 内层报错。

因此这不是产品断言缺陷，也不是跳过条件问题，是 **go-core job 环境缺少 userns 递归许可**。

## 排除的证据

- **产品代码/测试本身正确**：本机（Linux, bubblewrap 0.11.1）实测
  `go test -race -run 'TestLiveSyntheticRootAndAncestorsReadOnly|TestLiveNestedIsolationEntry' ./internal/fsbox/`
  → ok，exit 0（真嵌套与隔离断言全部通过，未改动任何断言）。
- **内核层嵌套 userns 无需特权**：本机实测 `unshare -U -r -- sh -c 'unshare -U -r true'` →
  NESTED-OK（含 no-new-privs 也 OK）。EPERM 只能来自 runner 的 AppArmor 中介。
- **本机与 runner 差异**：本机 /etc/apparmor.d/bwrap 存在宽松 profile
  （`flags=(unconfined) { userns, }`，非任何 dpkg 包所有，属宿主供给），使 bwrap 全层级
  不受限；GitHub runner 只有 Ubuntu apparmor 包自带的 `bwrap-userns-restrict`，它允许单层、
  刻意阻断递归。 Team/Integration 与 go-core 的唯一工作流差异正是前者有
  "Prepare Runner filesystem isolation"（安装 bwrap + 单层探针），而该探针根本不覆盖嵌套，
  其成功不代表环境支持真嵌套；fsbox live 测试（嵌套断言）只出现在 go-core。
- runner 侧不支持直接复现验证：本 checkout 无 root（sudo 被 no-new-privs 阻止），无法在本机
  重启 AppArmor 限制态复现失败；最终修复需以托管 CI run 实测为准。

## 建议的 .github 变更（受保护路径，交 Lead 审批）

复用现有准备步骤并补齐两层能力（ci.yml 的 go-core job，Team/Integration 同步加固）：

```yaml
- name: Prepare Runner filesystem isolation
  run: |
    if [ ! -x /usr/bin/bwrap ]; then
      sudo apt-get update -qq
      sudo apt-get install -y --no-install-recommends bubblewrap
    fi
    # GitHub ubuntu 24.04+ 默认 kernel.apparmor_restrict_unprivileged_userns=1：
    # Ubuntu 自带 bwrap profile 只放行单层 userns 并剥夺沙箱内子进程能力，
    # 嵌套隔离入口（#1017 验收）无法创建第二层 user namespace。
    sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
    /usr/bin/bwrap --ro-bind / / --unshare-pid --proc /proc --dev /dev -- /bin/true
    # 嵌套探针：环境必须支持真嵌套，退化在准备阶段即失败
    /usr/bin/bwrap --ro-bind / / --unshare-pid --proc /proc --dev /dev -- \
      /usr/bin/bwrap --unshare-pid --proc /proc --dev /dev -- /bin/true
```

- 不改 fsbox 代码、不跳过、不降低断言、不增产品开关。
- 替代方案（不推荐）：安装自定义宽松 bwrap AppArmor profile 会与 Ubuntu 自带同名 profile
  冲突，且 runner-images 社区认可的 workaround 就是上述 sysctl。
- ubuntu-latest 现为 26.04（runner-images #14748），限制自 24.04 延续，同一 workaround 适用。

## 未验证项

- sysctl=0 后嵌套 bwrap 在托管 runner 实际通过：未执行（无授权直接触发 CI run）。
- job 原始日志不可读（run 完成后仍需 token 下载），"外层成功/内层 EPERM"的失败形态
  采信任务给定诊断与两测试均含嵌套启动的结构证据。
