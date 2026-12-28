# #999 Web 审批测试 flake 修复证据（act 初始加载同步 + fixture 就绪屏障）

## 候选
分支 clickvibe/83cf8b609de60036a8277bd0。修复方式：仅在测试基建层（apps/web/src/test/helpers.ts 新增
`flushInitialLoad()` / `openFixtureButton()`），把真实 Workspace 初始加载改为
`await act(async () => {})` 确定性冲刷 + 同步 `getByRole` fixture 就绪屏障。
不改动生产代码，不引入任何全局超时放大（上轮候选 5682d8c6 的
`asyncUtilTimeout: 10_000` / `testTimeout: 15_000` 全局放大未采用、未集成）。
全部业务断言保持原样；仅把“初始加载第一个查询”从墙钟等待换成屏障，
并把 teamDialogRefresh841 上残留的 `{ timeout: 10000 }` 局部放大一并移除。

## 平台
- Linux（Ubuntu，16 核共享宿主），node v26.13.1，vitest（npm ci 安装，package-lock）。
- 宿主本身同时有其他 agent 负载（loadavg 40+），另加 10 进程有界 CPU 负载复现。

## 失败位置逐项核对（原始日志 fullrun-repro-8failures-under-load.log，复制自 $CV_ARTIFACT_DIR/web-flake-fix/）
1. blockers627 F2 — `Unable to find /#42 登录页记住我/`，DOM 快照侧栏已挂载、列表为空 → 初始 fixture 链未完成；首查在 render(<Workspace/>) 后 → 已换屏障。
2. discussion627 G1 — `Unable to find /#42 工单A/`，同类 → 已换屏障。
3. desk627.fixes #727 / recovery627.fixes 两例 — 同一 `登录页记住我` 首查类 → 已换屏障。
4. project847 — `openDeskAndRules` 内同一首查 → 已换屏障。
5. Workspace.history「全部会话全列表」— 首查 `complementary 会话列表` + `近期讨论 0`，5514ms → 已换 `flushInitialLoad()` + 同步 getBy 断言屏障。
6. teamDialogRefresh841 — 5s 整测超时（testTimeout 截断），首查原带 `{ timeout: 10000 }` 局部放大 → 已换屏障并移除放大。
7. approvalReceipt845 — 上轮同负载单文件 50s（同一初始加载类）→ 首查已换屏障。
- 本轮有界负载复跑发现同一类的 accept627.fixes「（未输入内容）」首查，一并换成屏障；
  并对全部 22 个 Workspace 测试文件逐一核对了 render 后第一个查询，凡属初始 fixture
  链的就绪等待均换成屏障（含 workspaceItems844、projectList842、itemFacts953、
  workspaceNavigation953、conversationTodos953、Workspace.test、teamEntries841）。

## 屏障可行性依据
Workspace 初始加载是纯 promise 链：/api/projects + /api/status（useProjectScope）→
/api/conversations + /api/items（refreshList/refreshItems）→ 列表渲染，路径上无定时器；
测试 fetch stub 均即时 resolve，因此一次 async act 冲刷即可确定性地走完整链，
与宿主负载无关（微任务调度不受墙钟预算约束）。屏障后若 fixture 真缺失会同步快速失败，
不烧超时。不存在“屏障不可行”需要替身等待的情形。

## 有界验证记录
- 无负载全量：98 文件 / 1200 用例通过。
- 有界负载复现负载画像：10 个 `timeout 900 bash -c 'while :; do :; done'` 进程
  （自终止，固定 15 分钟后停；PID 记录于 load-pids.txt），宿主另有外部负载。
  - 第 1 次复跑（屏障只覆盖日志失败位置时）：1 失败 accept627.fixes 同类首查
    （fullrun-act-barrier-under-load.log，1383ms findBy 超时）→ 补屏障后：
  - 第 2、3 次复跑（补齐后）：1200/1200 通过（fullrun-act-barrier-under-load-2.log、-3.log）。
- tsc -b、vite build、check-deps 通过；embed/dist/index.html 构建产物已还原。
- 原始替身说明：上轮 5682d8c6 是“全局等待预算放大”替身方案，本轮未集成；
  其两份日志仅作为失败位置与负载画像的原始证据来源。
