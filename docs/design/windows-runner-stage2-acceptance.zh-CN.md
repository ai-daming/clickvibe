# Windows Runner 第二阶段实机验收记录

2026-12-24，关联 [#907](https://github.com/ai-daming/clickvibe/issues/907) 和[实施设计](windows-runner-stage2.zh-CN.md)。本次只使用独立本地项目。**原单在恢复后完成正式检查、独立评审和候选交回。** 独立测试 Server 显示 approval，未授权、未合并。全程只使用一张工单。

## 实机与复核入口

- Windows 11 x64，内部版本 26200。登录桌面会话 1，运行令牌为中等完整性，管理员组未启用。未验证服务或无人登录环境。
- 正式 Windows Runner 由 `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 ./build.sh` 构建。首次样例运行文件 SHA-256 为 `d03d8e0709a8267957e78b20d59f6aaddb6fa1969aa4643a0644ae174a7d0db4`。后续集成修改的定向测试单独记录。
- MXC SDK 1.3.0，Git 2.56.1.windows.2，Go 1.27.4，Node.js 24.16.0。该桌面上的 MSYS Shell 在 MXC 中初始化失败。测试 PATH 使用 Git for Windows 的便携 BusyBox `sh.exe`。Pi 还需要在临时配置中显式指定 shellPath。
- 使用 macOS 上独立的 ClickVibe Server、独立数据目录和一个空白本地 Git 项目。基于 `apps/examples/runner-pi.json`，三个角色均使用 Pi 1.7.0。首次运行使用 glm-5.3-flash，恢复后使用 deepseek-flash。模型调用经临时回环转发，个人凭据留在 Mac。Server 和模型只对本次测试开放。人工审批打开，不自动合并。

## 同一张工单的可复查事实

1. 在独立项目创建 go.mod、add.go 和 add_test.go。基线实现为 `func Add(a, b int) int { return a - b }`。保留四组输入及期望结果，分别为 (2,3,5)、(-1,2,1)、(0,-7,-7)、(0,0,0)。基线 `go test -count=1 .` 报告 Add(2,3) 得到 -1，期望 5。
2. 通过 Server 创建工单 `783b9a5efb33`，要求修复求和并保留签名和测试。工单早于首次项目登记，初次领取返回 204。通过 Server 的 resume 操作把该单从 paused 恢复到 available。复测时可以先登记再建单。
3. 使用正式 Runner 的 `-once` 从空闲状态领单。Server 记录一次成功领取、41 次成功 tick，Git 拉取和两次进度包上传均返回 200。Lead 用 cv_assign 分派给 w1，Worker 运行本机工具、编辑、执行测试、提交并调用 cv_done。Lead 首轮未找到 Bash，补上临时 shellPath 后，Worker 和后续 Lead 会话的本机命令均可执行。
4. Server 的进度引用指向 `bf627f5`。其两个父提交分别为基线 `22971bb420286e5d9817cdb4f6e7ae0dd02c4ad8` 和 Worker 成果 `4a943cfa806612b066648cee707dcba956e3d83b`。从 Server 侧执行 `git diff 22971bb 4a943cf` 仅改动 add.go 一行，结果为 `return a + b`。Windows Worker 两次执行测试成功。将 Server 侧 Worker 提交用 git archive 导出到干净目录后，在 macOS 上独立执行 `go test -count=1 -v .`，TestAdd 通过。
5. 该引用只代表开发进度。创建的样例项目 dev 仍在基线。实机发现硬链接保护问题后停用本轮实例。模型服务同时报告额度不足。首次运行没有完成正式检查、独立评审或交回。

## 同单恢复与交回

在清空测试机上一次运行的会话和缓存后，用修复后的正式 Runner 再次领取原单。Server 保留初次 Worker 的成果。新一轮记录到 29 次成功 tick。Lead 通过 cv_team 找到已恢复的 Worker，复现了基线失败，调用 cv_integrate 接入原提交，再用 cv_review 申请审查。独立 Reviewer 在另一个副本上核对差异并调用 cv_approve。两个模型的结果只证明这次组合，未单独验证任一模型从零完成全流程。

| 复核对象 | Server 侧读回的结果 |
| --- | --- |
| 需求 | 按 protocol.Digest 以 NUL 连接工单 ID、标题和正文重新计算，SHA-256 为 `39ba823b335499251bb6a38751ebeb3a87a92bf5bd52a12503016ddfe9db039e`，与第一轮记录及交回审查一致 |
| Windows 原始检查报告 | 从检查归档读取 bodies/report.json，windows/amd64，review 阶段，工作区干净，执行 `go test -count=1 .`，退出码 0，passed。实际执行提交与检查副本基线均为 `4a943cf` |
| 独立评审 | 第 1 轮 approve。评审基线 `22971bb`，评审对象 `4a943cf`，对应 Worker 的单行修改 |
| 独立本地项目 | 本地测试 PR `ba6250c593e2`，候选分支、PR head、检查提交及审查 head 一致。人工审批开启，Authorized、merged、closed 均为 false。项目 dev 仍指向 `22971bb` |
| 清理 | Runner 正常退出。停止临时 Server 和回环转发，删除测试机的专用临时目录，确认计划任务和测试进程均为 0 |

该 PR 只存在于独立的本地样例项目。样例运行未向 GitHub 发布，也未使用生产任务。取消、超时、进程树回收及拒收旧结果分别通过定向测试覆盖。没有在两张真实模型工单同时运行时撤销其中一张。

## 验证范围

| 范围 | 已取得的证据 |
| --- | --- |
| Windows 隔离 | 两个角色及各自后代的普通文件写入边界、单独取消一棵树、短命令退出、双向传输、中文和空参数批处理、拒绝有损批处理均已实测。初轮发现的硬链接和目录联接问题已修复，启动前检查授权根、其各级父目录和树内文件。 |
| CLI | Pi 真实联网、角色工具回执和会话归档。Claude、Codex 只验证入口识别、工具选择及受控状态材料，未进行真实账户联网或实机多轮会话。 |
| 三端对照 | macOS 定向竞态测试覆盖 Team、模型工具、协议、领取与失效、缓存租约。Linux amd64 仅交叉编译。未执行全仓回归。 |

### 初期 Windows 定向验证（以下失败已修复）

两批独立测试共 86 个顶层测试通过，4 个失败。计数包含测试辅助入口和 3 个临时验证用例，不等同于 86 项验收标准。

- 通过：Worker 的 Git 独立引用、提交导入、普通检出、大小写冲突与模拟符号链接拒绝。合成提交的队列重验、检查失败后保留仓库、拒绝检查改脏的工作区、混合环境过滤和受管缓存租约测试均已运行。
- 通过：进程树取消、超时、管理进程退出。备用 Shell 证据入口单独核对中文管道、退出码 7 和缺少解释器。检查证据入口核对通过、退出码 9、命令缺失及超时。临时验证代码未加入正式 Runner。
- 失败：TestWindowsMXCAliasWriteIsolation、TestWindowsMXCSandboxCommandRejectsJunctionWritableRoot。前者中硬链接写入生效，目录联接内的写入被拒。后者中目录联接被接受为授权根。
- 失败：TestPrivatePackRoundTripsBinaryUnicodeAndModes 的测试副本没有提交者身份，TestPrivateGitBoundaryCarriesFilteredEnvAndNoDuplex 的替身命令未切换工作目录。不能用宿主 Git 配置或从仓库启动测试来代替修复。

### 修复和复验

- Windows 现在拒绝存在硬链接、重解析点或目录联接的可写树，也会拒绝经过目录联接的授权路径。替换为普通独立文件后，真实命令可写，受保护文件的内容和文件身份不变。23 个 MXC 测试入口均通过。每次启动前要遍历可写树。大仓库和大型可写缓存的额外开销，以及启动检查后文件系统并发变化的影响，均未量化。该设计只约束写入范围。
- Git 副本测试改用正式初始化流程准备本地身份。命令替身使用实际工作目录和过滤后的环境。环境变量名比较沿用产品的平台规则。双向 pack 验证二进制、中文空格路径和可执行位，重复内容的大小写冲突、父目录大小写冲突、不可准确检出的符号链接均有定向用例。
- 在 Windows 和 macOS 通过 TestFailedChecksRecheckRepairedCandidate。模拟 CLI 经真实 Team 入口先提交失败内容，检查报告 missing-green，Lead 收到原因并重新分派。第二版通过检查，独立 Reviewer 读取新内容，评审记录的提交、基线和需求摘要与实际候选一致，最终只发布一次。此项覆盖本地恢复机制，未使用远程模型额度。
- macOS 的 Team、模型工具和协议定向竞态测试共 140 个顶层用例通过，另有 Server、Node 和 Go 缓存的定向竞态测试通过。darwin/arm64、windows/amd64、linux/amd64 的上述三个包和 Runner 均通过 go vet。Linux 交叉编译了 Runner 和上述三个包的测试程序。
- 最终集成版在小新通过 86 个 Team 顶层定向测试，含 3 个临时验证入口，未跳过以上失败用例。另一次运行通过协议、模型工具、进程回收与缓存租约用例。正式 Runner 文件 SHA-256 为 `4eea960eecf24fd293832ad28bf377b544ea76e4dfa6da9c44e98730c62585ce`。
