# Windows Runner 第四阶段验收记录

对应 [#917](https://github.com/ai-daming/clickvibe/issues/917)、[#918](https://github.com/ai-daming/clickvibe/issues/918)、[#919](https://github.com/ai-daming/clickvibe/issues/919)。[实施设计](windows-runner-stage4.zh-CN.md)说明断点和租约时序。

## 实验条件

- 2026-12-24，产品基线 `d2018375`。macOS arm64 运行临时 Server 和一台 Runner。另一台运行 Windows x64 Runner，使用已登录的普通权限桌面（非管理员，中等完整性）、MXC 1.3.0 和 MinGit 2.56.1.2。Windows Runner 由 `apps/build.sh` 构建，SHA-256 为 `6f5dbd52e79628700bf8cd89752926c3cc802c2a15438de48068b4dfa1f289e1`。
- 每轮使用独立 Local 项目、空缓存、不同的 Runner 运行目录和身份。正式 Runner 以 `-once` 运行。受控 CLI 驱动分派、开发、审查，项目检查从工作区读取 `feature.txt` 并验证内容为 `green`。两机只通过 Server 共享项目进度。未使用生产 Server、真实模型或生产仓库。
- 在 Worker 提交后、交回前等待 Server 保存 `HandedBack=false` 的提交，再在原机写入未提交的 `scratch.txt`。另一断点在整合完成、Reviewer 已启动但还没有批准时。断开前从项目进度引用读取 Worker 和候选提交，并确认提交内容可读。
- 仅隔断原 Runner 的测试连接。为保留旧进程，除自然过期对照外，停下临时 Server 后只把目标租约的截止时间移到过去，再从同一数据目录启动。核对原领取身份未变且任务已可接管。没有调整系统时钟、断开整机网络或让电脑休眠。

## 双向接管

| 原机 → 接管机 | 断点 | 样例工单 | 项目基线 | 原机确认提交 → 最终候选 | 旧机重连 |
| --- | --- | --- | --- | --- | --- |
| Mac → Windows | Worker | `d3a1a683e0f8` | `4df9315f4` | `00526096c` → `00526096c` | 续期 409 |
| Windows → Mac | Worker | `2224efd5ecac` | `be22b30f3` | `648d6f57b` → `648d6f57b` | 续期 409 |
| Mac → Windows | 候选 | `0ba1aeebdda0` | `7e0d6d6b6` | `2c24723c5` → `2c24723c5` | 提交正式评审 409 |
| Windows → Mac | 候选 | `3afe685b7c1b` | `3f77f403b` | `8dc4ed43b` → `8dc4ed43b` | 读取评论、续期均 409 |

每轮各有两个不同的成功领取，接管机先取得新领取权，随后放行旧机。Worker 场景中，新 Lead 从项目基线开始，新 Worker 看到原提交和已提交文件，看不到私有草稿。候选场景中，新 Lead 从已整合提交继续，没有重新分派 Worker。两台机器各做过一次检查，分别核对检查原件中的平台、提交、退出码和工作区状态。

每个样例只有一次 `publish` 和一个 `ready` 结果。核对项目决策记录中的唯一正式评审、需求摘要、PR 基线、候选分支和 Git 内容。检查报告的执行起点为候选，评审基线为项目 `dev`。两者的被检查提交和交付提交一致。变更只有 `feature.txt`。项目要求人工批准，样例均停在 `approval`，没有授予批准或合入样例分支。

Mac 在 Windows 已接手后尝试提交评审，收到撤权错误并退出。旧机留下一次失败诊断，8 个未绑定的产物上传请求收到 409。另用[双 Runner 集成测试](../../apps/integration/remote_progress_takeover_test.go)让旧客户端在新机持有工单、尚未交付时，分别保存新进度和交回候选。两个断点下，两次 Git 包请求都返回 409，客户端均确认 `ErrRevoked`。项目引用保持不变，新机仍持有工单。

## 续回、自然过期与人工操作

| 场景 | 样例工单 | 结果 |
| --- | --- | --- |
| 无人接管，Mac | `b85085fc1b48` | 原 Reviewer 进程继续处理 `7c8b95674`，一次领取、一次发布 |
| 无人接管，Windows | `65f71cbfd7ab` | 原 Reviewer 进程继续处理 `c21a19a25`，一次领取、一次发布 |
| Windows 持续断线，Mac 接管 | `cc72a1ce6e84` | 租约自然到期，新机从 Worker 提交 `c58c4ab8f` 继续，未携带草稿，发布一次 |
| 暂停，Mac / Windows | `4519feb3a816` / `89b19151003a` | 原机退出，均保持 `paused`，零发布 |
| 取消，Mac / Windows | `8a2a17a8d237` / `791e6ddede5e` | 原机退出，均保持 `cancelled`，零发布 |

无人接管时，原领取记录和 Runner 身份不变，续期将截止时间推后，同一 Reviewer 进程在原工作区完成评审。暂停和取消经真实操作入口发出，旧机重连续期收到 409。项目决策未产生交付记录，未创建业务分支。各轮均核对项目评论历史，没有旧机重复评论。

自然过期对照全程不停 Server，不改租约。北京时间 20:38:12 隔断 Windows 测试连接，20:39:11 旧 Runner 记录 `context canceled`，20:39:41.747 租约到期，20:39:43 观察到 Mac 持有新领取权。持续断线时旧 Team 早于租约截止退出，与保留进程的过期夹具分别判定。

## 自动化验证与限制

- [正式评审恢复测试](../../apps/internal/server/e2e_review_recovery_test.go)改由 Server 测试目标运行，使用已有沙箱夹具。仍走真实 Node → Team → Server。验证同机和跨机复用正式评审、原件缺失时阻止交付、补齐后继续。删除 Node 重复绑定的测试夹具，解除 Windows Node 测试对本地 Server 的编译依赖。
- [过期租约集成测试](../../apps/integration/remote_delivery_test.go)覆盖普通工作优先、依赖受阻、原机续回、暂停与取消。人工操作后旧客户端正式交回失败，工单未关闭，无新增 PR 或评论，Git 引用不变，无活跃 Team。诊断含撤权原因，不含领取凭据。
- [补传测试](../../apps/internal/server/exec_artifact_drain_test.go)验证有来源记录的旧领取只能补齐正式批准依据待传项及对应摘要明确引用的原件。未绑定和放错位置的材料被拒，过期补传不能续租。晚到的诊断事件和可改变业务结果的请求分开处理。实机用的是评审前断点，正式批准后的受限补传由自动化覆盖。
- macOS 对 Node、Server 和 integration 运行定向 `go test -race` 和 `go vet`。另对 Windows amd64 的 Node、Linux amd64 的 Node、Server、integration 交叉编译测试程序。交叉编译只验证构建。未在本地运行全仓回归。
- 首次 Windows 原机试跑的 MinGit MSYS Shell 在 MXC 中初始化失败。按[第二阶段环境](windows-runner-stage2-acceptance.zh-CN.md)在临时 PATH 提供同版官方 MinGit BusyBox 的 `sh.exe`。另一轮临时 CLI 在工具交回期间退出，将该 CLI 的 MCP 请求超时从 15 秒调整到 75 秒后完成验证。未改产品超时、权限、检查或沙箱。失败轮次未计入上述成功样例。
- 测试结束后核对两机没有该试验的残留进程。Windows 临时计划任务为零，专用临时目录已删除。未验证真实休眠、无人登录运行、Windows 原生 Server、Intake 或 Backup。
